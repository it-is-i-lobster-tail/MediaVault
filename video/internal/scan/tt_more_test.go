package scan

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func (e *ttEnv) mkMultiLib(name, kind string, paths ...string) library.Library {
	e.t.Helper()
	var fs []library.Folder
	for _, p := range paths {
		fs = append(fs, library.Folder{Root: "m", Path: p})
	}
	l, err := librarytest.CreateLibrary(context.Background(), e.st, name, kind, fs)
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func TestMultiFolderLibrary(t *testing.T) {
	e := ttNew(t)
	e.put("f1/Heat (1995)/Heat (1995).mkv", "heat")
	e.put("f2/Alien (1979)/Alien (1979).mkv", "alien")
	lib := e.mkMultiLib("Films", library.KindMovies, "f1", "f2")
	u := e.user("al")
	e.scan(lib.ID)
	heat := e.itemByTitle(lib.ID, "movie", "Heat")
	e.setWatched(u, heat, 3)
	// Moved to the other folder of the same library: same item.
	e.mv("f1/Heat (1995)", "f2/Heat (1995)")
	e.scan(lib.ID)
	if got := e.itemByTitle(lib.ID, "movie", "Heat"); got != heat {
		t.Errorf("heat changed id across folders: %s -> %s", heat, got)
	} else {
		e.wantWatched(u, heat, 3, "moved across folders")
	}
	e.integrity("multi folder")
}

func TestMultiFolderSameRelPathIsMergedWithDistinctVersions(t *testing.T) {
	e := ttNew(t)
	e.put("f1/Heat (1995)/Heat (1995).mkv", "heat in folder one")
	e.put("f2/Heat (1995)/Heat (1995).mkv", "heat in folder two, a different copy")
	e.put("tv1/Show/Season 1/Show S01E01.mkv", "a")
	e.put("tv2/Show/Season 1/Show S01E01.mkv", "bb")
	films := e.mkMultiLib("Films", library.KindMovies, "f1", "f2")
	tv := e.mkMultiLib("TV", library.KindShows, "tv1", "tv2")
	e.scan(films.ID)
	e.scan(tv.ID)
	for _, l := range []library.Library{films, tv} {
		if n := e.num(`SELECT count(*) FROM (SELECT item_id FROM media_files WHERE library_id=? AND item_id IS NOT NULL GROUP BY item_id, version_name, part_index HAVING count(*)>1)`, l.ID); n != 0 {
			t.Errorf("the same item found in two folders of one library has two files with the same version and part (%s library)", l.Name)
		}
	}
}

func TestSubtitleRowsAreStableAcrossRescans(t *testing.T) {
	e := ttNew(t)
	e.put("films/Heat (1995)/Heat (1995).mkv", "heat")
	e.put("films/Heat (1995)/Heat (1995).en.srt", "1")
	e.put("films/Heat (1995)/Heat (1995).fr.srt", "1")
	lib := e.mkLib("Films", library.KindMovies, "films")
	e.scan(lib.ID)
	ids := func() string {
		rows, _ := e.d.Query(`SELECT id FROM subtitles ORDER BY rel_path`)
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			_ = rows.Scan(&s)
			out = append(out, s)
		}
		return strings.Join(out, ",")
	}
	a := ids()
	if strings.Count(a, ",") != 1 {
		t.Fatalf("subtitle ids after the first scan: %q, want two", a)
	}
	e.scan(lib.ID)
	if b := ids(); a != b {
		t.Errorf("a rescan with no change gave the subtitles new ids:\n before %s\n after  %s", a, b)
	}
	// A new sidecar adds a row; the unchanged (media file, path) rows keep
	// their ids.
	e.put("films/Heat (1995)/Heat (1995).de.srt", "1")
	e.scan(lib.ID)
	if b := ids(); !strings.HasSuffix(b, ","+a) || strings.Count(b, ",") != 2 {
		t.Errorf("after adding a German sidecar: ids %s, want a new one followed by the unchanged %s", b, a)
	}
}

