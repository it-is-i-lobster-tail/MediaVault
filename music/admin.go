package music

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Unmatched tracks are new logical tracks created by an import that also
// lost tracks: the scanner could not prove they are the same recordings.
// An operator links one to the vanished track it replaces; the vanished
// track keeps its ID (and so every playlist, favourite, rating and play)
// and takes over the new files.

type candidate struct {
	TrackID    string  `json:"track_id"`
	Title      string  `json:"title"`
	Artist     string  `json:"artist"`
	Album      string  `json:"album"`
	DurationMS int64   `json:"duration_ms"`
	LastSeenAt string  `json:"last_seen_at"`
	Score      float64 `json:"score"`
}

type unmatched struct {
	TrackID    string      `json:"track_id"`
	Media      string      `json:"media"`
	Path       string      `json:"path"`
	Title      string      `json:"title"`
	Artist     string      `json:"artist"`
	Album      string      `json:"album"`
	DurationMS int64       `json:"duration_ms"`
	Version    string      `json:"audio_version"`
	Candidates []candidate `json:"candidates"`
}

const describe = `SELECT t.id,t.path,t.title,coalesce((SELECT a.name FROM music_track_artists ta JOIN music_artists a ON a.id=ta.artist_id WHERE ta.track_id=t.id ORDER BY ta.ordinal LIMIT 1),''),
 al.title,t.duration_ms,t.version,t.vanished_ns FROM music_tracks t JOIN music_albums al ON al.id=t.album_id WHERE t.library_id=?`

func score(u unmatched, c candidate) float64 {
	s := 0.0
	if norm(u.Title) == norm(c.Title) {
		s += .5
	}
	if norm(u.Artist) == norm(c.Artist) {
		s += .2
	}
	if norm(u.Album) == norm(c.Album) {
		s += .2
	}
	if d := u.DurationMS - c.DurationMS; d > -2000 && d < 2000 {
		s += .1
	}
	return s
}

func (m *Module) unmatched(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	lib := r.PathValue("id")
	if !p.CanView(lib, "") || m.app.LibraryRoot(lib, audiocore.KindMusic) == "" {
		return audiocore.ErrNotFound
	}
	l, e := parseList(r, []string{"path"}, "path", 100, 50)
	if e != nil {
		return e
	}
	ctx := r.Context()
	load := func(cond string, args ...any) ([]unmatched, []int64, error) {
		rows, e := m.app.Read().QueryContext(ctx, describe+" AND "+cond, append([]any{lib}, args...)...)
		if e != nil {
			return nil, nil, e
		}
		defer rows.Close()
		out := []unmatched{}
		var seen []int64
		for rows.Next() {
			u := unmatched{Media: audiocore.KindMusic, Candidates: []candidate{}}
			var at int64
			if e = rows.Scan(&u.TrackID, &u.Path, &u.Title, &u.Artist, &u.Album, &u.DurationMS, &u.Version, &at); e != nil {
				return nil, nil, e
			}
			out = append(out, u)
			seen = append(seen, at)
		}
		return out, seen, rows.Err()
	}
	l.where("t.unmatched=1 AND t.available=1")
	tail, e := l.page("t.id", map[string]string{"path": "t.path"}, map[string]bool{"path": true})
	if e != nil {
		return e
	}
	open, _, e := load(strings.TrimPrefix(tail, " AND "), l.args...)
	if e != nil {
		return e
	}
	next := l.next(len(open), func(i int) (any, string) { return open[i].Path, open[i].TrackID })
	open = open[:min(len(open), l.limit)]
	gone, at, e := load("t.available=0 ORDER BY t.vanished_ns DESC,t.id LIMIT 2000")
	if e != nil {
		return e
	}
	for i := range open {
		for j, g := range gone {
			c := candidate{TrackID: g.TrackID, Title: g.Title, Artist: g.Artist, Album: g.Album, DurationMS: g.DurationMS, LastSeenAt: audiocore.Timestamp(at[j])}
			if c.Score = score(open[i], c); c.Score > 0 {
				open[i].Candidates = append(open[i].Candidates, c)
			}
		}
		sort.SliceStable(open[i].Candidates, func(x, y int) bool { return open[i].Candidates[x].Score > open[i].Candidates[y].Score })
		open[i].Candidates = open[i].Candidates[:min(10, len(open[i].Candidates))]
	}
	audiocore.JSON(w, 200, map[string]any{"tracks": open, "next_cursor": next})
	return nil
}

