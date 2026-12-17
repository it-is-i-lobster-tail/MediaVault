// Package music is the music backend: artists, albums, tracks and genres
// from music scan roots, per-account playlists, favourites, ratings, queue and
// plays, and the music providers for search, home, sync and artwork. It never
// imports another media module; libraries stay the authorization boundary.
package music

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// Module implements core.Module for music.
type Module struct {
	app *core.App
}

func New() *Module { return &Module{} }

func (m *Module) Name() string { return "music" }

func (m *Module) Open(app *core.App) error { m.app = app; return nil }

func (m *Module) Register(r *core.Router) {
	idem := m.app.Idempotent
	r.Handle("GET", "/artists", core.Listener, m.artists)
	r.Handle("GET", "/artists/{id}", core.Listener, m.artist)
	r.Handle("GET", "/albums", core.Listener, m.albums)
	r.Handle("GET", "/albums/{id}", core.Listener, m.album)
	r.Handle("GET", "/genres", core.Listener, m.genres)
	r.Handle("GET", "/music/tracks", core.Listener, m.tracks, core.QueryLimit(4096)) // ids= takes 100 ids
	r.Handle("GET", "/music/tracks/{id}", core.Listener, m.track)
	r.Handle("GET", "/music/tracks/{id}/audio", core.Listener, m.audio)
	r.Handle("GET", "/me/playlists", core.Listener, m.playlists)
	// Bodies sized to the documented maxima: 5000 playlist entries, 500
	// ids per add or remove, 1000 queue entries (36 bytes per id in JSON),
	// 500 plays (up to about 500 bytes each).
	playlistBody, idsBody, queueBody := core.BodyLimit(256<<10), core.BodyLimit(32<<10), core.BodyLimit(64<<10)
	r.Handle("POST", "/me/playlists", core.Listener, idem(m.createPlaylist), playlistBody)
	r.Handle("POST", "/me/durable/playlists", core.Listener, m.app.DurableCreate(m.createPlaylist), playlistBody)
	r.Handle("GET", "/me/playlists/{id}", core.Listener, m.playlist)
	r.Handle("PUT", "/me/playlists/{id}", core.Listener, idem(m.putPlaylist), playlistBody)
	r.Handle("DELETE", "/me/playlists/{id}", core.Listener, idem(m.deletePlaylist))
	r.Handle("POST", "/me/playlists/{id}/items", core.Listener, idem(m.addItems), idsBody)
	r.Handle("POST", "/me/playlists/{id}/items/remove", core.Listener, idem(m.removeItems), idsBody)
	r.Handle("POST", "/me/playlists/{id}/items/move", core.Listener, idem(m.moveItem))
	r.Handle("PUT", "/me/playlists/{id}/items/order", core.Listener, idem(m.orderItems), playlistBody)
	r.Handle("GET", "/me/favourites", core.Listener, m.favourites)
	r.Handle("PUT", "/me/favourites/{kind}/{id}", core.Listener, idem(m.putFavourite))
	r.Handle("DELETE", "/me/favourites/{kind}/{id}", core.Listener, idem(m.deleteFavourite))
	r.Handle("GET", "/me/ratings/{kind}/{id}", core.Listener, m.rating)
	r.Handle("PUT", "/me/ratings/{kind}/{id}", core.Listener, idem(m.putRating))
	r.Handle("GET", "/me/music-queue", core.Listener, m.queue)
	r.Handle("PUT", "/me/music-queue", core.Listener, idem(m.putQueue), queueBody)
	r.Handle("POST", "/me/plays", core.Listener, idem(m.plays), core.BodyLimit(256<<10)) // 500 plays
	r.Handle("GET", "/admin/libraries/{id}/unmatched", core.AdminOnly, m.unmatched)
	r.Handle("POST", "/admin/libraries/{id}/links", core.AdminOnly, idem(m.link))
}

func (m *Module) MediaKind() string { return core.KindMusic }
func (m *Module) ImportLibrary(ctx context.Context, lib string) error {
	return m.Import(ctx, lib)
}

func (m *Module) MediaKinds() []string { return []string{core.KindMusic} }

