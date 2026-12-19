package edgecore

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
)

// fakeIndex is a product's index as the link sees it: documents by key,
// changed through change, which records the row as a product write does.
type fakeIndex struct {
	mu      sync.Mutex
	name    string
	docs    map[SearchKey]SearchDoc
	applied int64
	ready   bool
	loads   int
	fail    error // Load's answer while set
}

// testDoc is a document as the composition root hands one over: the
// product's document in its own JSON.
func testDoc(kind, id, lib string, fields ...string) SearchDoc {
	b, err := json.Marshal(map[string]any{"kind": kind, "id": id, "scope": lib, "fields": append([]string{}, fields...), "tie": 3})
	if err != nil {
		panic(err)
	}
	return SearchDoc{Kind: kind, ID: id, Library: lib, JSON: b}
}

func (f *fakeIndex) Name() string { return f.name }

func (f *fakeIndex) Applied() (int64, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied, f.ready
}

func (f *fakeIndex) Keys(after SearchKey, limit int, keep func(string) bool) []SearchKey {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []SearchKey
	for k, d := range f.docs {
		if (k.Kind > after.Kind || k.Kind == after.Kind && k.ID > after.ID) && keep(d.Library) {
			out = append(out, k)
		}
	}
	slices.SortFunc(out, func(a, b SearchKey) int {
		if c := strings.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out[:min(limit, len(out))]
}

func (f *fakeIndex) Load(_ context.Context, keys []SearchKey) ([]SearchDoc, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loads++
	if f.fail != nil {
		return nil, f.fail
	}
	var out []SearchDoc
	for _, k := range keys {
		if d, ok := f.docs[k]; ok {
			out = append(out, d)
		}
	}
	return out, nil
}

type searchEnv struct {
	*invEnv
	video, music *fakeIndex
}

func newSearchEnv(t *testing.T) *searchEnv {
	t.Helper()
	e := &searchEnv{invEnv: newInvEnv(t),
		video: &fakeIndex{name: "video", docs: map[SearchKey]SearchDoc{}, ready: true},
		music: &fakeIndex{name: "music", docs: map[SearchKey]SearchDoc{}, ready: true}}
	e.svc.SetSearchIndex(edge.Video, e.video)
	e.svc.SetSearchIndex(edge.Music, e.music)
	return e
}

// put upserts (fields set) or deletes (nil) a document, recording the
// change in the database and moving the index on to it.
func (e *searchEnv) put(ix *fakeIndex, kind, id, lib string, fields ...string) {
	e.t.Helper()
	err := db.Tx(context.Background(), e.d, func(tx *sql.Tx) error {
		return db.RecordSearchChange(context.Background(), tx, ix.name, kind, id)
	})
	if err != nil {
		e.t.Fatal(err)
	}
	var top int64
	if err := e.d.QueryRow(`SELECT max(seq) FROM search_changes`).Scan(&top); err != nil {
		e.t.Fatal(err)
	}
	ix.mu.Lock()
	defer ix.mu.Unlock()
	k := SearchKey{kind, id}
	if fields == nil {
		delete(ix.docs, k)
	} else {
		ix.docs[k] = testDoc(kind, id, lib, fields...)
	}
	ix.applied = top
}

func (e *searchEnv) get(path, inm string) answer {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.ts.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+e.cred)
	if inm != "" {
		req.Header.Set("If-None-Match", inm)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	var b bytes.Buffer
	_, _ = b.ReadFrom(resp.Body)
	return answer{resp.StatusCode, resp.Header, b.Bytes()}
}

// snapshot pulls a whole snapshot, checking every page carries the
// first page's seq, index_seq, libraries and ETag.
func (e *searchEnv) snapshot(sv string, limit int) (edgegen.SearchSnapshotPage, []edgegen.SearchDocument, string) {
	e.t.Helper()
	var first edgegen.SearchSnapshotPage
	var all []edgegen.SearchDocument
	var tag string
	q := fmt.Sprintf("?limit=%d", limit)
	for i := 0; ; i++ {
		a := e.get("/edge/v1/search/"+sv+"/snapshot"+q, "")
		var p edgegen.SearchSnapshotPage
		if a.status != 200 || json.Unmarshal(a.body, &p) != nil {
			e.t.Fatalf("page %d: %d %s", i, a.status, a.body)
		}
		if i == 0 {
			first, tag = p, a.header.Get("ETag")
		} else if p.Seq != first.Seq || p.IndexSeq != first.IndexSeq || !slices.Equal(p.Libraries, first.Libraries) || a.header.Get("ETag") != tag {
			e.t.Fatalf("page %d differs from the first: %+v %q", i, p, a.header.Get("ETag"))
		}
		all = append(all, p.Items...)
		if p.NextCursor == nil {
			return first, all, tag
		}
		q = fmt.Sprintf("?limit=%d&cursor=%s", limit, url.QueryEscape(*p.NextCursor))
	}
}

func docIDs(docs []edgegen.SearchDocument) []string {
	var out []string
	for _, d := range docs {
		out = append(out, d.ID)
	}
	return out
}

func searchEdge(index string) *edge.ServicePolicy {
	return &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchEdge, Index: index}
}

// TestSearchSnapshotSelection: index all is every vault library of the
// service plus the native ones a placement names; index placed only the
// named ones; never a document without a library, another service's
// library or one a placement of another service names; a service whose
// search is not at the edge, off, web or unknown is 404.
func TestSearchSnapshotSelection(t *testing.T) {
	e := newSearchEnv(t)
	movies, shows := e.library("movies", "vault"), e.library("shows", "vault")
	native, placedNative := e.library("movies", "native"), e.library("movies", "native")
	musicLib := e.library("music", "vault")
	e.put(e.video, "movie", "m-movies", movies, "Alpha", "", "", "")
	e.put(e.video, "series", "s-shows", shows, "Bravo")
	e.put(e.video, "movie", "m-native", native, "Charlie")
	e.put(e.video, "movie", "m-placed-native", placedNative, "Delta")
	e.put(e.video, "person", "p-1", "", "Pat")
	e.put(e.music, "album", "a-1", musicLib, "Echo", "Foxtrot")

	notFound := func(name, sv string) {
		t.Helper()
		for _, op := range []string{"snapshot", "changes?after=0"} {
			if a := e.get("/edge/v1/search/"+sv+"/"+op, ""); a.status != 404 {
				t.Errorf("%s %s: %d %s", name, op, a.status, a.body)
			}
		}
	}
	notFound("default policy", "video")
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = serve("") })
	notFound("search at the core", "video")
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchOff}
	})
	notFound("search off", "video")
	notFound("web", "web")
	notFound("unknown", "photos")

	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = searchEdge("")
		p.Services.Music = serve("")
		// A video placement of the music library counts for nothing.
		p.Placements = []edge.Placement{place(edge.Video, placedNative, edge.TierCold, edge.ObjectsOriginals),
			place(edge.Video, musicLib, edge.TierCold, edge.ObjectsOriginals)}
	})
	first, docs, _ := e.snapshot("video", 100)
	if got := docIDs(docs); !slices.Equal(got, []string{"m-movies", "m-placed-native", "s-shows"}) ||
		!slices.Equal(first.Libraries, sorted(movies, shows, placedNative)) {
		t.Fatalf("index all: %v %v", got, first.Libraries)
	}
	notFound("music, search at the core", "music")

	e.setPolicy(func(p *edge.Policy) { p.Services.Video = searchEdge(edge.IndexPlaced) })
	first, docs, _ = e.snapshot("video", 100)
	if got := docIDs(docs); !slices.Equal(got, []string{"m-placed-native"}) || !slices.Equal(first.Libraries, []string{placedNative}) {
		t.Fatalf("index placed: %v %v", got, first.Libraries)
	}
	e.setPolicy(func(p *edge.Policy) {
		p.Placements = append(p.Placements, place(edge.Video, movies, edge.TierHot, edge.ObjectsAll))
	})
	if _, docs, _ = e.snapshot("video", 100); !slices.Equal(docIDs(docs), []string{"m-movies", "m-placed-native"}) {
		t.Fatalf("index placed, two placements: %v", docIDs(docs))
	}
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeOff} })
	notFound("video off", "video")

	// Not built yet: 503 with Retry-After; not run here: 404.
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = searchEdge("") })
	e.video.mu.Lock()
	e.video.ready = false
	e.video.mu.Unlock()
	a := e.get("/edge/v1/search/video/snapshot", "")
	e.problem(a, 503, "index_not_ready")
	if a.header.Get("Retry-After") == "" {
		t.Error("index_not_ready without Retry-After")
	}
	e.svc.SetSearchIndex(edge.Video, nil)
	notFound("no index", "video")
}