// TestEmbeddedTitleSurvivesRescansAndNFOOrder: a film keeps the title of
// its folder over an embedded one (CueMark API note 19), stably across
// rescans; an NFO beats both.
func TestEmbeddedTitleSurvivesRescansAndNFOOrder(t *testing.T) {
	e := ttNew(t)
	e.put("films/Heat (1995)/Heat (1995).mkv", "heat")
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, _ *http.Request, _ worker.ProbeRequest) {
			_ = json.NewEncoder(rw).Encode(worker.ProbeResult{Container: "mkv", DurationMS: 1000,
				Video: []worker.VideoStream{{Codec: "h264"}}, Tags: map[string]string{"title": "Heat Tagged", "date": "1995"}})
		}
	})
	lib := e.mkLib("Films", library.KindMovies, "films")
	e.scan(lib.ID)
	id := e.itemByTitle(lib.ID, "movie", "Heat")
	if id == "" {
		t.Fatalf("folder title not kept: %s", ttKeys(e.ids(lib.ID)))
	}
	for i := 0; i < 2; i++ {
		e.scan(lib.ID)
		if got := e.str(`SELECT title FROM items WHERE id=?`, id); got != "Heat" {
			t.Fatalf("title flapped to %q on rescan %d", got, i)
		}
	}
	e.put("films/Heat (1995)/movie.nfo", `<movie><title>Heat NFO</title></movie>`)
	e.scan(lib.ID)
	if got := e.str(`SELECT title FROM items WHERE id=?`, id); got != "Heat NFO" {
		t.Errorf("NFO did not win over tags: %q", got)
	}
	e.rm("films/Heat (1995)/movie.nfo")
	e.scan(lib.ID)
	if got := e.str(`SELECT title FROM items WHERE id=?`, id); got != "Heat" {
		t.Errorf("title after removing the NFO = %q, want the folder's", got)
	}
	e.integrity("tags")
}

func TestFailedProbeFileComesBackWhenItChanges(t *testing.T) {
	e := ttNew(t)
	e.put("films/Heat (1995)/Heat (1995).mkv", "partial")
	broken := true
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			if broken {
				ttErr(rw, 422, worker.CodeFailed, "moov atom not found")
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	lib := e.mkLib("Films", library.KindMovies, "films")
	e.scan(lib.ID)
	if e.itemCount(lib.ID) != 0 {
		t.Fatalf("a never-readable file produced an item")
	}
	broken = false
	e.scan(lib.ID) // unchanged: stays held, by design
	if e.itemCount(lib.ID) != 0 {
		t.Logf("INFO: an unchanged file whose probe failed is retried on the next scan")
	} else {
		t.Logf("INFO: an unchanged file whose probe failed stays out of the library until its size or mtime changes (a transient worker failure is therefore permanent for that file)")
	}
	e.put("films/Heat (1995)/Heat (1995).mkv", "complete copy of the movie")
	e.touch("films/Heat (1995)/Heat (1995).mkv", time.Now().Add(time.Hour))
	e.scan(lib.ID)
	if e.itemCount(lib.ID) != 1 {
		t.Errorf("a changed file did not come back: items = %d", e.itemCount(lib.ID))
	}
	e.integrity("failed probe recovered")
}

func TestShowExtrasKeepIdentityOnSeriesRename(t *testing.T) {
	s := newShowEnv(t)
	extra := s.str(`SELECT id FROM items WHERE kind='extra'`)
	if extra == "" {
		t.Fatal("no extra")
	}
	s.setWatched(s.user, extra, 8)
	s.mv("tv/Show (2010)", "tv/Show Renamed (2010)")
	s.scan(s.lib.ID)
	if got := s.str(`SELECT id FROM items WHERE kind='extra'`); got != extra {
		t.Errorf("series extra changed id on series rename: %s -> %s", extra, got)
	} else {
		s.wantWatched(s.user, extra, 8, "series extra")
	}
	s.integrity("extras rename")
}

// TestSeriesRenamedWhileAnEpisodeIsReplaced: two changes in one scan. The
// series is kept (most of its files are recognised) but the replaced episode
// has neither its old path nor its old inode, so it cannot be matched.
func TestSeriesRenamedWhileAnEpisodeIsReplaced(t *testing.T) {
	s := newShowEnv(t)
	e1 := s.eps["s1e1"]
	s.mv("tv/Show (2010)", "tv/Show Renamed (2010)")
	// Create the new file before removing the old one so the inode cannot be reused.
	s.put("tv/Show Renamed (2010)/Season 01/Show - S01E01 - upgraded.mkv", "a brand new upgraded file")
	s.rm("tv/Show Renamed (2010)/Season 01/Show - S01E01.mkv")
	s.scan(s.lib.ID)
	q := `SELECT count(*) FROM items WHERE kind='episode' AND season_number=1 AND index_number=1 AND series_id IN (SELECT id FROM items WHERE kind='series' AND title<>'Other')`
	if n := s.num(q); n != 1 {
		t.Logf("INFO: right after the scan the season holds %d items for S01E01 (the old one waits for its missing file to age out)", n)
	}
	s.scan(s.lib.ID)
	s.scan(s.lib.ID)
	if n := s.num(q); n != 1 {
		t.Fatalf("S01E01 items = %d after settling", n)
	}
	if got := s.str(`SELECT id FROM items WHERE kind='episode' AND season_number=1 AND index_number=1 AND series_id IN (SELECT id FROM items WHERE kind='series' AND title<>'Other')`); got != e1 {
		t.Fatalf("renaming a series folder in the same scan that replaces one of its episode files lost that episode's item id %s (new id %s)", e1, got)
	}
	s.wantWatched(s.user, e1, 777, "replaced episode in renamed series")
	s.integrity("rename + replace")
}
