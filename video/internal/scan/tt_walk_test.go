package scan

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// dumpHas reports whether any value of any table (shadow tables included)
// contains needle.
func (e *ttEnv) dumpHas(needle string) (table string, found bool) {
	e.t.Helper()
	rows, err := e.d.Query(`SELECT name FROM sqlite_master WHERE type='table'`)
	if err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	rows.Close()
	for _, n := range names {
		r, err := e.d.Query(`SELECT * FROM "` + n + `"`)
		if err != nil {
			continue
		}
		cols, _ := r.Columns()
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if r.Scan(ptrs...) != nil {
				continue
			}
			for _, v := range vals {
				var s string
				switch x := v.(type) {
				case []byte:
					s = string(x)
				case string:
					s = x
				}
				if strings.Contains(s, needle) {
					r.Close()
					return n, true
				}
			}
		}
		r.Close()
	}
	return "", false
}

func ttSymlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestWalkSymlinksNeverEscape(t *testing.T) {
	e := ttNew(t)
	const canary = "CANARY-OUTSIDE-SECRET-7731"
	e.put("films/Real (2000)/Real (2000).mkv", "real")
	e.put("outside/Out (2001)/Out (2001).mkv", "outside video")
	e.put("outside/Out (2001)/movie.nfo", "<movie><title>"+canary+"</title></movie>")
	e.put("secret/secret.txt", canary)
	ttSymlink(t, "../outside/Out (2001)/Out (2001).mkv", e.abs("films/LinkOutFile (2002).mkv"))
	ttSymlink(t, "../outside", e.abs("films/LinkOutDir"))
	ttSymlink(t, "/etc/passwd", e.abs("films/AbsLink (2003).mkv"))
	ttSymlink(t, "/", e.abs("films/RootLink"))
	ttSymlink(t, "does-not-exist.mkv", e.abs("films/Dangling (2004).mkv"))
	ttSymlink(t, "..", e.abs("films/Cycle"))
	ttSymlink(t, "../", e.abs("films/Real (2000)/Up"))
	ttSymlink(t, "Loop2 (2005).mkv", e.abs("films/Loop1 (2005).mkv"))
	ttSymlink(t, "Loop1 (2005).mkv", e.abs("films/Loop2 (2005).mkv"))
	ttSymlink(t, "../../outside/Out (2001)/movie.nfo", e.abs("films/Real (2000)/movie.nfo"))
	ttSymlink(t, "/etc/passwd", e.abs("films/Real (2000)/Real (2000).info.json"))
	ttSymlink(t, "../secret/secret.txt", e.abs("films/Real (2000)/Real (2000).nfo"))
	ttSymlink(t, "../outside/Out (2001)/Out (2001).mkv", e.abs("films/Real (2000)/poster.jpg"))
	lib := e.mkLib("Films", library.KindMovies, "films")
	sc := e.scan(lib.ID)
	if n := e.itemCount(lib.ID); n != 1 {
		t.Errorf("items = %d, want only Real (2000)", n)
	}
	for _, p := range e.w.probed() {
		if !strings.HasPrefix(p, "films/Real") {
			t.Errorf("worker was asked about %q", p)
		}
	}
	for _, p := range e.w.imaged() {
		if !strings.HasPrefix(p.Path, "films/Real") {
			t.Errorf("worker was asked for an image of %q", p.Path)
		}
	}
	if tb, found := e.dumpHas(canary); found {
		t.Errorf("content from outside the library reached the database (%s)", tb)
	}
	ent := e.entries(sc.ID)
	for _, rel := range []string{"films/LinkOutFile (2002).mkv", "films/LinkOutDir", "films/AbsLink (2003).mkv", "films/Dangling (2004).mkv", "films/Cycle", "films/RootLink", "films/Loop1 (2005).mkv"} {
		if !ttReportHas(ent, CodeSymlinkSkipped, rel) {
			t.Errorf("no symlink_skipped entry for %s:\n%s", rel, ttCodes(ent))
		}
	}
	e.integrity("symlinks")
}

