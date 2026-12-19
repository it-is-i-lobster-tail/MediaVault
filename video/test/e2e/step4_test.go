package e2e

import (
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

// apiPages follows next_cursor of a raw list route.
func apiPages[T any](st *stack, profile, path string) []T {
	st.t.Helper()
	var all []T
	cursor := ""
	for i := 0; i < 100; i++ {
		p := path
		sep := "?"
		if strings.Contains(p, "?") {
			sep = "&"
		}
		p += sep + "limit=200"
		if cursor != "" {
			p += "&cursor=" + url.QueryEscape(cursor)
		}
		r := st.apiAs(profile, "GET", p, nil)
		if r.status != 200 {
			st.t.Fatalf("GET %s: %d %s", p, r.status, r.body)
		}
		var pg pageOf[T]
		if err := r.json(&pg); err != nil {
			st.t.Fatalf("GET %s: %v", p, err)
		}
		all = append(all, pg.Items...)
		if pg.NextCursor == nil {
			return all
		}
		cursor = *pg.NextCursor
	}
	st.t.Fatalf("GET %s: more than 100 pages", path)
	return nil
}

var knownBrowseFail = regexp.MustCompile(`^FAIL (genre|studio) ".*" filter: no items$`)

var summaryRE = regexp.MustCompile(`(\d+) passed, (\d+) failed`)

func stepChecks(t *testing.T, st *stack) {
	// The admin A browses under the same rule as everyone: A owns the libraries.
	// Step 3 downloaded hundreds of images in a burst; let the per-IP limiter
	// (600 burst, 100/s) refill so that this measures check browse alone.
	time.Sleep(7 * time.Second)
	r := st.ctl("a", "check", "browse")
	t.Logf("check browse:\n%s", tail(r.out, 1500))
	m := summaryRE.FindStringSubmatch(r.out)
	if m == nil {
		t.Fatalf("check browse printed no summary: %s", r)
	}
	var unknown []string
	known := 0
	for _, l := range strings.Split(r.out, "\n") {
		if !strings.HasPrefix(l, "FAIL") {
			continue
		}
		if knownBrowseFail.MatchString(l) {
			known++
		} else {
			unknown = append(unknown, l)
		}
	}
	if len(unknown) > 0 {
		t.Errorf("check browse: unexpected failures:\n%s", strings.Join(unknown, "\n"))
	}
	if strings.Count(r.out, "PASS") < 30 {
		t.Errorf("check browse passed only %s checks", m[1])
	}
	t.Run("check browse exits 0", func(t *testing.T) {
		if known > 0 {
			t.Errorf("mediavaultctl check browse fails %d genre/studio filter checks", known)
		}
		if r.code != 0 {
			t.Errorf("check browse: %s", r)
		}
	})
	r = st.ctl("b", "check", "access")
	m = summaryRE.FindStringSubmatch(r.out)
	if r.code != 0 || m == nil || m[2] != "0" {
		t.Errorf("check access as B: %s", r)
	}
	if m != nil {
		t.Logf("check access as B: %s passed, %s failed", m[1], m[2])
	}
	// check access as an admin must refuse to run (it needs a non-admin).
	if r := st.ctl("a", "check", "access"); r.code == 0 {
		t.Errorf("check access ran as an admin and passed: %s", tail(r.out, 300))
	}
}

type idName struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type searchRes struct {
	Items  []aItem  `json:"items"`
	People []idName `json:"people"`
}

// searchUntil repeats a search for up to 10 s until ok holds (the search
// index applies a commit moments after it), leaving the last answer in v.
func (st *stack) searchUntil(t *testing.T, profile, path string, v *searchRes, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		*v = searchRes{}
		st.mustAPI(t, profile, path, v)
		if ok() || time.Now().After(deadline) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type homeRes struct {
	Continue  []aItem `json:"continue_watching"`
	NextUp    []aItem `json:"next_up"`
	Favourite []aItem `json:"favourites"`
	Latest    []struct {
		Library idName  `json:"library"`
		Items   []aItem `json:"items"`
	} `json:"latest"`
}

func idSet[T any](xs []T, id func(T) string) map[string]bool {
	m := map[string]bool{}
	for _, x := range xs {
		m[id(x)] = true
	}
	return m
}

func keys(m map[string]bool) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func allKinds() string {
	return "kind=movie&kind=series&kind=season&kind=episode&kind=video&kind=channel&kind=extra"
}

func stepAccess(t *testing.T, st *stack) {
	w := st.world
	if w == nil {
		t.Skip("no world from step 3")
	}
	movies, shows := w.lib["Movies"], w.lib["Shows"]
	moviesIDs := idSet(w.items["Movies"], func(i aItem) string { return i.ID })
	var someMovie, someSeries, someEp aItem
	for _, it := range w.items["Movies"] {
		if it.Title == "Big Buck Bunny" {
			someMovie = it
		}
	}
	for _, it := range w.items["Shows"] {
		if it.Title == "Test Show" {
			someSeries = it
		}
		if it.Kind == "episode" && someEp.ID == "" {
			someEp = it
		}
	}
	showArt := w.detail[someSeries.ID].Artwork.Poster
	movieArt := w.detail[someMovie.ID].Artwork.Poster
	if showArt == nil || movieArt == nil {
		t.Fatalf("fixture lacks posters: show %v movie %v", showArt, movieArt)
	}
	st.ids["bbb"], st.ids["testshow"] = someMovie.ID, someSeries.ID

	expect404 := func(who, method, path string) {
		t.Helper()
		r := st.apiAs(who, method, path, nil)
		if r.status != 404 {
			t.Errorf("%s %s %s: %d, want 404: %.200s", who, method, path, r.status, r.body)
		}
	}

	t.Run("no access", func(t *testing.T) {
		st.t = t
		libs := apiPages[libJSON](st, "b", "/api/v1/libraries")
		if len(libs) != 0 {
			t.Errorf("B sees libraries %v", libs)
		}
		if its := apiPages[aItem](st, "b", "/api/v1/items?"+allKinds()); len(its) != 0 {
			t.Errorf("B sees %d items with no access", len(its))
		}
		for _, p := range []string{"/api/v1/genres", "/api/v1/studios", "/api/v1/people"} {
			if xs := apiPages[idName](st, "b", p); len(xs) != 0 {
				t.Errorf("B sees %d entries at %s with no access", len(xs), p)
			}
		}
		var sr searchRes
		st.mustAPI(t, "b", "/api/v1/search?q=Matrix", &sr)
		st.mustAPI(t, "b", "/api/v1/search?q=Big", &sr)
		if len(sr.Items)+len(sr.People) != 0 {
			t.Errorf("B's search finds %d items %d people", len(sr.Items), len(sr.People))
		}
		var h homeRes
		st.mustAPI(t, "b", "/api/v1/home", &h)
		if len(h.Continue)+len(h.NextUp)+len(h.Favourite)+len(h.Latest) != 0 {
			for _, l := range h.Latest {
				if len(l.Items) != 0 {
					t.Errorf("B's home shows %q items", l.Library.Name)
				}
			}
		}
		expect404("b", "GET", "/api/v1/items/"+someMovie.ID)
		expect404("b", "GET", "/api/v1/items/"+someSeries.ID+"/children")
		expect404("b", "GET", "/api/v1/items/"+someSeries.ID+"/episodes")
		expect404("b", "GET", "/api/v1/libraries/"+movies)
		expect404("b", "GET", "/api/v1/artwork/"+movieArt.ID+"/small")
		expect404("b", "PUT", "/api/v1/items/"+someMovie.ID+"/played")
		expect404("b", "PUT", "/api/v1/items/"+someMovie.ID+"/favourite")
		r := st.apiAs("b", "GET", "/api/v1/items?library_id="+movies, nil)
		if r.status == 200 && strings.Contains(string(r.body), someMovie.ID) {
			t.Errorf("B lists a library it cannot see")
		}
	})

	st.t = t
	st.ids["moviesShare"] = st.shareMovies()

	t.Run("one library", func(t *testing.T) {
		st.t = t
		libs := apiPages[libJSON](st, "b", "/api/v1/libraries")
		if len(libs) != 1 || libs[0].ID != movies {
			t.Fatalf("B sees libraries %+v, want just Movies", libs)
		}
		its := apiPages[aItem](st, "b", "/api/v1/items?"+allKinds())
		got := idSet(its, func(i aItem) string { return i.ID })
		if fmt.Sprint(keys(got)) != fmt.Sprint(keys(moviesIDs)) {
			t.Errorf("B sees %d items, want exactly the %d Movies items", len(got), len(moviesIDs))
		}
		for _, it := range its {
			if it.LibraryID != movies {
				t.Errorf("B sees item %q of library %s", it.Title, it.LibraryID)
			}
		}
		// Genres, studios and people: exactly those with items in Movies.
		for _, kind := range []struct{ path, param string }{{"genres", "genre_id"}, {"studios", "studio_id"}, {"people", "person_id"}} {
			aAll := apiPages[idName](st, "a", "/api/v1/"+kind.path)
			bAll := idSet(apiPages[idName](st, "b", "/api/v1/"+kind.path), func(x idName) string { return x.ID })
			want := map[string]bool{}
			for _, x := range aAll {
				q := fmt.Sprintf("/api/v1/items?%s=%s&library_id=%s&%s", kind.param, x.ID, movies, allKinds())
				if len(apiPages[aItem](st, "a", q)) > 0 {
					want[x.ID] = true
				}
			}
			if fmt.Sprint(keys(bAll)) != fmt.Sprint(keys(want)) {
				var extra, missing []string
				for _, x := range aAll {
					if bAll[x.ID] && !want[x.ID] {
						extra = append(extra, x.Name)
					}
					if !bAll[x.ID] && want[x.ID] {
						missing = append(missing, x.Name)
					}
				}
				t.Errorf("B's %s: leaks %v, misses %v (A sees %d)", kind.path, extra, missing, len(aAll))
			}
			if kind.path == "genres" && len(aAll) <= len(bAll) {
				t.Errorf("fixture sanity: A sees %d genres, B %d; some genre should exist only in shows", len(aAll), len(bAll))
			}
		}
		// Genre item_count is what the caller can see.
		for _, g := range apiPages[struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Count int    `json:"item_count"`
		}](st, "b", "/api/v1/genres") {
			n := len(apiPages[aItem](st, "b", "/api/v1/items?genre_id="+g.ID+"&"+allKinds()))
			if n != g.Count {
				t.Errorf("genre %s: item_count %d, B lists %d items", g.Name, g.Count, n)
			}
		}
		var sr searchRes
		// The search index follows a commit within moments: give it them.
		st.searchUntil(t, "b", "/api/v1/search?q=Matrix", &sr, func() bool { return len(sr.Items) > 0 })
		if len(sr.Items) == 0 {
			t.Error("B cannot find The Matrix")
		}
		st.mustAPI(t, "b", "/api/v1/search?q=Test+Show", &sr)
		for _, it := range sr.Items {
			if it.LibraryID != movies {
				t.Errorf("B's search for Test Show returns %q from another library", it.Title)
			}
		}
		st.mustAPI(t, "b", "/api/v1/search?q=Pilot", &sr)
		if len(sr.Items) != 0 {
			t.Errorf("B's search finds the show episode Pilot: %v", sr.Items)
		}
		var h homeRes
		st.mustAPI(t, "b", "/api/v1/home", &h)
		if len(h.Latest) != 1 || h.Latest[0].Library.ID != movies {
			t.Errorf("B's home latest rows: %+v", h.Latest)
		}
		for _, row := range h.Latest {
			for _, it := range row.Items {
				if it.LibraryID != movies {
					t.Errorf("B's home shows %q of another library", it.Title)
				}
			}
		}
		r := st.apiAs("b", "GET", "/api/v1/artwork/"+movieArt.ID+"/small", nil)
		if r.status != 200 {
			t.Errorf("B cannot fetch Movies artwork: %d", r.status)
		}
		expect404("b", "GET", "/api/v1/artwork/"+showArt.ID+"/small")
		expect404("b", "GET", "/api/v1/artwork/"+showArt.ID+"/large")
		expect404("b", "GET", "/api/v1/items/"+someSeries.ID)
		expect404("b", "GET", "/api/v1/items/"+someEp.ID)
		expect404("b", "GET", "/api/v1/libraries/"+shows)
		expect404("b", "GET", "/api/v1/items/"+someSeries.ID+"/episodes")
		expect404("b", "PUT", "/api/v1/items/"+someEp.ID+"/played")
		// The same ids are fine for A.
		if r := st.apiAs("a", "GET", "/api/v1/artwork/"+showArt.ID+"/small", nil); r.status != 200 {
			t.Errorf("A cannot fetch show artwork: %d", r.status)
		}
		// CLI view agrees.
		out := st.mustCtl("b", "libraries").out
		if !strings.Contains(out, "Movies") || strings.Contains(out, "Shows") || strings.Contains(out, "YouTube") {
			t.Errorf("mediavaultctl libraries as B: %s", out)
		}
	})

	// Revoke: gone immediately, with the same access token.
	st.t = t
	if r := st.apiAs("a", "DELETE", "/core/v1/shares/"+st.ids["moviesShare"], nil); r.status != 204 {
		t.Fatalf("revoke: %d", r.status)
	}
	t.Run("revoked", func(t *testing.T) {
		st.t = t
		if libs := apiPages[libJSON](st, "b", "/api/v1/libraries"); len(libs) != 0 {
			t.Errorf("after revoke B still sees %v", libs)
		}
		expect404("b", "GET", "/api/v1/items/"+someMovie.ID)
		expect404("b", "GET", "/api/v1/artwork/"+movieArt.ID+"/small")
		if its := apiPages[aItem](st, "b", "/api/v1/items?"+allKinds()); len(its) != 0 {
			t.Errorf("after revoke B sees %d items", len(its))
		}
		var sr searchRes
		st.mustAPI(t, "b", "/api/v1/search?q=Matrix", &sr)
		if len(sr.Items) != 0 {
			t.Errorf("after revoke B still finds %d items", len(sr.Items))
		}
	})
	// Leave B with Movies for the next steps.
	st.t = t
	st.ids["moviesShare"] = st.shareMovies()
	_ = http.StatusOK
}

func (st *stack) mustAPI(t *testing.T, profile, path string, v any) {
	t.Helper()
	r := st.apiAs(profile, "GET", path, nil)
	// Search answers 503 preparing while its index builds after a start.
	for deadline := time.Now().Add(time.Minute); r.status == 503 && strings.Contains(string(r.body), `"preparing"`) && time.Now().Before(deadline); {
		time.Sleep(200 * time.Millisecond)
		r = st.apiAs(profile, "GET", path, nil)
	}
	if r.status != 200 {
		t.Fatalf("GET %s: %d %s", path, r.status, r.body)
	}
	if err := r.json(v); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
}

func (st *stack) shareMovies() string {
	r := st.apiAs("a", "POST", "/core/v1/shares", map[string]any{"resource": map[string]any{"kind": "library", "id": st.world.lib["Movies"]}, "grantee": map[string]any{"kind": "user", "user_id": st.ids["B"]}, "action": "download"})
	var sh struct{ ID string }
	if r.status != 201 || r.json(&sh) != nil || sh.ID == "" {
		st.t.Fatalf("share: %d", r.status)
	}
	return sh.ID
}
