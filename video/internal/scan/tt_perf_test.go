package scan

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// ttWriteProbe is installed as the worker's before hook: during every call
// it tries a short write on another database connection. If the scanner held
// a write transaction across the worker call, the write waits for SQLite's
// busy timeout and the elapsed time shows it.
type ttWriteProbe struct {
	e       *ttEnv
	every   int64
	n       atomic.Int64
	maxNs   atomic.Int64
	errs    atomic.Int64
	checked atomic.Int64
	libID   string
}

func (p *ttWriteProbe) hook(kind, path string) {
	if p.every > 1 && p.n.Add(1)%p.every != 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	start := time.Now()
	_, err := p.e.d.ExecContext(ctx, `UPDATE libraries SET updated_at = updated_at WHERE id = ?`, p.libID)
	d := time.Since(start).Nanoseconds()
	p.checked.Add(1)
	if err != nil {
		p.errs.Add(1)
	}
	for {
		old := p.maxNs.Load()
		if d <= old || p.maxNs.CompareAndSwap(old, d) {
			break
		}
	}
}

func TestNoWriteTransactionAcrossWorkerCalls(t *testing.T) {
	e := ttNew(t)
	for i := 0; i < 40; i++ {
		e.put(fmt.Sprintf("films/Film %d (%d)/Film %d (%d).mkv", i, 1950+i, i, 1950+i), "v")
		e.put(fmt.Sprintf("films/Film %d (%d)/poster.jpg", i, 1950+i), "p")
	}
	e.put("tv/Show/Season 1/Show S01E01.mkv", "v")
	e.put("tv/Show/Season 1/Show S01E02.mkv", "v")
	e.put("yt/C/x [dQw4w9WgXcQ].mkv", "v")
	films := e.mkLib("Films", library.KindMovies, "films")
	tv := e.mkLib("TV", library.KindShows, "tv")
	yt := e.mkLib("YT", library.KindYouTube, "yt")
	for _, l := range []library.Library{films, tv, yt} {
		p := &ttWriteProbe{e: e, every: 1, libID: l.ID}
		e.w.set(func(w *ttWorker) { w.before = p.hook })
		e.scan(l.ID)
		// A second pass with changes, so apply, probe, retag and artwork all run.
		if l.ID == films.ID {
			e.put("films/Film 0 (1950)/Film 0 (1950).mkv", "changed content")
			e.touch("films/Film 0 (1950)/Film 0 (1950).mkv", time.Now().Add(time.Hour))
			e.rm("films/Film 1 (1951)")
			e.scan(l.ID)
		}
		if p.checked.Load() == 0 {
			t.Errorf("%s: the worker was never called", l.Name)
		}
		if p.errs.Load() > 0 || time.Duration(p.maxNs.Load()) > 800*time.Millisecond {
			t.Errorf("%s: a write on a second connection took up to %v (%d failures) during worker calls: a write transaction is held across a worker call", l.Name, time.Duration(p.maxNs.Load()), p.errs.Load())
		}
		t.Logf("%s: %d worker calls probed, slowest concurrent write %v", l.Name, p.checked.Load(), time.Duration(p.maxNs.Load()).Round(time.Microsecond))
	}
}

func TestPerfTwentyThousandFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("performance smoke test")
	}
	e := ttNew(t)
	folders, perFolder := 200, 100 // 20,000 files
	if ttRace {
		// The race detector makes a 20k-file scan take minutes; run 600 files.
		folders, perFolder = 6, 100
	}
	for f := 0; f < folders; f++ {
		for i := 0; i < perFolder; i++ {
			n := f*perFolder + i
			// Collection folders of loose movies, one byte each (the walker
			// skips empty files).
			e.put(fmt.Sprintf("films/Collection %03d/Film %05d (%d).mkv", f, n, 1900+n%120), "v")
		}
	}
	// Audio-only probe results: no frames to take, so no image requests.
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, _ *http.Request, _ worker.ProbeRequest) {
			_, _ = rw.Write([]byte(`{"container":"mka","duration_ms":1000,"audio":[{"codec":"opus","channels":2}]}`))
		}
	})
	lib := e.mkLib("Films", library.KindMovies, "films")
	probe := &ttWriteProbe{e: e, every: 200, libID: lib.ID}
	e.w.set(func(w *ttWorker) { w.before = probe.hook })

	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
			if ms.HeapAlloc > peak.Load() {
				peak.Store(ms.HeapAlloc)
			}
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	start := time.Now()
	sc := e.scan(lib.ID)
	first := time.Since(start)
	start = time.Now()
	p0 := e.w.probes.Load()
	sc2 := e.scan(lib.ID)
	second := time.Since(start)
	close(stop)
	<-done
	t.Logf("PERF: %d files (race=%v): first scan %v (%d items, %d probes), rescan %v (%d probes, counters %+v), peak heap %d MiB; slowest concurrent write during probes %v",
		folders*perFolder, ttRace, first.Round(time.Millisecond), sc.ItemsAdded, p0, second.Round(time.Millisecond), e.w.probes.Load()-p0, sc2.ScanCounters, peak.Load()>>20,
		time.Duration(probe.maxNs.Load()).Round(time.Microsecond))
	if first > 120*time.Second || second > 120*time.Second {
		t.Errorf("scan too slow: %v / %v", first, second)
	}
	if peak.Load() > 1<<30 {
		t.Errorf("peak heap %d MiB", peak.Load()>>20)
	}
	if sc.ItemsAdded != int64(folders*perFolder) {
		t.Errorf("items added = %d", sc.ItemsAdded)
	}
	if e.w.probes.Load()-p0 != 0 {
		t.Errorf("rescan probed %d files", e.w.probes.Load()-p0)
	}
	if probe.errs.Load() > 0 || time.Duration(probe.maxNs.Load()) > 800*time.Millisecond {
		t.Errorf("a concurrent write waited %v (%d failures)", time.Duration(probe.maxNs.Load()), probe.errs.Load())
	}
}
