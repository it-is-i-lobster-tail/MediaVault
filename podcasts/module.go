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

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

const podcastSchema = `
CREATE TABLE podcast_shows(id TEXT PRIMARY KEY, source TEXT NOT NULL UNIQUE, library TEXT NOT NULL REFERENCES libraries, title TEXT NOT NULL, publisher TEXT NOT NULL, generation INTEGER NOT NULL DEFAULT 0, refreshed INTEGER NOT NULL DEFAULT 0);
CREATE TABLE podcast_episodes(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT NOT NULL UNIQUE,show_id TEXT NOT NULL REFERENCES podcast_shows, source_key TEXT NOT NULL, title TEXT NOT NULL, notes TEXT NOT NULL,published TEXT NOT NULL,seen_generation INTEGER NOT NULL,status TEXT NOT NULL,current_edition TEXT, UNIQUE(show_id,source_key));
CREATE INDEX podcast_episodes_show ON podcast_episodes(show_id,seq);
CREATE TABLE podcast_blobs(library TEXT REFERENCES libraries,digest TEXT,size INTEGER NOT NULL,mtime INTEGER NOT NULL,present INTEGER NOT NULL,PRIMARY KEY(library,digest));
CREATE TABLE podcast_editions(id TEXT PRIMARY KEY,episode TEXT NOT NULL REFERENCES podcast_episodes(id),digest TEXT NOT NULL,codec TEXT NOT NULL,duration INTEGER NOT NULL,UNIQUE(episode,digest));
CREATE INDEX podcast_editions_blob ON podcast_editions(digest);
CREATE TABLE podcast_receipts(source TEXT NOT NULL,batch TEXT NOT NULL,generation INTEGER NOT NULL,report_digest TEXT NOT NULL,committed INTEGER NOT NULL,PRIMARY KEY(source,batch));
CREATE TABLE podcast_reservation_uses(source TEXT NOT NULL,reservation TEXT NOT NULL,PRIMARY KEY(source,reservation));
CREATE TABLE podcast_follows(account TEXT REFERENCES accounts,show_id TEXT REFERENCES podcast_shows,after_seq INTEGER NOT NULL,PRIMARY KEY(account,show_id));
CREATE TABLE podcast_states(account TEXT REFERENCES accounts,episode TEXT REFERENCES podcast_episodes(id),read INTEGER NOT NULL DEFAULT 0,pin INTEGER NOT NULL DEFAULT 0,played INTEGER NOT NULL DEFAULT 0,played_at INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(account,episode));
CREATE TABLE podcast_progress(account TEXT REFERENCES accounts,episode TEXT REFERENCES podcast_episodes(id),edition TEXT NOT NULL REFERENCES podcast_editions,position INTEGER NOT NULL,completed INTEGER NOT NULL,revision TEXT NOT NULL,updated INTEGER NOT NULL,PRIMARY KEY(account,episode));
CREATE TABLE podcast_queue(account TEXT REFERENCES accounts,episode TEXT REFERENCES podcast_episodes(id),ordinal INTEGER NOT NULL,PRIMARY KEY(account,episode),UNIQUE(account,ordinal));
CREATE TABLE podcast_queue_revisions(account TEXT PRIMARY KEY REFERENCES accounts,revision TEXT NOT NULL);
CREATE TABLE podcast_bookmarks(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES accounts,episode TEXT NOT NULL REFERENCES podcast_episodes(id),edition TEXT NOT NULL REFERENCES podcast_editions,position INTEGER NOT NULL,label TEXT NOT NULL);
`

type (
	principal     = core.Principal
	problem       = core.Problem
	PodcastSource = core.PodcastSource
	PodcastConfig = core.PodcastConfig
)

var invalid, missing = core.ErrInvalid, core.ErrNotFound

// Module implements core.Module for podcasts. It is enabled only when the
// configuration has a podcasts section; its tables always exist.
type Module struct {
	app *core.App
	cfg core.Config
	// podMu serializes report import against backup snapshots.
	podMu sync.Mutex
	// podStreams counts active streams per library/digest; guarded by app.LockStreams.
	podStreams map[string]int
	log        *core.ChangeLog
}

func New() *Module {
	m := &Module{}
	m.log = &core.ChangeLog{Table: "podcast_changes", Kinds: feedKinds, Snapshot: snapshotIDs, Resolve: m.resolve, Finish: m.finish}
	return m
}

func (m *Module) Name() string { return "podcast" }
func (m *Module) Migrations() []core.Migration {
	return []core.Migration{{Version: 1, Name: "baseline", Legacy: 2, SQL: podcastSchema}, {Version: 2, Name: "bookmark creation order", SQL: `
ALTER TABLE podcast_bookmarks ADD COLUMN created_seq INTEGER NOT NULL DEFAULT 0;
UPDATE podcast_bookmarks SET created_seq=rowid;`}, {Version: 3, Name: "artwork, search and change feed", SQL: podcastV3}}
}