// ResolveMedia resolves a logical music track to its default audio version.
func (m *Module) ResolveMedia(ctx context.Context, p core.Principal, ref core.MediaRef) (core.MediaFile, error) {
	var lib, path, codec, digest string
	var size, mtime, duration int64
	var available bool
	e := m.app.Read().QueryRowContext(ctx, `SELECT t.library_id,t.path,t.codec,t.version,t.size,t.mtime_ns,t.duration_ms,t.available FROM music_tracks t
 JOIN grants g ON g.library_id=t.library_id WHERE t.id=? AND g.account_id=?`, ref.ID, p.AccountID).Scan(&lib, &path, &codec, &digest, &size, &mtime, &duration, &available)
	if e != nil {
		return core.MediaFile{}, e
	}
	root := m.app.C.LibraryRoot(lib, core.KindMusic)
	if !available || root == "" {
		return core.MediaFile{}, core.Problem{Status: 409, Code: "media_unavailable"}
	}
	f := core.NewMediaFile(root, path)
	f.Digest, f.Size, f.MTimeNS, f.Codec, f.DurationMS, f.LibraryID, f.Kind = digest, size, mtime, codec, duration, lib, core.KindMusic
	return f, nil
}

func (m *Module) audio(w http.ResponseWriter, r *http.Request, p core.Principal) error {
	version := r.URL.Query().Get("version")
	if version != "" && !core.HashPattern.MatchString(version) {
		return core.ErrInvalid
	}
	// A transcoded profile or a time offset is served by core's
	// ProfileServer (transcoding); without one it is 409 profile_unavailable.
	if core.ProfileRequested(r) {
		ref := core.MediaRef{Kind: core.KindMusic, ID: r.PathValue("id")}
		if version != "" {
			f, e := m.ResolveMedia(r.Context(), p, ref)
			if e != nil {
				return e
			}
			if version != f.Digest {
				return core.Problem{Status: 409, Code: "media_revision_changed"}
			}
		}
		return m.app.ServeProfile(w, r, p, ref)
	}
	return m.app.ServeAudio(w, r, p, func(ctx context.Context) (core.Stream, error) {
		var lib, path, codec, container, digest string
		var size, mtime int64
		var available bool
		e := m.app.Read().QueryRowContext(ctx, `SELECT t.library_id,t.path,t.codec,t.container,t.version,t.size,t.mtime_ns,t.available FROM music_tracks t
 JOIN grants g ON g.library_id=t.library_id WHERE t.id=? AND g.account_id=?`, r.PathValue("id"), p.AccountID).Scan(&lib, &path, &codec, &container, &digest, &size, &mtime, &available)
		if e != nil {
			return core.Stream{}, e
		}
		root := m.app.C.LibraryRoot(lib, core.KindMusic)
		if !available || root == "" {
			return core.Stream{}, core.Problem{Status: 409, Code: "media_unavailable"}
		}
		if version != "" && version != digest {
			return core.Stream{}, core.Problem{Status: 409, Code: "media_revision_changed"}
		}
		return core.Stream{Root: root, Path: path, Digest: digest, Codec: codec, Size: size, MTimeNS: mtime,
			Header:     map[string]string{"Content-Type": catalog.MusicContainers[container], "X-Neptone-Profile": "original", "X-Neptone-Representation-State": "cached"},
			RootFailed: core.Problem{Status: 409, Code: "media_unavailable"}, OpenFailed: core.Problem{Status: 409, Code: "media_revision_changed"}}, nil
	})
}

var _ interface {
	core.Module
	core.ScanImporter
	core.MediaResolver
	core.Searcher
	core.HomeProvider
	core.ChangeFeed
	core.ArtworkProvider
	core.ScanReporter
	core.DownloadExpander
} = (*Module)(nil)

// MediaCounts reports per-library album and track counts for GET /v1/admin/system.
func (m *Module) MediaCounts(ctx context.Context, rd *sql.DB) ([]core.MediaCount, error) {
	tracks, e := core.CountRows(ctx, rd, "music_tracks", "SELECT library_id,count(*) FROM music_tracks GROUP BY library_id")
	if e != nil {
		return nil, e
	}
	albums, e := core.CountRows(ctx, rd, "music_albums", "SELECT library_id,count(*) FROM music_albums GROUP BY library_id")
	return append(tracks, albums...), e
}