func TestWalkLibraryFolderIsSymlink(t *testing.T) {
	e := ttNew(t)
	e.put("real/Heat (1995)/Heat (1995).mkv", "heat")
	ttSymlink(t, "real", e.abs("inside"))
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "Out (2001).mkv"), []byte("o"), 0o644); err != nil {
		t.Fatal(err)
	}
	ttSymlink(t, outside, e.abs("escape"))

	inside := e.mkLibNoMkdir("Inside", library.KindMovies, "inside")
	esc := e.mkLibNoMkdir("Escape", library.KindMovies, "escape")
	sc := e.scan(inside.ID)
	t.Logf("INFO: a library folder that is a symlink to a folder inside the media root scans as: %d items", e.itemCount(inside.ID))
	_ = sc
	sc = e.scan(esc.ID)
	if n := e.itemCount(esc.ID); n != 0 {
		t.Errorf("a library folder symlinked outside the media root yielded %d items", n)
	}
	if !ttReportHas(e.entries(sc.ID), CodeFolderUnavailable, "escape") {
		t.Errorf("no folder_unavailable entry:\n%s", ttCodes(e.entries(sc.ID)))
	}
	for _, p := range e.w.probed() {
		if strings.Contains(p, "Out (2001)") {
			t.Errorf("worker asked about %q", p)
		}
	}
}