const podcastV3 = `
ALTER TABLE podcast_shows ADD COLUMN artwork TEXT NOT NULL DEFAULT '';
ALTER TABLE podcast_episodes ADD COLUMN artwork TEXT NOT NULL DEFAULT '';
ALTER TABLE podcast_episodes ADD COLUMN added_ns INTEGER NOT NULL DEFAULT 0;
UPDATE podcast_episodes SET added_ns=CAST(strftime('%s','now') AS INTEGER)*1000000000;
ALTER TABLE podcast_queue_revisions ADD COLUMN updated INTEGER NOT NULL DEFAULT 0;
CREATE INDEX podcast_shows_artwork ON podcast_shows(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_artwork ON podcast_episodes(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_added ON podcast_episodes(added_ns);
CREATE INDEX podcast_progress_account ON podcast_progress(account,updated);
CREATE TABLE podcast_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,library_id TEXT NOT NULL,account_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,at_ns INTEGER NOT NULL);
CREATE INDEX podcast_changes_by_key ON podcast_changes(library_id,account_id,kind,item_id);
CREATE INDEX podcast_changes_by_account ON podcast_changes(account_id,kind,item_id);
CREATE INDEX podcast_changes_by_time ON podcast_changes(at_ns);
CREATE TABLE podcast_changes_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO podcast_changes_feed VALUES(1,0);
CREATE VIRTUAL TABLE podcast_search USING fts5(id UNINDEXED,kind UNINDEXED,title,subtitle,tokenize='unicode61');
INSERT INTO podcast_search SELECT id,'show',title,publisher FROM podcast_shows;
INSERT INTO podcast_search SELECT id,'episode',title,'' FROM podcast_episodes;
CREATE TRIGGER podcast_search_show_insert AFTER INSERT ON podcast_shows BEGIN
 INSERT INTO podcast_search VALUES(new.id,'show',new.title,new.publisher);
END;
CREATE TRIGGER podcast_search_show_update AFTER UPDATE OF title,publisher ON podcast_shows BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
 INSERT INTO podcast_search VALUES(new.id,'show',new.title,new.publisher);
END;
CREATE TRIGGER podcast_search_show_delete AFTER DELETE ON podcast_shows BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
END;
CREATE TRIGGER podcast_search_episode_insert AFTER INSERT ON podcast_episodes BEGIN
 INSERT INTO podcast_search VALUES(new.id,'episode',new.title,'');
END;
CREATE TRIGGER podcast_search_episode_update AFTER UPDATE OF title ON podcast_episodes BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
 INSERT INTO podcast_search VALUES(new.id,'episode',new.title,'');
END;
CREATE TRIGGER podcast_search_episode_delete AFTER DELETE ON podcast_episodes BEGIN
 DELETE FROM podcast_search WHERE id=old.id;
END;
`

