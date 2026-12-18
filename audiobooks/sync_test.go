package audiobook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

type syncChange struct {
	Op     string                     `json:"op"`
	Kind   string                     `json:"kind"`
	ID     string                     `json:"id"`
	Reason string                     `json:"reason"`
	Item   map[string]json.RawMessage `json:"item"`
}

type syncPage struct {
	Changes []syncChange `json:"changes"`
	Next    string       `json:"next_cursor"`
	More    bool         `json:"has_more"`
}

type spoken struct {
	t    *testing.T
	x    *audiocoretest.Fixture
	h    http.Handler
	a, b *audiocoretest.Caller // two accounts
}

// newSpoken imports a two-book library (one book of two tracks) and enrolls
// two listener accounts, alice and bob, both granted the library.
func newSpoken(t *testing.T) *spoken {
	x := audiocoretest.New(t, modules)
	s := &spoken{t: t, x: x, h: x.Handler()}
	s.publish(1, map[string][]string{"Saga": {"Saga/01.mp3", "Saga/02.mp3"}, "Short": {"Short/01.mp3"}})
	s.a, _ = x.Enroll(t, s.h, "alice", "alice")
	s.b, _ = x.Enroll(t, s.h, "bob", "bob")
	s.grant("alice", "demo")
	s.grant("bob", "demo")
	return s
}

func (s *spoken) grant(account string, libs ...string) {
	s.t.Helper()
	b, _ := json.Marshal(map[string][]string{"libraries": append([]string{}, libs...)})
	if w := s.x.Req(s.h, "PUT", "/v1/admin/accounts/"+account+"/grants", string(b), nil); w.Code != 200 {
		s.t.Fatalf("grant %s: %d %s", account, w.Code, w.Body)
	}
}

// publish writes the files and a manifest of books -> track paths, then imports it.
func (s *spoken) publish(gen int64, books map[string][]string) catalog.Manifest {
	s.t.Helper()
	root := s.x.Config.Libraries["demo"]
	m := catalog.Manifest{Version: 1, LibraryID: "demo", Generation: gen, Complete: true, Errors: []catalog.FileError{}}
	for title, paths := range books {
		b := catalog.Book{Title: title, Author: "Author " + title}
		for i, p := range paths {
			full := filepath.Join(root, p)
			_ = os.MkdirAll(filepath.Dir(full), 0700)
			payload := []byte("audio of " + p)
			if _, e := os.Stat(full); e != nil {
				if e = os.WriteFile(full, payload, 0600); e != nil {
					s.t.Fatal(e)
				}
			}
			payload, _ = os.ReadFile(full)
			st, _ := os.Stat(full)
			sum := sha256.Sum256(payload)
			b.Tracks = append(b.Tracks, catalog.Track{Path: p, Digest: hex.EncodeToString(sum[:]), Codec: "mp3", Size: st.Size(), MTimeNS: st.ModTime().UnixNano(),
				DurationMS: int64(1000 * (i + 1)), Disc: 1, Number: i + 1, Chapters: []catalog.Chapter{{Title: "Part", EndMS: int64(1000 * (i + 1))}}})
		}
		m.Books = append(m.Books, b)
	}
	s.write(m)
	return m
}

func (s *spoken) write(m catalog.Manifest) {
	s.t.Helper()
	raw, _ := json.Marshal(m)
	if e := os.WriteFile(filepath.Join(s.x.Config.ExchangeDir, "demo.json"), raw, 0600); e != nil {
		s.t.Fatal(e)
	}
	if e := s.x.App.Import(context.Background(), "demo"); e != nil {
		s.t.Fatalf("import: %v", e)
	}
	if e := s.x.App.CatchUpSearch(context.Background()); e != nil {
		s.t.Fatal(e)
	}
}

func (s *spoken) do(cert *audiocoretest.Caller, method, path, body string, hdr map[string]string, want int) []byte {
	s.t.Helper()
	w := audiocoretest.Serve(s.h, audiocoretest.Request(cert, method, path, body, hdr))
	if w.Code != want {
		s.t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body)
	}
	return w.Body.Bytes()
}