func (e *ttEnv) mkLibNoMkdir(name, kind, path string) library.Library {
	e.t.Helper()
	l, err := e.st.CreateLibrary(context.Background(), name, kind, []library.Folder{{Root: "m", Path: path}})
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func TestWalkHardLinksAndLinkedFiles(t *testing.T) {
	e := ttNew(t)
	e.put("films/Heat (1995)/Heat (1995).mkv", "heat video")
	if err := os.Link(e.abs("films/Heat (1995)/Heat (1995).mkv"), e.abs("films/Copy (2000)/Heat Copy (2000).mkv")); err != nil {
		if os.MkdirAll(e.abs("films/Copy (2000)"), 0o755) == nil {
			err = os.Link(e.abs("films/Heat (1995)/Heat (1995).mkv"), e.abs("films/Copy (2000)/Heat Copy (2000).mkv"))
		}
		if err != nil {
			t.Skipf("hard links unsupported: %v", err)
		}
	}
	// A symlink to a regular file inside the folder is followed.
	ttSymlink(t, "Heat (1995)/Heat (1995).mkv", e.abs("films/Linked (2010).mkv"))
	lib := e.mkLib("Films", library.KindMovies, "films")
	u := e.user("al")
	e.scan(lib.ID)
	keys := e.num(`SELECT count(DISTINCT file_key) FROM media_files`)
	files := e.num(`SELECT count(*) FROM media_files`)
	t.Logf("INFO: %d paths of one inode were recorded as %d media_files with %d distinct file_key(s), %d items", 3, files, keys, e.itemCount(lib.ID))
	if files != 3 {
		t.Errorf("media files = %d, want 3 (one per path)", files)
	}
	e.integrity("hard links")
	heat := e.itemByTitle(lib.ID, "movie", "Heat")
	copyID := e.itemOfFile("Copy (2000)/Heat Copy (2000).mkv")
	if heat == "" || copyID == "" {
		t.Fatalf("heat %q copy %q", heat, copyID)
	}
	e.setWatched(u, heat, 9)
	e.setWatched(u, copyID, 10)
	// Renaming one name of the shared inode must follow the right item.
	e.mv("films/Copy (2000)/Heat Copy (2000).mkv", "films/Copy (2000)/Heat Duplicate (2000).mkv")
	e.scan(lib.ID)
	if got := e.itemOfFile("Copy (2000)/Heat Duplicate (2000).mkv"); got == "" {
		t.Fatalf("renamed hard link is attached to nothing")
	}
	if e.num(`SELECT count(*) FROM items WHERE id=?`, heat) != 1 {
		t.Errorf("renaming a hard link removed the original's item")
	}
	e.wantWatched(u, heat, 9, "original after hard-link rename")
	if e.num(`SELECT count(*) FROM user_data WHERE item_id=?`, copyID) != 1 {
		t.Errorf("the renamed link lost its watch state: its item %s is gone (have %s)", copyID, ttKeys(e.ids(lib.ID)))
	}
	e.integrity("after hard-link rename")
}

func TestWalkSpecialFiles(t *testing.T) {
	e := ttNew(t)
	e.put("films/Real (2000)/Real (2000).mkv", "real")
	e.put("films/Real (2000)/Real (2000).nfo", "<movie><title>Real</title></movie>")
	dir := e.abs("films/Weird")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "movie.mkv"), 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "Fifo (2001).nfo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "poster.jpg"), 0o644); err != nil {
		t.Fatal(err)
	}
	ttSymlink(t, "movie.mkv", filepath.Join(dir, "Link To Fifo (2002).mkv"))
	sock, err := net.Listen("unix", filepath.Join(dir, "Socket (2003).mkv"))
	if err == nil {
		defer sock.Close()
	}
	if err := syscall.Mknod(filepath.Join(dir, "Dev (2004).mkv"), syscall.S_IFCHR|0o666, int(1<<8|3)); err != nil {
		t.Logf("mknod unavailable (%v); skipping the device node", err)
	}
	if err := syscall.Mknod(filepath.Join(dir, "Blk (2005).mkv"), syscall.S_IFBLK|0o666, int(7<<8)); err != nil {
		t.Logf("mknod block unavailable (%v)", err)
	}
	lib := e.mkLib("Films", library.KindMovies, "films")
	start := time.Now()
	done := make(chan library.Scan, 1)
	go func() { done <- e.startWait(lib.ID) }()
	select {
	case sc := <-done:
		if sc.State != library.ScanDone {
			t.Errorf("scan %s: %s", sc.State, sc.Error)
		}
	case <-time.After(30 * time.Second):
		t.Fatalf("scan blocked on a special file")
	}
	t.Logf("scan with special files took %v", time.Since(start).Round(time.Millisecond))
	if n := e.itemCount(lib.ID); n != 1 {
		t.Errorf("items = %d, want 1", n)
	}
	if n := e.num(`SELECT count(*) FROM media_files WHERE rel_path LIKE 'Weird/%'`); n != 0 {
		t.Errorf("%d special files were recorded as media files", n)
	}
	for _, p := range e.w.probed() {
		if strings.Contains(p, "Weird") {
			t.Errorf("worker asked to probe %q", p)
		}
	}
	e.integrity("special files")
}

// TestSidecarFIFOSwap: a sidecar that is a regular file at walk time and a
// FIFO when the classifier reads it must not hang the scan.
func TestSidecarFIFOSwap(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "movie.nfo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	res := make(chan error, 1)
	go func() {
		_, err := rootSidecars{root: root}.Read("movie.nfo", 1<<20)
		res <- err
	}()
	select {
	case err := <-res:
		if err == nil {
			t.Errorf("read of a FIFO succeeded")
		}
	case <-time.After(2 * time.Second):
		// Unblock the reader so the goroutine ends, then fail.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		<-res
		t.Error("rootSidecars.Read blocked on a FIFO")
	}
}

