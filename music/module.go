// Package music is the music backend: artists, albums, tracks and genres
// from music scan roots, per-account playlists, favourites, ratings, queue and
// plays, and the music providers for search, home, sync and artwork. It never
// imports another media module; libraries stay the authorization boundary.
package music

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

// Module implements audiocore.Module for music.
type Module struct {
	app *audiocore.App
	ix  *search.Index // handed to the host in Open, which closes it
}

func New() *Module { return &Module{} }

func (m *Module) Name() string { return "music" }

func (m *Module) Open(app *audiocore.App) error {
	m.app = app
	app.RegisterCatalog(audiocore.KindMusic, "SELECT library_id FROM music_albums WHERE id=?", map[string]string{
		"album":       "SELECT id FROM music_albums WHERE library_id=?",
		"music_track": "SELECT id FROM music_tracks WHERE library_id=?",
		"artist":      "SELECT artist_id||'@'||library_id FROM music_artist_stats WHERE library_id=?",
		"genre":       "SELECT genre_id||'@'||library_id FROM music_genre_stats WHERE library_id=?",
	},
		"DELETE FROM music_favourites WHERE (kind='album' AND item_id IN (SELECT id FROM music_albums WHERE library_id=?1)) OR (kind='music_track' AND item_id IN (SELECT id FROM music_tracks WHERE library_id=?1))",
		"DELETE FROM music_ratings WHERE (kind='album' AND item_id IN (SELECT id FROM music_albums WHERE library_id=?1)) OR (kind='music_track' AND item_id IN (SELECT id FROM music_tracks WHERE library_id=?1))")
	return m.openSearch(app)
}

func (m *Module) Register(r *audiocore.Router) {
	idem := m.app.Idempotent
	r.Handle("GET", "/artists", audiocore.Listener, m.artists)
	r.Handle("GET", "/artists/{id}", audiocore.Listener, m.artist)
	r.Handle("GET", "/albums", audiocore.Listener, m.albums)
	r.Handle("GET", "/albums/{id}", audiocore.Listener, m.album)
	r.Handle("GET", "/genres", audiocore.Listener, m.genres)
	r.Handle("GET", "/music/tracks", audiocore.Listener, m.tracks, audiocore.QueryLimit(4096)) // ids= takes 100 ids
	r.Handle("GET", "/music/tracks/{id}", audiocore.Listener, m.track)
	r.Handle("GET", "/music/tracks/{id}/audio", audiocore.Listener, m.audio)
	r.Handle("GET", "/music/tracks/{id}/delivery", audiocore.Listener, audiocore.NotBuilt)
	r.Handle("GET", "/me/playlists", audiocore.Listener, m.playlists)
	// Bodies sized to the documented maxima: 5000 playlist entries, 500
	// ids per add or remove, 1000 queue entries (36 bytes per id in JSON),
	// 500 plays (up to about 500 bytes each).
	playlistBody, idsBody, queueBody := audiocore.BodyLimit(256<<10), audiocore.BodyLimit(32<<10), audiocore.BodyLimit(64<<10)
	r.Handle("POST", "/me/playlists", audiocore.Listener, idem(m.createPlaylist), playlistBody)
	r.Handle("POST", "/me/durable/playlists", audiocore.Listener, m.app.DurableCreate(m.createPlaylist), playlistBody)
	r.Handle("GET", "/me/playlists/{id}", audiocore.Listener, m.playlist)
	r.Handle("PUT", "/me/playlists/{id}", audiocore.Listener, idem(m.putPlaylist), playlistBody)
	r.Handle("DELETE", "/me/playlists/{id}", audiocore.Listener, idem(m.deletePlaylist))
	r.Handle("POST", "/me/playlists/{id}/items", audiocore.Listener, idem(m.addItems), idsBody)
	r.Handle("POST", "/me/playlists/{id}/items/remove", audiocore.Listener, idem(m.removeItems), idsBody)
	r.Handle("POST", "/me/playlists/{id}/items/move", audiocore.Listener, idem(m.moveItem))
	r.Handle("PUT", "/me/playlists/{id}/items/order", audiocore.Listener, idem(m.orderItems), playlistBody)
	r.Handle("GET", "/me/favourites", audiocore.Listener, m.favourites)
	r.Handle("PUT", "/me/favourites/{kind}/{id}", audiocore.Listener, idem(m.putFavourite))
	r.Handle("DELETE", "/me/favourites/{kind}/{id}", audiocore.Listener, idem(m.deleteFavourite))
	r.Handle("GET", "/me/ratings/{kind}/{id}", audiocore.Listener, m.rating)
	r.Handle("PUT", "/me/ratings/{kind}/{id}", audiocore.Listener, idem(m.putRating))
	r.Handle("GET", "/me/music-queue", audiocore.Listener, m.queue)
	r.Handle("PUT", "/me/music-queue", audiocore.Listener, idem(m.putQueue), queueBody)
	r.Handle("POST", "/me/plays", audiocore.Listener, idem(m.plays), audiocore.BodyLimit(256<<10)) // 500 plays
	r.Handle("GET", "/admin/libraries/{id}/unmatched", audiocore.AdminOnly, m.unmatched)
	r.Handle("POST", "/admin/libraries/{id}/links", audiocore.AdminOnly, idem(m.link))
}