// sync pages until has_more is false and returns every change and the cursor.
func (s *spoken) sync(cert *audiocoretest.Caller, cursor, query string, limit int) ([]syncChange, string) {
	s.t.Helper()
	var all []syncChange
	for range 1000 {
		target := fmt.Sprintf("/v1/sync?limit=%d%s", limit, query)
		if cursor != "" {
			target += "&cursor=" + url.QueryEscape(cursor)
		}
		var p syncPage
		if e := json.Unmarshal(s.do(cert, "GET", target, "", nil, 200), &p); e != nil {
			s.t.Fatal(e)
		}
		all = append(all, p.Changes...)
		cursor = p.Next
		if !p.More {
			return all, cursor
		}
	}
	s.t.Fatal("sync did not finish")
	return nil, ""
}

// spokenOnly drops core's library grant changes.
func spokenOnly(changes []syncChange) []syncChange {
	var out []syncChange
	for _, c := range changes {
		if c.Kind != "library" {
			out = append(out, c)
		}
	}
	return out
}

// state folds changes into the latest op per kind/id.
func state(changes []syncChange) map[string]syncChange {
	out := map[string]syncChange{}
	for _, c := range changes {
		out[c.Kind+"/"+c.ID] = c
	}
	return out
}

func (s *spoken) bookID(title string) string {
	var id string
	if e := s.x.App.Read().QueryRow("SELECT id FROM books WHERE title=?", title).Scan(&id); e != nil {
		s.t.Fatal(e)
	}
	return id
}

func (s *spoken) tracks(book string) (ids, digests []string) {
	rows, e := s.x.App.Read().Query("SELECT id,digest FROM tracks WHERE book_id=? AND available=1 ORDER BY ordinal", book)
	if e != nil {
		s.t.Fatal(e)
	}
	defer rows.Close()
	for rows.Next() {
		var id, d string
		_ = rows.Scan(&id, &d)
		ids, digests = append(ids, id), append(digests, d)
	}
	return
}