func TestWalkNames(t *testing.T) {
	e := ttNew(t)
	type nm struct{ dir, file string }
	long := strings.Repeat("L", 240)
	names := []nm{
		{"n1", "New\nLine (2010).mkv"},
		{"n2", "Tab\tName (2011).mkv"},
		{"n3", "Bell\x07 (2012).mkv"},
		{"n4", "Bad\xff\xfe (2013).mkv"},
		{"n5", "-leading dash (2014).mkv"},
		{"n6", long + " (2015).mkv"},
		{"n7", "Trailing space (2016) .mkv"},
		{"n8", "Trailing dots (2017)...mkv"},
		{"n9", "emoji \U0001F600 (2018).mkv"},
		{"n10", "Quote\"Name' (2019).mkv"},
		{"n11", "back\\slash (2020).mkv"},
		{"n12", "percent %s %d %x (2021).mkv"},
		{"n13", "semi;colon&amp (2022).mkv"},
		{"n14", "Zero\u200bWidth (2023).mkv"},
		{"n15", "RTL \u202e (2024).mkv"},
		{"n16 ", "In trailing space dir (2025).mkv"},
		{"n17.", "In dotted dir (2026).mkv"},
		{"nfc", "Caf\u00e9 (2027).mkv"},
		{"nfd", "Cafe\u0301 (2028).mkv"},
		{"cs", "Case (2029).mkv"},
		{"cs", "CASE (2029).mkv"},
		{"cs", "case (2029).mkv"},
		{"-dash dir", "x (2030).mkv"},
		{"nul\x01dir", "ctl dir (2031).mkv"},
	}
	// The file system decides which of these names can exist side by side:
	// APFS refuses names that are not UTF-8 (EILSEQ) and, by default, treats
	// names differing only in case as one. A name the file system cannot hold
	// is dropped from the expectations; every name that is on disk must be
	// scanned exactly as it is written there.
	var kept []nm
	for _, n := range names {
		p := e.abs("films/" + n.dir + "/" + n.file)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			if errors.Is(err, syscall.EILSEQ) {
				t.Logf("file system refuses directory name %q: %v", n.dir, err)
				continue
			}
			t.Fatalf("%q: %v", n.dir, err)
		}
		if _, err := os.Lstat(p); err == nil {
			t.Logf("file system folds %q onto an existing name", n.file)
			continue
		}
		if err := os.WriteFile(p, []byte(n.file), 0o644); err != nil {
			if errors.Is(err, syscall.EILSEQ) {
				t.Logf("file system refuses file name %q: %v", n.file, err)
				continue
			}
			t.Fatalf("%q: %v", n.file, err)
		}
		kept = append(kept, n)
	}
	names = kept
	lib := e.mkLib("Films", library.KindMovies, "films")
	sc := e.scan(lib.ID)
	if sc.FilesSeen != int64(len(names)) {
		t.Errorf("files seen = %d, want %d", sc.FilesSeen, len(names))
	}
	ent := e.entries(sc.ID)
	for _, n := range names {
		rel := n.dir + "/" + n.file
		if !utf8.ValidString(rel) {
			// Decision 9: a name that is not UTF-8 is reported once and
			// skipped (the worker protocol is JSON, so it could never be
			// opened by name).
			if !ttReportHas(ent, CodeInvalidName, "films/"+strings.ToValidUTF8(rel, "\uFFFD")) {
				t.Errorf("no invalid_name entry for %q:\n%s", rel, ttCodes(ent))
			}
			if n := e.num(`SELECT count(*) FROM media_files WHERE rel_path=?`, rel); n != 0 {
				t.Errorf("invalid name %q recorded as a media file", rel)
			}
			continue
		}
		if id := e.itemOfFile(rel); id == "" {
			t.Errorf("file %q has no item (probe error: %q)", rel, e.str(`SELECT probe_error FROM media_files WHERE rel_path=?`, rel))
		}
	}
	// The worker must be told the path as it is on disk.
	asked := map[string]bool{}
	for _, p := range e.w.probed() {
		asked[p] = true
	}
	for _, n := range names {
		p := "films/" + n.dir + "/" + n.file
		if !asked[p] {
			if !utf8.ValidString(p) {
				continue // skipped, checked above
			}
			t.Errorf("worker was not asked for the exact path %q", p)
		}
	}
	e.integrity("names")
}

