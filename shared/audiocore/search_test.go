package audiocore_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"iter"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
)

// indexed is a music-scoped module that owns an in-memory index, as
// docs/search.md tells a module to: its documents live in a map here
// instead of tables, and its first build waits for gate.
type indexed struct {
	app  *audiocore.App
	ix   *search.Index
	gate chan struct{}
	mu   sync.Mutex
	docs map[feed.Key]string
}

func (m *indexed) Name() string                 { return "indexed" }
func (m *indexed) Register(r *audiocore.Router) {}
func (m *indexed) Open(a *audiocore.App) error {
	m.app = a
	ix, e := search.New(search.Schema{Name: audiocore.ScopeMusic, Fields: []search.Field{{Name: "name", Weight: 1}}})
	if e != nil {
		return e
	}
	m.ix = ix
	return a.RegisterSearchIndex(audiocore.ScopeMusic, audiocore.SearchIndex{Index: ix, Source: feed.Source{
		All: func(ctx context.Context) iter.Seq2[search.Document, error] {
			return func(yield func(search.Document, error) bool) {
				select {
				case <-m.gate:
				case <-ctx.Done():
					yield(search.Document{}, ctx.Err())
					return
				}
				m.mu.Lock()
				var docs []search.Document
				for k, v := range m.docs {
					docs = append(docs, search.Document{Kind: k.Kind, ID: k.ID, Fields: []string{v}})
				}
				m.mu.Unlock()
				for _, d := range docs {
					if !yield(d, nil) {
						return
					}
				}
			}
		},
		Load: func(ctx context.Context, _ *sql.Tx, keys []feed.Key) ([]search.Document, error) {
			m.mu.Lock()
			defer m.mu.Unlock()
			var out []search.Document
			for _, k := range keys {
				if v, ok := m.docs[k]; ok {
					out = append(out, search.Document{Kind: k.Kind, ID: k.ID, Fields: []string{v}})
				}
			}
			return out, nil
		},
	}, Options: feed.Options{Poll: time.Hour}}) // only the commit wake-up may deliver a change
}
func (m *indexed) SearchScope() string   { return audiocore.ScopeMusic }
func (m *indexed) SearchKinds() []string { return []string{"artist", "album"} }
func (m *indexed) Search(ctx context.Context, p audiocore.Principal, q audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	var out []audiocore.SearchHit
	for _, h := range m.ix.Search(search.Query{Text: q.Text, Kinds: q.Kinds, Scopes: search.Scopes{All: true}, Limit: q.Limit}) {
		out = append(out, audiocore.SearchHit{Kind: h.Kind, ID: h.ID, Score: h.Score,
			Item: audiocore.Wrap(h.Kind, h.Kind, map[string]string{"id": h.ID})})
	}
	return out, nil
}

// put changes a document the way a module's write does: the data and its
// search change in one App.Write.
func (m *indexed) put(t *testing.T, kind, id, name string) {
	t.Helper()
	ctx := context.Background()
	if e := m.app.Write(ctx, func(tx *sql.Tx) error {
		m.mu.Lock()
		m.docs[feed.Key{Kind: kind, ID: id}] = name
		m.mu.Unlock()
		return db.RecordSearchChange(ctx, tx, audiocore.ScopeMusic, kind, id)
	}); e != nil {
		t.Fatal(e)
	}
}

// listed is a module that searches without an index, so it is always
// ready; off makes it a disabled product.
type listed struct {
	scope string
	kinds []string
	off   bool
}

func (m *listed) Name() string                 { return "listed-" + m.scope }
func (m *listed) Open(a *audiocore.App) error  { return nil }
func (m *listed) Register(r *audiocore.Router) {}
func (m *listed) Enabled() bool                { return !m.off }
func (m *listed) SearchScope() string          { return m.scope }
func (m *listed) SearchKinds() []string        { return m.kinds }
func (m *listed) Search(ctx context.Context, p audiocore.Principal, q audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	// Out of order, a kind of another product and a hit without an
	// object: the host sorts, filters and drops.
	return []audiocore.SearchHit{
		{Kind: m.kinds[0], ID: "low", Score: 0.25, Item: audiocore.Wrap(m.kinds[0], m.kinds[0], map[string]string{"id": "low"})},
		{Kind: "artist", ID: "foreign", Score: 1, Item: audiocore.Wrap("artist", "artist", map[string]string{"id": "foreign"})},
		{Kind: m.kinds[0], ID: "high", Score: 0.75, Item: audiocore.Wrap(m.kinds[0], m.kinds[0], map[string]string{"id": "high"})},
		{Kind: m.kinds[0], ID: "bare", Score: 0.5},
	}, nil
}

