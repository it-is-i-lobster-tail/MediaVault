// Package podcast is the podcast backend: shows, episodes and editions from
// collector reports, listener follow/state, progress, queue, bookmarks,
// retention and the podcast operator routes. It keeps its own source model
// and API-private media store; it does not use scan manifests.
package podcast

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

type (
	principal     = audiocore.Principal
	problem       = audiocore.Problem
	PodcastSource = audiocore.PodcastSource
	PodcastConfig = audiocore.PodcastConfig
)

var invalid, missing = audiocore.ErrInvalid, audiocore.ErrNotFound

// Module implements audiocore.Module for podcasts. It is enabled only when the
// configuration has a podcasts section; its tables always exist.
type Module struct {
	app *audiocore.App
	// podMu serializes report imports.
	podMu sync.Mutex
	// podStreams counts active streams per library/digest; guarded by app.LockStreams.
	podStreams map[string]int
	log        *audiocore.ChangeLog
	// ix is the podcasts search index (search.go); nil while disabled.
	ix *search.Index
}

func New() *Module {
	m := &Module{}
	m.log = &audiocore.ChangeLog{Table: "podcast_changes", Kinds: feedKinds, Snapshot: snapshotIDs, Resolve: m.resolve, Finish: m.finish}
	return m
}

func (m *Module) Name() string { return "podcast" }

// Configured reports whether c mounts the podcasts: the server lists the
// service from it before the module is open, so the two cannot disagree.
func Configured(c audiocore.Config) bool { return c.Podcasts != nil }

