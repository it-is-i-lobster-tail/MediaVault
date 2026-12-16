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

func (m *Module) Migrations() []core.Migration {
	return []core.Migration{{Version: 1, Name: "catalog and listener state", SQL: `
CREATE TABLE music_scans(library_id TEXT PRIMARY KEY REFERENCES libraries,generation INTEGER NOT NULL,digest TEXT NOT NULL,accepted_ns INTEGER NOT NULL,files INTEGER NOT NULL,errors INTEGER NOT NULL);
CREATE TABLE music_artists(id TEXT PRIMARY KEY,name TEXT NOT NULL,sort_name TEXT NOT NULL,mbid TEXT NOT NULL,added_ns INTEGER NOT NULL,shuffle INTEGER NOT NULL);
CREATE TABLE music_albums(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries,title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,
 compilation INTEGER NOT NULL,year INTEGER NOT NULL,original_year INTEGER NOT NULL,mb_release TEXT NOT NULL,mb_release_group TEXT NOT NULL,rg_gain REAL,rg_peak REAL,artwork TEXT NOT NULL,
 disc_count INTEGER NOT NULL,track_count INTEGER NOT NULL,duration_ms INTEGER NOT NULL,added_ns INTEGER NOT NULL,available INTEGER NOT NULL,shuffle INTEGER NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_albums_by_library ON music_albums(library_id,available);
CREATE INDEX music_albums_by_artist ON music_albums(artist_id);
CREATE TABLE music_tracks(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries,album_id TEXT NOT NULL REFERENCES music_albums,title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_sort TEXT NOT NULL,
 disc INTEGER NOT NULL,number INTEGER NOT NULL,year INTEGER NOT NULL,compilation INTEGER NOT NULL,mb_recording TEXT NOT NULL,mb_track TEXT NOT NULL,mb_release TEXT NOT NULL,mb_artists TEXT NOT NULL,
 rg_track_gain REAL,rg_track_peak REAL,rg_album_gain REAL,rg_album_peak REAL,artwork TEXT NOT NULL,
 version TEXT NOT NULL,path TEXT NOT NULL,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,sample_rate INTEGER NOT NULL,
 bit_depth INTEGER NOT NULL,channels INTEGER NOT NULL,lossless INTEGER NOT NULL,duration_ms INTEGER NOT NULL,
 added_ns INTEGER NOT NULL,available INTEGER NOT NULL,vanished_ns INTEGER NOT NULL,unmatched INTEGER NOT NULL,shuffle INTEGER NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_tracks_by_library ON music_tracks(library_id,available);
CREATE INDEX music_tracks_by_album ON music_tracks(album_id,disc,number);
CREATE INDEX music_tracks_by_recording ON music_tracks(library_id,mb_recording);
CREATE TABLE music_files(library_id TEXT NOT NULL REFERENCES libraries,path TEXT NOT NULL,digest TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,
 codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,sample_rate INTEGER NOT NULL,bit_depth INTEGER NOT NULL,channels INTEGER NOT NULL,lossless INTEGER NOT NULL,duration_ms INTEGER NOT NULL,
 PRIMARY KEY(library_id,path));
CREATE INDEX music_files_by_track ON music_files(track_id);
CREATE TABLE music_track_artists(track_id TEXT NOT NULL REFERENCES music_tracks,ordinal INTEGER NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,PRIMARY KEY(track_id,ordinal));
CREATE INDEX music_track_artists_by_artist ON music_track_artists(artist_id);
CREATE TABLE music_genres(id TEXT PRIMARY KEY,name TEXT NOT NULL);
CREATE TABLE music_track_genres(track_id TEXT NOT NULL REFERENCES music_tracks,genre_id TEXT NOT NULL REFERENCES music_genres,PRIMARY KEY(track_id,genre_id));
CREATE INDEX music_track_genres_by_genre ON music_track_genres(genre_id);
CREATE VIRTUAL TABLE music_search USING fts5(kind UNINDEXED,id UNINDEXED,name,extra,tokenize='unicode61');
CREATE TABLE music_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,library_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,generation INTEGER NOT NULL,at_ns INTEGER NOT NULL);
CREATE INDEX music_changes_by_library ON music_changes(library_id,seq);
CREATE TABLE music_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO music_feed VALUES(1,0);
CREATE TABLE music_playlists(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES accounts,name TEXT NOT NULL,description TEXT NOT NULL,revision TEXT NOT NULL,created_ns INTEGER NOT NULL,updated_ns INTEGER NOT NULL);
CREATE INDEX music_playlists_by_account ON music_playlists(account_id);
CREATE TABLE music_playlist_entries(id TEXT PRIMARY KEY,playlist_id TEXT NOT NULL REFERENCES music_playlists ON DELETE CASCADE,ordinal INTEGER NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,added_ns INTEGER NOT NULL);
CREATE INDEX music_playlist_entries_by_playlist ON music_playlist_entries(playlist_id,ordinal);
CREATE INDEX music_playlist_entries_by_track ON music_playlist_entries(track_id);
CREATE TABLE music_favourites(account_id TEXT NOT NULL REFERENCES accounts,kind TEXT NOT NULL CHECK(kind IN ('artist','album','music_track')),item_id TEXT NOT NULL,created_ns INTEGER NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE INDEX music_favourites_recent ON music_favourites(account_id,created_ns);
CREATE TABLE music_ratings(account_id TEXT NOT NULL REFERENCES accounts,kind TEXT NOT NULL CHECK(kind IN ('album','music_track')),item_id TEXT NOT NULL,rating INTEGER NOT NULL CHECK(rating BETWEEN 1 AND 5),updated_ns INTEGER NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE TABLE music_queues(account_id TEXT PRIMARY KEY REFERENCES accounts,revision TEXT NOT NULL,state TEXT NOT NULL,updated_ns INTEGER NOT NULL,device_id TEXT NOT NULL);
CREATE TABLE music_plays(account_id TEXT NOT NULL REFERENCES accounts,play_id TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks,started_ns INTEGER NOT NULL,played_ms INTEGER NOT NULL,completed INTEGER NOT NULL,fingerprint TEXT NOT NULL,received_ns INTEGER NOT NULL,PRIMARY KEY(account_id,play_id));
CREATE INDEX music_plays_recent ON music_plays(account_id,started_ns);
`}, {Version: 2, Name: "search row map, genre statistics and list indexes", SQL: `
DROP TABLE music_search;
CREATE VIRTUAL TABLE music_search USING fts5(kind,id UNINDEXED,name,extra,tokenize='unicode61',prefix='1 2 3');
INSERT INTO music_search(kind,id,name,extra) SELECT 'artist',id,name,'' FROM music_artists;
INSERT INTO music_search(kind,id,name,extra) SELECT 'album',al.id,al.title,a.name FROM music_albums al JOIN music_artists a ON a.id=al.artist_id;
INSERT INTO music_search(kind,id,name,extra) SELECT 'music_track',t.id,t.title,coalesce((SELECT group_concat(a.name,' ') FROM music_track_artists ta JOIN music_artists a ON a.id=ta.artist_id WHERE ta.track_id=t.id),'')||' '||al.title
 FROM music_tracks t JOIN music_albums al ON al.id=t.album_id WHERE t.available=1;
CREATE TABLE music_search_rows(kind TEXT NOT NULL,id TEXT NOT NULL,row INTEGER NOT NULL,PRIMARY KEY(kind,id)) WITHOUT ROWID;
INSERT INTO music_search_rows SELECT kind,id,rowid FROM music_search;
CREATE TABLE music_genre_stats(library_id TEXT NOT NULL,genre_id TEXT NOT NULL,album_count INTEGER NOT NULL,track_count INTEGER NOT NULL,PRIMARY KEY(library_id,genre_id)) WITHOUT ROWID;
INSERT INTO music_genre_stats SELECT t.library_id,tg.genre_id,count(DISTINCT t.album_id),count(*) FROM music_track_genres tg JOIN music_tracks t ON t.id=tg.track_id WHERE t.available=1 GROUP BY t.library_id,tg.genre_id;
CREATE TABLE music_artist_stats(library_id TEXT NOT NULL,artist_id TEXT NOT NULL,album_count INTEGER NOT NULL,track_count INTEGER NOT NULL,
 artwork TEXT NOT NULL,artwork_year INTEGER NOT NULL,artwork_album TEXT NOT NULL,PRIMARY KEY(library_id,artist_id)) WITHOUT ROWID;
CREATE INDEX music_artist_stats_by_artist ON music_artist_stats(artist_id);
INSERT INTO music_artist_stats SELECT library_id,artist_id,sum(albums),sum(tracks),'',0,'' FROM (
 SELECT al.library_id,al.artist_id,count(*) albums,0 tracks FROM music_albums al WHERE al.available=1 GROUP BY al.library_id,al.artist_id
 UNION ALL SELECT t.library_id,ta.artist_id,0,count(DISTINCT t.id) FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id WHERE t.available=1 GROUP BY t.library_id,ta.artist_id)
 GROUP BY library_id,artist_id;
CREATE INDEX music_tracks_page_id ON music_tracks(library_id,available,id);
CREATE INDEX music_tracks_page_title ON music_tracks(library_id,available,sort_title COLLATE NOCASE,id);
CREATE INDEX music_tracks_page_artist ON music_tracks(library_id,available,artist_sort COLLATE NOCASE,id);
CREATE INDEX music_tracks_page_added ON music_tracks(library_id,available,added_ns,id);
CREATE INDEX music_tracks_page_year ON music_tracks(library_id,available,year,id);
CREATE INDEX music_tracks_page_shuffle ON music_tracks(library_id,available,shuffle,id);
CREATE INDEX music_tracks_unmatched ON music_tracks(library_id,unmatched,available,path,id);
CREATE INDEX music_albums_by_artist_library ON music_albums(artist_id,library_id,available);
CREATE INDEX music_albums_page_id ON music_albums(library_id,available,id);
CREATE INDEX music_albums_page_title ON music_albums(library_id,available,sort_title COLLATE NOCASE,id);
CREATE INDEX music_albums_page_added ON music_albums(library_id,available,added_ns,id);
CREATE INDEX music_albums_page_year ON music_albums(library_id,available,year,id);
CREATE INDEX music_albums_page_shuffle ON music_albums(library_id,available,shuffle,id);
CREATE INDEX music_artists_page_name ON music_artists(sort_name COLLATE NOCASE,id);
CREATE INDEX music_artists_page_added ON music_artists(added_ns,id);
CREATE INDEX music_favourites_page ON music_favourites(account_id,created_ns,kind,item_id);
`}, {Version: 3, Name: "scan report details and cumulative removals", SQL: `
ALTER TABLE music_scans ADD COLUMN overflow INTEGER NOT NULL DEFAULT 0;
ALTER TABLE music_scans ADD COLUMN error_codes TEXT NOT NULL DEFAULT '{}';
ALTER TABLE music_scans ADD COLUMN unapproved_removed INTEGER NOT NULL DEFAULT 0;
ALTER TABLE music_scans ADD COLUMN peak_tracks INTEGER NOT NULL DEFAULT 0;
UPDATE music_scans SET peak_tracks=(SELECT count(*) FROM music_tracks t WHERE t.library_id=music_scans.library_id AND t.available=1);
`}, {Version: 4, Name: "account state in the change log", SQL: `
ALTER TABLE music_changes ADD COLUMN account_id TEXT NOT NULL DEFAULT '';
CREATE INDEX music_changes_by_account ON music_changes(account_id,seq);
`}}
}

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
