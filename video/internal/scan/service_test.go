package scan

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// fakeWorker answers probes and image requests without ffmpeg. busy makes
// the first n requests answer busy; fail makes every probe of a path with
// "broken" in it a file error.
type fakeWorker struct {
	busy      atomic.Int64
	probes    atomic.Int64
	images    atomic.Int64
	keyframes atomic.Int64
}

func (f *fakeWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if f.busy.Add(-1) >= 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(worker.ErrorBody{Code: worker.CodeBusy, Message: "busy"})
		return
	}
	switch r.URL.Path {
	case worker.PathProbe:
		f.probes.Add(1)
		var req worker.ProbeRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(req.Path, "broken") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(worker.ErrorBody{Code: worker.CodeUnsupported, Message: "not media"})
			return
		}
		_ = json.NewEncoder(w).Encode(worker.ProbeResult{Container: "mkv", DurationMS: 60000,
			Video: []worker.VideoStream{{Codec: "h264", Width: 640, Height: 360}},
			Tags:  map[string]string{"title": "Tagged Title"}})
	case worker.PathKeyframes:
		f.keyframes.Add(1)
		var req worker.KeyframesRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		if strings.Contains(strings.ToLower(req.Path), "nokf") {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(worker.ErrorBody{Code: worker.CodeUnsupported, Message: "no keyframes"})
			return
		}
		_ = json.NewEncoder(w).Encode(worker.KeyframesResult{TimesMS: []int64{0, 2000, 4000}, DurationMS: 60000})
	case worker.PathImage:
		f.images.Add(1)
		var req worker.ImageRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		res := worker.ImageResult{SourceWidth: 2000, SourceHeight: 1000}
		for _, wd := range req.Widths {
			res.Images = append(res.Images, worker.Image{Width: wd, Height: wd / 2, JPEG: ttJPEGSized(wd, wd/2, "jpeg "+req.Path)})
		}
		_ = json.NewEncoder(w).Encode(res)
	}
}

type svcEnv struct {
	db          *sql.DB
	media, data string
	st          *library.Store
	svc         *Service
	fw          *fakeWorker
	hs          *httptest.Server
}

func newSvcEnv(t *testing.T) *svcEnv {
	t.Helper()
	d, st, _ := librarytest.Open(t)
	e := &svcEnv{db: d, media: t.TempDir(), data: t.TempDir(), st: st, fw: &fakeWorker{}}
	e.hs = httptest.NewServer(e.fw)
	t.Cleanup(e.hs.Close)
	svc, err := New(Deps{Store: st, Worker: worker.NewClient(e.hs.URL, nil), Roots: map[string]string{"m": e.media},
		DataDir: e.data, Logger: slog.New(slog.DiscardHandler), RetryBase: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close(context.Background()) })
	e.svc = svc
	return e
}