func (m *Module) link(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	lib := r.PathValue("id")
	if !p.CanView(lib, "") || m.app.LibraryRoot(lib, audiocore.KindMusic) == "" {
		return audiocore.ErrNotFound
	}
	var b struct {
		TrackID  string `json:"track_id"`
		Replaces string `json:"replaces_track_id"`
	}
	if e := audiocore.DecodeBody(r, &b); e != nil || !audiocore.ValidID(b.TrackID) || !audiocore.ValidID(b.Replaces) || b.TrackID == b.Replaces {
		return audiocore.ErrInvalid
	}
	ctx, aid := r.Context(), audiocore.NewID()
	var version string
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		var fresh, old bool
		var title, previous string
		var gen int64
		if e := tx.QueryRowContext(ctx, "SELECT available,album_id FROM music_tracks WHERE id=? AND library_id=?", b.TrackID, lib).Scan(&fresh, &title); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, "SELECT available,album_id FROM music_tracks WHERE id=? AND library_id=?", b.Replaces, lib).Scan(&old, &previous); e != nil {
			return e
		}
		if !fresh || old {
			return audiocore.Problem{Status: 409, Code: "link_conflict"}
		}
		_ = tx.QueryRowContext(ctx, "SELECT generation FROM music_scans WHERE library_id=?", lib).Scan(&gen)
		before, e := takeSearchSnapshot(ctx, tx, lib)
		if e != nil {
			return e
		}
		if e := mergeTrack(ctx, tx, b.TrackID, b.Replaces); e != nil {
			return e
		}
		if e := tx.QueryRowContext(ctx, "SELECT version FROM music_tracks WHERE id=?", b.Replaces).Scan(&version); e != nil {
			return e
		}
		now := time.Now().UnixNano()
		changes := [][2]string{{title, b.TrackID}, {title, b.Replaces}}
		if previous != title {
			changes = append(changes, [2]string{previous, b.Replaces})
		}
		for _, change := range changes {
			if _, e := tx.ExecContext(ctx, "INSERT INTO music_changes(title_id,library_id,kind,item_id,generation,at_ns) VALUES(?,?, 'music_track',?,?,?)", change[0], lib, change[1], gen, now); e != nil {
				return e
			}
		}
		// The merged-away track leaves the index and the survivor joins it;
		// the merge refreshes the library's albums and statistics, so their
		// documents are compared too.
		rec := newSearchRecorder(tx)
		for _, id := range []string{b.TrackID, b.Replaces} {
			if e := rec.add(ctx, "music_track", id); e != nil {
				return e
			}
		}
		after, e := takeSearchSnapshot(ctx, tx, lib)
		if e != nil {
			return e
		}
		if e := rec.recordSnapshotChanges(ctx, lib, before, after); e != nil {
			return e
		}
		return audiocore.Audit(ctx, tx, aid, p.AccountID, "music-link", lib+":"+b.TrackID+">"+b.Replaces)
	})
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, map[string]string{"track_id": b.Replaces, "audio_version": version, "audit_id": aid})
	return nil
}