type searchResult struct {
	Results []map[string]any `json:"results"`
}

func TestSearchHost(t *testing.T) {
	var made []*indexed
	x := audiocoretest.New(t, func() []audiocore.Module {
		m := &indexed{gate: make(chan struct{}), docs: map[feed.Key]string{
			{Kind: "artist", ID: "a1"}: "Ambient Works",
			{Kind: "album", ID: "b1"}:  "Ambient",
		}}
		made = append(made, m)
		return []audiocore.Module{m,
			&listed{scope: audiocore.ScopeAudiobooks, kinds: []string{"book"}},
			&listed{scope: audiocore.ScopePodcasts, kinds: []string{"show", "episode"}, off: true}}
	})
	var mod *indexed
	for _, m := range made {
		if m.app == x.App {
			mod = m
		}
	}
	h := x.Handler()
	get := func(target string, code int, problem string) *searchResult {
		t.Helper()
		w := x.Req(h, "GET", target, "", nil)
		if w.Code != code {
			t.Fatalf("%s: %d %s", target, w.Code, w.Body)
		}
		if code != 200 {
			var p struct{ Code string }
			if e := json.Unmarshal(w.Body.Bytes(), &p); e != nil || p.Code != problem {
				t.Fatalf("%s: %s", target, w.Body)
			}
			if code == 503 && w.Header().Get("Retry-After") != "5" {
				t.Fatalf("%s: Retry-After %q", target, w.Header().Get("Retry-After"))
			}
			return nil
		}
		var r searchResult
		if e := json.Unmarshal(w.Body.Bytes(), &r); e != nil {
			t.Fatal(e)
		}
		return &r
	}

	// The music index is building: preparing, and the status says so.
	get("/v1/search?scope=music&q=ambient", 503, "preparing")
	if st := x.App.SearchStatus(); len(st) != 1 || st[0].Scope != audiocore.ScopeMusic || st[0].Ready || st[0].State != "building" {
		t.Fatalf("status while building: %+v", st)
	}
	// A product without an index is always ready, sorted by score, its
	// foreign and bare hits dropped.
	r := get("/v1/search?scope=audiobooks&q=anything", 200, "")
	if len(r.Results) != 2 || r.Results[0]["book"].(map[string]any)["id"] != "high" || r.Results[0]["score"] != 0.75 || r.Results[1]["score"] != 0.25 {
		t.Fatalf("audiobooks: %+v", r.Results)
	}
	if r := get("/v1/search?scope=audiobooks&q=anything&limit=1", 200, ""); len(r.Results) != 1 {
		t.Fatalf("limit: %+v", r.Results)
	}

	// Refusals.
	for target, code := range map[string]int{
		"/v1/search?q=ambient":                                  400, // no scope
		"/v1/search?scope=video&q=ambient":                      400,
		"/v1/search?scope=music,audiobooks&q=ambient":           400,
		"/v1/search?scope=music&scope=audiobooks&q=ambient":     400,
		"/v1/search?scope=music&q=ambient&kinds=book":           400, // a kind of another scope
		"/v1/search?scope=audiobooks&q=ambient&kinds=artist":    400,
		"/v1/search?scope=audiobooks&q=":                        400,
		"/v1/search?scope=audiobooks&q=ambient&limit=101":       400,
		"/v1/search?scope=podcasts&q=ambient":                   404, // disabled
		"/v1/search?scope=podcasts&q=ambient&kinds=show":        404,
		"/v1/search?scope=audiobooks&q=ambient&kinds=book,book": 400,
	} {
		problem := "invalid_request"
		if code == 404 {
			problem = "not_found"
		}
		get(target, code, problem)
	}

	// Built: scores from the index, best first.
	close(mod.gate)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if e := x.App.CatchUpSearch(ctx); e != nil {
		t.Fatal(e)
	}
	r = get("/v1/search?scope=music&q=ambient", 200, "")
	if len(r.Results) != 2 || r.Results[0]["kind"] != "album" || r.Results[0]["score"].(float64) <= r.Results[1]["score"].(float64) || r.Results[1]["score"].(float64) <= 0 || r.Results[0]["score"].(float64) > 1 {
		t.Fatalf("music: %+v", r.Results)
	}
	if r := get("/v1/search?scope=music&q=ambient&kinds=artist", 200, ""); len(r.Results) != 1 || r.Results[0]["kind"] != "artist" {
		t.Fatalf("kinds: %+v", r.Results)
	}
	if st := x.App.SearchStatus(); len(st) != 1 || !st[0].Ready || st[0].Documents != 2 {
		t.Fatalf("status when built: %+v", st)
	}

	// The commit of App.Write wakes the feeder (its poll is an hour away).
	mod.put(t, "artist", "a2", "Drone Ambient")
	deadline := time.Now().Add(10 * time.Second)
	for len(get("/v1/search?scope=music&q=drone", 200, "").Results) != 1 {
		if time.Now().After(deadline) {
			t.Fatal("the change never reached the index")
		}
		time.Sleep(10 * time.Millisecond)
	}

	if e := x.App.RebuildSearch(audiocore.ScopeMusic); e != nil {
		t.Fatal(e)
	}
	if e := x.App.RebuildSearch(audiocore.ScopeAudiobooks); !errors.Is(e, audiocore.ErrNotFound) {
		t.Fatalf("rebuild without an index: %v", e)
	}
	if e := x.App.RegisterSearchIndex(audiocore.ScopePodcasts, audiocore.SearchIndex{}); e == nil {
		t.Fatal("registered an index after the modules opened")
	}

	// Close stops the feeder and closes the index the module handed over.
	x.App.Close()
	if e := mod.ix.Upsert(search.Document{Kind: "artist", ID: "late", Fields: []string{"late"}}); !errors.Is(e, search.ErrClosed) {
		t.Fatalf("index open after Close: %v", e)
	}
	if st := x.App.SearchStatus(); len(st) != 0 {
		t.Fatalf("status after Close: %+v", st)
	}
}