func ttDeepTree(t *testing.T, levels int, seg string) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	rel := ""
	for i := 1; i <= levels; i++ {
		if rel == "" {
			rel = seg
		} else {
			rel += "/" + seg
		}
		if err := root.Mkdir(rel, 0o755); err != nil {
			t.Fatalf("mkdir depth %d: %v", i, err)
		}
		f, err := root.Create(rel + "/v.mkv")
		if err != nil {
			t.Fatalf("create depth %d: %v", i, err)
		}
		f.WriteString("v")
		f.Close()
	}
	return root, dir
}

func TestWalkDepthLimit(t *testing.T) {
	root, _ := ttDeepTree(t, maxDepth+8, "d")
	rep := &Report{}
	tree, stats, err := walkTree(context.Background(), root, rep)
	if err != nil {
		t.Fatal(err)
	}
	got := len(ttVideos(tree))
	if got != maxDepth {
		t.Errorf("videos found = %d, want %d (depths 1..%d)", got, maxDepth, maxDepth)
	}
	if stats.videos != got {
		t.Errorf("stats.videos %d != tree videos %d", stats.videos, got)
	}
	found := false
	for _, x := range rep.Entries() {
		found = found || x.Code == CodeTooDeep
	}
	if !found {
		t.Errorf("too_deep not reported for the folders below depth %d", maxDepth)
	}
}

func TestWalkPathLongerThanPathMax(t *testing.T) {
	const levels = 25
	root, _ := ttDeepTree(t, levels, strings.Repeat("d", 200)) // 25 x 201 = 5 KB
	rep := &Report{}
	tree, _, err := walkTree(context.Background(), root, rep)
	if err != nil {
		t.Fatal(err)
	}
	got := len(ttVideos(tree))
	if got != levels && len(rep.Entries()) == 0 {
		t.Errorf("%d of %d videos below a path longer than PATH_MAX were silently skipped with no report entry", levels-got, levels)
	}
}

func TestWalkDepth40ThroughService(t *testing.T) {
	e := ttNew(t)
	p := "films"
	for i := 1; i <= 40; i++ {
		p += "/d" + fmt.Sprint(i)
	}
	e.put(p+"/Deep (2000).mkv", "deep")
	e.put("films/Shallow (2001)/Shallow (2001).mkv", "s")
	lib := e.mkLib("Films", library.KindMovies, "films")
	sc := e.scan(lib.ID)
	if n := e.itemCount(lib.ID); n != 1 {
		t.Errorf("items = %d", n)
	}
	ent := e.entries(sc.ID)
	if !ttReportHas(ent, CodeTooDeep, "") {
		t.Errorf("deep file not reported:\n%s", ttCodes(ent))
	}
	if sc.FilesSeen != 1 {
		t.Logf("INFO: files_seen = %d; a video below the depth limit is not counted as seen", sc.FilesSeen)
	}
}

