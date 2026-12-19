package scan

import (
	"context"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// ttIDs maps "kind|title" to item id for a library (titles must be unique
// per kind in the scenarios that use it).
func (e *ttEnv) ids(libID string) map[string]string {
	e.t.Helper()
	rows, err := e.d.Query(`SELECT kind, title, id FROM items WHERE library_id=?`, libID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, ti, id string
		if err := rows.Scan(&k, &ti, &id); err != nil {
			e.t.Fatal(err)
		}
		out[k+"|"+ti] = id
	}
	return out
}

func ttKeys(m map[string]string) string {
	var ks []string
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return strings.Join(ks, ", ")
}

func ttCaseSensitiveFS(t *testing.T) bool {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := os.Stat(filepath.Join(dir, "A"))
	return err != nil
}

// movieEnv seeds a movies library with three movies and watch state on all.
type movieEnv struct {
	*ttEnv
	lib  library.Library
	user access.Set
	ids  map[string]string // title -> id
	p0   int               // probes made by the first scan
}

func newMovieEnv(t *testing.T) *movieEnv {
	e := ttNew(t)
	e.put("films/Action/Heat (1995)/Heat (1995).mkv", "heat")
	e.put("films/Action/Heat (1995)/poster.jpg", "poster")
	e.put("films/Action/Heat (1995)/Heat (1995)-trailer.mkv", "trailer")
	e.put("films/Action/Heat (1995)/Featurettes/making of.mkv", "making of")
	e.put("films/Drama/Alien (1979)/Alien (1979).mkv", "alien-video")
	e.put("films/Collection/Dune (1984).mkv", "dune84")
	e.put("films/Collection/Dune (2021).mkv", "dune2021-longer")
	lib := e.mkLib("Films", library.KindMovies, "films")
	m := &movieEnv{ttEnv: e, lib: lib, user: e.user("al")}
	m.scan(lib.ID)
	m.p0 = len(m.w.probed())
	m.refresh()
	for title, id := range m.ids {
		m.setWatched(m.user, id, int64(1000+len(title)))
	}
	e.integrity("after first scan")
	return m
}

func (m *movieEnv) refresh() {
	m.ids = map[string]string{}
	rows, err := m.d.Query(`SELECT title, year, id FROM items WHERE library_id=? AND kind='movie'`, m.lib.ID)
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ti, id string
		var y *int
		_ = rows.Scan(&ti, &y, &id)
		if y != nil {
			ti = fmt.Sprintf("%s (%d)", ti, *y)
		}
		m.ids[ti] = id
	}
}

func (m *movieEnv) extraIDs() map[string]string {
	out := map[string]string{}
	rows, err := m.d.Query(`SELECT title, id FROM items WHERE library_id=? AND kind='extra'`, m.lib.ID)
	if err != nil {
		m.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var ti, id string
		_ = rows.Scan(&ti, &id)
		out[ti] = id
	}
	return out
}

// keepsAll rescans and checks every movie kept its id and watch state; a
// title in renames is expected to show up under its new title.
func (m *movieEnv) keepsAll(what string, renames map[string]string) scanfw.Scan {
	m.t.Helper()
	before := map[string]string{}
	for k, v := range m.ids {
		before[k] = v
	}
	extrasBefore := m.extraIDs()
	if len(extrasBefore) != 2 {
		m.t.Fatalf("setup: extras = %v", extrasBefore)
	}
	for _, id := range extrasBefore {
		m.setWatched(m.user, id, 5)
	}
	sc := m.scan(m.lib.ID)
	m.refresh()
	for title, id := range m.extraIDs() {
		if extrasBefore[title] != id {
			m.t.Errorf("%s: extra %q changed id %s -> %s", what, title, extrasBefore[title], id)
		} else {
			m.wantWatched(m.user, id, 5, what+": extra "+title)
		}
	}
	for title, id := range before {
		now := title
		if n, ok := renames[title]; ok {
			now = n
		}
		if m.ids[now] != id {
			m.t.Errorf("%s: %s should be %s as %q, have %s", what, title, id, now, ttKeys(m.ids))
			continue
		}
		m.wantWatched(m.user, id, int64(1000+len(title)), what+": "+title)
	}
	if len(m.ids) != len(before) {
		m.t.Errorf("%s: movies = %s, want %d", what, ttKeys(m.ids), len(before))
	}
	m.integrity(what)
	return sc
}