func TestSyncBooksAndAccountState(t *testing.T) {
	s := newSpoken(t)
	saga, short := s.bookID("Saga"), s.bookID("Short")
	tracks, digests := s.tracks(saga)

	snap, cur := s.sync(s.a, "", "", 2)
	snap = spokenOnly(snap)
	st := state(snap)
	if len(snap) != 2 || st["book/"+saga].Op != "upsert" || st["book/"+saga].Reason != "access_granted" || st["book/"+short].Op != "upsert" {
		t.Fatalf("snapshot: %+v", snap)
	}
	var book BookView
	_ = json.Unmarshal(st["book/"+saga].Item["book"], &book)
	if string(st["book/"+saga].Item["kind"]) != `"book"` || len(book.Tracks) != 2 || book.TrackCount != 2 || book.DurationMS != 3000 {
		t.Fatalf("book object: %+v", book)
	}
	if *book.Tracks[0].Index != 0 || *book.Tracks[1].Index != 1 || *book.Tracks[1].StartMS != 1000 || book.Tracks[1].ID != tracks[1] {
		t.Fatalf("track sequence: %+v", book.Tracks)
	}

	// Alice saves progress and a bookmark on one device; her second device
	// converges through sync. Bob sees none of it.
	pos := fmt.Sprintf(`{"track_id":%q,"position_ms":700,"media_revision":%q,"completed":false}`, tracks[1], digests[1])
	s.do(s.a, "PUT", "/v1/me/progress/"+saga, pos, map[string]string{"If-None-Match": "*"}, 200)
	var mark map[string]any
	_ = json.Unmarshal(s.do(s.a, "POST", "/v1/me/bookmarks", fmt.Sprintf(`{"book_id":%q,"track_id":%q,"position_ms":5,"media_revision":%q,"label":"here"}`, saga, tracks[0], digests[0]), nil, 201), &mark)
	delta, cur2 := s.sync(s.a, cur, "", 50)
	st = state(delta)
	p := st["book_progress/"+saga]
	if p.Op != "upsert" || p.Reason != "changed" || !strings.Contains(string(p.Item["book_progress"]), `"position_ms":700`) || !strings.Contains(string(p.Item["book_progress"]), `"updated_at":"`) {
		t.Fatalf("progress not in the feed: %+v", delta)
	}
	if b := st["book_bookmark/"+mark["id"].(string)]; b.Op != "upsert" || !strings.Contains(string(b.Item["book_bookmark"]), `"label":"here"`) {
		t.Fatalf("bookmark not in the feed: %+v", delta)
	}
	bobSnap, bobCur := s.sync(s.b, "", "", 100)
	for _, c := range spokenOnly(bobSnap) {
		if c.Kind != "book" {
			t.Fatalf("bob sees alice's state: %+v", c)
		}
	}

	// Deleting the bookmark is a tombstone; kinds filter keeps cursors apart.
	s.do(s.a, "DELETE", "/v1/me/bookmarks/"+mark["id"].(string), "", nil, 204)
	delta, cur3 := s.sync(s.a, cur2, "", 50)
	if b := state(delta)["book_bookmark/"+mark["id"].(string)]; b.Op != "delete" || b.Reason != "deleted" || b.Item != nil {
		t.Fatalf("bookmark tombstone: %+v", delta)
	}
	only, _ := s.sync(s.a, "", "&kinds=book_progress", 50)
	if len(only) != 1 || only[0].Kind != "book_progress" {
		t.Fatalf("kinds filter: %+v", only)
	}
	s.do(s.a, "GET", "/v1/sync?kinds=book_progress&cursor="+url.QueryEscape(cur3), "", nil, 410)
	s.do(s.a, "GET", "/v1/sync?kinds=book_nonsense", "", nil, 400)

	// Bob's cursor sees no change from alice's writes.
	if again, _ := s.sync(s.b, bobCur, "", 50); len(spokenOnly(again)) != 0 {
		t.Fatalf("bob's delta has alice's writes: %+v", again)
	}

	// Revoking the grant tombstones books and alice's state; re-granting
	// delivers them again.
	s.grant("alice")
	revoked, cur4 := s.sync(s.a, cur3, "", 1)
	st = state(revoked)
	for _, k := range []string{"book/" + saga, "book/" + short, "book_progress/" + saga} {
		if st[k].Op != "delete" || st[k].Reason != "access_revoked" {
			t.Fatalf("revocation of %s: %+v", k, revoked)
		}
	}
	s.do(s.a, "GET", "/v1/books/"+saga, "", nil, 404)
	s.grant("alice", "demo")
	back, cur5 := s.sync(s.a, cur4, "", 1)
	st = state(back)
	if st["book/"+saga].Reason != "access_granted" || st["book_progress/"+saga].Op != "upsert" || st["book_progress/"+saga].Reason != "access_granted" {
		t.Fatalf("re-grant: %+v", back)
	}

	// An approved removal of a book is a "deleted" tombstone; a rescan that
	// changes nothing logs nothing.
	m := s.publish(2, map[string][]string{"Saga": {"Saga/01.mp3", "Saga/02.mp3"}, "Short": {"Short/01.mp3"}})
	if same, _ := s.sync(s.a, cur5, "", 50); len(spokenOnly(same)) != 0 {
		t.Fatalf("unchanged import logged: %+v", same)
	}
	m.Generation = 3
	m2 := s.manifestWithout(m, "Short") // one of three tracks: no approval needed
	s.write(m2)
	gone, _ := s.sync(s.a, cur5, "", 50)
	if g := state(gone)["book/"+short]; g.Op != "delete" || g.Reason != "deleted" {
		t.Fatalf("removed book: %+v", gone)
	}
}