// TestSearchSnapshotPaging: pages in key order whose union is the index,
// one ETag for all, If-None-Match 304 on a first page, a new tag when the
// index moves on; a change of index_seq or of the indexed libraries
// between pages is 410; cursors are checked; refusals.
func TestSearchSnapshotPaging(t *testing.T) {
	e := newSearchEnv(t)
	lib, other := e.library("movies", "vault"), e.library("movies", "vault")
	var want []string
	for i := range 25 {
		id := fmt.Sprintf("m-%02d", i)
		e.put(e.video, "movie", id, lib, "Title "+id)
		want = append(want, id)
	}
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = searchEdge(edge.IndexPlaced)
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierCold, edge.ObjectsOriginals)}
	})
	first, docs, tag := e.snapshot("video", 10)
	if !slices.Equal(docIDs(docs), want) || first.Seq != e.video.applied || first.IndexSeq != 0 || !validTag(tag) {
		t.Fatalf("snapshot %v seq %d tag %q", docIDs(docs), first.Seq, tag)
	}
	if a := e.get("/edge/v1/search/video/snapshot", tag); a.status != 304 || a.header.Get("ETag") != tag {
		t.Fatalf("If-None-Match: %d %s", a.status, a.body)
	}
	e.put(e.video, "movie", "m-25", lib, "New")
	if a := e.get("/edge/v1/search/video/snapshot", tag); a.status != 200 || a.header.Get("ETag") == tag {
		t.Fatalf("after a change: %d, tag %q", a.status, a.header.Get("ETag"))
	}

	next := func() string {
		a := e.get("/edge/v1/search/video/snapshot?limit=5", "")
		var p edgegen.SearchSnapshotPage
		if err := json.Unmarshal(a.body, &p); err != nil || p.NextCursor == nil {
			t.Fatalf("first page: %s", a.body)
		}
		return *p.NextCursor
	}
	cur := next()
	e.setPolicy(func(p *edge.Policy) { p.Services.Video.IndexSeq = 1 })
	e.problem(e.get("/edge/v1/search/video/snapshot?cursor="+url.QueryEscape(cur), ""), 410, "snapshot_required")
	cur = next()
	e.setPolicy(func(p *edge.Policy) {
		p.Placements = append(p.Placements, place(edge.Video, other, edge.TierCold, edge.ObjectsOriginals))
	})
	e.problem(e.get("/edge/v1/search/video/snapshot?cursor="+url.QueryEscape(cur), ""), 410, "snapshot_required")
	// A change of the index alone keeps the pull going.
	cur = next()
	e.put(e.video, "movie", "m-26", lib, "Newer")
	if a := e.get("/edge/v1/search/video/snapshot?cursor="+url.QueryEscape(cur), ""); a.status != 200 {
		t.Fatalf("cursor after a document change: %d %s", a.status, a.body)
	}

	var good snapshotCursor
	if err := auth.DecodeCursor(cur, &good); err != nil {
		t.Fatal(err)
	}
	forge := func(change func(c *snapshotCursor)) string {
		c := good
		change(&c)
		return auth.EncodeCursor(c)
	}
	for _, c := range []string{"!!!", forge(func(c *snapshotCursor) { c.List = "edge-inventory" }),
		forge(func(c *snapshotCursor) { c.Edge = edgeB }), forge(func(c *snapshotCursor) { c.Service = "music" }),
		forge(func(c *snapshotCursor) { c.Tag = `"short"` }), forge(func(c *snapshotCursor) { c.Seq = -1 })} {
		e.problem(e.get("/edge/v1/search/video/snapshot?cursor="+url.QueryEscape(c), ""), 400, "invalid_cursor")
	}
	// A made-up keyset still cuts only the edge's own libraries.
	a := e.get("/edge/v1/search/video/snapshot?cursor="+url.QueryEscape(forge(func(c *snapshotCursor) { c.ID = "" })), "")
	if a.status != 200 {
		t.Fatalf("made-up keyset: %d %s", a.status, a.body)
	}
	for _, l := range []string{"0", "5001", "-1", "x"} {
		if a := e.get("/edge/v1/search/video/snapshot?limit="+l, ""); a.status != 400 {
			t.Errorf("limit %s: %d", l, a.status)
		}
		if a := e.get("/edge/v1/search/video/changes?after=0&limit="+l, ""); a.status != 400 {
			t.Errorf("changes limit %s: %d", l, a.status)
		}
	}

	cred := e.cred
	e.cred = userToken
	e.problem(e.get("/edge/v1/search/video/snapshot", ""), 401, "unauthenticated")
	e.cred = cred
	if err := write(t, e.d, func(q *edgedb.Queries) error { _, err := q.RevokeEdge(context.Background(), edgeA); return err }); err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"snapshot", "changes?after=0"} {
		if a := e.get("/edge/v1/search/video/"+op, ""); a.status != 401 {
			t.Errorf("revoked edge, %s: %d %s", op, a.status, a.body)
		}
	}
}