func TestRescanMovieIdentity(t *testing.T) {
	type tc struct {
		name   string
		mutate func(m *movieEnv)
		want   map[string]string
		check  func(t *testing.T, m *movieEnv, sc scanfw.Scan)
	}
	tests := []tc{
		{name: "rename the file", mutate: func(m *movieEnv) {
			m.mv("films/Action/Heat (1995)/Heat (1995).mkv", "films/Action/Heat (1995)/Heat.1995.1080p.BluRay.mkv")
		}},
		{name: "rename the movie folder", mutate: func(m *movieEnv) {
			m.mv("films/Action/Heat (1995)", "films/Action/Heat Renamed (1995)")
		}, want: map[string]string{"Heat (1995)": "Heat Renamed (1995)"}},
		{name: "rename folder and file", mutate: func(m *movieEnv) {
			m.mv("films/Drama/Alien (1979)/Alien (1979).mkv", "films/Drama/Alien (1979)/x.mkv")
			m.mv("films/Drama/Alien (1979)", "films/Drama/Alien Directors Cut (1979)")
		}, want: map[string]string{"Alien (1979)": "Alien Directors Cut (1979)"}},
		{name: "move between folders of the same library", mutate: func(m *movieEnv) {
			m.mv("films/Action/Heat (1995)", "films/Drama/Heat (1995)")
		}},
		{name: "move a loose movie into its own folder", mutate: func(m *movieEnv) {
			m.mv("films/Collection/Dune (1984).mkv", "films/Dune (1984)/Dune (1984).mkv")
		}},
		{name: "add a second version", mutate: func(m *movieEnv) {
			m.put("films/Action/Heat (1995)/Heat (1995) - 4K.mkv", "heat in 4k, much longer")
		}, check: func(t *testing.T, m *movieEnv, sc scanfw.Scan) {
			if n := m.num(`SELECT count(*) FROM media_files WHERE item_id=?`, m.ids["Heat (1995)"]); n != 2 {
				t.Errorf("heat files = %d, want 2", n)
			}
			if sc.FilesAdded != 1 || sc.ItemsAdded != 0 {
				t.Errorf("counters %+v", sc.Counters)
			}
		}},
		{name: "replace a file with a better copy in place", mutate: func(m *movieEnv) {
			m.put("films/Drama/Alien (1979)/Alien (1979).mkv", "a much better alien rip with more bytes")
			m.touch("films/Drama/Alien (1979)/Alien (1979).mkv", time.Now().Add(time.Hour))
		}, check: func(t *testing.T, m *movieEnv, sc scanfw.Scan) {
			if sc.FilesChanged != 1 {
				t.Errorf("files changed = %d", sc.FilesChanged)
			}
			if got := m.num(`SELECT size FROM media_files WHERE rel_path LIKE '%Alien (1979).mkv'`); got != len("a much better alien rip with more bytes") {
				t.Errorf("recorded size %d is stale", got)
			}
			if got := len(m.w.probed()) - m.p0; got != 1 {
				t.Errorf("re-probes = %d, want 1 (%v)", got, m.w.probed()[m.p0:])
			}
		}},
		{name: "replace a file by rename-over (new inode)", mutate: func(m *movieEnv) {
			m.put("films/Drama/Alien (1979)/tmp.part", "replacement with new inode")
			m.mv("films/Drama/Alien (1979)/tmp.part", "films/Drama/Alien (1979)/Alien (1979).mkv")
		}, check: func(t *testing.T, m *movieEnv, sc scanfw.Scan) {
			if got := len(m.w.probed()) - m.p0; got != 1 {
				t.Errorf("re-probes = %d, want 1 (%v)", got, m.w.probed()[m.p0:])
			}
		}},
		{name: "touch mtime only", mutate: func(m *movieEnv) {
			m.touch("films/Action/Heat (1995)/Heat (1995).mkv", time.Now().Add(2*time.Hour))
		}},
		{name: "change only the case of a file name", mutate: func(m *movieEnv) {
			if !ttCaseSensitiveFS(m.t) {
				m.t.Skip("case-insensitive file system")
			}
			m.mv("films/Action/Heat (1995)/Heat (1995).mkv", "films/Action/Heat (1995)/HEAT (1995).MKV")
		}},
		{name: "change only the case of the folder", mutate: func(m *movieEnv) {
			if !ttCaseSensitiveFS(m.t) {
				m.t.Skip("case-insensitive file system")
			}
			m.mv("films/Action/Heat (1995)", "films/Action/HEAT (1995)")
		}, want: map[string]string{"Heat (1995)": "HEAT (1995)"}},
		{name: "swap two files' names", mutate: func(m *movieEnv) {
			a, b := "films/Collection/Dune (1984).mkv", "films/Collection/Dune (2021).mkv"
			m.mv(a, "films/Collection/swap.tmp")
			m.mv(b, a)
			m.mv("films/Collection/swap.tmp", b)
		}},
		{name: "add an NFO then remove it", mutate: func(m *movieEnv) {
			m.put("films/Action/Heat (1995)/movie.nfo", `<movie><title>Heat Director's Cut</title><year>1995</year><plot>Cops.</plot></movie>`)
			sc := m.scan(m.lib.ID)
			_ = sc
			if id := m.str(`SELECT id FROM items WHERE title='Heat Director''s Cut'`); id != m.ids["Heat (1995)"] {
				m.t.Errorf("NFO retitled a different item: %s vs %s", id, m.ids["Heat (1995)"])
			}
			if m.str(`SELECT overview FROM items WHERE id=?`, m.ids["Heat (1995)"]) != "Cops." {
				m.t.Errorf("overview not taken from the NFO")
			}
			m.integrity("with NFO")
			m.rm("films/Action/Heat (1995)/movie.nfo")
		}, check: func(t *testing.T, m *movieEnv, sc scanfw.Scan) {
			if got := m.str(`SELECT title FROM items WHERE id=?`, m.ids["Heat (1995)"]); got != "Heat" {
				t.Errorf("title after removing the NFO = %q, want the name-based one", got)
			}
			if got := m.str(`SELECT overview FROM items WHERE id=?`, m.ids["Heat (1995)"]); got != "" {
				t.Errorf("overview %q survived the NFO's removal", got)
			}
		}},
		{name: "invalid NFO added", mutate: func(m *movieEnv) {
			m.put("films/Action/Heat (1995)/movie.nfo", "not xml at all")
		}, check: func(t *testing.T, m *movieEnv, sc scanfw.Scan) {
			if !ttReportHas(m.entries(sc.ID), CodeNFOInvalid, "films/Action/Heat (1995)/movie.nfo") {
				t.Errorf("no nfo_invalid entry")
			}
		}},
		{name: "poster replaced then removed", mutate: func(m *movieEnv) {
			m.put("films/Action/Heat (1995)/poster.jpg", "a different and larger poster")
			m.touch("films/Action/Heat (1995)/poster.jpg", time.Now().Add(time.Hour))
			m.scan(m.lib.ID)
			m.integrity("poster replaced")
			m.rm("films/Action/Heat (1995)/poster.jpg")
		}, check: func(t *testing.T, m *movieEnv, sc scanfw.Scan) {
			if got := m.str(`SELECT source FROM artwork WHERE item_id=? AND kind='poster'`, m.ids["Heat (1995)"]); got != "" {
				t.Errorf("poster row %q survived the removal of poster.jpg", got)
			}
		}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			m := newMovieEnv(t)
			c.mutate(m)
			sc := m.keepsAll(c.name, c.want)
			if c.check != nil {
				c.check(t, m, sc)
			}
		})
	}
}

