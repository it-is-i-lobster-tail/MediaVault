package audiocore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
)

// Search scopes: a search is for one product, answered by the module that
// names the scope. docs/search.md tells a module author what to implement.
const (
	ScopeMusic      = "music"
	ScopeAudiobooks = "audiobooks"
	ScopePodcasts   = "podcasts"
)

// searchScopes is the contract's SearchScope enum, in the order statuses
// are listed.
var searchScopes = []string{ScopeMusic, ScopeAudiobooks, ScopePodcasts}

// ErrSearchPreparing answers a search while its product's index is still
// being built; WriteError adds Retry-After.
var ErrSearchPreparing = Problem{503, "preparing"}

// SearchQuery is one search handed to a module.
type SearchQuery struct {
	// Text is user text, 1 to 200 bytes; the module escapes it.
	Text string
	// Kinds are the kinds wanted, every kind of SearchKinds when empty;
	// never a kind the module did not name.
	Kinds []string
	// Limit is the most hits wanted, 1 to 100.
	Limit int
}

// Wants reports whether kind is asked for.
func (q SearchQuery) Wants(kind string) bool {
	return len(q.Kinds) == 0 || slices.Contains(q.Kinds, kind)
}

// SearchHit is one result of a module's search.
type SearchHit struct {
	Kind      string `json:"kind"` // one of the module's SearchKinds
	ID        string `json:"id"`
	LibraryID string `json:"library_id"`
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle"`
	// Score is in [0, 1], higher is better: an index's search.Hit.Score,
	// so lists of different products can be merged by it.
	Score float64 `json:"score"`
	// Item is the contract's CatalogItem wrapper ({"kind": ..., "<member>":
	// object}) served by GET /v1/search; a hit without one is left out.
	Item any `json:"-"`
}

// Searcher answers GET /v1/search for one product. SearchScope names it
// (ScopeMusic, ScopeAudiobooks or ScopePodcasts) and SearchKinds the
// CatalogItem kinds its hits have; the host refuses other kinds before
// calling Search. Search returns granted hits best first, at most q.Limit
// of them. The host merges hits by Score, so a later search over several
// scopes needs nothing new from a module.
type Searcher interface {
	SearchScope() string
	SearchKinds() []string
	Search(ctx context.Context, p Principal, q SearchQuery) ([]SearchHit, error)
}

// SearchIndex is a module's in-memory index and the source its feeder
// builds it from and keeps it current with (see shared/search/feed). A
// module hands it to App.RegisterSearchIndex from Open; from then on the
// host owns it: it starts the feeder once every module is open, answers
// ErrSearchPreparing for the scope until the first build has finished,
// reports its status, and at Close stops the feeder and closes the index
// before the modules close. Options may be zero.
type SearchIndex struct {
	Index   *search.Index
	Source  feed.Source
	Options feed.Options
}

// searchFeed is a registered index and, once started, its feeder.
type searchFeed struct {
	scope  string
	ix     SearchIndex
	feeder *feed.Feeder
}

// RegisterSearchIndex registers the index of scope. Call it from
// Module.Open, at most once per scope. An index whose scope has no
// enabled Searcher is closed without being fed.
func (a *App) RegisterSearchIndex(scope string, ix SearchIndex) error {
	if !slices.Contains(searchScopes, scope) {
		return fmt.Errorf("search index for unknown scope %q", scope)
	}
	if ix.Index == nil || ix.Source.All == nil || ix.Source.Load == nil {
		return fmt.Errorf("search index %q: index and both source functions are required", scope)
	}
	if a.searchStarted {
		return fmt.Errorf("search index %q registered after the modules opened", scope)
	}
	for _, f := range a.searchFeeds {
		if f.scope == scope {
			return fmt.Errorf("search index %q registered twice", scope)
		}
	}
	a.searchFeeds = append(a.searchFeeds, &searchFeed{scope: scope, ix: ix})
	return nil
}

// startSearch starts the feeders of the registered indexes, once every
// module is open. Each feeder wakes when a db.Tx that recorded a search
// change commits (App.Write is one), so no write path has to remember to.
func (a *App) startSearch() error {
	a.searchStarted = true
	for _, f := range a.searchFeeds {
		if a.searcher(context.Background(), f.scope) == nil {
			continue
		}
		opt := f.ix.Options
		if opt.Logger == nil {
			opt.Logger = a.Log
		}
		fd, e := feed.Start(f.ix.Index, a.db, f.ix.Source, opt)
		if e != nil {
			return fmt.Errorf("search index %q: %w", f.scope, e)
		}
		f.feeder = fd
	}
	return nil
}

// closeSearch stops every feeder, then closes the indexes.
func (a *App) closeSearch() {
	for _, f := range a.searchFeeds {
		if f.feeder != nil {
			_ = f.feeder.Close()
		}
	}
	for _, f := range a.searchFeeds {
		_ = f.ix.Index.Close()
	}
	a.searchFeeds = nil
}