// TestSearchChanges: from a snapshot's seq, every change of an indexed
// document is an upsert with the document now, and a document removed,
// moved out of the indexed libraries or of a library not indexed is a
// delete; a key changed twice is listed once; nothing past the core's own
// position; a withdrawn library leaves `libraries`; pruned or future
// positions are 410.
func TestSearchChanges(t *testing.T) {
	e := newSearchEnv(t)
	lib, unplaced := e.library("movies", "vault"), e.library("movies", "vault")
	e.put(e.video, "movie", "a", lib, "Alpha")
	e.put(e.video, "movie", "b", lib, "Bravo")
	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = searchEdge(edge.IndexPlaced)
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierCold, edge.ObjectsOriginals)}
	})
	first, _, _ := e.snapshot("video", 100)
	changes := func(after int64) edgegen.SearchChangePage {
		t.Helper()
		a := e.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d", after), "")
		var p edgegen.SearchChangePage
		if a.status != 200 || json.Unmarshal(a.body, &p) != nil {
			t.Fatalf("changes after %d: %d %s", after, a.status, a.body)
		}
		return p
	}
	if p := changes(first.Seq); len(p.Items) != 0 || p.LastSeq != first.Seq || !slices.Equal(p.Libraries, []string{lib}) {
		t.Fatalf("no changes: %+v", p)
	}
	e.put(e.video, "movie", "a", lib, "Alpha one")
	e.put(e.music, "album", "x", lib, "Music") // another index's row
	e.put(e.video, "movie", "a", lib, "Alpha two")
	e.put(e.video, "movie", "b", "", nil...)              // deleted
	e.put(e.video, "movie", "c", unplaced, "Charlie")     // not indexed
	e.put(e.video, "movie", "d", lib, "Delta")            // new
	e.put(e.video, "movie", "d", unplaced, "Delta moved") // moved out
	e.put(e.video, "person", "p", "", "Pat")              // no library
	p := changes(first.Seq)
	type ch struct{ op, id, title string }
	var got []ch
	for _, c := range p.Items {
		g := ch{string(c.Op), c.ID, ""}
		if c.Document != nil {
			g.title = c.Document.Fields[0]
			if c.Document.Scope != lib || c.Document.Kind != c.Kind || c.Document.ID != c.ID {
				t.Errorf("document %+v", c.Document)
			}
		}
		got = append(got, g)
	}
	want := []ch{{"upsert", "a", "Alpha two"}, {"delete", "b", ""}, {"delete", "c", ""}, {"delete", "d", ""}, {"delete", "p", ""}}
	if !slices.Equal(got, want) || p.LastSeq != e.video.applied || p.AppliedSeq != e.video.applied {
		t.Fatalf("changes %+v (last %d applied %d), want %+v", got, p.LastSeq, p.AppliedSeq, want)
	}
	for i := 1; i < len(p.Items); i++ {
		if p.Items[i].Seq <= p.Items[i-1].Seq {
			t.Fatalf("out of order: %+v", p.Items)
		}
	}

	// Paged: a full page ends at its last row.
	a := e.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d&limit=2", first.Seq), "")
	var p2 edgegen.SearchChangePage
	if json.Unmarshal(a.body, &p2) != nil || len(p2.Items) != 1 || p2.LastSeq >= p.LastSeq {
		t.Fatalf("limit 2: %s", a.body)
	}

	// The core serves only what its own index has applied.
	err := db.Tx(context.Background(), e.d, func(tx *sql.Tx) error {
		return db.RecordSearchChange(context.Background(), tx, "video", "movie", "a")
	})
	if err != nil {
		t.Fatal(err)
	}
	if p := changes(p.LastSeq); len(p.Items) != 0 || p.LastSeq != e.video.applied {
		t.Fatalf("a change the core has not applied: %+v", p)
	}

	// Withdrawn: the library leaves `libraries`, and its documents'
	// changes are deletes.
	e.setPolicy(func(p *edge.Policy) { p.Placements = []edge.Placement{} })
	e.put(e.video, "movie", "a", lib, "Alpha three")
	if p := changes(p.LastSeq); len(p.Libraries) != 0 || len(p.Items) != 1 || p.Items[0].Op != edgegen.SearchChangeOpDelete || p.Items[0].Document != nil {
		t.Fatalf("withdrawn: %+v", p)
	}

	e.problem(e.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d", e.video.applied+1), ""), 410, "snapshot_required")
	e.exec(`DELETE FROM search_changes WHERE seq <= ?`, first.Seq+1)
	e.problem(e.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d", first.Seq), ""), 410, "snapshot_required")
	if a := e.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d", first.Seq+1), ""); a.status != 200 {
		t.Fatalf("after the pruned rows: %d %s", a.status, a.body)
	}
	e.exec(`DELETE FROM search_changes`)
	e.problem(e.get("/edge/v1/search/video/changes?after=1", ""), 410, "snapshot_required")
	if a := e.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d", e.video.applied), ""); a.status != 200 {
		t.Fatalf("at the core's position with every row pruned: %d %s", a.status, a.body)
	}
	e.problem(e.get("/edge/v1/search/video/changes?after=-1", ""), 400, "invalid_request")
}