func TestRescanFileMovedToAnotherLibrary(t *testing.T) {
	e := ttNew(t)
	e.put("a/Heat (1995)/Heat (1995).mkv", "heat")
	e.put("a/Alien (1979)/Alien (1979).mkv", "alien")
	e.put("b/Other (2000)/Other (2000).mkv", "other")
	la := e.mkLib("A", library.KindMovies, "a")
	lb := e.mkLib("B", library.KindMovies, "b")
	u := e.user("al")
	e.scan(la.ID)
	e.scan(lb.ID)
	heatA := e.itemByTitle(la.ID, "movie", "Heat")
	e.setWatched(u, heatA, 4242)

	e.mv("a/Heat (1995)", "b/Heat (1995)")
	// Library A has not seen it vanish yet; B finds it as new.
	e.scan(lb.ID)
	heatB := e.itemByTitle(lb.ID, "movie", "Heat")
	if heatB == "" || heatB == heatA {
		t.Fatalf("heat in B = %q (A had %q): a move across libraries must create a new item", heatB, heatA)
	}
	if n := e.num(`SELECT count(*) FROM user_data WHERE item_id=?`, heatB); n != 0 {
		t.Errorf("user data followed the file into another library")
	}
	e.scan(la.ID)
	if e.itemByTitle(la.ID, "movie", "Heat") == "" {
		t.Errorf("heat removed from A after one scan; vanished files must survive one scan")
	}
	e.scan(la.ID)
	if got := e.itemByTitle(la.ID, "movie", "Heat"); got != "" {
		t.Errorf("heat still in A after two scans: %s", got)
	}
	if e.itemByTitle(la.ID, "movie", "Alien") == "" {
		t.Errorf("alien lost")
	}
	e.integrity("after move across libraries")
}

