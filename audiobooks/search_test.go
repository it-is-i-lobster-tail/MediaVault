package audiobook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

type searchPage struct {
	Results []struct {
		Kind  string   `json:"kind"`
		Book  BookView `json:"book"`
		Score float64  `json:"score"`
	} `json:"results"`
}

type booksPage struct {
	Books []BookView `json:"books"`
	Next  string     `json:"next_cursor"`
}

// searchIDs returns the ids GET /v1/search?scope=audiobooks lists for q.
func (s *spoken) searchIDs(c *audiocoretest.Caller, q string) []string {
	s.t.Helper()
	var p searchPage
	if e := json.Unmarshal(s.do(c, "GET", "/v1/search?scope=audiobooks&q="+url.QueryEscape(q), "", nil, 200), &p); e != nil {
		s.t.Fatal(e)
	}
	var out []string
	for _, r := range p.Results {
		if r.Kind != "book" || r.Score <= 0 || r.Score > 1 {
			s.t.Fatalf("search %q: hit %+v", q, r)
		}
		out = append(out, r.Book.ID)
	}
	return out
}

// listIDs pages GET /v1/books with query and limit to the end and returns
// every id in order.
func (s *spoken) listIDs(c *audiocoretest.Caller, query string, limit int) []string {
	s.t.Helper()
	var out []string
	cursor := ""
	for range 100 {
		target := fmt.Sprintf("/v1/books?limit=%d", limit)
		if query != "" {
			target += "&" + query
		}
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		var p booksPage
		if e := json.Unmarshal(s.do(c, "GET", target, "", nil, 200), &p); e != nil {
			s.t.Fatal(e)
		}
		if len(p.Books) > limit {
			s.t.Fatalf("%s: %d books over the limit", target, len(p.Books))
		}
		for _, b := range p.Books {
			out = append(out, b.ID)
		}
		if p.Next == "" {
			return out
		}
		cursor = p.Next
	}
	s.t.Fatal("paging did not end")
	return nil
}

// An import, an edit and a removal reach both searches without a restart:
// a new title is found, the old one no longer is, and a book made
// unavailable disappears.
func TestSearchFollowsImports(t *testing.T) {
	s := newSpoken(t)
	saga, short := s.bookID("Saga"), s.bookID("Short")
	if got := s.searchIDs(s.a, "saga"); !slices.Equal(got, []string{saga}) {
		t.Fatalf("after the import: %v", got)
	}
	if got := s.listIDs(s.a, "q=short", 50); !slices.Equal(got, []string{short}) {
		t.Fatalf("list after the import: %v", got)
	}

	// The same tracks under a new title keep the book's id.
	s.publish(2, map[string][]string{"Odyssey": {"Saga/01.mp3", "Saga/02.mp3"}, "Short": {"Short/01.mp3"}, "Third": {"Third/01.mp3"}})
	if s.bookID("Odyssey") != saga {
		t.Fatal("the edit made a new book")
	}
	if got := s.searchIDs(s.a, "saga"); len(got) != 0 {
		t.Fatalf("the old title still found: %v", got)
	}
	if got := s.searchIDs(s.a, "odyss"); !slices.Equal(got, []string{saga}) {
		t.Fatalf("the new title: %v", got)
	}
	// Author is "Author Odyssey": the author field is searched too.
	if got := s.listIDs(s.a, "q=author+odyssey", 50); !slices.Equal(got, []string{saga}) {
		t.Fatalf("list by author: %v", got)
	}
	third := s.bookID("Third")
	if got := s.searchIDs(s.a, "third"); !slices.Equal(got, []string{third}) {
		t.Fatalf("a new book: %v", got)
	}

	// Short's only track leaves the manifest: the book becomes unavailable
	// and leaves both searches, while the plain list still shows it.
	s.publish(3, map[string][]string{"Odyssey": {"Saga/01.mp3", "Saga/02.mp3"}, "Third": {"Third/01.mp3"}})
	var avail bool
	if e := s.x.App.Read().QueryRow("SELECT available FROM books WHERE id=?", short).Scan(&avail); e != nil || avail {
		t.Fatalf("short still available: %v", e)
	}
	if got := s.searchIDs(s.a, "short"); len(got) != 0 {
		t.Fatalf("an unavailable book found: %v", got)
	}
	if got := s.listIDs(s.a, "q=short", 50); len(got) != 0 {
		t.Fatalf("an unavailable book listed by q: %v", got)
	}
	if got := s.listIDs(s.a, "", 50); !slices.Contains(got, short) {
		t.Fatalf("the unfiltered list lost the unavailable book: %v", got)
	}

	// It comes back when its track does.
	s.publish(4, map[string][]string{"Odyssey": {"Saga/01.mp3", "Saga/02.mp3"}, "Short": {"Short/01.mp3"}, "Third": {"Third/01.mp3"}})
	if got := s.searchIDs(s.a, "short"); !slices.Equal(got, []string{short}) {
		t.Fatalf("a book available again: %v", got)
	}
}