func (m *Module) Enabled() bool { return m.app != nil && Configured(m.app.C) }
func (m *Module) Open(app *audiocore.App) error {
	m.app = app
	app.RegisterCatalog(audiocore.KindPodcast, "SELECT library FROM podcast_shows WHERE id=?", map[string]string{
		"show":    "SELECT id FROM podcast_shows WHERE library=?",
		"episode": "SELECT id FROM podcast_episodes WHERE show_id IN (SELECT id FROM podcast_shows WHERE library=?)",
	}, "DELETE FROM podcast_receipts WHERE source IN (SELECT source FROM podcast_shows WHERE library=?)",
		"DELETE FROM podcast_reservation_uses WHERE source IN (SELECT source FROM podcast_shows WHERE library=?)")
	if !Configured(app.C) {
		return nil
	}
	if e := m.openSearch(); e != nil {
		return e
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	return m.reconcilePodcasts(ctx)
}
func (m *Module) Register(r *audiocore.Router) {
	r.Handle("GET", "/shows", audiocore.Listener, m.podShows)
	r.Handle("GET", "/shows/{id}", audiocore.Listener, m.podShows)
	r.Handle("GET", "/shows/{id}/episodes", audiocore.Listener, m.podEpisodes)
	r.Handle("GET", "/episodes/{id}", audiocore.Listener, m.podEpisodes)
	r.Handle("GET", "/episodes/{id}/audio", audiocore.Listener, m.podAudio)
	r.Handle("GET", "/episodes/{id}/delivery", audiocore.Listener, audiocore.NotBuilt)
	r.Handle("GET", "/me/inbox", audiocore.Listener, m.podEpisodes)
	r.Handle("GET", "/me/episodes/{id}/progress", audiocore.Listener, m.podGetProgress)
	r.Handle("PUT", "/me/episodes/{id}/progress", audiocore.Listener, m.app.Idempotent(m.podPutProgress))
	r.Handle("PATCH", "/me/episodes/{id}", audiocore.Listener, m.app.Idempotent(m.podState))
	r.Handle("PUT", "/me/follows/{id}", audiocore.Listener, m.app.Idempotent(m.podFollow))
	r.Handle("DELETE", "/me/follows/{id}", audiocore.Listener, m.app.Idempotent(m.podFollow))
	r.Handle("GET", "/me/queue", audiocore.Listener, m.podQueue)
	r.Handle("PUT", "/me/queue", audiocore.Listener, m.app.Idempotent(m.podQueue))
	r.Handle("GET", "/admin/podcast-sources", audiocore.AdminOnly, m.podSources)
	r.Handle("GET", "/admin/podcast-runs", audiocore.AdminOnly, m.podRuns)
	r.Handle("GET", "/admin/episodes/{id}/editions", audiocore.AdminOnly, m.podEditions)
	r.Handle("POST", "/admin/episodes/{id}/edition", audiocore.AdminOnly, m.app.Idempotent(m.podApproveEdition))
}

func (m *Module) Ingest(ctx context.Context) error { return m.ImportPodcasts(ctx) }

func (m *Module) Healthy(ctx context.Context) bool {
	p := m.app.C.Podcasts
	return p == nil || audiocore.WritableDir(p.Store) && audiocore.ReadableDir(p.Staging) && audiocore.ReadableDir(p.Reports)
}

// Continue is the "episodes" member of GET /v1/me/continue.
func (m *Module) Continue(ctx context.Context, p principal) (string, any, error) {
	out, e := m.podContinue(ctx, p)
	return "episodes", out, e
}

func (m *Module) BookmarkSelectors() []string { return []string{"episode_id", "edition_id"} }
func (m *Module) ListBookmarks(ctx context.Context, p principal) (string, any, error) {
	out, e := m.podBookmarks(ctx, p)
	return "episode_bookmarks", out, e
}
func (m *Module) AddBookmark(w http.ResponseWriter, r *http.Request, p principal, raw []byte) error {
	// The audiobook members are accepted only empty, as in the baseline union body.
	var v struct {
		podBookmark
		BookID        string `json:"book_id"`
		TrackID       string `json:"track_id"`
		MediaRevision string `json:"media_revision"`
		Completed     bool   `json:"completed"`
		Revision      string `json:"revision"`
	}
	if e := audiocore.Decode(strings.NewReader(string(raw)), &v, 16<<10); e != nil {
		return invalid
	}
	if strings.TrimSpace(v.Label) == "" || len(v.Label) > 200 || v.ID != "" || v.Completed || !audiocore.ValidID(v.Episode) || !audiocore.ValidID(v.Edition) || v.BookID != "" || v.TrackID != "" || v.MediaRevision != "" || v.Revision != "" {
		return invalid
	}
	return m.addPodBookmark(w, r, p, v.podBookmark)
}
func (m *Module) DeleteBookmark(ctx context.Context, tx *sql.Tx, p principal, id string) (bool, error) {
	var episode string
	e := tx.QueryRowContext(ctx, `SELECT n.episode FROM podcast_bookmarks n JOIN podcast_episodes ep ON ep.id=n.episode JOIN podcast_shows s ON s.id=ep.show_id
 WHERE `+p.VisibleSQL("s.library", "s.id")+` AND n.id=? AND n.account=?`, p.VisibleArgs(id, p.AccountID)...).Scan(&episode)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if _, e = tx.ExecContext(ctx, "DELETE FROM podcast_bookmarks WHERE id=? AND account=?", id, p.AccountID); e != nil {
		return false, e
	}
	return true, m.logEpisode(ctx, tx, p.AccountID, "episode_bookmark", episode, id)
}
func (m *Module) CountBookmarks(ctx context.Context, q audiocore.RowQuery, account string) (n int, e error) {
	e = q.QueryRowContext(ctx, "SELECT count(*) FROM podcast_bookmarks WHERE account=?", account).Scan(&n)
	return
}

func (m *Module) MediaKinds() []string { return []string{audiocore.KindPodcast} }

// ResolveMedia resolves an episode's current edition for an authorized principal.
func (m *Module) ResolveMedia(ctx context.Context, p principal, ref audiocore.MediaRef) (audiocore.MediaFile, error) {
	var title, lib, digest, codec, edition string
	var size, mtime, duration int64
	var avail bool
	e := m.app.Read().QueryRowContext(ctx, `SELECT s.id,s.library,coalesce(d.digest,''),coalesce(d.codec,''),coalesce(d.duration,0),coalesce(b.size,0),coalesce(b.mtime,0),coalesce(b.present,0),coalesce(d.id,'')
 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id
 LEFT JOIN podcast_editions d ON d.id=e.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE e.id=?`, ref.ID).Scan(&title, &lib, &digest, &codec, &duration, &size, &mtime, &avail, &edition)
	if e != nil {
		return audiocore.MediaFile{}, e
	}
	if !p.CanView(lib, title) {
		return audiocore.MediaFile{}, sql.ErrNoRows
	}
	if !avail {
		return audiocore.MediaFile{}, problem{Status: 409, Code: "episode_audio_unavailable"}
	}
	f := audiocore.NewMediaFile(m.app.C.Podcasts.Store, lib+"/"+digest)
	f.Digest, f.Size, f.MTimeNS, f.Codec, f.DurationMS, f.LibraryID, f.Kind, f.EditionID = digest, size, mtime, codec, duration, lib, audiocore.KindPodcast, edition
	f.TitleID = title
	return f, nil
}

func (m *Module) DownloadKinds() []string { return []string{"episode"} }

// ExpandDownload resolves a granted episode to its current edition.
func (m *Module) ExpandDownload(ctx context.Context, p principal, kind, id string) ([]audiocore.MediaRef, error) {
	var one int
	if e := m.app.Read().QueryRowContext(ctx, `SELECT 1 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id AND `+p.VisibleSQL("s.library", "s.id")+`
 WHERE e.id=? AND e.current_edition IS NOT NULL`, p.VisibleArgs(id)...).Scan(&one); e != nil {
		return nil, e
	}
	return []audiocore.MediaRef{{Kind: audiocore.KindPodcast, ID: id}}, nil
}

var _ interface {
	audiocore.Module
	audiocore.DownloadExpander
	audiocore.Conditional
	audiocore.Ingester
	audiocore.HealthChecker
	audiocore.ContinueProvider
	audiocore.BookmarkProvider
	audiocore.MediaResolver
	audiocore.Searcher
	audiocore.HomeProvider
	audiocore.ChangeFeed
	audiocore.ArtworkProvider
} = (*Module)(nil)

// MediaCounts reports per-library show and episode counts for GET /v1/admin/system.
func (m *Module) MediaCounts(ctx context.Context, rd *sql.DB, p audiocore.Principal) ([]audiocore.MediaCount, error) {
	shows, e := audiocore.CountRows(ctx, rd, "podcast_shows", "SELECT library,count(*) FROM podcast_shows WHERE "+p.VisibleSQL("library", "NULL")+" GROUP BY library", p.VisibleArgs()...)
	if e != nil {
		return nil, e
	}
	eps, e := audiocore.CountRows(ctx, rd, "podcast_episodes", "SELECT s.library,count(*) FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id WHERE "+p.VisibleSQL("s.library", "NULL")+" GROUP BY s.library", p.VisibleArgs()...)
	return append(shows, eps...), e
}