func TestRescanVanishedFiles(t *testing.T) {
	m := newMovieEnv(t)
	heat := m.ids["Heat (1995)"]
	rel := "Action/Heat (1995)/Heat (1995).mkv"
	m.mv("films/"+rel, "stash.mkv")

	sc := m.scan(m.lib.ID)
	if sc.FilesRemoved != 0 {
		t.Errorf("a file missing for the first time was removed: %+v", sc.Counters)
	}
	if m.str(`SELECT missing_since FROM media_files WHERE rel_path=?`, rel) == "" {
		t.Errorf("file not marked missing after the first scan")
	}
	if m.num(`SELECT count(*) FROM items WHERE id=?`, heat) != 1 {
		t.Fatalf("item removed after the first scan")
	}
	m.integrity("one scan after vanish")

	// Restored between the two: fully back, same id and watch state.
	m.mv("stash.mkv", "films/"+rel)
	sc = m.scan(m.lib.ID)
	if m.str(`SELECT missing_since FROM media_files WHERE rel_path=?`, rel) != "" {
		t.Errorf("file still marked missing after it returned")
	}
	if got := m.itemOfFile(rel); got != heat {
		t.Errorf("restored file belongs to %q, want %q", got, heat)
	}
	m.wantWatched(m.user, heat, int64(1000+len("Heat (1995)")), "restored")
	if sc.FilesRemoved != 0 || sc.ItemsRemoved != 0 {
		t.Errorf("counters %+v", sc.Counters)
	}
	if sc.FilesAdded != 0 {
		t.Errorf("a restored file counted as added: %+v", sc.Counters)
	}
	// And it must not be removed by the scan after the restore.
	m.scan(m.lib.ID)
	if m.num(`SELECT count(*) FROM items WHERE id=?`, heat) != 1 {
		t.Fatalf("restored item removed later")
	}

	// Vanish for two scans: removed, with its artwork files.
	artRows := m.num(`SELECT count(*) FROM artwork WHERE item_id=?`, heat)
	if artRows == 0 {
		t.Fatalf("expected artwork on heat")
	}
	m.rm("films/Action/Heat (1995)")
	m.scan(m.lib.ID)
	sc = m.scan(m.lib.ID)
	if sc.FilesRemoved != 3 { // the movie and its two extras
		t.Errorf("counters after second scan: %+v", sc.Counters)
	}
	if m.num(`SELECT count(*) FROM items WHERE id=?`, heat) != 0 || m.num(`SELECT count(*) FROM user_data WHERE item_id=?`, heat) != 0 {
		t.Errorf("heat or its user data still present")
	}
	m.integrity("after removal") // includes artwork files of the removed item
	// No empty containers left; the other movies are untouched.
	m.refresh()
	if len(m.ids) != 3 {
		t.Errorf("movies = %s", ttKeys(m.ids))
	}
}