func TestWalkHugeDirectory(t *testing.T) {
	if testing.Short() {
		t.Skip("creates 25k files")
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// The real cap is 100,000 entries; the test lowers it to keep the file
	// count down.
	old := maxDirEntries
	maxDirEntries = 20000
	t.Cleanup(func() { maxDirEntries = old })
	mk := func(prefix string, n int) {
		for i := 0; i < n; i++ {
			f, err := root.Create(fmt.Sprintf("%s%05d.mkv", prefix, i))
			if err != nil {
				t.Fatal(err)
			}
			f.WriteString("v")
			f.Close()
		}
	}
	mk("f", 19900)
	rep := &Report{}
	tree1, _, err := walkTree(context.Background(), root, rep)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tree1.Files); n != 19900 {
		t.Fatalf("first walk found %d of 19900", n)
	}
	mk("g", 5100) // 25,000 entries now
	rep = &Report{}
	start := time.Now()
	tree2, stats, err := walkTree(context.Background(), root, rep)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("walk of 25k entries took %v", time.Since(start).Round(time.Millisecond))
	if len(tree2.Files) != maxDirEntries || stats.videos != maxDirEntries {
		t.Errorf("walk kept %d files (stats %d), want the cap %d", len(tree2.Files), stats.videos, maxDirEntries)
	}
	found := false
	for _, x := range rep.Entries() {
		found = found || x.Code == CodeDirTruncated
	}
	if !found {
		t.Errorf("dir_truncated not reported")
	}
	if !stats.underIncomplete("f00001.mkv") {
		t.Errorf("a truncated folder is not marked incomplete: its unlisted files would be marked missing")
	}
	have := map[string]bool{}
	for _, f := range tree2.Files {
		have[f.Name] = true
	}
	lost := 0
	for _, f := range tree1.Files {
		if !have[f.Name] {
			lost++
		}
	}
	// Files dropped by the cut (directory order) are not marked missing:
	// the folder is incomplete, checked above.
	t.Logf("INFO: %d recorded files fell past the cut", lost)
}

func TestWalkIgnoreMarkers(t *testing.T) {
	e := ttNew(t)
	e.put("films/Keep (2000)/Keep (2000).mkv", "k")
	e.put("films/Hidden (2001)/Hidden (2001).mkv", "h")
	e.put("films/Hidden (2001)/.nomedia", "")
	e.put("films/Coll/Deep/Deeper/Buried (2002)/Buried (2002).mkv", "b")
	e.put("films/Coll/Deep/.ignore", "")
	e.put("films/Coll/Sibling (2003)/Sibling (2003).mkv", "s")
	e.put("films/.hidden file (2004).mkv", "x")
	e.put("films/@eaDir/Junk (2005).mkv", "x")
	e.put("films/#recycle/Junk (2006).mkv", "x")
	lib := e.mkLib("Films", library.KindMovies, "films")
	sc := e.scan(lib.ID)
	ids := e.ids(lib.ID)
	if len(ids) != 2 || ids["movie|Keep"] == "" || ids["movie|Sibling"] == "" {
		t.Errorf("items = %s", ttKeys(ids))
	}
	ent := e.entries(sc.ID)
	if !ttReportHas(ent, CodeSkippedIgnoredDir, "films/Hidden (2001)") || !ttReportHas(ent, CodeSkippedIgnoredDir, "films/Coll/Deep") {
		t.Errorf("markers not reported:\n%s", ttCodes(ent))
	}
	if !ttReportHas(ent, CodeSkippedIgnoredDir, "films/Hidden (2001)") {
		t.Errorf("no report for the skipped folder")
	}
	t.Logf("INFO: hidden (dot) files and junk folders such as @eaDir/#recycle are dropped without a report entry; report was:\n%s", ttCodes(ent))

	// A marker in the library folder itself hides everything.
	e.put("films/.ignore", "")
	e.scan(lib.ID)
	sc = e.scan(lib.ID)
	if n := e.itemCount(lib.ID); n != 0 {
		t.Errorf("items after a root marker = %d, want 0 (removed after two scans)", n)
	}
	if !ttReportHas(e.entries(sc.ID), CodeSkippedIgnoredDir, "films") {
		t.Errorf("root marker not reported:\n%s", ttCodes(e.entries(sc.ID)))
	}
	e.integrity("root marker")
}