// manifestWithout rebuilds the current manifest leaving out one book.
func (s *spoken) manifestWithout(m catalog.Manifest, title string) catalog.Manifest {
	books := map[string][]string{"Saga": {"Saga/01.mp3", "Saga/02.mp3"}, "Short": {"Short/01.mp3"}}
	delete(books, title)
	root := s.x.Config.Libraries["demo"]
	out := catalog.Manifest{Version: 1, LibraryID: "demo", Generation: m.Generation, Complete: true, Errors: []catalog.FileError{}}
	for t, paths := range books {
		b := catalog.Book{Title: t, Author: "Author " + t}
		for i, p := range paths {
			payload, _ := os.ReadFile(filepath.Join(root, p))
			st, _ := os.Stat(filepath.Join(root, p))
			sum := sha256.Sum256(payload)
			b.Tracks = append(b.Tracks, catalog.Track{Path: p, Digest: hex.EncodeToString(sum[:]), Codec: "mp3", Size: st.Size(), MTimeNS: st.ModTime().UnixNano(),
				DurationMS: int64(1000 * (i + 1)), Disc: 1, Number: i + 1, Chapters: []catalog.Chapter{{Title: "Part", EndMS: int64(1000 * (i + 1))}}})
		}
		out.Books = append(out.Books, b)
	}
	return out
}

// TestSyncPagingUnderConcurrentWrites pages with a tiny limit while progress
// writes land between pages: the device must end with every final position.
func TestSyncPagingUnderConcurrentWrites(t *testing.T) {
	s := newSpoken(t)
	saga := s.bookID("Saga")
	tracks, digests := s.tracks(saga)
	_, cur := s.sync(s.a, "", "", 500)
	s.do(s.a, "PUT", "/v1/me/progress/"+saga, fmt.Sprintf(`{"track_id":%q,"position_ms":1,"media_revision":%q,"completed":false}`, tracks[0], digests[0]), map[string]string{"If-None-Match": "*"}, 200)
	var wg sync.WaitGroup
	stop := make(chan struct{})
	wg.Add(1)
	final := 0
	go func() {
		defer wg.Done()
		rev := ""
		for i := 2; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			if rev == "" {
				var v map[string]any
				_ = json.Unmarshal(s.do(s.a, "GET", "/v1/me/progress/"+saga, "", nil, 200), &v)
				rev = v["revision"].(string)
			}
			w := audiocoretest.Serve(s.h, audiocoretest.Request(s.a, "PUT", "/v1/me/progress/"+saga, fmt.Sprintf(`{"track_id":%q,"position_ms":%d,"media_revision":%q,"completed":false}`, tracks[0], i%999, digests[0]),
				map[string]string{"If-Match": `"` + rev + `"`}))
			var v map[string]any
			_ = json.Unmarshal(w.Body.Bytes(), &v)
			rev, _ = v["revision"].(string)
			if w.Code == 200 {
				final = i % 999
			}
			if i > 60 {
				return
			}
		}
	}()
	seen := map[string]syncChange{}
	for range 40 {
		page, next := s.sync(s.a, cur, "", 1)
		for k, v := range state(page) {
			seen[k] = v
		}
		cur = next
	}
	close(stop)
	wg.Wait()
	page, _ := s.sync(s.a, cur, "", 1)
	for k, v := range state(page) {
		seen[k] = v
	}
	if p := seen["book_progress/"+saga]; !strings.Contains(string(p.Item["book_progress"]), fmt.Sprintf(`"position_ms":%d,`, final)) {
		t.Fatalf("device did not converge on %d: %s", final, p.Item["book_progress"])
	}
}