func TestRegisterSearchIndexRefusals(t *testing.T) {
	ix, e := search.New(search.Schema{Name: "x", Fields: []search.Field{{Name: "a", Weight: 1}}})
	if e != nil {
		t.Fatal(e)
	}
	defer ix.Close()
	src := feed.Source{
		All: func(context.Context) iter.Seq2[search.Document, error] {
			return func(func(search.Document, error) bool) {}
		},
		Load: func(context.Context, *sql.Tx, []feed.Key) ([]search.Document, error) { return nil, nil },
	}
	for name, reg := range map[string]func(a *audiocore.App) error{
		"unknown scope": func(a *audiocore.App) error {
			return a.RegisterSearchIndex("video", audiocore.SearchIndex{Index: ix, Source: src})
		},
		"no source": func(a *audiocore.App) error {
			return a.RegisterSearchIndex(audiocore.ScopeMusic, audiocore.SearchIndex{Index: ix})
		},
		"twice": func(a *audiocore.App) error {
			if e := a.RegisterSearchIndex(audiocore.ScopeMusic, audiocore.SearchIndex{Index: ix, Source: src}); e != nil {
				return e
			}
			return a.RegisterSearchIndex(audiocore.ScopeMusic, audiocore.SearchIndex{Index: ix, Source: src})
		},
	} {
		t.Run(name, func(t *testing.T) {
			x := audiocoretest.New(t, func() []audiocore.Module { return nil })
			x.App.Close()
			c := x.Config
			if _, e := audiocore.Open(c, x.DB, accesstest.Service(x.DB), audiocoretest.Quiet(), &opener{reg}); e == nil {
				t.Fatal("opened")
			}
		})
	}
}

// opener runs fn as its Open.
type opener struct{ fn func(*audiocore.App) error }

func (o *opener) Name() string                 { return "opener" }
func (o *opener) Open(a *audiocore.App) error  { return o.fn(a) }
func (o *opener) Register(r *audiocore.Router) {}