func TestSidecarCaps(t *testing.T) {
	e := ttNew(t)
	e.putBig("films/Big (2000)/movie.nfo", 64<<20)
	e.put("films/Big (2000)/Big (2000).mkv", "b")
	e.putBig("tube/Chan/x [dQw4w9WgXcQ].info.json", 64<<20)
	e.put("tube/Chan/x [dQw4w9WgXcQ].mkv", "v")
	e.putBig("tube/Chan/Chan.info.json", 64<<20)
	films := e.mkLib("Films", library.KindMovies, "films")
	tube := e.mkLib("Tube", library.KindYouTube, "tube")
	var ms0, ms1 runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms0)
	sc1 := e.scan(films.ID)
	sc2 := e.scan(tube.ID)
	runtime.ReadMemStats(&ms1)
	if d := ms1.TotalAlloc - ms0.TotalAlloc; d > 48<<20 {
		t.Errorf("scanning three 64 MiB sidecars allocated %d MiB; they must not be read", d>>20)
	}
	if !ttReportHas(e.entries(sc1.ID), CodeNFOInvalid, "films/Big (2000)/movie.nfo") {
		t.Errorf("oversized NFO not reported:\n%s", ttCodes(e.entries(sc1.ID)))
	}
	ent := e.entries(sc2.ID)
	if !ttReportHas(ent, CodeInfoJSONInvalid, "tube/Chan/x [dQw4w9WgXcQ].info.json") || !ttReportHas(ent, CodeInfoJSONInvalid, "tube/Chan/Chan.info.json") {
		t.Errorf("oversized info.json not reported:\n%s", ttCodes(ent))
	}
	if e.itemCount(films.ID) != 1 || e.itemCount(tube.ID) != 2 {
		t.Errorf("items: films %d tube %d (name-based fallback expected)", e.itemCount(films.ID), e.itemCount(tube.ID))
	}
	e.integrity("sidecar caps")
}