// A restart builds the index from the books themselves, not from the
// change rows: with every change row gone, the reopened server still finds
// every available book and no unavailable one.
func TestSearchRebuildsAtStart(t *testing.T) {
	s := newSpoken(t)
	s.publish(2, map[string][]string{"Saga": {"Saga/01.mp3", "Saga/02.mp3"}})
	saga := s.bookID("Saga")
	s.x.App.Close()
	if _, e := s.x.DB.Exec("DELETE FROM search_changes"); e != nil {
		t.Fatal(e)
	}
	s.x.App = s.x.Open(t)
	s.h = s.x.Handler()
	if e := s.x.App.CatchUpSearch(context.Background()); e != nil {
		t.Fatal(e)
	}
	if got := s.searchIDs(s.a, "saga"); !slices.Equal(got, []string{saga}) {
		t.Fatalf("after the restart: %v", got)
	}
	if got := s.searchIDs(s.a, "short"); len(got) != 0 {
		t.Fatalf("an unavailable book after the restart: %v", got)
	}
	if st := s.x.App.SearchStatus(); len(st) != 1 || st[0].Scope != audiocore.ScopeAudiobooks || !st[0].Ready || st[0].Documents != 1 {
		t.Fatalf("status: %+v", st)
	}
}

// Both searches show only the libraries the caller is granted, and the
// list's library filter narrows them further.
func TestSearchHonoursGrants(t *testing.T) {
	s := newSpoken(t)
	saga := s.bookID("Saga")
	carol, _ := s.x.Enroll(t, s.h, "carol", "carol")
	if got := s.searchIDs(carol, "saga"); len(got) != 0 {
		t.Fatalf("search without a grant: %v", got)
	}
	if got := s.listIDs(carol, "q=saga", 50); len(got) != 0 {
		t.Fatalf("list without a grant: %v", got)
	}
	s.grant("carol", "demo")
	if got := s.searchIDs(carol, "saga"); !slices.Equal(got, []string{saga}) {
		t.Fatalf("search with the grant: %v", got)
	}
	if got := s.listIDs(carol, "q=saga&library=demo", 50); !slices.Equal(got, []string{saga}) {
		t.Fatalf("list of the granted library: %v", got)
	}
	if got := s.listIDs(carol, "q=saga&library=other", 50); len(got) != 0 {
		t.Fatalf("list of another library: %v", got)
	}
	s.grant("carol")
	if got := s.searchIDs(carol, "saga"); len(got) != 0 {
		t.Fatalf("search after the grant went: %v", got)
	}
	if got := s.listIDs(carol, "q=saga", 50); len(got) != 0 {
		t.Fatalf("list after the grant went: %v", got)
	}
}

// GET /v1/books?q= pages the matches by id: every page within the limit,
// ids ascending, each match once, nothing that does not match.
func TestBooksQueryPages(t *testing.T) {
	s := newSpoken(t)
	books := map[string][]string{"Short": {"Short/01.mp3"}}
	for i := range 7 {
		title := fmt.Sprintf("Voyage %d", i)
		books[title] = []string{fmt.Sprintf("Voyage%d/01.mp3", i)}
	}
	s.publish(2, books)
	var want []string
	for i := range 7 {
		want = append(want, s.bookID(fmt.Sprintf("Voyage %d", i)))
	}
	slices.Sort(want)
	for _, limit := range []int{1, 2, 3, 7, 50} {
		if got := s.listIDs(s.a, "q=voy", limit); !slices.Equal(got, want) {
			t.Fatalf("limit %d: %v, want %v", limit, got, want)
		}
	}
	// A cursor in the middle of the matches starts after it.
	var p booksPage
	if e := json.Unmarshal(s.do(s.a, "GET", "/v1/books?q=voyage&limit=2&cursor="+want[2], "", nil, 200), &p); e != nil {
		t.Fatal(e)
	}
	if len(p.Books) != 2 || p.Books[0].ID != want[3] || p.Books[1].ID != want[4] || p.Next != want[4] {
		t.Fatalf("page after %s: %+v", want[2], p)
	}
	// Every word must match; a word nothing has matches nothing.
	if got := s.listIDs(s.a, "q=voyage+3", 50); !slices.Equal(got, []string{s.bookID("Voyage 3")}) {
		t.Fatalf("two words: %v", got)
	}
	if got := s.listIDs(s.a, "q=nothing", 50); len(got) != 0 {
		t.Fatalf("no match: %v", got)
	}
}

// Before the index is fed (here: no feeder at all) the q filter answers
// 503 preparing, and the list without q is unaffected.
func TestBooksQueryWaitsForTheIndex(t *testing.T) {
	x := audiocoretest.New(t, func() []audiocore.Module { return nil })
	m := New()
	m.app = x.App
	ix, e := search.New(bookSchema)
	if e != nil {
		t.Fatal(e)
	}
	defer ix.Close()
	m.ix = ix
	p := audiocore.Principal{AccountID: "admin"}
	if e := m.books(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/books?q=saga", nil), p); !errors.Is(e, audiocore.ErrSearchPreparing) {
		t.Fatalf("q before the index: %v", e)
	}
	w := httptest.NewRecorder()
	if e := m.books(w, httptest.NewRequest("GET", "/v1/books", nil), p); e != nil || !strings.Contains(w.Body.String(), `"books":[]`) {
		t.Fatalf("list without q: %v %s", e, w.Body)
	}
}