// mergeTrack moves the catalog row and files of from onto into, re-points
// per-account references, and deletes from.
func mergeTrack(ctx context.Context, tx *sql.Tx, from, into string) error {
	// Account state that changes with the merge reaches /v1/sync: the
	// favourite moves to the surviving id and playlists holding from change.
	type ref struct{ account, kind, id string }
	var refs []ref
	rows, e := tx.QueryContext(ctx, `SELECT account_id,'favourite' FROM music_favourites WHERE kind='music_track' AND item_id=?1
 UNION SELECT DISTINCT p.account_id,p.id FROM music_playlist_entries e JOIN music_playlists p ON p.id=e.playlist_id WHERE e.track_id=?1`, from)
	if e != nil {
		return e
	}
	for rows.Next() {
		var account, what string
		if e = rows.Scan(&account, &what); e != nil {
			rows.Close()
			return e
		}
		if what == "favourite" {
			refs = append(refs, ref{account, "favourite", "music_track:" + from}, ref{account, "favourite", "music_track:" + into})
		} else {
			refs = append(refs, ref{account, "playlist", what})
		}
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return e
	}
	for _, r := range refs {
		if e := logAccount(ctx, tx, r.account, r.kind, r.id); e != nil {
			return e
		}
	}
	stmts := []string{
		`UPDATE music_tracks SET (album_id,title,sort_title,artist_sort,disc,number,year,compilation,mb_recording,mb_track,mb_release,mb_artists,rg_track_gain,rg_track_peak,rg_album_gain,rg_album_peak,
 artwork,version,path,size,mtime_ns,codec,container,bitrate_kbps,sample_rate,bit_depth,channels,lossless,duration_ms,available,vanished_ns,unmatched,fp)=
 (SELECT album_id,title,sort_title,artist_sort,disc,number,year,compilation,mb_recording,mb_track,mb_release,mb_artists,rg_track_gain,rg_track_peak,rg_album_gain,rg_album_peak,
 artwork,version,path,size,mtime_ns,codec,container,bitrate_kbps,sample_rate,bit_depth,channels,lossless,duration_ms,1,0,0,'' FROM music_tracks WHERE id=?1) WHERE id=?2`,
		"UPDATE music_track_artists SET track_id=?2 WHERE track_id=?1",
		"UPDATE music_track_genres SET track_id=?2 WHERE track_id=?1",
		"UPDATE music_files SET track_id=?2 WHERE track_id=?1",
		"UPDATE music_playlist_entries SET track_id=?2 WHERE track_id=?1",
		"UPDATE music_favourites AS src SET item_id=?2 WHERE kind='music_track' AND item_id=?1 AND NOT EXISTS (SELECT 1 FROM music_favourites d WHERE d.account_id=src.account_id AND d.kind=src.kind AND d.item_id=?2)",
		"DELETE FROM music_favourites WHERE kind='music_track' AND item_id=?1",
		"UPDATE music_ratings AS src SET item_id=?2 WHERE kind='music_track' AND item_id=?1 AND NOT EXISTS (SELECT 1 FROM music_ratings d WHERE d.account_id=src.account_id AND d.kind=src.kind AND d.item_id=?2)",
		"DELETE FROM music_ratings WHERE kind='music_track' AND item_id=?1",
		"UPDATE music_plays SET track_id=?2 WHERE track_id=?1",
		"DELETE FROM music_tracks WHERE id=?1",
	}
	// The surviving track takes the other's credits and genres.
	for _, q := range []string{"DELETE FROM music_track_artists WHERE track_id=?", "DELETE FROM music_track_genres WHERE track_id=?"} {
		if _, e := tx.ExecContext(ctx, q, into); e != nil {
			return e
		}
	}
	for _, q := range stmts {
		if _, e := tx.ExecContext(ctx, q, from, into); e != nil {
			return e
		}
	}
	// Queues hold track IDs inside their JSON state.
	rows, e = tx.QueryContext(ctx, "SELECT account_id,state FROM music_queues WHERE instr(state,?)>0", from)
	if e != nil {
		return e
	}
	type q struct{ account, state string }
	var qs []q
	for rows.Next() {
		var x q
		if e = rows.Scan(&x.account, &x.state); e != nil {
			rows.Close()
			return e
		}
		qs = append(qs, x)
	}
	rows.Close()
	for _, x := range qs {
		if _, e = tx.ExecContext(ctx, "UPDATE music_queues SET state=?,revision=? WHERE account_id=?", strings.ReplaceAll(x.state, `"`+from+`"`, `"`+into+`"`), audiocore.NewID(), x.account); e != nil {
			return e
		}
	}
	return refreshAllAlbums(ctx, tx, into)
}

func refreshAllAlbums(ctx context.Context, tx *sql.Tx, track string) error {
	var lib string
	if e := tx.QueryRowContext(ctx, "SELECT library_id FROM music_tracks WHERE id=?", track).Scan(&lib); e != nil {
		return e
	}
	return refreshAlbums(ctx, tx, lib)
}

// ScanStatus reports the accepted music manifest of a library root.
func (m *Module) ScanStatus(ctx context.Context, lib, kind string) (audiocore.ScanStatus, bool, error) {
	var s audiocore.ScanStatus
	var codes string
	e := m.app.Read().QueryRowContext(ctx, "SELECT generation,accepted_ns,files,errors,overflow,error_codes FROM music_scans WHERE library_id=?", lib).Scan(&s.Generation, &s.AcceptedNS, &s.Files, &s.Errors, &s.Overflow, &codes)
	if errors.Is(e, sql.ErrNoRows) || kind != audiocore.KindMusic {
		return audiocore.ScanStatus{}, false, nil
	}
	if e == nil {
		e = json.Unmarshal([]byte(codes), &s.ErrorCodes)
	}
	return s, e == nil, e
}