func TestSearchHomeAndIdempotentProgress(t *testing.T) {
	s := newSpoken(t)
	saga := s.bookID("Saga")
	tracks, digests := s.tracks(saga)
	res := string(s.do(s.a, "GET", "/v1/search?scope=audiobooks&q=saga&kinds=book", "", nil, 200))
	if !strings.Contains(res, `"kind":"book"`) || !strings.Contains(res, saga) || !strings.Contains(res, `"artwork_hash":null`) {
		t.Fatalf("book search: %s", res)
	}
	// Query syntax is literal: operators and quotes are plain text, never an error.
	for _, q := range []string{`"`, `sa* OR x`, `title:saga`, `NEAR(a b)`, `-`, `)`} {
		s.do(s.a, "GET", "/v1/search?scope=audiobooks&q="+url.QueryEscape(q), "", nil, 200)
	}
	for _, q := range []string{"bogus=1", "limit=1&limit=2", "limit=1;q=x", "q=%zz"} {
		s.do(s.a, "GET", "/v1/books?"+q, "", nil, 400)
	}
	s.grant("bob")
	if res := string(s.do(s.b, "GET", "/v1/search?scope=audiobooks&q=saga", "", nil, 200)); strings.Contains(res, saga) {
		t.Fatalf("ungranted search hit: %s", res)
	}
	key := map[string]string{"If-None-Match": "*", "Idempotency-Key": "8d6f0f9e-9d36-4b5c-9a43-2c1f1f0e8a11"}
	pos := fmt.Sprintf(`{"track_id":%q,"position_ms":900,"media_revision":%q,"completed":false}`, tracks[1], digests[1])
	first := audiocoretest.Serve(s.h, audiocoretest.Request(s.a, "PUT", "/v1/me/progress/"+saga, pos, key))
	again := audiocoretest.Serve(s.h, audiocoretest.Request(s.a, "PUT", "/v1/me/progress/"+saga, pos, key))
	if first.Code != 200 || again.Code != 200 || again.Header().Get("Idempotent-Replayed") != "true" || again.Body.String() != first.Body.String() {
		t.Fatalf("idempotent replay: %d %d %q", first.Code, again.Code, again.Header().Get("Idempotent-Replayed"))
	}
	if w := audiocoretest.Serve(s.h, audiocoretest.Request(s.a, "PUT", "/v1/me/progress/"+saga, strings.Replace(pos, "900", "901", 1), key)); w.Code != 422 {
		t.Fatalf("reused key: %d", w.Code)
	}
	home := string(s.do(s.a, "GET", "/v1/me/home", "", nil, 200))
	if !strings.Contains(home, `"continue_listening":[{"item":{"book":`) || !strings.Contains(home, `"track_id":"`+tracks[1]+`"`) || !strings.Contains(home, `"position_ms":900`) {
		t.Fatalf("home continue: %s", home)
	}
	if !strings.Contains(home, `"recently_added":[{`) {
		t.Fatalf("home added: %s", home)
	}
	if home := string(s.do(s.b, "GET", "/v1/me/home", "", nil, 200)); strings.Contains(home, saga) {
		t.Fatalf("ungranted home: %s", home)
	}
}

// TestBookArtwork imports an embedded cover, a folder cover and a hostile
// "image", and checks rendition storage and grant-scoped serving.
func TestBookArtwork(t *testing.T) {
	ffmpeg, e := exec.LookPath("ffmpeg")
	if e != nil {
		t.Skip("ffmpeg unavailable")
	}
	s := newSpoken(t)
	s.x.App.C.FFmpeg = ffmpeg
	root := s.x.Config.Libraries["demo"]
	cover := filepath.Join(root, "Saga", "cover.png")
	if out, e := exec.Command(ffmpeg, "-v", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "color=c=green:s=80x60:d=1", "-frames:v", "1", cover).CombinedOutput(); e != nil {
		t.Fatalf("%v %s", e, out)
	}
	hostile := filepath.Join(root, "Short", "cover.jpg")
	if e := os.WriteFile(hostile, append([]byte{0xff, 0xd8, 0xff, 0xe0}, []byte(strings.Repeat("<svg onload=x>", 50))...), 0600); e != nil {
		t.Fatal(e)
	}
	m := s.manifestWithout(catalog.Manifest{Generation: 2}, "")
	hash := func(p string) catalog.Artwork {
		b, _ := os.ReadFile(p)
		st, _ := os.Stat(p)
		sum := sha256.Sum256(b)
		rel, _ := filepath.Rel(root, p)
		return catalog.Artwork{Hash: hex.EncodeToString(sum[:]), Path: rel, Digest: hex.EncodeToString(sum[:]), Size: st.Size(), MTimeNS: st.ModTime().UnixNano()}
	}
	good, bad := hash(cover), hash(hostile)
	m.Artwork = []catalog.Artwork{good, bad}
	for i := range m.Books {
		if m.Books[i].Title == "Saga" {
			m.Books[i].Artwork = good.Hash
		} else {
			m.Books[i].Artwork = bad.Hash
		}
	}
	s.write(m)
	saga, short := s.bookID("Saga"), s.bookID("Short")
	var got map[string]any
	_ = json.Unmarshal(s.do(s.a, "GET", "/v1/books/"+saga, "", nil, 200), &got)
	if got["artwork_hash"] != good.Hash {
		t.Fatalf("cover not recorded: %v", got["artwork_hash"])
	}
	_ = json.Unmarshal(s.do(s.a, "GET", "/v1/books/"+short, "", nil, 200), &got)
	if got["artwork_hash"] != nil {
		t.Fatalf("hostile image recorded as a cover: %v", got["artwork_hash"])
	}
	for _, size := range []string{"", "?size=96", "?size=600"} {
		w := audiocoretest.Serve(s.h, audiocoretest.Request(s.a, "GET", "/v1/artwork/"+good.Hash+size, "", nil))
		if w.Code != 200 || w.Header().Get("Content-Type") != "image/jpeg" || w.Body.Len() < 4 {
			t.Fatalf("artwork %s: %d", size, w.Code)
		}
	}
	s.do(s.a, "GET", "/v1/artwork/"+bad.Hash, "", nil, 404)
	s.grant("bob")
	s.do(s.b, "GET", "/v1/artwork/"+good.Hash, "", nil, 404)
	// The cover is part of the book in the feed.
	snap, _ := s.sync(s.a, "", "&kinds=book", 50)
	if b := state(snap)["book/"+saga]; !strings.Contains(string(b.Item["book"]), good.Hash) {
		t.Fatalf("sync book lacks its cover: %s", b.Item["book"])
	}
	_ = audiocore.ArtworkSizes
}