func (a *App) searchFeed(scope string) *searchFeed {
	for _, f := range a.searchFeeds {
		if f.scope == scope && f.feeder != nil {
			return f
		}
	}
	return nil
}

// SearchFeeder is scope's running feeder, nil when the scope runs no
// index, for the edge link's copy of it.
func (a *App) SearchFeeder(scope string) *feed.Feeder {
	if f := a.searchFeed(scope); f != nil {
		return f.feeder
	}
	return nil
}

// SearchStatus pairs a scope with its feeder's status.
type SearchStatus struct {
	Scope string
	feed.Status
}

// SearchStatus lists the status of every running index, in scope order.
// A scope that is not listed searches its database tables and is always
// ready.
func (a *App) SearchStatus() []SearchStatus {
	out := []SearchStatus{}
	for _, s := range searchScopes {
		if f := a.searchFeed(s); f != nil {
			out = append(out, SearchStatus{Scope: s, Status: f.feeder.Status()})
		}
	}
	return out
}

// RebuildSearch asks scope's feeder for a new build and returns at once;
// the old content answers meanwhile. ErrNotFound when scope runs no index.
func (a *App) RebuildSearch(scope string) error {
	f := a.searchFeed(scope)
	if f == nil {
		return ErrNotFound
	}
	f.feeder.Rebuild()
	return nil
}

// searchIndexStatus is the contract's SearchIndexStatus.
type searchIndexStatus struct {
	Index           string  `json:"index"`
	State           string  `json:"state"`
	Ready           bool    `json:"ready"`
	Documents       int     `json:"documents"`
	Bytes           int64   `json:"bytes"`
	AppliedSeq      int64   `json:"applied_seq"`
	NewestSeq       int64   `json:"newest_seq"`
	Lag             int64   `json:"lag"`
	Gaps            int     `json:"gaps"`
	BuiltAt         *string `json:"built_at"`
	BuildDurationMS int64   `json:"build_duration_ms"`
	LastError       *string `json:"last_error"`
	LastErrorAt     *string `json:"last_error_at"`
}

func toSearchIndexStatus(s SearchStatus) searchIndexStatus {
	at := func(t time.Time) *string {
		if t.IsZero() {
			return nil
		}
		v := t.UTC().Format(time.RFC3339)
		return &v
	}
	out := searchIndexStatus{
		Index: s.Scope, State: s.State, Ready: s.Ready, Documents: s.Documents, Bytes: s.Bytes,
		AppliedSeq: s.AppliedSeq, NewestSeq: s.NewestSeq, Lag: s.Lag, Gaps: s.Gaps,
		BuiltAt: at(s.BuiltAt), BuildDurationMS: s.BuildDuration.Milliseconds(),
	}
	if s.LastError != "" {
		out.LastError, out.LastErrorAt = &s.LastError, at(s.LastErrorAt)
	}
	return out
}

// searchIndexes serves GET /v1/admin/system/search-indexes.
func (a *App) searchIndexes(w http.ResponseWriter, r *http.Request, p Principal) error {
	if _, e := StrictQuery(r.URL.RawQuery); e != nil {
		return e
	}
	out := []searchIndexStatus{}
	for _, s := range a.SearchStatus() {
		out = append(out, toSearchIndexStatus(s))
	}
	JSON(w, 200, map[string]any{"indexes": out})
	return nil
}

// rebuildSearchIndex serves POST /v1/admin/system/search-indexes/{index}/rebuild.
func (a *App) rebuildSearchIndex(w http.ResponseWriter, r *http.Request, p Principal) error {
	if _, e := StrictQuery(r.URL.RawQuery); e != nil {
		return e
	}
	scope := r.PathValue("index")
	if e := a.RebuildSearch(scope); e != nil {
		return e
	}
	a.Log.Info("search_index_rebuild", "index", scope)
	for _, s := range a.SearchStatus() {
		if s.Scope == scope {
			JSON(w, 202, toSearchIndexStatus(s))
			return nil
		}
	}
	return ErrNotFound
}

// searchGauges are the running indexes' figures for GET /v1/admin/metrics.
func (a *App) searchGauges() map[string]int64 {
	out := map[string]int64{}
	b := func(v bool) int64 {
		if v {
			return 1
		}
		return 0
	}
	for _, s := range a.SearchStatus() {
		k := "search_" + s.Scope + "_"
		out[k+"ready"] = b(s.Ready)
		out[k+"building"] = b(s.State == "building")
		out[k+"documents"] = int64(s.Documents)
		out[k+"bytes"] = s.Bytes
		out[k+"lag"] = s.Lag
		out[k+"gaps"] = int64(s.Gaps)
		out[k+"build_ms"] = s.BuildDuration.Milliseconds()
	}
	return out
}

