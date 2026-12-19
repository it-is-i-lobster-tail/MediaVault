package contracttest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

func TestProductAccess(t *testing.T) {
	for _, tc := range []struct{ lib, product, kind, table, children, route, media, stream, download string }{
		{"demo", "audiobooks", "book", "books", "tracks", "books", "audiobook", "tracks", "book"},
		{"music", "music", "album", "music_albums", "music_tracks", "albums", "music", "music/tracks", "music_track"},
		{"pods", "podcasts", "show", "podcast_shows", "podcast_episodes", "shows", "podcast", "episodes", "episode"},
	} {
		t.Run(tc.product, func(t *testing.T) {
			ctx := context.Background()
			now := time.Now()
			f := serverWithClock(t, nil, func() time.Time { return now })
			c := f.x.SignIn(t, "player", "listener")
			x := atkFixture{f: f}
			a := f.app.Access
			owner := access.Actor{UserID: accesstest.OwnerID}
			d := f.app.Read()
			sibling := audiocore.NewID()
			switch tc.lib {
			case "demo":
				f.seedAudiobook(t)
				_, e := d.Exec("INSERT INTO books(id,library_id,title,author,narrator,series) VALUES(?,'demo','Private','','','')", sibling)
				must(t, e)
			case "music":
				f.seedMusic(t, 1, nil, musicFile{path: "A/B/01 One.mp3", title: "One", album: "First", artist: "Artist", number: 1, payload: "song bytes"}, musicFile{path: "A/C/02 Two.mp3", title: "Two", album: "Private", artist: "Artist", number: 2, payload: "other bytes"})
				must(t, d.QueryRow("SELECT id FROM music_albums WHERE title='Private'").Scan(&sibling))
			case "pods":
				f.seedPodcastBatch(t, "first", 1, podEpisode{key: "ep-a", title: "One", audio: "episode bytes"})
				_, e := d.Exec("INSERT INTO podcast_shows(id,source,library,title,publisher) VALUES(?,'extra','pods','Private','')", sibling)
				must(t, e)
			}
			var title, child string
			must(t, d.QueryRow("SELECT id FROM "+tc.table+" WHERE id<>?", sibling).Scan(&title))
			must(t, d.QueryRow("SELECT id FROM "+tc.children+" WHERE "+tc.kind+"_id=?", title).Scan(&child))
			hash := fmt.Sprintf("%x", sha256Sum(coverPNG()))
			_, e := d.Exec("UPDATE "+tc.table+" SET artwork=? WHERE id=?", hash, title)
			must(t, e)
			path := f.app.ArtworkPath(hash, audiocore.ArtworkSizes[0])
			must(t, os.MkdirAll(filepath.Dir(path), 0700))
			must(t, os.WriteFile(path, coverPNG(), 0600))
			item := "/v1/" + tc.route + "/" + title
			audio := "/v1/" + tc.stream + "/" + child + "/audio"
			art := "/v1/artwork/" + hash
			get := func(who *audiocoretest.Caller, url string, status int) string {
				t.Helper()
				w := x.send(who, "GET", url, "")
				if w.Code != status {
					t.Fatalf("read returned %d, want %d", w.Code, status)
				}
				return w.Body.String()
			}
			hiddenLib := func(who *audiocoretest.Caller) {
				t.Helper()
				if _, err := a.GetLibrary(ctx, access.Actor{UserID: who.UserID}, 0, tc.lib); !errors.Is(err, access.ErrNotFound) {
					t.Fatalf("library visibility: %v", err)
				}
				for _, url := range []string{"/v1/libraries", "/v1/me"} {
					if !strings.Contains(get(who, url, 200), `"libraries":[]`) {
						t.Fatal("library listed")
					}
				}
			}
			for _, who := range []*audiocoretest.Caller{c, f.operator} {
				hiddenLib(who)
				if _, err := f.app.ResolveMedia(ctx, audiocore.Principal{AccountID: who.UserID}, audiocore.MediaRef{Kind: tc.media, ID: child}); err == nil {
					t.Fatal("unshared media resolved")
				}
				get(who, item, 404)
				get(who, art, 404)
				get(who, audio, 404)
			}
			snapshot := func(visible ...string) string {
				t.Helper()
				body := get(c, "/v1/sync", 200)
				var page struct {
					Next    string `json:"next_cursor"`
					Changes []struct{ Kind, ID, Op string }
				}
				must(t, json.Unmarshal([]byte(body), &page))
				got := map[string]bool{}
				for _, v := range page.Changes {
					if v.Op != "upsert" {
						t.Fatal("snapshot delete")
					}
					if v.Kind == tc.kind {
						got[v.ID] = true
					}
				}
				if len(got) != len(visible) {
					t.Fatal("unexpected visible set")
				}
				for _, id := range visible {
					if !got[id] {
						t.Fatal("missing visible item")
					}
				}
				return page.Next
			}
			expired := func(cursor string) {
				t.Helper()
				if !strings.Contains(get(c, "/v1/sync?cursor="+cursor, 410), "cursor_expired") {
					t.Fatal("wrong problem")
				}
			}
			empty := snapshot()
			share, e := a.Share(ctx, owner, access.ShareInput{GranteeID: c.UserID, Kind: access.KindTitle, ResourceID: title, Action: access.View})
			must(t, e)
			expired(empty)
			f.handler = f.app.Handler(func(ctx context.Context, token string) (audiocore.TokenOwner, error) {
				if !audiocore.ReadOnlyAuth(ctx) {
					t.Fatal("sync allows activity writes")
				}
				return f.x.Check(ctx, token)
			})
			before := tableContents(t, d)
			curRead := snapshot(title)
			get(c, "/v1/sync?cursor="+curRead, 200)
			f.handler = f.app.Handler(f.x.Check)
			if !maps.Equal(before, tableContents(t, d)) {
				t.Fatal("sync mutated database")
			}
			hiddenLib(c)
			get(c, item, 200)
			get(c, art, 200)
			if tc.lib == "music" {
				artists := get(c, "/v1/artists", 200)
				if !strings.Contains(artists, `"album_count":1`) || !strings.Contains(artists, `"track_count":1`) {
					t.Fatal("artist included hidden album or omitted visible credit")
				}
			}
			get(c, audio, 200)
			get(c, "/v1/"+tc.route+"/"+sibling, 404)
			for _, url := range []string{"/v1/" + tc.route, "/v1/sync"} {
				body := get(c, url, 200)
				if !strings.Contains(body, title) || strings.Contains(body, sibling) {
					t.Fatal("incorrect title scope")
				}
			}
			term := map[string]string{"demo": "fixture", "music": "first", "pods": "fixture"}[tc.lib]
			search := "/v1/search?scope=" + tc.product + "&q=" + term
			if strings.Contains(get(c, search, 200), title) {
				t.Fatal("title-only search hit")
			}
			var cur struct {
				Next string `json:"next_cursor"`
			}
			must(t, json.Unmarshal([]byte(get(c, "/v1/sync", 200)), &cur))
			id := child
			if tc.download == "book" {
				id = title
			}
			download := func(want int) {
				t.Helper()
				w := x.send(c, "POST", "/v1/me/downloads", fmt.Sprintf(`{"items":[{"kind":"%s","id":"%s","profile":"original"}]}`, tc.download, id))
				if w.Code != want || want == 403 && !strings.Contains(w.Body.String(), "downloads_not_permitted") {
					t.Fatalf("download status %d, want %d", w.Code, want)
				}
			}
			download(403)
			change := func(action access.Action, expires int64) {
				t.Helper()
				share, e = a.UpdateShare(ctx, owner, share.ID, share.Revision, access.SharePatch{Action: &action, ExpiresAt: &expires})
				must(t, e)
			}
			open := func() context.Context {
				t.Helper()
				p := audiocore.Principal{AccountID: c.UserID, DeviceID: c.DeviceID, Expiry: time.Now().Add(time.Hour)}
				stream, done, err := f.app.AdmitStream(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil), p, func(ctx context.Context, p audiocore.Principal) (func(), error) {
					_, e := f.app.ResolveMedia(ctx, p, audiocore.MediaRef{Kind: tc.media, ID: child})
					return nil, e
				})
				must(t, err)
				t.Cleanup(done)
				return stream
			}
			stale := func(stream context.Context) {
				t.Helper()
				if stream.Err() == nil {
					t.Fatal("stream still open")
				}
				var n, bad int
				must(t, d.QueryRow("SELECT count(*),sum(CASE WHEN state='stale' THEN 0 ELSE 1 END) FROM audio_downloads WHERE account=?", c.UserID).Scan(&n, &bad))
				if n == 0 || bad != 0 {
					t.Fatal("download still active")
				}
			}
			change(access.Download, 0)
			if !strings.Contains(get(c, "/v1/sync?cursor="+cur.Next, 200), `"full_snapshot":false`) {
				t.Fatal("download restarted snapshot")
			}
			download(201)
			stream := open()
			change(access.View, 0)
			stale(stream)
			download(403)
			change(access.Download, now.Add(time.Minute).UnixMilli())
			download(201)
			stream = open()
			now = now.Add(2 * time.Minute)
			get(c, item, 404)
			f.app.SweepAccess(ctx)
			stale(stream)
			expired(cur.Next)
			empty = snapshot()
			whole, err := a.Share(ctx, owner, access.ShareInput{GranteeID: c.UserID, Kind: access.KindLibrary, ResourceID: tc.lib, Action: access.Download})
			must(t, err)
			expired(empty)
			wide := snapshot(title, sibling)
			if !strings.Contains(get(c, "/v1/libraries", 200), `"can_download":true`) {
				t.Fatal("missing library access")
			}
			get(c, item, 200)
			if !strings.Contains(get(c, search, 200), title) {
				t.Fatal("library search missed shared title")
			}
			download(201)
			stream = open()
			must(t, a.Revoke(ctx, owner, whole.ID))
			stale(stream)
			get(c, audio, 404)
			expired(wide)
			snapshot()
			_, e = a.Share(ctx, owner, access.ShareInput{GranteeID: c.UserID, Kind: access.KindTitle, ResourceID: title, Action: access.View})
			must(t, e)
			whole, e = a.Share(ctx, owner, access.ShareInput{GranteeID: c.UserID, Kind: access.KindLibrary, ResourceID: tc.lib, Action: access.View})
			must(t, e)
			wide = snapshot(title, sibling)
			must(t, a.Revoke(ctx, owner, whole.ID))
			expired(wide)
			beforeDelete := snapshot(title)
			var head int64
			must(t, d.QueryRow("SELECT coalesce(max(seq),0) FROM search_changes").Scan(&head))
			must(t, a.DeleteLibrary(ctx, owner, tc.lib))
			expired(beforeDelete)
			snapshot()
			for _, table := range []string{tc.table, tc.children} {
				var n int
				must(t, d.QueryRow("SELECT count(*) FROM "+table).Scan(&n))
				if n != 0 {
					t.Fatal("catalog rows survived")
				}
			}
			var count int
			must(t, d.QueryRow("SELECT count(*) FROM search_changes WHERE seq>? AND index_name=? AND kind=? AND ref_id=?", head, tc.product, tc.kind, title).Scan(&count))
			if count != 1 {
				t.Fatal("missing search removal")
			}
		})
	}
}

