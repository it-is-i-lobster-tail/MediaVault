package contracttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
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
			share, e := a.Share(ctx, owner, access.ShareInput{GranteeID: c.UserID, Kind: access.KindTitle, ResourceID: title, Action: access.View})
			must(t, e)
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
			if strings.Contains(get(c, "/v1/sync?cursor="+cur.Next, 200), "access_granted") {
				t.Fatal("download change restarted sync")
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
			body := get(c, "/v1/sync?cursor="+cur.Next, 200)
			if !strings.Contains(body, title) || strings.Contains(body, sibling) || !strings.Contains(body, "access_revoked") {
				t.Fatal("unsafe removal")
			}
			whole, err := a.Share(ctx, owner, access.ShareInput{GranteeID: c.UserID, Kind: access.KindLibrary, ResourceID: tc.lib, Action: access.Download})
			must(t, err)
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
			var head int64
			must(t, d.QueryRow("SELECT coalesce(max(seq),0) FROM search_changes").Scan(&head))
			must(t, a.DeleteLibrary(ctx, owner, tc.lib))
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

func TestLargeSync(t *testing.T) {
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
			for range 200 {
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
			for i := 0; ; i++ {
				if i > 20 {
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
					if !want[x.ID] || x.Op != "upsert" {
						t.Fatal("unexpected snapshot item")
					}
					delete(want, x.ID)
				}
				cursor = next
				if !more {
					break
				}
			}
			if len(want) != 0 {
				t.Fatalf("missing %d", len(want))
			}
			must(t, f.app.Access.Revoke(ctx, owner, share.ID))
			for _, who := range []*audiocoretest.Caller{c, other} {
				changes, _, more := page(who, cursor)
				if more || len(changes) != 1 || changes[0] != (change{"delete", share.ResourceID}) {
					t.Fatalf("wrong removals: %d", len(changes))
				}
			}
			if w := f.serve(f.operator, httptest.NewRequest("GET", "/v1/sync?kinds="+tc.kind+"&cursor="+cursor, nil)); w.Code != 410 {
				t.Fatal("accepted another account's cursor")
			}
			_, err := d.Exec("UPDATE audio_sync_cursors SET expires_at=0")
			must(t, err)
			f.app.SweepAccess(ctx)
			var n int
			must(t, d.QueryRow("SELECT count(*) FROM audio_sync_cursors").Scan(&n))
			if n != 0 {
				t.Fatal("expired checkpoints retained")
			}

		})
	}
}
