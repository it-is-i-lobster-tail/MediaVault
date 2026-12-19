package edgecore

import (
	"cmp"
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// SearchKey names one document of a search index.
type SearchKey struct{ Kind, ID string }

// SearchDoc is a search document as the link carries it: what search
// matches on and nothing else (the index schema's text fields), so no
// path, file name or other column can reach the edge.
type SearchDoc struct {
	Kind, ID string
	// Library is the document's scope; "" for one the core shows to
	// everyone it lets see the things behind it, which the edge cannot
	// check, so it never gets such a document.
	Library string
	Fields  []string
	Tie     int64
}

// SearchIndex is one service's running in-memory index on the core
// (shared/search, kept current from search_changes). The products own the
// indexes and core imports none of them, so the composition root adapts
// each one and hands it to SetSearchIndex.
type SearchIndex interface {
	// Name is the index's name in search_changes.
	Name() string
	// Applied is the change sequence the index is current to; false
	// until its first build has finished.
	Applied() (seq int64, ready bool)
	// Keys lists up to limit keys of the index's documents after
	// `after`, in (kind, id) byte order, whose library keep accepts.
	Keys(after SearchKey, limit int, keep func(library string) bool) []SearchKey
	// Load returns the current documents of keys; a key without one is
	// gone.
	Load(ctx context.Context, keys []SearchKey) ([]SearchDoc, error)
}

// SetSearchIndex registers sv's index for the link; nil removes it. A
// service without one answers its search routes 404.
func (s *Service) SetSearchIndex(sv edge.Service, ix SearchIndex) {
	s.searchMu.Lock()
	defer s.searchMu.Unlock()
	if s.search == nil {
		s.search = map[edge.Service]SearchIndex{}
	}
	if ix == nil {
		delete(s.search, sv)
		return
	}
	s.search[sv] = ix
}

func (s *Service) searchIndex(sv edge.Service) SearchIndex {
	s.searchMu.RLock()
	defer s.searchMu.RUnlock()
	return s.search[sv]
}

// Search link paging (the spec's limit parameters).
const (
	searchDefaultLimit = 1000
	searchMaxLimit     = 5000
	// searchLoadBatch is the most keys one Load call takes (the feeder's
	// own batch).
	searchLoadBatch = 256
)

var (
	errSnapshotRequired = &httpapi.Error{Status: http.StatusGone, Code: "snapshot_required", Detail: "start again from a snapshot"}
	errIndexNotReady    = &httpapi.Error{Status: http.StatusServiceUnavailable, Code: "index_not_ready", Detail: "the search index is being built", RetryAfter: 5 * time.Second}
)

// IndexLibrary is a library as the index selection reads it.
type IndexLibrary struct {
	ID, Kind string
	Native   bool
}

// Indexed is which of libs the edge indexes for sv, in libs' order: those
// of the service that a serve-mode placement of it names, and under
// `index: all` every other vault library of it too. A native library is
// indexed only when named: its titles leave the core only by an admin's
// choice. Nothing is indexed unless sv's search is at the edge, which
// takes serve.
func (p Placed) Indexed(sv edge.Service, libs []IndexLibrary) []string {
	sp := p.policy.Service(sv)
	if sp.Mode != edge.ModeServe || p.policy.SearchAt(sv) != edge.SearchEdge {
		return nil
	}
	out := []string{}
	for _, l := range libs {
		if edge.ServiceOfLibraryKind(l.Kind) != sv {
			continue
		}
		named := slices.ContainsFunc(p.ByLibrary[l.ID], func(pl edge.Placement) bool { return pl.Service == sv })
		if named || (sp.Index == edge.IndexAll && !l.Native) {
			out = append(out, l.ID)
		}
	}
	return out
}

// searchScope is what a search request of the link works on: the
// service's index, the libraries it covers for this edge (sorted) and the
// service's index_seq.
type searchScope struct {
	edgeID   string
	sv       edge.Service
	ix       SearchIndex
	libs     []string
	indexSeq int64
	applied  int64
}

func (sc searchScope) has(lib string) bool {
	_, ok := slices.BinarySearch(sc.libs, lib)
	return ok && lib != ""
}

// searchScopeOf checks a search request: an active edge, a service in
// serve with its search at the edge, an index the core runs and has
// built. Every other service, web and an unknown one included, is 404.
func (s *Service) searchScopeOf(ctx context.Context, index edgegen.EdgeService) (searchScope, error) {
	c, ok := callerOf(ctx)
	if !ok {
		return searchScope{}, auth.ErrUnauthenticated
	}
	e, err := s.q.GetEdge(ctx, c.id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && e.State != "active" {
		return searchScope{}, errEdgeRevoked
	}
	if err != nil {
		return searchScope{}, fmt.Errorf("edgecore: read edge: %w", err)
	}
	p, err := edge.DecodePolicy([]byte(e.Policy))
	if err != nil {
		return searchScope{}, fmt.Errorf("edgecore: stored policy: %w", err)
	}
	sv := edge.Service(index)
	if len(edge.LibraryKinds(sv)) == 0 || p.Mode(sv) != edge.ModeServe || p.SearchAt(sv) != edge.SearchEdge {
		return searchScope{}, httpapi.ErrNotFound
	}
	ix := s.searchIndex(sv)
	if ix == nil {
		return searchScope{}, httpapi.ErrNotFound
	}
	applied, ready := ix.Applied()
	if !ready {
		return searchScope{}, errIndexNotReady
	}
	placed := Resolve(p)
	var named []string
	for id, pls := range placed.ByLibrary {
		if slices.ContainsFunc(pls, func(pl edge.Placement) bool { return pl.Service == sv }) {
			named = append(named, id)
		}
	}
	var kinds []string
	if p.Service(sv).Index == edge.IndexAll {
		kinds = edge.LibraryKinds(sv)
	}
	rows, err := s.q.ListLibrariesOf(ctx, edgedb.ListLibrariesOfParams{Ids: jsonIDs(named), Kinds: jsonIDs(kinds)})
	if err != nil {
		return searchScope{}, fmt.Errorf("edgecore: search libraries: %w", err)
	}
	libs := make([]IndexLibrary, len(rows))
	for i, r := range rows {
		libs[i] = IndexLibrary{ID: r.ID, Kind: r.Kind, Native: r.SourceMode == "native"}
	}
	ids := placed.Indexed(sv, libs)
	slices.Sort(ids)
	return searchScope{edgeID: c.id, sv: sv, ix: ix, libs: ids, indexSeq: p.Service(sv).IndexSeq, applied: applied}, nil
}

// load reads keys' documents in the index's batches, in keys' order,
// keeping only those of an indexed library.
func (sc searchScope) load(ctx context.Context, keys []SearchKey) (map[SearchKey]SearchDoc, error) {
	out := make(map[SearchKey]SearchDoc, len(keys))
	for c := range slices.Chunk(keys, searchLoadBatch) {
		docs, err := sc.ix.Load(ctx, c)
		if err != nil {
			return nil, fmt.Errorf("edgecore: search documents: %w", err)
		}
		for _, d := range docs {
			if sc.has(d.Library) {
				out[SearchKey{d.Kind, d.ID}] = d
			}
		}
	}
	return out, nil
}

func wireDoc(d SearchDoc) edgegen.SearchDocument {
	f := d.Fields
	if f == nil {
		f = []string{}
	}
	return edgegen.SearchDocument{Kind: d.Kind, ID: d.ID, Scope: d.Library, Fields: f, Tie: d.Tie}
}

func searchLimit(l *int32) (int, error) {
	if l == nil {
		return searchDefaultLimit, nil
	}
	if *l < 1 || *l > searchMaxLimit {
		return 0, httpapi.BadRequest("limit: 1 to 5000")
	}
	return int(*l), nil
}

// snapshotCursor is the keyset of the next page and what the first page
// was cut under, which every page repeats. Like the inventory's it is not
// signed: whatever an edge writes into it, the page is still cut from its
// own indexed libraries.
type snapshotCursor struct {
	List     string `json:"l"`
	Edge     string `json:"e"`
	Service  string `json:"s"`
	Seq      int64  `json:"q"`
	IndexSeq int64  `json:"x"`
	Kind     string `json:"k"`
	ID       string `json:"i"`
	Tag      string `json:"t"`
}

const snapshotList = "edge-search-snapshot"

// snapshotTag names a snapshot: service, index_seq, sequence and the
// indexed libraries, so it changes whenever a pull would differ in what
// it starts from.
func snapshotTag(sv edge.Service, indexSeq, seq int64, libs []string) string {
	h := sha512.New384()
	fmt.Fprintf(h, "mediavault edge search snapshot v1\n%s %d %d\n", sv, indexSeq, seq)
	for _, l := range libs {
		fmt.Fprintf(h, "%s\n", l)
	}
	return `"` + base64.RawURLEncoding.EncodeToString(h.Sum(nil)) + `"`
}

// GetSearchSnapshot answers a page of a service's search documents for
// the edge's indexed libraries.
func (l link) GetSearchSnapshot(ctx context.Context, r edgegen.GetSearchSnapshotRequestObject) (edgegen.GetSearchSnapshotResponseObject, error) {
	limit, err := searchLimit(r.Params.Limit)
	if err != nil {
		return nil, err
	}
	c, ok := callerOf(ctx)
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	var cur snapshotCursor
	if r.Params.Cursor != nil {
		if auth.DecodeCursor(*r.Params.Cursor, &cur) != nil || cur.List != snapshotList || cur.Edge != c.id ||
			cur.Service != string(r.Index) || cur.Seq < 0 || !validTag(cur.Tag) {
			return nil, httpapi.ErrBadCursor
		}
	}
	sc, err := l.s.searchScopeOf(ctx, r.Index)
	if err != nil {
		return nil, err
	}
	seq, after := sc.applied, SearchKey{}
	if r.Params.Cursor == nil {
		if seq, err = l.s.snapshotSeq(ctx, sc.applied); err != nil {
			return nil, err
		}
	}
	tag := snapshotTag(sc.sv, sc.indexSeq, seq, sc.libs)
	if r.Params.Cursor != nil {
		// The cursor's tag must name what the first page was cut from
		// as it is now, else the pull starts again.
		if cur.IndexSeq != sc.indexSeq || snapshotTag(sc.sv, cur.IndexSeq, cur.Seq, sc.libs) != cur.Tag {
			return nil, errSnapshotRequired
		}
		seq, after, tag = cur.Seq, SearchKey{cur.Kind, cur.ID}, cur.Tag
	} else if r.Params.IfNoneMatch != nil && *r.Params.IfNoneMatch == tag {
		return edgegen.GetSearchSnapshot304Response{Headers: edgegen.GetSearchSnapshot304ResponseHeaders{ETag: &tag}}, nil
	}
	keys := sc.ix.Keys(after, limit+1, sc.has)
	more := len(keys) > limit
	keys = keys[:min(len(keys), limit)]
	docs, err := sc.load(ctx, keys)
	if err != nil {
		return nil, err
	}
	page := edgegen.SearchSnapshotPage{Seq: seq, IndexSeq: sc.indexSeq, Libraries: sc.libs, Items: []edgegen.SearchDocument{}}
	for _, k := range keys {
		if d, ok := docs[k]; ok {
			page.Items = append(page.Items, wireDoc(d))
		}
	}
	if more {
		last := keys[len(keys)-1]
		next := auth.EncodeCursor(snapshotCursor{snapshotList, c.id, string(sc.sv), seq, sc.indexSeq, last.Kind, last.ID, tag})
		page.NextCursor = &next
	}
	return edgegen.GetSearchSnapshot200JSONResponse{Body: page, Headers: edgegen.GetSearchSnapshot200ResponseHeaders{ETag: &tag}}, nil
}

// GetSearchChanges answers a service's search changes after a sequence,
// up to the core's own index's: each as the document is now when it is
// in an indexed library, else as a delete.
func (l link) GetSearchChanges(ctx context.Context, r edgegen.GetSearchChangesRequestObject) (edgegen.GetSearchChangesResponseObject, error) {
	limit, err := searchLimit(r.Params.Limit)
	if err != nil {
		return nil, err
	}
	after := r.Params.After
	if after < 0 {
		return nil, httpapi.BadRequest("after: 0 or more")
	}
	sc, err := l.s.searchScopeOf(ctx, r.Index)
	if err != nil {
		return nil, err
	}
	if after > sc.applied {
		// A position the core never reached: its database was replaced.
		return nil, errSnapshotRequired
	}
	first, err := l.s.q.FirstSearchChange(ctx)
	if err != nil {
		return nil, fmt.Errorf("edgecore: search changes: %w", err)
	}
	// Prunes go oldest first: when the oldest row kept is not the one
	// after `after` (or none is kept while the core moved on), rows the
	// edge has not read may be gone.
	if after < sc.applied && (first == 0 || first > after+1) {
		return nil, errSnapshotRequired
	}
	all, pos, err := l.s.settledChanges(ctx, after, sc.applied, limit)
	if err != nil {
		return nil, err
	}
	name := sc.ix.Name()
	var rows []edgedb.SearchChange
	for _, row := range all {
		if row.IndexName == name {
			rows = append(rows, row)
		}
	}
	last := map[SearchKey]int64{}
	var keys []SearchKey
	for _, row := range rows {
		k := SearchKey{row.Kind, row.RefID}
		if _, seen := last[k]; !seen {
			keys = append(keys, k)
		}
		last[k] = row.Seq
	}
	docs, err := sc.load(ctx, keys)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(keys, func(a, b SearchKey) int { return cmp.Compare(last[a], last[b]) })
	page := edgegen.SearchChangePage{Items: []edgegen.SearchChange{}, LastSeq: after, AppliedSeq: sc.applied, Libraries: sc.libs}
	for _, k := range keys {
		ch := edgegen.SearchChange{Seq: last[k], Op: edgegen.SearchChangeOpDelete, Kind: k.Kind, ID: k.ID}
		if d, ok := docs[k]; ok {
			w := wireDoc(d)
			ch.Op, ch.Document = edgegen.SearchChangeOpUpsert, &w
		}
		page.Items = append(page.Items, ch)
	}
	page.LastSeq = pos
	return edgegen.GetSearchChanges200JSONResponse(page), nil
}

// searchGapWait is how long a missing change number is waited for, as
// the core's own feeder does (shared/search/feed's GapWait).
const searchGapWait = time.Minute

// snapshotWindow is how far below the core's position a snapshot looks
// for numbers still open (the feeder's maxGaps).
const snapshotWindow = 4096

// settledChanges reads every index's changes after `after` up to upto,
// at most limit rows, and stops before the first missing number that may
// still commit: on Postgres a transaction can take a number and commit
// after a later one, and an edge whose position passed it would never
// see it. A missing number counts as rolled back, as the feeder counts
// it, once a later row is older than searchGapWait. pos is where the
// edge may move to: the last number before an open one, else the last
// row read.
func (s *Service) settledChanges(ctx context.Context, after, upto int64, limit int) ([]edgedb.SearchChange, int64, error) {
	rows, err := s.q.SearchChangesAfter(ctx, edgedb.SearchChangesAfterParams{After: after, Upto: upto, Lim: int64(limit)})
	if err != nil {
		return nil, 0, fmt.Errorf("edgecore: search changes: %w", err)
	}
	// oldest[i] is the oldest commit time among rows i and later.
	oldest := make([]int64, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		oldest[i] = rows[i].At
		if i+1 < len(rows) {
			oldest[i] = min(oldest[i], oldest[i+1])
		}
	}
	settled := s.now().Add(-searchGapWait).UnixMilli()
	next := after + 1
	for i, r := range rows {
		if r.Seq > next && oldest[i] >= settled {
			return rows[:i], next - 1, nil
		}
		next = r.Seq + 1
	}
	return rows, next - 1, nil
}

// snapshotSeq is the position a snapshot may start from: the core's own,
// or the number before the lowest one below it that may still commit.
// Numbers below the oldest row kept were pruned, not left open.
func (s *Service) snapshotSeq(ctx context.Context, applied int64) (int64, error) {
	first, err := s.q.FirstSearchChange(ctx)
	if err != nil {
		return 0, fmt.Errorf("edgecore: search changes: %w", err)
	}
	from := max(applied-snapshotWindow, first-1, 0)
	if from >= applied {
		return applied, nil
	}
	_, pos, err := s.settledChanges(ctx, from, applied, snapshotWindow+1)
	return pos, err
}