func TestBoundedSync(t *testing.T) {
	for _, tc := range []struct{ kind, query string }{
		{"library", ""},
		{"book", "INSERT INTO books(id,library_id,title,author,narrator,series) VALUES(?,'demo','Book','','','')"},
		{"show", "INSERT INTO podcast_shows(id,source,library,title,publisher) VALUES(?1,?1,'pods','Show','')"},
		{"album", "INSERT INTO music_albums VALUES(?,'music','Album','','1234567890abcdef1234567890abcdef',0,0,0,'','',NULL,NULL,'',1,1,1000,0,1,0,'')"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := startServer(t)
			c := f.x.SignIn(t, "one", "listener")
			other := f.x.SignIn(t, "two", "listener")
			ctx := context.Background()
			owner := access.Actor{UserID: accesstest.OwnerID}
			d := f.app.Read()
			if tc.kind == "album" {
				_, e := d.Exec("INSERT INTO music_artists VALUES('1234567890abcdef1234567890abcdef','Artist','','',0,0)")
				must(t, e)
			}
			var share access.Share
			want := map[string]bool{}
			for range 300 {
				id := audiocore.NewID()
				want[id] = true
				kind := access.KindTitle
				if tc.kind == "library" {
					kind = access.KindLibrary
					audiocoretest.SeedLibrary(t, d, id, "music", "")
				} else {
					_, e := d.Exec(tc.query, id)
					must(t, e)
				}
				var e error
				share, e = f.app.Access.Share(ctx, owner, access.ShareInput{GranteeID: c.UserID, Kind: kind, ResourceID: id, Action: access.View})
				must(t, e)
			}
			type change struct{ Op, ID string }
			page := func(who *audiocoretest.Caller, cursor string) ([]change, string, bool) {
				w := f.serve(who, httptest.NewRequest("GET", "/v1/sync?kinds="+tc.kind+"&limit=31&cursor="+cursor, nil))
				if w.Code != 200 {
					t.Fatalf("sync status %d", w.Code)
				}
				var v struct {
					Changes []change
					Next    string `json:"next_cursor"`
					More    bool   `json:"has_more"`
				}
				must(t, json.Unmarshal(w.Body.Bytes(), &v))
				if len(v.Changes) > 31 {
					t.Fatal("page overflow")
				}
				if len(v.Next) > 2048 || v.Next == "" {
					t.Fatal("invalid cursor size")
				}
				return v.Changes, v.Next, v.More
			}
			cursor := ""
			replay := ""
			for i := 0; ; i++ {
				if i > 50 {
					t.Fatal("no progress")
				}
				changes, next, more := page(c, cursor)
				if i == 1 {
					again, n, _ := page(other, cursor)
					if n != next || fmt.Sprint(again) != fmt.Sprint(changes) {
						t.Fatal("replay diverged")
					}
				}
				for _, x := range changes {
					if x.ID == replay && len(want) == 0 && x.Op == "upsert" {
						replay = ""
						continue
					}
					if !want[x.ID] || x.Op != "upsert" {
						t.Fatal("unexpected snapshot item")
					}
					delete(want, x.ID)
				}
				// Change an already delivered item while the snapshot is still
				// paging. Its change must replay after the last snapshot item.
				if i == 0 && tc.kind != "library" {
					if !more || len(changes) == 0 {
						t.Fatal("expected a partial snapshot")
					}
					replay = changes[0].ID
					var query string
					switch tc.kind {
					case "book":
						query = "INSERT INTO book_changes(title_id,library_id,account_id,kind,item_id,at_ns) VALUES(?1,'demo','','book',?1,?2)"
					case "show":
						query = "INSERT INTO podcast_changes(title_id,library_id,account_id,kind,item_id,at_ns) VALUES(?1,'pods','','show',?1,?2)"
					case "album":
						query = "INSERT INTO music_changes(title_id,library_id,kind,item_id,generation,at_ns) VALUES(?1,'music','album',?1,1,?2)"
					}
					_, err := d.Exec(query, replay, time.Now().UnixNano())
					must(t, err)
				}
				cursor = next
				if !more {
					break
				}
			}
			if replay != "" {
				t.Fatal("skipped concurrent change")
			}
			if len(want) != 0 {
				t.Fatalf("missing %d", len(want))
			}
			if w := f.serve(f.operator, httptest.NewRequest("GET", "/v1/sync?kinds="+tc.kind+"&cursor="+cursor, nil)); w.Code != 410 {
				t.Fatal("accepted another account's cursor")
			}
			must(t, f.app.Access.Revoke(ctx, owner, share.ID))
			for _, who := range []*audiocoretest.Caller{c, other} {
				if w := f.serve(who, httptest.NewRequest("GET", "/v1/sync?kinds="+tc.kind+"&cursor="+cursor, nil)); w.Code != 410 {
					t.Fatal("accepted stale scope")
				}
			}
		})
	}
}