// CatchUpSearch waits until every running index has its first build and
// every search change committed before the call (for tests).
func (a *App) CatchUpSearch(ctx context.Context) error {
	var errs []error
	for _, f := range a.searchFeeds {
		if f.feeder != nil {
			errs = append(errs, f.feeder.CatchUp(ctx))
		}
	}
	return errors.Join(errs...)
}

// searcher is the module that answers searches for scope and serves the
// request of ctx.
func (a *App) searcher(ctx context.Context, scope string) Searcher {
	for _, m := range a.modules {
		if s, ok := m.(Searcher); ok && serves(ctx, m) && s.SearchScope() == scope {
			return s
		}
	}
	return nil
}

// searchHere reports whether the core answers scope's search for the
// request of ctx: always directly; through the edge only while that
// service's search there is at the core (at the edge the app asks the
// edge, off nowhere). Scopes are named as the edge's services.
func searchHere(ctx context.Context, scope string) bool {
	if !edge.Via(ctx) {
		return true
	}
	e, ok := edge.EntryOf(ctx)
	return ok && e.Policy.SearchAt(edge.Service(scope)) == edge.SearchCore
}

// search serves GET /v1/search: one scope, its module's kinds only.
func (a *App) search(w http.ResponseWriter, r *http.Request, p Principal) error {
	qv := r.URL.Query()
	q, scope := qv.Get("q"), qv.Get("scope")
	if len(qv["scope"]) != 1 || !slices.Contains(searchScopes, scope) || strings.TrimSpace(q) == "" || len(q) > 200 {
		return ErrInvalid
	}
	lim, e := limitParam(r, 50, 100)
	if e != nil {
		return e
	}
	s := a.searcher(r.Context(), scope)
	if s == nil {
		return ErrNotFound // the product is not enabled, as its own routes
	}
	set, _, e := kindSet(qv.Get("kinds"), s.SearchKinds())
	if e != nil {
		return e
	}
	query := SearchQuery{Text: q, Limit: lim}
	for k := range set {
		query.Kinds = append(query.Kinds, k)
	}
	sort.Strings(query.Kinds)
	results, e := a.searchScopes(r.Context(), p, []string{scope}, query)
	if e != nil {
		return e
	}
	JSON(w, 200, map[string]any{"results": results, "next_cursor": ""})
	return nil
}

// searchScopes runs q in every scope and merges the hits best first. The
// route asks one scope today; a search over several would call this with
// each, its kinds checked against the modules of all of them. A scope the
// core does not answer for the request (its module off, or through the
// edge its search not at the core) is left out before anything is merged.
func (a *App) searchScopes(ctx context.Context, p Principal, scopes []string, q SearchQuery) ([]scoredItem, error) {
	var hits []SearchHit
	for _, scope := range scopes {
		s := a.searcher(ctx, scope)
		if s == nil || !searchHere(ctx, scope) {
			continue
		}
		if f := a.searchFeed(scope); f != nil && errors.Is(f.feeder.Check(), feed.ErrPreparing) {
			return nil, ErrSearchPreparing
		}
		got, e := s.Search(ctx, p, q)
		if e != nil {
			return nil, e
		}
		kinds := s.SearchKinds()
		for _, h := range got {
			// Only complete CatalogItem objects of the scope's kinds are
			// listed: a hit without an object is left out rather than
			// served in a shape the contract does not define.
			if h.Item != nil && slices.Contains(kinds, h.Kind) && q.Wants(h.Kind) {
				hits = append(hits, h)
			}
		}
	}
	// Stable, so a module's order stands among equal scores.
	sort.SliceStable(hits, func(i, j int) bool { return clampScore(hits[i].Score) > clampScore(hits[j].Score) })
	out := make([]scoredItem, 0, min(len(hits), q.Limit))
	for _, h := range hits {
		if len(out) == q.Limit {
			break
		}
		out = append(out, scoredItem{item: h.Item, score: clampScore(h.Score)})
	}
	return out, nil
}

func clampScore(s float64) float64 {
	if math.IsNaN(s) {
		return 0
	}
	return min(max(s, 0), 1)
}

// scoredItem is a CatalogItem with the search's score added as a member.
type scoredItem struct {
	item  any
	score float64
}

func (s scoredItem) MarshalJSON() ([]byte, error) {
	b, e := json.Marshal(s.item)
	if e != nil {
		return nil, e
	}
	b = bytes.TrimSpace(b)
	if len(b) < 2 || b[0] != '{' || b[len(b)-1] != '}' {
		return nil, errors.New("search: a CatalogItem is not a JSON object")
	}
	score, _ := json.Marshal(math.Round(s.score*1e6) / 1e6)
	out := append([]byte{}, b[:len(b)-1]...)
	if len(bytes.TrimSpace(b[1:len(b)-1])) > 0 {
		out = append(out, ',')
	}
	out = append(out, `"score":`...)
	out = append(out, score...)
	return append(out, '}'), nil
}