// TestRescanUnmountedFolderKeepsLibrary: a folder that held files and now
// holds no video looks unmounted; nothing is marked missing or deleted and
// the scan reports folder_unavailable (decision 3).
func TestRescanUnmountedFolderKeepsLibrary(t *testing.T) {
	m := newMovieEnv(t)
	before := m.itemCount(m.lib.ID)
	if err := os.RemoveAll(m.abs("films")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(m.abs("films"), 0o755); err != nil {
		t.Fatal(err)
	}
	m.scan(m.lib.ID)
	sc := m.scan(m.lib.ID)
	if n := m.itemCount(m.lib.ID); n != before {
		t.Errorf("items = %d after scanning an emptied folder, want all %d kept", n, before)
	}
	if n := m.num(`SELECT count(*) FROM media_files WHERE missing_since IS NOT NULL`); n != 0 {
		t.Errorf("%d files marked missing", n)
	}
	if !ttReportHas(m.entries(sc.ID), scanfw.CodeFolderUnavailable, "films") {
		t.Errorf("no folder_unavailable entry:\n%s", ttCodes(m.entries(sc.ID)))
	}
	if sc.State != scanfw.Done || sc.Error == "" {
		t.Errorf("scan %s %q, want done with the problem as its error", sc.State, sc.Error)
	}
}

func TestRescanIdempotent(t *testing.T) {
	e := ttNew(t)
	e.put("films/Heat (1995)/Heat (1995).mkv", "heat")
	e.put("films/Heat (1995)/poster.jpg", "p")
	e.put("films/Heat (1995)/movie.nfo", `<movie><title>Heat</title><genre>Crime</genre><actor><name>Al</name><role>Vincent</role></actor><studio>Warner</studio></movie>`)
	e.put("films/Dune (1984).mkv", "dune")
	e.put("films/Dune (1984).en.srt", "1\n00:00:01,000 --> 00:00:02,000\nhi\n")
	e.put("films/Alien (1979)/Alien (1979).mkv", "alien")
	e.put("films/Alien (1979)/Alien (1979)-trailer.mkv", "alient")
	lib := e.mkLib("Films", library.KindMovies, "films")
	e.scan(lib.ID)
	before := e.snapshot()
	p0, i0 := e.w.probes.Load(), e.w.images.Load()
	sc := e.scan(lib.ID)
	if got := e.w.probes.Load() - p0; got != 0 {
		t.Errorf("rescan made %d probes", got)
	}
	if got := e.w.images.Load() - i0; got != 0 {
		t.Errorf("rescan made %d image requests", got)
	}
	if sc.FilesAdded != 0 || sc.FilesChanged != 0 || sc.FilesRemoved != 0 || sc.ItemsAdded != 0 || sc.ItemsRemoved != 0 {
		t.Errorf("rescan counters %+v", sc.Counters)
	}
	if sc.FilesSeen != 4 {
		t.Errorf("files seen = %d, want 4", sc.FilesSeen)
	}
	after := e.snapshot()
	var churn []string
	for tb, h := range before {
		if after[tb] != h {
			churn = append(churn, tb)
		}
	}
	sort.Strings(churn)
	if len(churn) > 0 {
		t.Logf("INFO: an unchanged rescan rewrote rows of: %s", strings.Join(churn, ", "))
	} else {
		t.Logf("INFO: an unchanged rescan rewrote no rows")
	}
	e.integrity("idempotent")
}

func ttShowTree(e *ttEnv) {
	for _, ep := range []string{"S01E01", "S01E02", "S02E01", "S02E02"} {
		e.put("tv/Show (2010)/Season "+ep[1:3]+"/Show - "+ep+".mkv", "v"+ep)
	}
	e.put("tv/Show (2010)/poster.jpg", "p")
	e.put("tv/Show (2010)/Season 01/Show - S01E01-thumb.jpg", "t")
	e.put("tv/Show (2010)/Extras/making of.mkv", "mo")
	e.put("tv/Other/Other S01E01.mkv", "o1")
}

type showEnv struct {
	*ttEnv
	lib  library.Library
	user access.Set
	eps  map[string]string // "s1e1" -> id (series Show)
}

func newShowEnv(t *testing.T) *showEnv {
	e := ttNew(t)
	ttShowTree(e)
	lib := e.mkLib("TV", library.KindShows, "tv")
	s := &showEnv{ttEnv: e, lib: lib, user: e.user("al")}
	e.scan(lib.ID)
	s.refresh()
	for _, id := range s.eps {
		e.setWatched(s.user, id, 777)
	}
	e.integrity("after first scan")
	return s
}

func (s *showEnv) refresh() {
	s.eps = map[string]string{}
	rows, err := s.d.Query(`SELECT i.season_number, i.index_number, i.id, p.title FROM items i JOIN items se ON se.id=i.series_id JOIN items p ON p.id=i.parent_id WHERE i.library_id=? AND i.kind='episode' AND se.title<>'Other'`, s.lib.ID)
	if err != nil {
		s.t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var sn, ix int
		var id, pt string
		_ = rows.Scan(&sn, &ix, &id, &pt)
		s.eps[fmt.Sprintf("s%de%d", sn, ix)] = id
	}
}

func TestRescanShowIdentity(t *testing.T) {
	type tc struct {
		name   string
		mutate func(s *showEnv)
		check  func(t *testing.T, s *showEnv)
	}
	same := func(t *testing.T, s *showEnv, before map[string]string, keys ...string) {
		t.Helper()
		for _, k := range keys {
			if s.eps[k] != before[k] || before[k] == "" {
				t.Errorf("episode %s: id %q, was %q (have %v)", k, s.eps[k], before[k], s.eps)
			} else {
				s.wantWatched(s.user, before[k], 777, "episode "+k)
			}
		}
	}
	tests := []tc{
		{name: "rename an episode file", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)/Season 01/Show - S01E01.mkv", "tv/Show (2010)/Season 01/Show.S01E01.1080p.WEB.mkv")
		}},
		{name: "rename a season folder", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)/Season 02", "tv/Show (2010)/Staffel 2")
		}},
		{name: "rename a season folder to a different style", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)/Season 01", "tv/Show (2010)/S01")
		}},
		{name: "rename the series folder", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)", "tv/The Show (2010)")
		}, check: func(t *testing.T, s *showEnv) {
			if n := s.num(`SELECT count(*) FROM items WHERE library_id=? AND kind='series'`, s.lib.ID); n != 2 {
				t.Errorf("series = %d, want 2 (renamed, not duplicated)", n)
			}
		}},
		{name: "rename series folder and a season folder", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)/Season 02", "tv/Show (2010)/Series 2")
			s.mv("tv/Show (2010)", "tv/Renamed (2011)")
		}},
		{name: "rename series folder and all file names", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)/Season 01/Show - S01E01.mkv", "tv/Show (2010)/Season 01/A S01E01.mkv")
			s.mv("tv/Show (2010)/Season 01/Show - S01E02.mkv", "tv/Show (2010)/Season 01/A S01E02.mkv")
			s.mv("tv/Show (2010)/Season 02/Show - S02E01.mkv", "tv/Show (2010)/Season 02/A S02E01.mkv")
			s.mv("tv/Show (2010)/Season 02/Show - S02E02.mkv", "tv/Show (2010)/Season 02/A S02E02.mkv")
			s.mv("tv/Show (2010)", "tv/New Name")
		}},
		{name: "episode gets a second version", mutate: func(s *showEnv) {
			s.put("tv/Show (2010)/Season 01/Show - S01E01 - 4K.mkv", "much longer 4k version of the episode")
		}, check: func(t *testing.T, s *showEnv) {
			if n := s.num(`SELECT count(*) FROM media_files WHERE item_id=?`, s.eps["s1e1"]); n != 2 {
				t.Errorf("versions = %d", n)
			}
		}},
		{name: "series split in two", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)/Season 02", "tv/Show Part Two/Season 02")
		}, check: func(t *testing.T, s *showEnv) {
			if n := s.num(`SELECT count(*) FROM items WHERE library_id=? AND kind='series'`, s.lib.ID); n != 3 {
				t.Errorf("series = %d, want 3", n)
			}
		}},
		{name: "two series merged into one folder", mutate: func(s *showEnv) {
			// Other's S01E01 joins Show's (2010) tree as S03E01 so nothing collides.
			s.mv("tv/Other/Other S01E01.mkv", "tv/Show (2010)/Season 03/Show - S03E01.mkv")
		}, check: func(t *testing.T, s *showEnv) {
			if n := s.num(`SELECT count(*) FROM items WHERE library_id=? AND kind='series'`, s.lib.ID); n != 1 {
				t.Errorf("series = %d, want 1 (Other is empty and must be pruned)", n)
			}
		}},
		{name: "episode moved to another season folder with the matching name", mutate: func(s *showEnv) {
			s.mv("tv/Show (2010)/Season 02/Show - S02E02.mkv", "tv/Show (2010)/Season 02/Show - S02E02 (renamed).mkv")
		}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			s := newShowEnv(t)
			before := map[string]string{}
			for k, v := range s.eps {
				before[k] = v
			}
			if len(before) != 4 {
				t.Fatalf("setup: episodes = %v", before)
			}
			c.mutate(s)
			s.scan(s.lib.ID)
			s.refresh()
			// "Other" S01E01 is s1e1 too; the map key collides, so compare
			// only Show's by series title.
			keys := []string{"s1e2", "s2e1", "s2e2"}
			same(t, s, before, keys...)
			s.integrity(c.name)
			if c.check != nil {
				c.check(t, s)
			}
		})
	}
}