// TestOverflowingManifestRemovesNothing: books missing from a manifest that
// overflowed stay available, and the scan status reports the overflow.
func TestOverflowingManifestRemovesNothing(t *testing.T) {
	s := newSpoken(t)
	short := s.bookID("Short")
	m := s.manifestWithout(catalog.Manifest{Generation: 2}, "Short")
	m.Overflow = 7
	m.Errors = []catalog.FileError{{Path: "x/y.flac", Code: "unsupported_codec"}}
	s.write(m)
	var got BookView
	_ = json.Unmarshal(s.do(s.a, "GET", "/v1/books/"+short, "", nil, 200), &got)
	if !got.Available || got.TrackCount != 1 {
		t.Fatalf("overflow removed a book: %+v", got)
	}
	scans := string(s.x.Req(s.h, "GET", "/v1/admin/scans", "", nil).Body.String())
	if !strings.Contains(scans, `"overflow_files":7`) || !strings.Contains(scans, `"unsupported_codec":1`) {
		t.Fatalf("scan status: %s", scans)
	}
}

// TestUnreadableDirectoryKeepsBooks: a sub-folder the scanner could not list
// is reported as unreadable_directory; the books known under it stay
// available instead of being removed (which two of three tracks would be
// without an approval). A complete manifest without the report removes them.
func TestUnreadableDirectoryKeepsBooks(t *testing.T) {
	s := newSpoken(t)
	saga := s.bookID("Saga")
	m := s.manifestWithout(catalog.Manifest{Generation: 2}, "Saga")
	m.Errors = []catalog.FileError{{Path: "Saga", Code: catalog.UnreadableDirectory}}
	s.write(m)
	var got BookView
	_ = json.Unmarshal(s.do(s.a, "GET", "/v1/books/"+saga, "", nil, 200), &got)
	if !got.Available || got.TrackCount != 2 {
		t.Fatalf("unreadable folder removed a book: %+v", got)
	}
	if scans := s.x.Req(s.h, "GET", "/v1/admin/scans", "", nil).Body.String(); !strings.Contains(scans, `"unreadable_directory":1`) {
		t.Fatalf("scan status: %s", scans)
	}
	s.write(s.manifestWithout(catalog.Manifest{Generation: 3}, "Saga"))
	got = BookView{}
	_ = json.Unmarshal(s.do(s.a, "GET", "/v1/books/"+saga, "", nil, 200), &got)
	if got.Available {
		t.Fatalf("complete manifest kept a missing book: %+v", got)
	}
}