func (m *Module) MediaKind() string { return audiocore.KindMusic }
func (m *Module) ImportLibrary(ctx context.Context, lib string) error {
	return m.Import(ctx, lib)
}

func (m *Module) MediaKinds() []string { return []string{audiocore.KindMusic} }

// ResolveMedia resolves a logical music track to its default audio version.
func (m *Module) ResolveMedia(ctx context.Context, p audiocore.Principal, ref audiocore.MediaRef) (audiocore.MediaFile, error) {
	var title, lib, path, codec, digest string
	var size, mtime, duration int64
	var available bool
	e := m.app.Read().QueryRowContext(ctx, `SELECT t.album_id,t.library_id,t.path,t.codec,t.version,t.size,t.mtime_ns,t.duration_ms,t.available FROM music_tracks t
 WHERE t.id=?`, ref.ID).Scan(&title, &lib, &path, &codec, &digest, &size, &mtime, &duration, &available)
	if e != nil {
		return audiocore.MediaFile{}, e
	}
	if !p.CanView(lib, title) {
		return audiocore.MediaFile{}, sql.ErrNoRows
	}
	root := m.app.LibraryRoot(lib, audiocore.KindMusic)
	if !available || root == "" {
		return audiocore.MediaFile{}, audiocore.Problem{Status: 409, Code: "media_unavailable"}
	}
	f := audiocore.NewMediaFile(root, path)
	f.Digest, f.Size, f.MTimeNS, f.Codec, f.DurationMS, f.LibraryID, f.Kind = digest, size, mtime, codec, duration, lib, audiocore.KindMusic
	f.TitleID = title
	return f, nil
}

func (m *Module) audio(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	version := r.URL.Query().Get("version")
	if version != "" && !audiocore.HashPattern.MatchString(version) {
		return audiocore.ErrInvalid
	}
	// A transcoded profile or a time offset is served by core's
	// ProfileServer (transcoding); without one it is 409 profile_unavailable.
	if audiocore.ProfileRequested(r) {
		ref := audiocore.MediaRef{Kind: audiocore.KindMusic, ID: r.PathValue("id")}
		if version != "" {
			f, e := m.ResolveMedia(r.Context(), p, ref)
			if e != nil {
				return e
			}
			if version != f.Digest {
				return audiocore.Problem{Status: 409, Code: "media_revision_changed"}
			}
		}
		return m.app.ServeProfile(w, r, p, ref)
	}
	return m.app.ServeAudio(w, r, p, func(ctx context.Context, p audiocore.Principal) (audiocore.Stream, error) {
		var lib, path, codec, container, digest string
		var size, mtime int64
		var available bool
		e := m.app.Read().QueryRowContext(ctx, `SELECT t.library_id,t.path,t.codec,t.container,t.version,t.size,t.mtime_ns,t.available FROM music_tracks t
 WHERE `+p.VisibleSQL("t.library_id", "t.album_id")+` AND t.id=?`, p.VisibleArgs(r.PathValue("id"))...).Scan(&lib, &path, &codec, &container, &digest, &size, &mtime, &available)
		if e != nil {
			return audiocore.Stream{}, e
		}
		root := m.app.LibraryRoot(lib, audiocore.KindMusic)
		if !available || root == "" {
			return audiocore.Stream{}, audiocore.Problem{Status: 409, Code: "media_unavailable"}
		}
		if version != "" && version != digest {
			return audiocore.Stream{}, audiocore.Problem{Status: 409, Code: "media_revision_changed"}
		}
		return audiocore.Stream{Root: root, Path: path, Digest: digest, Codec: codec, Size: size, MTimeNS: mtime,
			Header:     map[string]string{"Content-Type": catalog.MusicContainers[container], "X-MediaVault-Profile": "original", "X-MediaVault-Representation-State": "cached"},
			RootFailed: audiocore.Problem{Status: 409, Code: "media_unavailable"}, OpenFailed: audiocore.Problem{Status: 409, Code: "media_revision_changed"}}, nil
	})
}

var _ interface {
	audiocore.Module
	audiocore.ScanImporter
	audiocore.MediaResolver
	audiocore.Searcher
	audiocore.HomeProvider
	audiocore.ChangeFeed
	audiocore.ArtworkProvider
	audiocore.ScanReporter
	audiocore.DownloadExpander
} = (*Module)(nil)

// MediaCounts reports per-library album and track counts for GET /v1/admin/system.
func (m *Module) MediaCounts(ctx context.Context, rd *sql.DB, p audiocore.Principal) ([]audiocore.MediaCount, error) {
	tracks, e := audiocore.CountRows(ctx, rd, "music_tracks", "SELECT library_id,count(*) FROM music_tracks WHERE "+p.VisibleSQL("library_id", "NULL")+" GROUP BY library_id", p.VisibleArgs()...)
	if e != nil {
		return nil, e
	}
	albums, e := audiocore.CountRows(ctx, rd, "music_albums", "SELECT library_id,count(*) FROM music_albums WHERE "+p.VisibleSQL("library_id", "NULL")+" GROUP BY library_id", p.VisibleArgs()...)
	return append(tracks, albums...), e
}