// TestSearchDocumentsArriveWhole: the link writes a document as the
// composition root encoded it, member for member and byte for byte, on
// the snapshot and the change routes alike, a member it does not know
// (as MED-74's title id will be) included; what it reads for itself
// (kind, id, library) adds nothing. That the encoding holds the whole
// shared/search.Document and only it is TestLinkDocIsTheWholeDocument
// in core/cmd/mediavault.
func TestSearchDocumentsArriveWhole(t *testing.T) {
	e := newSearchEnv(t)
	lib := e.library("movies", "vault")
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = searchEdge("") })
	e.put(e.video, "movie", "a", lib, "Alpha")
	doc := json.RawMessage(`{"kind":"movie","id":"a","scope":"` + lib + `","title_id":"t-1","fields":["Alpha","","",""],"tie":7,"later":{"x":[1,2]}}`)
	e.video.mu.Lock()
	e.video.docs[SearchKey{"movie", "a"}] = SearchDoc{Kind: "movie", ID: "a", Library: lib, JSON: doc}
	e.video.mu.Unlock()

	a := e.get("/edge/v1/search/video/snapshot", "")
	var snap struct {
		Items []json.RawMessage `json:"items"`
	}
	if a.status != 200 || json.Unmarshal(a.body, &snap) != nil || len(snap.Items) != 1 || !bytes.Equal(snap.Items[0], doc) {
		t.Fatalf("snapshot: %d %s", a.status, a.body)
	}
	a = e.get("/edge/v1/search/video/changes?after=0", "")
	var ch struct {
		Items []struct {
			Op       string          `json:"op"`
			Document json.RawMessage `json:"document"`
		} `json:"items"`
	}
	if a.status != 200 || json.Unmarshal(a.body, &ch) != nil || len(ch.Items) != 1 || ch.Items[0].Op != "upsert" || !bytes.Equal(ch.Items[0].Document, doc) {
		t.Fatalf("changes: %d %s", a.status, a.body)
	}
	// The generated types still read both pages.
	var p edgegen.SearchSnapshotPage
	if err := json.Unmarshal(e.get("/edge/v1/search/video/snapshot", "").body, &p); err != nil || p.Items[0].TitleID == nil || *p.Items[0].TitleID != "t-1" || p.Items[0].Tie != 7 {
		t.Fatalf("as the spec reads it: %+v %v", p, err)
	}
	if strings.Contains(string(a.body), "Secret Library Name") {
		t.Fatal("a library name went to the edge")
	}
}