// TestSidecarNeverLeaks puts a canary outside the media root and links to it
// in every sidecar shape; none of it may reach any table.
func TestSidecarNeverLeaks(t *testing.T) {
	e := ttNew(t)
	const canary = "CANARY-9f3a1c-never-in-db"
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "canary.txt"), []byte("<movie><title>"+canary+"</title><plot>"+canary+"</plot></movie>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "canary.json"), []byte(`{"id":"dQw4w9WgXcQ","title":"`+canary+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	e.put("films/A (2000)/A (2000).mkv", "a")
	e.put("tube/C/x [dQw4w9WgXcQ].mkv", "x")
	ttSymlink(t, filepath.Join(outside, "canary.txt"), e.abs("films/A (2000)/movie.nfo"))
	ttSymlink(t, filepath.Join(outside, "canary.txt"), e.abs("films/A (2000)/A (2000).nfo"))
	ttSymlink(t, "../../../"+filepath.Base(outside)+"/canary.txt", e.abs("films/A (2000)/x.nfo"))
	ttSymlink(t, filepath.Join(outside, "canary.json"), e.abs("tube/C/x [dQw4w9WgXcQ].info.json"))
	ttSymlink(t, filepath.Join(outside, "canary.txt"), e.abs("films/A (2000)/poster.jpg"))
	ttSymlink(t, outside, e.abs("films/A (2000)/Subs"))
	ttSymlink(t, filepath.Join(outside, "canary.txt"), e.abs("films/A (2000)/A (2000).en.srt"))
	films := e.mkLib("Films", library.KindMovies, "films")
	tube := e.mkLib("Tube", library.KindYouTube, "tube")
	e.scan(films.ID)
	e.scan(tube.ID)
	if tb, found := e.dumpHas(canary); found {
		t.Errorf("a file outside the media root leaked into table %s", tb)
	}
	if n := e.num(`SELECT count(*) FROM subtitles`); n != 0 {
		t.Errorf("a symlinked subtitle outside the root was recorded")
	}
	// The same through a whole-root library (path ".").
	e2 := ttNew(t)
	e2.put("A (2000)/A (2000).mkv", "a")
	ttSymlink(t, "/etc/passwd", e2.abs("A (2000)/movie.nfo"))
	l := e2.mkLibNoMkdir("Root", library.KindMovies, ".")
	e2.scan(l.ID)
	if tb, found := e2.dumpHas("root:x:0:0"); found {
		t.Errorf("/etc/passwd leaked into %s", tb)
	}
}

func TestWalkUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission bits do not apply, unreadable paths cannot be tested")
	}
	e := ttNew(t)
	e.put("films/Ok (2000)/Ok (2000).mkv", "k")
	e.put("films/Locked (2001)/Locked (2001).mkv", "l")
	e.put("films/Ok (2000)/movie.nfo", "<movie><title>X</title></movie>")
	e.put("films/NoRead (2002)/NoRead (2002).mkv", "n")
	if err := os.Chmod(e.abs("films/Locked (2001)"), 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(e.abs("films/Ok (2000)/movie.nfo"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(e.abs("films/Locked (2001)"), 0o755) })
	lib := e.mkLib("Films", library.KindMovies, "films")
	sc := e.scan(lib.ID)
	ent := e.entries(sc.ID)
	if !ttReportHas(ent, CodeDirUnreadable, "films/Locked (2001)") {
		t.Errorf("locked folder not reported:\n%s", ttCodes(ent))
	}
	if !ttReportHas(ent, CodeNFOInvalid, "films/Ok (2000)/movie.nfo") {
		t.Errorf("unreadable NFO not reported:\n%s", ttCodes(ent))
	}
	e.integrity("unreadable")
}

// TestWalkEveryFileAccounted drives a real directory of mixed junk through
// the walker and a classifier and applies the vanish invariant to the tree
// the walker produced.
func TestWalkEveryFileAccounted(t *testing.T) {
	for _, kind := range []string{library.KindMovies, library.KindShows, library.KindYouTube} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			names := ttMovieNames
			switch kind {
			case library.KindShows:
				names = ttShowNames
			case library.KindYouTube:
				names = ttChanNames
			}
			total := 0
			for i := 0; i < 60; i++ {
				d := ttDirNames[(i*7)%len(ttDirNames)]
				if i%3 == 0 {
					d = ""
				}
				name := strings.ReplaceAll(names[(i*5)%len(names)], "/", "_")
				name = strings.TrimSpace(name) + fmt.Sprintf(" %d.mkv", i)
				rel := name
				if d != "" {
					if err := root.MkdirAll(d, 0o755); err != nil {
						t.Fatal(err)
					}
					rel = d + "/" + name
				}
				if err := root.WriteFile(rel, []byte("v"), 0o644); err != nil {
					t.Fatal(err)
				}
				total++
			}
			_ = root.WriteFile("zero.mkv", nil, 0o644) // empty: reported
			_ = root.WriteFile("Show sample.mkv", []byte("s"), 0o644)
			rep := &Report{}
			tree, stats, err := walkTree(context.Background(), root, rep)
			if err != nil {
				t.Fatal(err)
			}
			items := ttSafeClassify(t, kind, tree, rootSidecars{root: root}, rep)
			// Files the walker dropped on purpose must have a report entry or
			// an ignored name.
			var missing []string
			inTree := map[string]bool{}
			for _, f := range ttVideos(tree) {
				inTree[f.Rel] = true
			}
			_ = filepath.WalkDir(dir, func(p string, de os.DirEntry, err error) error {
				if err != nil || de.IsDir() || naming.Classify(de.Name()) != naming.ClassVideo {
					return nil
				}
				rel, _ := filepath.Rel(dir, p)
				rel = filepath.ToSlash(rel)
				if !inTree[rel] && !naming.IsIgnoredPath(rel) && !ttReported(rep, rel) {
					missing = append(missing, rel)
				}
				return nil
			})
			sort.Strings(missing)
			if len(missing) > 0 {
				t.Errorf("walker dropped files without a report entry: %v", missing)
			}
			ttCheckPlan(func(f string, a ...any) { t.Errorf(f, a...) }, tree, items, rep)
			if stats.videos < total {
				t.Errorf("walker counted %d videos, created %d", stats.videos, total)
			}
		})
	}
}
