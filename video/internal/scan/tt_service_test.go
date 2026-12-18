package scan

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/naming"
)

// ttGate holds every probe until released and counts arrivals.
type ttGate struct {
	release chan struct{}
	arrived chan string
}

func ttNewGate(e *ttEnv) *ttGate {
	g := &ttGate{release: make(chan struct{}), arrived: make(chan string, 1024)}
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			g.arrived <- req.Path
			select {
			case <-g.release:
			case <-r.Context().Done():
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	return g
}

func (g *ttGate) open() {
	select {
	case <-g.release:
	default:
		close(g.release)
	}
}

func TestServiceOneScanPerLibrary(t *testing.T) {
	e, lib := ttMoviesEnv(t, 3)
	g := ttNewGate(e)
	defer g.open()
	const n = 20
	var wg sync.WaitGroup
	start := make(chan struct{})
	var ok, conflict, other atomic.Int64
	var id atomic.Value
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			sc, err := e.svc.Start(context.Background(), lib.ID)
			switch {
			case err == nil:
				ok.Add(1)
				id.Store(sc.ID)
			case ttConflict(err):
				conflict.Add(1)
			default:
				other.Add(1)
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != n-1 {
		t.Fatalf("ok=%d conflict=%d other=%d", ok.Load(), conflict.Load(), other.Load())
	}
	if c := e.num(`SELECT count(*) FROM scans`); c != 1 {
		t.Errorf("scan rows = %d", c)
	}
	select {
	case <-g.arrived:
	case <-time.After(10 * time.Second):
		t.Fatal("scan never reached the worker")
	}
	// Still busy while running: more Starts conflict, and leave nothing behind.
	for i := 0; i < 5; i++ {
		if _, err := e.svc.Start(context.Background(), lib.ID); !ttConflict(err) {
			t.Errorf("start while running: %v", err)
		}
	}
	g.open()
	if sc := e.waitScan(id.Load().(string)); sc.State != scanfw.Done {
		t.Errorf("state %s %s", sc.State, sc.Error)
	}
	sc := e.scan(lib.ID) // the reservation was released
	if sc.State != scanfw.Done {
		t.Errorf("second scan %s", sc.State)
	}
}

func TestServiceLibrariesScanInParallel(t *testing.T) {
	e := ttNew(t)
	e.put("a/A (2000)/A (2000).mkv", "a")
	e.put("b/B (2001)/B (2001).mkv", "b")
	la := e.mkLib("A", library.KindMovies, "a")
	lb := e.mkLib("B", library.KindMovies, "b")
	g := ttNewGate(e)
	defer g.open()
	sa, err := e.svc.Start(context.Background(), la.ID)
	if err != nil {
		t.Fatal(err)
	}
	sb, err := e.svc.Start(context.Background(), lb.ID)
	if err != nil {
		t.Fatalf("a scan of another library was refused: %v", err)
	}
	seen := map[string]bool{}
	for len(seen) < 2 {
		select {
		case p := <-g.arrived:
			seen[p] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("only %v reached the worker while both were held: libraries are not scanned in parallel", seen)
		}
	}
	g.open()
	if e.waitScan(sa.ID).State != scanfw.Done || e.waitScan(sb.ID).State != scanfw.Done {
		t.Errorf("scans did not finish")
	}
	e.integrity("parallel")
}

func TestServiceCancelSemantics(t *testing.T) {
	e, lib := ttMoviesEnv(t, 2)
	ctx := context.Background()
	for _, bad := range []string{"", "nope", "00000000-0000-4000-8000-000000000000", "../../etc/passwd", "' OR 1=1 --"} {
		if err := e.svc.Cancel(ctx, bad); !errors.Is(err, library.ErrNotFound) {
			t.Errorf("Cancel(%q) = %v, want not found", bad, err)
		}
		if _, err := e.svc.Start(ctx, bad); !errors.Is(err, library.ErrNotFound) {
			t.Errorf("Start(%q) = %v, want not found", bad, err)
		}
	}
	sc := e.scan(lib.ID)
	if err := e.svc.Cancel(ctx, sc.ID); !ttConflict(err) {
		t.Errorf("Cancel of a finished scan = %v, want conflict", err)
	}
	if got, _ := e.st.GetScan(ctx, sc.ID); got.State != scanfw.Done {
		t.Errorf("finished scan changed to %s", got.State)
	}
	// Stale rows from another process: queued and running.
	for _, run := range []bool{false, true} {
		stale, err := e.st.CreateScan(ctx, lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		if run {
			if err := e.st.MarkScanRunning(ctx, stale.ID); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := e.svc.Start(ctx, lib.ID); !ttConflict(err) {
			t.Errorf("Start with a stale active row = %v, want conflict", err)
		}
		if err := e.svc.Cancel(ctx, stale.ID); err != nil {
			t.Errorf("Cancel of a stale scan: %v", err)
		}
		if got, _ := e.st.GetScan(ctx, stale.ID); got.State != scanfw.Cancelled {
			t.Errorf("stale scan state %s", got.State)
		}
	}
	e.scan(lib.ID) // and the library is usable
}

func TestServiceFailInterruptedScans(t *testing.T) {
	e, lib := ttMoviesEnv(t, 2)
	ctx := context.Background()
	queued, _ := e.st.CreateScan(ctx, lib.ID)
	if _, err := e.svc.Start(ctx, lib.ID); !ttConflict(err) {
		t.Fatalf("Start = %v", err)
	}
	n, err := e.st.FailInterruptedScans(ctx)
	if err != nil || n != 1 {
		t.Fatalf("FailInterruptedScans = %d, %v", n, err)
	}
	if got, _ := e.st.GetScan(ctx, queued.ID); got.State != scanfw.Failed {
		t.Errorf("state %s", got.State)
	}
	// The failed Start must not have left the library reserved.
	sc := e.scan(lib.ID)
	if sc.State != scanfw.Done {
		t.Errorf("scan after recovery: %s", sc.State)
	}
	// Failing interrupted scans while this service has a live one would
	// mark it failed in the database; the live scan then cannot finish.
	g := ttNewGate(e)
	defer g.open()
	e.put("films/Late (2020)/Late (2020).mkv", "late")
	live, err := e.svc.Start(ctx, lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	<-g.arrived
	if _, err := e.st.FailInterruptedScans(ctx); err != nil {
		t.Fatal(err)
	}
	g.open()
	got := e.waitScan(live.ID)
	t.Logf("INFO: a scan running while FailInterruptedScans is called ends as %q (%q)", got.State, got.Error)
	e.integrity("fail interrupted")
}

func TestServiceCloseDuringScans(t *testing.T) {
	e := ttNew(t)
	e.put("a/A (2000)/A (2000).mkv", "a")
	e.put("b/B (2001)/B (2001).mkv", "b")
	la := e.mkLib("A", library.KindMovies, "a")
	lb := e.mkLib("B", library.KindMovies, "b")
	e.scan(la.ID)
	e.scan(lb.ID)
	e.put("a/A2 (2002)/A2 (2002).mkv", "a2")
	e.put("b/B2 (2003)/B2 (2003).mkv", "b2")
	g := ttNewGate(e)
	defer g.open()
	base := runtime.NumGoroutine()
	sa, _ := e.svc.Start(context.Background(), la.ID)
	sb, _ := e.svc.Start(context.Background(), lb.ID)
	<-g.arrived
	<-g.arrived
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	if err := e.svc.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("Close took %v", d)
	}
	for _, id := range []string{sa.ID, sb.ID} {
		got, _ := e.st.GetScan(context.Background(), id)
		if got.State != scanfw.Cancelled {
			t.Errorf("scan %s state %s (%s), want cancelled", id, got.State, got.Error)
		}
	}
	if _, err := e.svc.Start(context.Background(), la.ID); err == nil {
		t.Errorf("Start after Close succeeded")
	}
	if err := e.svc.Close(context.Background()); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if err := e.svc.Cancel(context.Background(), sa.ID); !ttConflict(err) {
		t.Errorf("Cancel after Close = %v", err)
	}
	e.integrity("close during scans")
	e.tr.CloseIdleConnections()
	ttSettle(t, base)
}

func TestServiceCloseTimeoutWhenWorkerHangs(t *testing.T) {
	// A worker that ignores cancellation (does not watch its request
	// context) must not make Close hang beyond its own context.
	e, lib := ttMoviesEnv(t, 2)
	block := make(chan struct{})
	defer close(block)
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) { <-block }
	})
	sc, _ := e.svc.Start(context.Background(), lib.ID)
	ttWaitFor(t, 5*time.Second, "probe", func() bool { return e.w.probes.Load() > 0 })
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := e.svc.Close(ctx)
	// The HTTP client returns as soon as its context is cancelled, so Close
	// should succeed well within the budget.
	if err != nil {
		t.Errorf("Close: %v", err)
	}
	if got, _ := e.st.GetScan(context.Background(), sc.ID); got.State != scanfw.Cancelled {
		t.Errorf("state %s", got.State)
	}
}

// TestServiceCounters checks every counter against a reference tree.
func TestServiceCounters(t *testing.T) {
	e := ttNew(t)
	e.put("films/A (1995)/A (1995).mkv", "a1")
	e.put("films/A (1995)/A (1995) - 4K.mkv", "a2 bigger")
	e.put("films/A (1995)/A (1995)-sample.mkv", "sample") // ignored, not seen
	e.put("films/A (1995)/Thumbs.db", "junk")
	e.put("films/B (1996)/B (1996).mkv", "b")
	e.put("films/C (1997)/C (1997).mkv", "") // empty: seen, never added
	e.put("films/D (1998)/D broken.mkv", "d")
	e.put("films/E (1999)/E (1999).avi", "e")
	e.put("films/.hidden.mkv", "x") // hidden: not seen
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			if strings.Contains(req.Path, "broken") {
				ttErr(rw, 422, worker.CodeUnsupported, "no")
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	lib := e.mkLib("Films", library.KindMovies, "films")
	sc := e.scan(lib.ID)
	// D's item is created and pruned again in the same scan (its only file
	// fails its probe): the counters are net, so it is in neither.
	want := scanfw.Counters{FilesSeen: 6, FilesAdded: 5, FilesChanged: 0, FilesRemoved: 0, ItemsAdded: 3, ItemsRemoved: 0}
	if sc.Counters != want {
		t.Errorf("first scan counters\n got %+v\nwant %+v", sc.Counters, want)
	}
	if n := e.itemCount(lib.ID); n != 3 {
		t.Errorf("items = %d, want A, B, E", n)
	}
	// Second scan: replace B's file, remove E, rename A's 4K file.
	e.put("films/B (1996)/B (1996).mkv", "b is now longer")
	e.touch("films/B (1996)/B (1996).mkv", time.Now().Add(time.Hour))
	e.rm("films/E (1999)")
	e.mv("films/A (1995)/A (1995) - 4K.mkv", "films/A (1995)/A (1995) - 2160p.mkv")
	sc = e.scan(lib.ID)
	want = scanfw.Counters{FilesSeen: 5, FilesAdded: 0, FilesChanged: 2, FilesRemoved: 0, ItemsAdded: 0, ItemsRemoved: 0}
	if sc.Counters != want {
		t.Errorf("second scan counters\n got %+v\nwant %+v", sc.Counters, want)
	}
	sc = e.scan(lib.ID)
	want = scanfw.Counters{FilesSeen: 5, FilesRemoved: 1, ItemsRemoved: 1}
	if sc.Counters != want {
		t.Errorf("third scan counters\n got %+v\nwant %+v", sc.Counters, want)
	}
	e.integrity("counters")
}

// TestServiceCountersCountCascadedItems: removing a movie removes its extras
// with it; the scan's items_removed must count them like items_added did.
func TestServiceCountersCountCascadedItems(t *testing.T) {
	e := ttNew(t)
	e.put("films/A (1995)/A (1995).mkv", "a")
	e.put("films/A (1995)/A (1995)-trailer.mkv", "t")
	e.put("films/A (1995)/Extras/making of.mkv", "m")
	e.put("tv/S/Season 1/S S01E01.mkv", "e")
	// Keepers, so neither folder looks unmounted once A and S are gone
	// (decision 3).
	e.put("films/K (2000)/K (2000).mkv", "k")
	e.put("tv/K/K S01E01.mkv", "k")
	films := e.mkLib("Films", library.KindMovies, "films")
	tv := e.mkLib("TV", library.KindShows, "tv")
	sc := e.scan(films.ID)
	if sc.ItemsAdded != 4 {
		t.Fatalf("items added = %d, want 4 (movie + 2 extras, keeper)", sc.ItemsAdded)
	}
	sct := e.scan(tv.ID)
	if sct.ItemsAdded != 6 {
		t.Fatalf("tv items added = %d, want 6 (series, season, episode; twice)", sct.ItemsAdded)
	}
	e.rm("films/A (1995)")
	e.rm("tv/S")
	e.scan(films.ID)
	e.scan(tv.ID)
	sc = e.scan(films.ID)
	sct = e.scan(tv.ID)
	_ = sc
	_ = sct
	// The removal happened in the scan after the one that marked the files
	// missing; read the counters of that scan.
	var removedFilms, removedTV int64
	for _, c := range []struct {
		lib string
		dst *int64
	}{{films.ID, &removedFilms}, {tv.ID, &removedTV}} {
		*c.dst = int64(e.num(`SELECT coalesce(sum(items_removed),0) FROM scans WHERE library_id=?`, c.lib))
	}
	if removedFilms != 3 || removedTV != 3 {
		t.Errorf("items_removed: films scans report %d removed items (want movie + 2 extras = 3), tv scans %d (want series, season, episode = 3)", removedFilms, removedTV)
	}
}

// The framework's report caps (shared/scan): warnings in all, of them
// before the probe phase, and entries in all.
const (
	ttWarnCap   = 2000
	ttWarnEarly = 1600
	ttReportMax = 5000
)

// TestServiceReportCap: the report cap is reserved by severity, each with
// its own truncation marker, and a share is kept for the probe and artwork
// phases so their entries still land after a flood (decision 17).
func TestServiceReportCap(t *testing.T) {
	e := ttNew(t)
	const n = ttWarnCap + 300
	for i := 0; i < n; i++ {
		e.put(fmt.Sprintf("tv/Show/clip%05d.mkv", i), "v")
	}
	e.put("tv/Show/Show S01E01.mkv", "v")
	e.put("tv/Show/Show S01E02.mkv", "v")
	lib := e.mkLib("TV", library.KindShows, "tv")
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			if strings.Contains(req.Path, "S01E02") {
				ttErr(rw, 422, worker.CodeFailed, "bad")
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	sc := e.scan(lib.ID)
	ent := e.entries(sc.ID)
	var warnings, markers int
	for _, x := range ent {
		if x.Code == scanfw.CodeTruncated {
			markers++
			if x.Severity != "warning" || !strings.Contains(x.Message, fmt.Sprint(ttWarnEarly)) {
				t.Errorf("marker = %+v", x)
			}
			continue
		}
		if x.Severity == "warning" {
			warnings++
		}
	}
	if markers != 1 {
		t.Errorf("truncation markers = %d, want 1", markers)
	}
	early := ttWarnEarly
	if warnings < early+1 || warnings > ttWarnCap {
		t.Errorf("warnings = %d, want the early cap %d plus the late probe_failed", warnings, early)
	}
	if !ttReportHas(ent, scanfw.CodeProbeFailed, "tv/Show/Show S01E02.mkv") {
		t.Errorf("a late probe_failed entry was dropped by the flood")
	}
	if sc.FilesSeen != n+2 {
		t.Errorf("files seen = %d, want %d", sc.FilesSeen, n+2)
	}
	if e.itemCount(lib.ID) != 3 { // series, season, episode 1; episode 2 failed its probe
		t.Errorf("items = %d", e.itemCount(lib.ID))
	}
	// The cap is per scan: the next scan starts a fresh report.
	sc = e.scan(lib.ID)
	if got := len(e.entries(sc.ID)); got < early+1 || got > ttReportMax+3 {
		t.Errorf("rescan report entries = %d", got)
	}
}

// TestServiceNoPanicSeam documents that the service has no hook for
// injecting a classifier panic; the closest real trigger is a panic in
// naming, which this sweep looks for.
func TestClassifyUnicodeSweep(t *testing.T) {
	var panics []string
	try := func(kind, name string) {
		defer func() {
			if p := recover(); p != nil {
				panics = append(panics, fmt.Sprintf("%s %q: %v", kind, name, p))
			}
		}()
		var root *scanfw.Dir
		switch kind {
		case library.KindMovies:
			root = BuildTree(name+" (2000)/"+name+" (2000).mkv", name+" (2001).mkv")
			ClassifyMovies(root, nil, &scanfw.Report{})
		case library.KindShows:
			root = BuildTree(name+"/Season 1/"+name+" S01E01.mkv", name+"/"+name+" - 2023-01-02.mkv", name+"/"+name+" 1x02.mkv")
			ClassifyShows(root, nil, &scanfw.Report{})
		default:
			root = BuildTree(name+"/"+name+" ["+"dQw4w9WgXcQ"+"].mkv", name+"/20230101 - "+name+".mkv")
			ClassifyYouTube(root, nil, &scanfw.Report{})
		}
		naming.ParseMovieFile(name + ".mkv")
		naming.ParseEpisode(name+" S01E01.mkv", naming.EpisodeHints{})
		naming.GroupMovieFolder(name, []string{name + ".mkv", name + " cd1.mkv"})
	}
	// Letters, marks and symbols in the planes where case mapping lives.
	step := rune(1)
	if ttRace {
		step = 5
	}
	for r := rune(1); r < 0x2000; r += step {
		if r >= 0xD800 && r < 0xE000 || r == '/' {
			continue
		}
		s := "A" + string(r) + "b"
		for _, k := range []string{library.KindMovies, library.KindShows, library.KindYouTube} {
			try(k, s)
		}
		if len(panics) > 5 {
			break
		}
	}
	for r := rune(0x2000); r < 0x30000 && len(panics) <= 5; r += 97 {
		if r >= 0xD800 && r < 0xE000 {
			continue
		}
		for _, k := range []string{library.KindMovies, library.KindShows, library.KindYouTube} {
			try(k, "A"+string(r)+"b")
		}
	}
	for _, s := range []string{"ǅ", "ß", "ŉ", "İ", "ﬃ", "ǰ", "ΐ", "ͅ", "İ", "ῼ", "ᾈ", "ẞ", "ſ", "K", "Å"} {
		for _, k := range []string{library.KindMovies, library.KindShows, library.KindYouTube} {
			try(k, s+" "+strings.ToUpper(s)+" "+strings.ToLower(s))
		}
	}
	if len(panics) > 0 {
		t.Errorf("classifiers/naming panic on %d inputs (naming); first: %s", len(panics), strings.Join(panics[:min(3, len(panics))], "\n"))
	}
}

func TestServiceDeadlineLeavesNoGoroutines(t *testing.T) {
	e, lib := ttMoviesEnv(t, 5)
	e.scan(lib.ID)
	e.tr.CloseIdleConnections()
	time.Sleep(100 * time.Millisecond)
	base := runtime.NumGoroutine()
	for i := 0; i < 5; i++ {
		e.scan(lib.ID)
	}
	e.tr.CloseIdleConnections()
	ttSettle(t, base)
	_ = os.Getpid
}

// TestServicePanicFailsScan: a panic anywhere in a scan, in its own
// goroutine or in a worker goroutine, ends that scan as failed with the
// panic in its error, and the next scan runs normally (decision 10).
func TestServicePanicFailsScan(t *testing.T) {
	for _, phase := range []string{"classify", "probe", "image"} {
		t.Run(phase, func(t *testing.T) {
			e, lib := ttMoviesEnv(t, 3)
			testHook = func(p, _ string) {
				if p == phase {
					panic("injected " + phase + " panic")
				}
			}
			t.Cleanup(func() { testHook = nil })
			sc := e.startWait(lib.ID)
			if sc.State != scanfw.Failed || !strings.Contains(sc.Error, "injected "+phase+" panic") {
				t.Fatalf("scan %s %q, want failed with the panic", sc.State, sc.Error)
			}
			testHook = nil
			if sc := e.startWait(lib.ID); sc.State != scanfw.Done {
				t.Fatalf("next scan %s %q", sc.State, sc.Error)
			}
			if n := e.itemCount(lib.ID); n != 3 {
				t.Errorf("items = %d after recovery", n)
			}
			e.integrity("panic " + phase)
		})
	}
}

// TestServiceCloseCancelsWithShutdownCause: a scan stopped by Close is
// recorded as cancelled with "server shutting down"; a user's Cancel keeps
// "cancelled".
func TestServiceCloseCancelsWithShutdownCause(t *testing.T) {
	e, lib := ttMoviesEnv(t, 3)
	started := make(chan struct{})
	var once sync.Once
	testHook = func(p, _ string) {
		if p == "probe" {
			once.Do(func() { close(started) })
			time.Sleep(200 * time.Millisecond)
		}
	}
	t.Cleanup(func() { testHook = nil })
	sc, err := e.svc.Start(context.Background(), lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := e.svc.Close(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := e.st.GetScan(context.Background(), sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != scanfw.Cancelled || got.Error != "server shutting down" {
		t.Errorf("scan %s %q, want cancelled \"server shutting down\"", got.State, got.Error)
	}
}

// TestServiceUserCancelMessage: a user's Cancel records "cancelled".
func TestServiceUserCancelMessage(t *testing.T) {
	e, lib := ttMoviesEnv(t, 3)
	started := make(chan struct{})
	var once sync.Once
	testHook = func(p, _ string) {
		if p == "probe" {
			once.Do(func() { close(started) })
			time.Sleep(200 * time.Millisecond)
		}
	}
	t.Cleanup(func() { testHook = nil })
	sc, err := e.svc.Start(context.Background(), lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	<-started
	if err := e.svc.Cancel(context.Background(), sc.ID); err != nil {
		t.Fatal(err)
	}
	got := e.waitScan(sc.ID)
	if got.State != scanfw.Cancelled || got.Error != "cancelled" {
		t.Errorf("scan %s %q, want cancelled \"cancelled\"", got.State, got.Error)
	}
}

// ttConflict: a scan refused because one is queued or running, by the
// service (this process) or by the store (a scan row of another).
func ttConflict(err error) bool {
	return errors.Is(err, scanfw.ErrConflict) || errors.Is(err, library.ErrConflict)
}