// TestRescanMergedSeriesKeepsEpisodeState checks the harder merge: two
// series folders become one and an episode of the absorbed one is moved
// under a season with a free number.
func TestRescanMergedSeriesKeepsWatchState(t *testing.T) {
	e := ttNew(t)
	e.put("tv/Alpha/Season 1/Alpha S01E01.mkv", "a1")
	e.put("tv/Alpha/Season 1/Alpha S01E02.mkv", "a2")
	e.put("tv/Beta/Season 1/Beta S01E03.mkv", "b3")
	e.put("tv/Beta/Season 1/Beta S01E04.mkv", "b4")
	lib := e.mkLib("TV", library.KindShows, "tv")
	u := e.user("al")
	e.scan(lib.ID)
	ep := func(title string) string {
		return e.str(`SELECT id FROM items WHERE kind='episode' AND title=?`, title)
	}
	b3, b4 := ep("Episode 3"), ep("Episode 4")
	e.setWatched(u, b3, 33)
	e.setWatched(u, b4, 44)
	e.mv("tv/Beta/Season 1/Beta S01E03.mkv", "tv/Alpha/Season 1/Beta S01E03.mkv")
	e.mv("tv/Beta/Season 1/Beta S01E04.mkv", "tv/Alpha/Season 1/Beta S01E04.mkv")
	e.scan(lib.ID)
	if got := ep("Episode 3"); got != b3 {
		t.Errorf("episode 3 changed id: %s -> %s", b3, got)
	} else {
		e.wantWatched(u, b3, 33, "merged ep3")
	}
	if got := ep("Episode 4"); got != b4 {
		t.Errorf("episode 4 changed id: %s -> %s", b4, got)
	} else {
		e.wantWatched(u, b4, 44, "merged ep4")
	}
	if n := e.num(`SELECT count(*) FROM items WHERE kind='series'`); n != 1 {
		t.Errorf("series = %d, want 1", n)
	}
	e.integrity("merged")
}