func (m *Module) Enabled() bool { return m.app != nil && m.app.C.Podcasts != nil }
func (m *Module) Open(app *core.App) error {
	m.app = app
	if app.C.Podcasts == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	unlock, err := app.LockPodcastStore(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	return m.reconcilePodcasts(ctx)
}
func (m *Module) Register(r *core.Router) {
	r.Handle("GET", "/shows", core.Listener, m.podShows)
	r.Handle("GET", "/shows/{id}", core.Listener, m.podShows)
	r.Handle("GET", "/shows/{id}/episodes", core.Listener, m.podEpisodes)
	r.Handle("GET", "/episodes/{id}", core.Listener, m.podEpisodes)
	r.Handle("GET", "/episodes/{id}/audio", core.Listener, m.podAudio)
	r.Handle("GET", "/me/inbox", core.Listener, m.podEpisodes)
	r.Handle("GET", "/me/episodes/{id}/progress", core.Listener, m.podGetProgress)
	r.Handle("PUT", "/me/episodes/{id}/progress", core.Listener, m.app.Idempotent(m.podPutProgress))
	r.Handle("PATCH", "/me/episodes/{id}", core.Listener, m.app.Idempotent(m.podState))
	r.Handle("PUT", "/me/follows/{id}", core.Listener, m.app.Idempotent(m.podFollow))
	r.Handle("DELETE", "/me/follows/{id}", core.Listener, m.app.Idempotent(m.podFollow))
	r.Handle("GET", "/me/queue", core.Listener, m.podQueue)
	r.Handle("PUT", "/me/queue", core.Listener, m.app.Idempotent(m.podQueue))
	r.Handle("GET", "/admin/podcast-sources", core.AdminOnly, m.podSources)
	r.Handle("GET", "/admin/podcast-runs", core.AdminOnly, m.podRuns)
	r.Handle("GET", "/admin/episodes/{id}/editions", core.AdminOnly, m.podEditions)
	r.Handle("POST", "/admin/episodes/{id}/edition", core.AdminOnly, m.app.Idempotent(m.podApproveEdition))
}

func (m *Module) Ingest(ctx context.Context) error { return m.ImportPodcasts(ctx) }

func (m *Module) Healthy(ctx context.Context) bool {
	p := m.app.C.Podcasts
	return p == nil || core.WritableDir(p.Store) && core.ReadableDir(p.Staging) && core.ReadableDir(p.Reports)
}

func (m *Module) BackupLock() func() {
	m.podMu.Lock()
	return m.podMu.Unlock
}
func (m *Module) BackupFiles(ctx context.Context, app *core.App, snapshot *sql.DB, stage string) (map[string]any, error) {
	blobs, e := backupPodcastFiles(ctx, app.C.Podcasts, snapshot, stage)
	if e != nil {
		return nil, e
	}
	return map[string]any{"podcast_blobs": blobs, "podcast_config": app.C.Podcasts}, nil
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
	if e := core.Decode(strings.NewReader(string(raw)), &v, 16<<10); e != nil {
		return invalid
	}
	if strings.TrimSpace(v.Label) == "" || len(v.Label) > 200 || v.ID != "" || v.Completed || !core.ValidID(v.Episode) || !core.ValidID(v.Edition) || v.BookID != "" || v.TrackID != "" || v.MediaRevision != "" || v.Revision != "" {
		return invalid
	}
	return m.addPodBookmark(w, r, p, v.podBookmark)
}
func (m *Module) DeleteBookmark(ctx context.Context, tx *sql.Tx, p principal, id string) (bool, error) {
	var episode string
	e := tx.QueryRowContext(ctx, `SELECT n.episode FROM podcast_bookmarks n JOIN podcast_episodes ep ON ep.id=n.episode JOIN podcast_shows s ON s.id=ep.show_id
 JOIN grants g ON g.library_id=s.library AND g.account_id=n.account WHERE n.id=? AND n.account=?`, id, p.AccountID).Scan(&episode)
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
func (m *Module) CountBookmarks(ctx context.Context, q core.RowQuery, account string) (n int, e error) {
	e = q.QueryRowContext(ctx, "SELECT count(*) FROM podcast_bookmarks WHERE account=?", account).Scan(&n)
	return
}

func (m *Module) MediaKinds() []string { return []string{core.KindPodcast} }

// ResolveMedia resolves an episode's current edition for an authorized principal.
func (m *Module) ResolveMedia(ctx context.Context, p principal, ref core.MediaRef) (core.MediaFile, error) {
	var lib, digest, codec, edition string
	var size, mtime, duration int64
	var avail bool
	e := m.app.Read().QueryRowContext(ctx, `SELECT s.library,coalesce(d.digest,''),coalesce(d.codec,''),coalesce(d.duration,0),coalesce(b.size,0),coalesce(b.mtime,0),coalesce(b.present,0),coalesce(d.id,'')
 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN grants g ON g.library_id=s.library AND g.account_id=?
 LEFT JOIN podcast_editions d ON d.id=e.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE e.id=?`, p.AccountID, ref.ID).Scan(&lib, &digest, &codec, &duration, &size, &mtime, &avail, &edition)
	if e != nil {
		return core.MediaFile{}, e
	}
	if !avail {
		return core.MediaFile{}, problem{Status: 409, Code: "episode_audio_unavailable"}
	}
	f := core.NewMediaFile(m.app.C.Podcasts.Store, lib+"/"+digest)
	f.Digest, f.Size, f.MTimeNS, f.Codec, f.DurationMS, f.LibraryID, f.Kind, f.EditionID = digest, size, mtime, codec, duration, lib, core.KindPodcast, edition
	return f, nil
}

func (m *Module) DownloadKinds() []string { return []string{"episode"} }

// ExpandDownload resolves a granted episode to its current edition.
func (m *Module) ExpandDownload(ctx context.Context, p principal, kind, id string) ([]core.MediaRef, error) {
	var one int
	if e := m.app.Read().QueryRowContext(ctx, `SELECT 1 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN grants g ON g.library_id=s.library AND g.account_id=?
 WHERE e.id=? AND e.current_edition IS NOT NULL`, p.AccountID, id).Scan(&one); e != nil {
		return nil, e
	}
	return []core.MediaRef{{Kind: core.KindPodcast, ID: id}}, nil
}

var _ interface {
	core.Module
	core.DownloadExpander
	core.Conditional
	core.Ingester
	core.HealthChecker
	core.BackupContributor
	core.ContinueProvider
	core.BookmarkProvider
	core.MediaResolver
	core.Searcher
	core.HomeProvider
	core.ChangeFeed
	core.ArtworkProvider
} = (*Module)(nil)

// MediaCounts reports per-library show and episode counts for GET /v1/admin/system.
func (m *Module) MediaCounts(ctx context.Context, rd *sql.DB) ([]core.MediaCount, error) {
	shows, e := core.CountRows(ctx, rd, "podcast_shows", "SELECT library,count(*) FROM podcast_shows GROUP BY library")
	if e != nil {
		return nil, e
	}
	eps, e := core.CountRows(ctx, rd, "podcast_episodes", "SELECT s.library,count(*) FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id GROUP BY s.library")
	return append(shows, eps...), e
}