// TestSearchChangesWaitForLateCommits: the edge's position never passes
// a change number that may still commit. On Postgres a transaction that
// took a number and commits after a later one is held back for, and so
// is a missing number until a later row is older than the feeder's gap
// wait; a snapshot starts below it too.
func TestSearchChangesWaitForLateCommits(t *testing.T) {
	e := newSearchEnv(t)
	lib := e.library("movies", "vault")
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = searchEdge("") })
	e.put(e.video, "movie", "a", lib, "Alpha")
	ctx := context.Background()
	changes := func(after int64) (int64, []string) {
		t.Helper()
		a := e.get(fmt.Sprintf("/edge/v1/search/video/changes?after=%d", after), "")
		var p edgegen.SearchChangePage
		if a.status != 200 || json.Unmarshal(a.body, &p) != nil {
			t.Fatalf("changes after %d: %d %s", after, a.status, a.body)
		}
		var ids []string
		for _, c := range p.Items {
			ids = append(ids, c.ID)
		}
		return p.LastSeq, ids
	}
	snapSeq := func() int64 {
		t.Helper()
		var p edgegen.SearchSnapshotPage
		if a := e.get("/edge/v1/search/video/snapshot", ""); a.status != 200 || json.Unmarshal(a.body, &p) != nil {
			t.Fatalf("snapshot: %d %s", a.status, a.body)
		}
		return p.Seq
	}
	setDoc := func(id string, applied int64) {
		e.video.mu.Lock()
		defer e.video.mu.Unlock()
		e.video.docs[SearchKey{"movie", id}] = testDoc("movie", id, lib, id)
		e.video.applied = max(e.video.applied, applied)
	}
	pos := e.video.applied

	if db.DialectOf(e.d) == db.Postgres {
		// Two transactions outside the writer gate, as two processes
		// whose numbers were taken in one order and committed in the
		// other.
		begin := func(id string) (*sql.Tx, int64) {
			tx, err := e.d.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			var seq int64
			if err := tx.QueryRowContext(ctx, `INSERT INTO search_changes(index_name, kind, ref_id, at) VALUES ('video', 'movie', ?, ?) RETURNING seq`,
				id, time.Now().UnixMilli()).Scan(&seq); err != nil {
				t.Fatal(err)
			}
			return tx, seq
		}
		slow, slowSeq := begin("slow")
		fast, fastSeq := begin("fast")
		if fastSeq <= slowSeq {
			t.Fatalf("numbers %d then %d", slowSeq, fastSeq)
		}
		if err := fast.Commit(); err != nil {
			t.Fatal(err)
		}
		setDoc("fast", fastSeq) // the core's feeder has moved past the gap
		setDoc("slow", 0)
		if last, ids := changes(pos); last != slowSeq-1 || len(ids) != 0 {
			t.Fatalf("with a lower number uncommitted: last %d %v, want %d and nothing", last, ids, slowSeq-1)
		}
		if s := snapSeq(); s != slowSeq-1 {
			t.Fatalf("snapshot seq %d, want %d", s, slowSeq-1)
		}
		if err := slow.Commit(); err != nil {
			t.Fatal(err)
		}
		if last, ids := changes(pos); last != fastSeq || !slices.Equal(ids, []string{"slow", "fast"}) {
			t.Fatalf("after the late commit: last %d %v", last, ids)
		}
		pos = fastSeq
	}

	// A number left missing (rolled back, or not committed yet) holds the
	// position until a later row is older than the gap wait.
	row := func(seq int64, id string) {
		t.Helper()
		e.exec(`INSERT INTO search_changes(seq, index_name, kind, ref_id, at) VALUES (?, 'video', 'movie', ?, ?)`, seq, id, time.Now().UnixMilli())
		setDoc(id, seq)
	}
	base := pos + 1000 // above anything a Postgres sequence will hand out here
	row(base, "b")
	if last, ids := changes(pos); last != pos || len(ids) != 0 {
		t.Fatalf("a run of missing numbers: last %d %v, want %d", last, ids, pos)
	}
	if s := snapSeq(); s != pos {
		t.Fatalf("snapshot seq %d, want %d", s, pos)
	}
	// Another index's row takes a number too.
	row(base+2, "c")
	e.exec(`INSERT INTO search_changes(seq, index_name, kind, ref_id, at) VALUES (?, 'music', 'album', 'x', ?)`, pos+1, time.Now().UnixMilli())
	if last, _ := changes(pos); last != pos+1 {
		t.Fatalf("with numbers still missing below: last %d, want %d", last, pos+1)
	}
	e.now = time.Now().Add(2 * searchGapWait)
	if last, ids := changes(pos); last != base+2 || !slices.Equal(ids, []string{"b", "c"}) {
		t.Fatalf("after the gap wait: last %d %v", last, ids)
	}
	if s := snapSeq(); s != base+2 {
		t.Fatalf("snapshot seq after the gap wait %d, want %d", s, base+2)
	}
}