func TestRescanYouTubeIdentity(t *testing.T) {
	e := ttNew(t)
	e.put("yt/Chan [UCabcdefghijklmnopqrstuv]/2023/20230101 - One [dQw4w9WgXcQ].mkv", "one")
	e.put("yt/Chan [UCabcdefghijklmnopqrstuv]/2023/20230101 - One [dQw4w9WgXcQ].info.json", `{"id":"dQw4w9WgXcQ","title":"One","extractor_key":"Youtube","channel":"Chan"}`)
	e.put("yt/Chan [UCabcdefghijklmnopqrstuv]/20230202 - Two [9bZkp7q19f0].mkv", "two")
	lib := e.mkLib("Tube", library.KindYouTube, "yt")
	u := e.user("al")
	e.scan(lib.ID)
	one := e.itemByTitle(lib.ID, "video", "One")
	two := e.itemByTitle(lib.ID, "video", "Two")
	ch := e.str(`SELECT id FROM items WHERE kind='channel'`)
	if one == "" || two == "" || ch == "" {
		t.Fatalf("items one=%q two=%q ch=%q", one, two, ch)
	}
	e.setWatched(u, one, 11)
	e.setWatched(u, two, 22)
	// Move into another year folder, rename the file; the video id keeps identity.
	e.mv("yt/Chan [UCabcdefghijklmnopqrstuv]/2023/20230101 - One [dQw4w9WgXcQ].mkv", "yt/Chan [UCabcdefghijklmnopqrstuv]/2024/renamed [dQw4w9WgXcQ].mkv")
	e.mv("yt/Chan [UCabcdefghijklmnopqrstuv]/2023/20230101 - One [dQw4w9WgXcQ].info.json", "yt/Chan [UCabcdefghijklmnopqrstuv]/2024/renamed [dQw4w9WgXcQ].info.json")
	// Rename the channel folder (keeping the channel id).
	e.mv("yt/Chan [UCabcdefghijklmnopqrstuv]", "yt/Chan Renamed [UCabcdefghijklmnopqrstuv]")
	e.scan(lib.ID)
	if got := e.itemByTitle(lib.ID, "video", "One"); got != one {
		t.Errorf("video One: %q, was %q", got, one)
	} else {
		e.wantWatched(u, one, 11, "One")
	}
	if got := e.itemByTitle(lib.ID, "video", "Two"); got != two {
		t.Errorf("video Two: %q, was %q", got, two)
	} else {
		e.wantWatched(u, two, 22, "Two")
	}
	if n := e.num(`SELECT count(*) FROM items WHERE kind='channel'`); n != 1 {
		t.Errorf("channels = %d", n)
	}
	if got := e.str(`SELECT id FROM items WHERE kind='channel'`); got != ch {
		t.Errorf("channel id changed on folder rename")
	}
	e.integrity("youtube")
}

// TestRescanArtworkLifecycle checks artwork rows and files through add,
// change and removal of local art and through item removal.
func TestRescanArtworkLifecycle(t *testing.T) {
	e := ttNew(t)
	e.put("films/Heat (1995)/Heat (1995).mkv", "heat")
	// A second movie keeps the folder from looking unmounted once Heat is
	// gone (decision 3).
	e.put("films/Keep (2000)/Keep (2000).mkv", "keep")
	lib := e.mkLib("Films", library.KindMovies, "films")
	e.scan(lib.ID)
	id := e.itemByTitle(lib.ID, "movie", "Heat")
	kinds := func() []string {
		rows, _ := e.d.Query(`SELECT kind||':'||source FROM artwork WHERE item_id=? ORDER BY kind`, id)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		return out
	}
	got := kinds()
	if len(got) != 2 || !strings.HasPrefix(got[0], "backdrop:frame:") || !strings.HasPrefix(got[1], "thumb:frame:") {
		t.Errorf("generated art = %v, want backdrop and thumb from frames (never a frame poster)", got)
	}
	e.integrity("frames")
	// Artwork is private to the server: directories 0700, files 0600.
	_ = filepath.WalkDir(filepath.Join(e.data, "artwork"), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		fi, _ := d.Info()
		want := os.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode %v, want %v", p, fi.Mode().Perm(), want)
		}
		return nil
	})
	e.put("films/Heat (1995)/poster.jpg", "poster")
	e.put("films/Heat (1995)/fanart.jpg", "fanart")
	e.scan(lib.ID)
	got = kinds()
	if !slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "poster:local:") }) ||
		!slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "backdrop:local:") }) {
		t.Errorf("art after adding local images = %v", got)
	}
	e.integrity("local art")
	e.rm("films/Heat (1995)/fanart.jpg")
	e.scan(lib.ID)
	got = kinds()
	if slices.ContainsFunc(got, func(s string) bool { return strings.HasPrefix(s, "backdrop:local:") }) {
		t.Errorf("backdrop from a removed fanart.jpg survived: %v", got)
	}
	e.integrity("art removed")
	e.rm("films/Heat (1995)")
	e.scan(lib.ID)
	e.scan(lib.ID)
	if n := e.num(`SELECT count(*) FROM artwork WHERE item_id=?`, id); n != 0 {
		t.Errorf("artwork rows left: %d", n)
	}
	e.integrity("item removed")
	keep := e.num(`SELECT count(*) FROM artwork`)
	var left []string
	_ = filepath.WalkDir(filepath.Join(e.data, "artwork"), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			left = append(left, p)
		}
		return nil
	})
	if len(left) != 3*keep {
		t.Errorf("artwork files on disk: %v, want the %d of the other movie's %d rows", left, 3*keep, keep)
	}
}