// Compare complete rows, including updates that preserve the row count.
func tableContents(t *testing.T, d *sql.DB) map[string][32]byte {
	t.Helper()
	tables, err := db.Tables(t.Context(), d)
	must(t, err)
	result := map[string][32]byte{}
	for _, table := range append(tables, "search_changes") {
		rows, err := d.QueryContext(t.Context(), `SELECT * FROM "`+table+`"`)
		must(t, err)
		cols, err := rows.Columns()
		must(t, err)
		values := make([]any, len(cols))
		args := make([]any, len(cols))
		for i := range args {
			args[i] = &values[i]
		}
		var data []string
		for rows.Next() {
			must(t, rows.Scan(args...))
			raw, err := json.Marshal(values)
			must(t, err)
			data = append(data, string(raw))
		}
		must(t, rows.Err())
		rows.Close()
		sort.Strings(data)
		result[table] = sha256.Sum256([]byte(strings.Join(data, "\n")))
	}
	return result
}

// A second title cannot displace the first title's tombstone. Only a
// newer change within the same title replaces it.
func TestChangeKeyIncludesTitle(t *testing.T) {
	f := startServer(t)
	ctx := t.Context()
	for _, table := range []string{"book_changes", "podcast_changes"} {
		log := audiocore.ChangeLog{Table: table}
		must(t, f.app.Write(ctx, func(tx *sql.Tx) error {
			for _, title := range []string{"one", "two", "one"} {
				if err := log.LogChange(ctx, tx, "lib", title, "", "kind", "item"); err != nil {
					return err
				}
			}
			return nil
		}))
		var count, titles int
		must(t, f.app.Read().QueryRow("SELECT count(*),count(DISTINCT title_id) FROM "+table+" WHERE item_id='item'").Scan(&count, &titles))
		if count != 2 || titles != 2 {
			t.Fatal("change replacement crossed title boundary")
		}
	}
}