func (e *svcEnv) write(t *testing.T, rel, content string) {
	t.Helper()
	p := filepath.Join(e.media, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e *svcEnv) scan(t *testing.T, libID string) library.Scan {
	t.Helper()
	ctx := context.Background()
	sc, err := e.svc.Start(ctx, libID)
	if err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := e.svc.Wait(wctx, sc.ID); err != nil {
		t.Fatal(err)
	}
	got, err := e.st.GetScan(ctx, sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func (e *svcEnv) report(t *testing.T, scanID string) []string {
	t.Helper()
	p, err := e.st.ListScanEntries(context.Background(), scanID, "", library.Page{Limit: 200})
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range p.Entries {
		out = append(out, x.Code+" "+x.RelPath)
	}
	return out
}

func TestServiceScanWithFakeWorker(t *testing.T) {
	e := newSvcEnv(t)
	ctx := context.Background()
	e.write(t, "films/Heat (1995)/Heat (1995).mkv", "video")
	e.write(t, "films/Heat (1995)/poster.jpg", "img")
	e.write(t, "films/Plain (2001)/Plain (2001).mkv", "video")
	e.write(t, "films/Broken (2002)/broken.mkv", "video")
	e.write(t, "films/Empty (2003)/Empty (2003).mkv", "")
	e.write(t, "films/Hidden/.nomedia", "")
	e.write(t, "films/Hidden/Secret (2004).mkv", "video")
	e.write(t, "outside/Elsewhere (2005).mkv", "video")
	if err := os.Symlink(filepath.Join(e.media, "outside"), filepath.Join(e.media, "films", "Linked Dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(e.media, "outside", "Elsewhere (2005).mkv"), filepath.Join(e.media, "films", "Escape (2005).mkv")); err != nil {
		t.Fatal(err)
	}
	lib, err := e.st.CreateLibrary(ctx, "Films", library.KindMovies, []library.Folder{{Root: "m", Path: "films"}})
	if err != nil {
		t.Fatal(err)
	}
	e.fw.busy.Store(2) // the first requests are refused; the scan retries
	sc := e.scan(t, lib.ID)
	if sc.State != library.ScanDone {
		t.Fatalf("scan: %s %s", sc.State, sc.Error)
	}
	rep := strings.Join(e.report(t, sc.ID), "\n")
	for _, want := range []string{
		"probe_failed m:films/Broken (2002)/broken.mkv",
		"empty_or_corrupt_file m:films/Empty (2003)/Empty (2003).mkv",
		"skipped_ignored_dir m:films/Hidden",
		"symlink_skipped m:films/Linked Dir",
		"symlink_skipped m:films/Escape (2005).mkv",
	} {
		if !strings.Contains(rep, want) {
			t.Errorf("report lacks %q:\n%s", want, rep)
		}
	}
	page, err := e.st.ListItems(ctx, library.SystemAccess, library.ItemFilter{LibraryID: lib.ID}, library.Page{})
	if err != nil {
		t.Fatal(err)
	}
	var titles []string
	for _, it := range page.Items {
		titles = append(titles, it.Title)
	}
	// Films keep the titles of their names: an embedded title is often a
	// release group's text.
	if len(titles) != 2 || strings.Contains(strings.Join(titles, "|"), "Tagged Title") {
		t.Errorf("items = %v", titles)
	}
	// Broken's item is created and removed again within this scan: counted
	// in neither (counters are the scan's net effect).
	if sc.ItemsAdded != 2 || sc.ItemsRemoved != 0 {
		t.Errorf("counters %+v", sc.ScanCounters)
	}

	// A rescan probes nothing, makes no images, keeps the broken file out.
	p0, i0 := e.fw.probes.Load(), e.fw.images.Load()
	sc = e.scan(t, lib.ID)
	if sc.State != library.ScanDone || e.fw.probes.Load() != p0 || e.fw.images.Load() != i0 {
		t.Errorf("rescan: %s, %d probes, %d images", sc.State, e.fw.probes.Load()-p0, e.fw.images.Load()-i0)
	}
	if sc.ItemsAdded != 0 || sc.FilesAdded != 0 || sc.FilesChanged != 0 {
		t.Errorf("rescan counters %+v", sc.ScanCounters)
	}
	if !strings.Contains(strings.Join(e.report(t, sc.ID), "\n"), "probe_failed m:films/Broken (2002)/broken.mkv") {
		t.Errorf("held file not reported again")
	}
	page, _ = e.st.ListItems(ctx, library.SystemAccess, library.ItemFilter{LibraryID: lib.ID}, library.Page{})
	if len(page.Items) != 2 {
		t.Errorf("rescan items = %d", len(page.Items))
	}
}

func TestServiceWorkerUnreachable(t *testing.T) {
	e := newSvcEnv(t)
	ctx := context.Background()
	e.write(t, "films/Heat (1995)/Heat (1995).mkv", "video")
	lib, err := e.st.CreateLibrary(ctx, "Films", library.KindMovies, []library.Folder{{Root: "m", Path: "films"}})
	if err != nil {
		t.Fatal(err)
	}
	e.hs.Close()
	sc := e.scan(t, lib.ID)
	if sc.State != library.ScanFailed || !strings.Contains(sc.Error, "media worker unreachable") {
		t.Fatalf("scan: %s %q", sc.State, sc.Error)
	}
	// What was done before the worker was needed stays.
	page, _ := e.st.ListItems(ctx, library.SystemAccess, library.ItemFilter{LibraryID: lib.ID}, library.Page{})
	if len(page.Items) != 1 {
		t.Errorf("items = %d", len(page.Items))
	}
}

func TestServiceStartErrors(t *testing.T) {
	e := newSvcEnv(t)
	if _, err := e.svc.Start(context.Background(), "00000000-0000-4000-8000-000000000000"); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("unknown library: %v", err)
	}
	if err := e.svc.Cancel(context.Background(), "00000000-0000-4000-8000-000000000000"); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("unknown scan: %v", err)
	}
}

func TestServiceUnavailableFolderKeepsFiles(t *testing.T) {
	e := newSvcEnv(t)
	ctx := context.Background()
	e.write(t, "films/Heat (1995)/Heat (1995).mkv", "video")
	lib, err := e.st.CreateLibrary(ctx, "Films", library.KindMovies, []library.Folder{{Root: "m", Path: "films"}})
	if err != nil {
		t.Fatal(err)
	}
	if sc := e.scan(t, lib.ID); sc.State != library.ScanDone {
		t.Fatal(sc.Error)
	}
	if err := os.Rename(filepath.Join(e.media, "films"), filepath.Join(e.media, "gone")); err != nil {
		t.Fatal(err)
	}
	sc := e.scan(t, lib.ID)
	if !strings.Contains(strings.Join(e.report(t, sc.ID), "\n"), "folder_unavailable m:films") {
		t.Errorf("unavailable folder not reported")
	}
	files, _ := e.st.KnownFiles(ctx, lib.Folders[0].ID)
	if len(files) != 1 || files[0].MissingSince != nil {
		t.Errorf("files of an unavailable folder were touched: %+v", files)
	}
}

func TestWalkLimits(t *testing.T) {
	dir := t.TempDir()
	deep := dir
	for range maxDepth + 2 {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "x.mkv"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.mkv"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rep := &Report{}
	tree, stats, err := walkTree(context.Background(), root, rep)
	if err != nil {
		t.Fatal(err)
	}
	if stats.videos != 1 || len(tree.Files) != 1 {
		t.Errorf("videos = %d", stats.videos)
	}
	if !strings.Contains(strings.Join(codes(rep), "\n"), CodeTooDeep) {
		t.Errorf("too_deep not reported: %v", codes(rep))
	}
}

// TestServiceKeyframeIndex: the scan builds each probed file's keyframe
// index outside its write transactions; a failure is a report entry, not a
// scan failure; an unchanged file is not indexed again, a changed one is.
func TestServiceKeyframeIndex(t *testing.T) {
	e := newSvcEnv(t)
	ctx := context.Background()
	e.write(t, "films/Heat (1995)/Heat (1995).mkv", "video")
	e.write(t, "films/Nokf (2001)/Nokf (2001).mkv", "video")
	lib, err := e.st.CreateLibrary(ctx, "Films", library.KindMovies, []library.Folder{{Root: "m", Path: "films"}})
	if err != nil {
		t.Fatal(err)
	}
	sc := e.scan(t, lib.ID)
	if sc.State != library.ScanDone {
		t.Fatalf("scan: %s %s", sc.State, sc.Error)
	}
	if n := e.fw.keyframes.Load(); n != 2 {
		t.Fatalf("%d keyframe requests, want 2", n)
	}
	rep := strings.Join(e.report(t, sc.ID), "\n")
	if !strings.Contains(rep, CodeKeyframesFailed+" m:films/Nokf (2001)/Nokf (2001).mkv") || strings.Contains(rep, CodeKeyframesFailed+" m:films/Heat") {
		t.Fatalf("report:\n%s", rep)
	}
	page, err := e.st.ListItems(ctx, library.SystemAccess, library.ItemFilter{LibraryID: lib.ID}, library.Page{})
	if err != nil || len(page.Items) != 2 {
		t.Fatalf("a keyframe failure cost an item: %d items (%v)", len(page.Items), err)
	}
	heat := mediaFileID(t, e, "Heat (1995)/Heat (1995).mkv")
	idx, ok, err := e.st.Keyframes(ctx, heat, 0)
	if !ok || err != nil || len(idx.TimesMS) != 3 || idx.DurationMs != 60000 || idx.Size != int64(len("video")) {
		t.Fatalf("stored index %+v %v %v", idx, ok, err)
	}
	// Unchanged: no new keyframe request.
	e.scan(t, lib.ID)
	if n := e.fw.keyframes.Load(); n != 2 {
		t.Fatalf("%d keyframe requests after an unchanged rescan, want 2", n)
	}
	// Changed: probed and indexed again.
	e.write(t, "films/Heat (1995)/Heat (1995).mkv", "a longer video")
	e.scan(t, lib.ID)
	if n := e.fw.keyframes.Load(); n != 3 {
		t.Fatalf("%d keyframe requests after a change, want 3", n)
	}
	if idx, _, _ := e.st.Keyframes(ctx, heat, 0); idx.Size != int64(len("a longer video")) {
		t.Fatalf("index not rebuilt for the changed file: %+v", idx)
	}
	// An unchanged file's index from before byte counts (gop_bytes NULL)
	// is rebuilt by the next scan, once.
	if _, err := e.db.Exec(`UPDATE media_keyframes SET gop_bytes = NULL WHERE media_file_id = ?`, heat); err != nil {
		t.Fatal(err)
	}
	e.scan(t, lib.ID)
	if n := e.fw.keyframes.Load(); n != 4 {
		t.Fatalf("%d keyframe requests after a scan with an index without bytes, want 4", n)
	}
	if idx, _, _ := e.st.Keyframes(ctx, heat, 0); idx.GOPBytes == nil {
		t.Fatal("index without bytes not rebuilt")
	}
	e.scan(t, lib.ID)
	if n := e.fw.keyframes.Load(); n != 4 {
		t.Fatalf("%d keyframe requests after another scan, want 4", n)
	}
}

// mediaFileID finds a media file by its path in the library folder.
func mediaFileID(t *testing.T, e *svcEnv, rel string) string {
	t.Helper()
	var id string
	if err := e.db.QueryRow(`SELECT id FROM media_files WHERE rel_path = ?`, rel).Scan(&id); err != nil {
		t.Fatalf("media file %s: %v", rel, err)
	}
	return id
}