// TestRescanEmptyContainersPruned removes the last episode of a season, the
// last season of a series and the last video of a channel.
func TestRescanEmptyContainersPruned(t *testing.T) {
	e := ttNew(t)
	e.put("tv/S/Season 1/S S01E01.mkv", "a")
	e.put("tv/S/Season 2/S S02E01.mkv", "b")
	e.put("yt/C/x [dQw4w9WgXcQ].mkv", "c")
	// Keepers, so the folders never look unmounted (decision 3).
	e.put("tv/K/K S01E01.mkv", "k")
	e.put("yt/K/k [9bZkp7q19f0].mkv", "k")
	tv := e.mkLib("TV", library.KindShows, "tv")
	yt := e.mkLib("YT", library.KindYouTube, "yt")
	e.scan(tv.ID)
	e.scan(yt.ID)
	e.rm("tv/S/Season 2")
	e.scan(tv.ID)
	e.scan(tv.ID)
	if n := e.num(`SELECT count(*) FROM items WHERE library_id=? AND kind='season'`, tv.ID); n != 2 {
		t.Errorf("seasons = %d, want 2 (S's season 1 and the keeper's)", n)
	}
	e.rm("tv/S")
	e.rm("yt/C")
	e.scan(tv.ID)
	e.scan(tv.ID)
	e.scan(yt.ID)
	e.scan(yt.ID)
	if n := e.num(`SELECT count(*) FROM items`); n != 5 { // the keepers: series, season, episode; channel, video
		t.Errorf("items left: %d, want the 5 of the keepers", n)
	}
	e.integrity("pruned")
	_ = context.Background()
}

// TestRescanMassMissingNeedsForce: when nearly every recorded file of a
// folder vanishes at once, the files are marked missing and reported
// mass_missing, and kept by every later scan; only a forced scan deletes
// them (and the items left empty).
func TestRescanMassMissingNeedsForce(t *testing.T) {
	e := ttNew(t)
	const n = 20 + 1 // the framework's mass_missing floor, plus one
	for i := range n {
		title := fmt.Sprintf("Film %02d (%d)", i, 1960+i)
		e.put("films/"+title+"/"+title+".mkv", title)
	}
	e.put("films/Kept (2001)/Kept (2001).mkv", "kept")
	lib := e.mkLib("Films", library.KindMovies, "films")
	e.scan(lib.ID)
	if got := e.itemCount(lib.ID); got != n+1 {
		t.Fatalf("items = %d, want %d", got, n+1)
	}
	for i := range n {
		e.rm(fmt.Sprintf("films/Film %02d (%d)", i, 1960+i))
	}

	for pass := 1; pass <= 2; pass++ {
		sc := e.scan(lib.ID)
		if !ttReportHas(e.entries(sc.ID), scanfw.CodeMassMissing, "films") {
			t.Errorf("pass %d: no mass_missing entry:\n%s", pass, ttCodes(e.entries(sc.ID)))
		}
		if got := e.num(`SELECT count(*) FROM media_files WHERE missing_since IS NOT NULL`); got != n {
			t.Errorf("pass %d: %d files marked missing, want %d", pass, got, n)
		}
		if got := e.num(`SELECT count(*) FROM media_files`); got != n+1 {
			t.Errorf("pass %d: %d files left, want all %d kept", pass, got, n+1)
		}
		if sc.FilesRemoved != 0 {
			t.Errorf("pass %d: files_removed = %d", pass, sc.FilesRemoved)
		}
	}

	sc, err := e.svc.StartWith(context.Background(), lib.ID, scanfw.StartOptions{Force: true})
	if err != nil {
		t.Fatal(err)
	}
	sc = e.waitScan(sc.ID)
	if sc.State != scanfw.Done {
		t.Fatalf("forced scan %s: %s", sc.State, sc.Error)
	}
	if ttReportHas(e.entries(sc.ID), scanfw.CodeMassMissing, "films") {
		t.Errorf("forced scan still reports mass_missing")
	}
	if sc.FilesRemoved != n {
		t.Errorf("forced scan: files_removed = %d, want %d", sc.FilesRemoved, n)
	}
	if got := e.num(`SELECT count(*) FROM media_files`); got != 1 {
		t.Errorf("%d files left after the forced scan, want 1", got)
	}
	if got := e.itemCount(lib.ID); got != 1 {
		t.Errorf("items = %d after the forced scan, want 1", got)
	}
	e.integrity("after forced scan")
}
