package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func ttMoviesEnv(t *testing.T, n int) (*ttEnv, library.Library) {
	t.Helper()
	e := ttNew(t)
	for i := 0; i < n; i++ {
		e.put(fmt.Sprintf("films/Film %d (%d)/Film %d (%d).mkv", i, 2000+i, i, 2000+i), fmt.Sprintf("film %d", i))
	}
	return e, e.mkLib("Films", library.KindMovies, "films")
}

func TestWorkerFileErrorCodes(t *testing.T) {
	for _, code := range []string{worker.CodeNotFound, worker.CodeUnsupported, worker.CodeFailed, worker.CodeTimeout} {
		t.Run(code, func(t *testing.T) {
			e, lib := ttMoviesEnv(t, 3)
			e.w.set(func(w *ttWorker) {
				w.probeFn = func(rw http.ResponseWriter, _ *http.Request, req worker.ProbeRequest) {
					if strings.Contains(req.Path, "Film 1 ") {
						ttErr(rw, 422, code, "nope")
						return
					}
					ttDefaultProbe(rw, nil, req)
				}
			})
			sc := e.scan(lib.ID)
			if !ttReportHas(e.entries(sc.ID), scanfw.CodeProbeFailed, "films/Film 1 (2001)/Film 1 (2001).mkv") {
				t.Errorf("no probe_failed entry:\n%s", ttCodes(e.entries(sc.ID)))
			}
			if n := e.itemCount(lib.ID); n != 2 {
				t.Errorf("items = %d, want the 2 good films", n)
			}
			// A rescan does not lose the report line. It retries a
			// timeout (transient, decision 6) and nothing else.
			p0 := e.w.probes.Load()
			sc = e.scan(lib.ID)
			retried := e.w.probes.Load() != p0
			if code == worker.CodeTimeout && !retried {
				t.Errorf("rescan did not retry a file that timed out")
			}
			if code != worker.CodeTimeout && retried {
				t.Errorf("rescan re-probed a held file")
			}
			if !ttReportHas(e.entries(sc.ID), scanfw.CodeProbeFailed, "films/Film 1 (2001)/Film 1 (2001).mkv") {
				t.Errorf("held file not reported again")
			}
			e.integrity("file error " + code)
		})
	}
}

func TestWorkerFatalCodes(t *testing.T) {
	cases := map[string]func(http.ResponseWriter){
		"internal":           func(w http.ResponseWriter) { ttErr(w, 500, worker.CodeInternal, "scratch dir missing") },
		"bad_request":        func(w http.ResponseWriter) { ttErr(w, 400, worker.CodeBadRequest, "bad") },
		"method_not_allowed": func(w http.ResponseWriter) { ttErr(w, 405, worker.CodeMethodNotAllowed, "bad") },
		"html_error_page":    func(w http.ResponseWriter) { w.WriteHeader(502); io.WriteString(w, "<html>Bad gateway</html>") },
		"garbage_json_200":   func(w http.ResponseWriter) { io.WriteString(w, "{not json") },
		"json_array_200":     func(w http.ResponseWriter) { io.WriteString(w, "[1,2,3]") },
		"empty_200":          func(w http.ResponseWriter) {},
	}
	for name, respond := range cases {
		t.Run(name, func(t *testing.T) {
			e, lib := ttMoviesEnv(t, 2)
			var calls atomic.Int64
			e.w.set(func(w *ttWorker) {
				w.probeFn = func(rw http.ResponseWriter, _ *http.Request, _ worker.ProbeRequest) {
					calls.Add(1)
					respond(rw)
				}
			})
			start := time.Now()
			sc := e.startWait(lib.ID)
			if sc.State != scanfw.Failed {
				t.Fatalf("state = %s (%s), want failed", sc.State, sc.Error)
			}
			if !strings.Contains(sc.Error, "media worker unreachable") {
				t.Errorf("error %q does not say the worker is the problem", sc.Error)
			}
			if len(sc.Error) > 1000 {
				t.Errorf("error message is %d bytes", len(sc.Error))
			}
			if n := calls.Load(); n > 12 {
				t.Errorf("%d probe attempts for 2 files: retries are not bounded", n)
			}
			if time.Since(start) > 10*time.Second {
				t.Errorf("failing took %v", time.Since(start))
			}
			if e.itemCount(lib.ID) != 2 {
				t.Errorf("items committed before the worker was needed = %d, want 2", e.itemCount(lib.ID))
			}
			// The worker recovers: the next scan finishes the job without
			// duplicating anything.
			ids := e.ids(lib.ID)
			e.w.set(func(w *ttWorker) { w.probeFn = nil })
			e.scan(lib.ID)
			after := e.ids(lib.ID)
			if fmt.Sprint(ids) != fmt.Sprint(after) {
				t.Errorf("items changed across the failed scan:\n%v\n%v", ids, after)
			}
			if n := e.num(`SELECT count(*) FROM media_files WHERE probed_at IS NULL`); n != 0 {
				t.Errorf("%d files still unprobed after recovery", n)
			}
			e.integrity("fatal " + name)
		})
	}
}

func TestWorkerBusyThenSuccess(t *testing.T) {
	e, lib := ttMoviesEnv(t, 3)
	var busy atomic.Int64
	busy.Store(12)
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			if busy.Add(-1) >= 0 {
				ttErr(rw, 503, worker.CodeBusy, "busy")
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	sc := e.scan(lib.ID)
	if n := e.num(`SELECT count(*) FROM media_files WHERE probed_at IS NULL`); n != 0 {
		t.Errorf("%d files unprobed after busy retries", n)
	}
	if sc.State != scanfw.Done {
		t.Errorf("state %s", sc.State)
	}
	if ttReportHas(e.entries(sc.ID), scanfw.CodeProbeFailed, "") {
		t.Errorf("busy was reported as a file failure:\n%s", ttCodes(e.entries(sc.ID)))
	}
}

// ttDownTransport fails every request like a refused connection while down.
type ttDownTransport struct {
	down atomic.Bool
	base http.RoundTripper
}

func (d *ttDownTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if d.down.Load() {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connect: connection refused")}
	}
	return d.base.RoundTrip(r)
}

func TestWorkerConnectionRefusedThenResume(t *testing.T) {
	e, lib := ttMoviesEnv(t, 4)
	dt := &ttDownTransport{base: e.tr}
	dt.down.Store(true)
	svc, err := New(Deps{Store: e.st, Worker: worker.NewClient(e.hs.URL, &http.Client{Transport: dt}), Roots: map[string]string{"m": e.media},
		DataDir: e.data, RetryBase: time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer svc.Close(context.Background())
	e.svc = svc
	sc := e.startWait(lib.ID)
	if sc.State != scanfw.Failed {
		t.Fatalf("state %s (%s)", sc.State, sc.Error)
	}
	if !strings.Contains(sc.Error, "unreachable") || !strings.Contains(sc.Error, "connection refused") {
		t.Errorf("error %q lacks the cause", sc.Error)
	}
	if e.itemCount(lib.ID) != 4 {
		t.Errorf("items = %d", e.itemCount(lib.ID))
	}
	before := e.ids(lib.ID)
	dt.down.Store(false)
	sc = e.scan(lib.ID)
	if sc.ItemsAdded != 0 || sc.FilesAdded != 0 {
		t.Errorf("resume duplicated work: %+v", sc.Counters)
	}
	if fmt.Sprint(before) != fmt.Sprint(e.ids(lib.ID)) {
		t.Errorf("ids changed")
	}
	if n := e.num(`SELECT count(*) FROM media_files WHERE probed_at IS NULL`); n != 0 {
		t.Errorf("%d unprobed", n)
	}
	e.integrity("resume")
}

func ttSettle(t *testing.T, base int) {
	t.Helper()
	for i := 0; i < 100; i++ {
		runtime.GC()
		if runtime.NumGoroutine() <= base+1 {
			return
		}
		time.Sleep(30 * time.Millisecond)
	}
	buf := make([]byte, 1<<16)
	n := runtime.Stack(buf, true)
	t.Errorf("goroutines: %d, started with %d\n%s", runtime.NumGoroutine(), base, buf[:n])
}

func TestWorkerCancelMidProbe(t *testing.T) {
	e, lib := ttMoviesEnv(t, 6)
	e.scan(lib.ID) // warm up: connections, pools
	e.tr.CloseIdleConnections()
	time.Sleep(100 * time.Millisecond)
	base := runtime.NumGoroutine()
	for i := 0; i < 6; i++ {
		e.put(fmt.Sprintf("films/New %d (%d)/New %d (%d).mkv", i, 1900+i, i, 1900+i), "n")
	}
	hit := make(chan struct{}, 16)
	e.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			hit <- struct{}{}
			<-r.Context().Done() // a slow worker
		}
	})
	sc, err := e.svc.Start(context.Background(), lib.ID)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-hit:
	case <-time.After(10 * time.Second):
		t.Fatal("no probe arrived")
	}
	start := time.Now()
	if err := e.svc.Cancel(context.Background(), sc.ID); err != nil {
		t.Fatal(err)
	}
	got := e.waitScan(sc.ID)
	if got.State != scanfw.Cancelled {
		t.Errorf("state %s (%s), want cancelled", got.State, got.Error)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("cancel took %v", d)
	}
	e.w.set(func(w *ttWorker) { w.probeFn = nil })
	e.integrity("cancel mid probe")
	e.tr.CloseIdleConnections()
	ttSettle(t, base)
	// A cancelled scan's committed work stays and the next scan finishes it.
	sc2 := e.scan(lib.ID)
	if n := e.num(`SELECT count(*) FROM media_files WHERE probed_at IS NULL`); n != 0 {
		t.Errorf("%d unprobed after the follow-up scan (%+v)", n, sc2.Counters)
	}
	e.integrity("after follow-up")
}

func TestWorkerCancelMidArtwork(t *testing.T) {
	for _, slow := range []bool{true, false} {
		t.Run(fmt.Sprintf("blocked=%v", slow), func(t *testing.T) {
			e, lib := ttMoviesEnv(t, 8)
			e.scan(lib.ID)
			e.tr.CloseIdleConnections()
			time.Sleep(100 * time.Millisecond)
			base := runtime.NumGoroutine()
			for i := 0; i < 8; i++ {
				e.put(fmt.Sprintf("films/New %d (%d)/New %d (%d).mkv", i, 1900+i, i, 1900+i), "n")
			}
			hit := make(chan struct{}, 64)
			e.w.set(func(w *ttWorker) {
				w.imageFn = func(rw http.ResponseWriter, r *http.Request, req worker.ImageRequest) {
					select {
					case hit <- struct{}{}:
					default:
					}
					if slow {
						<-r.Context().Done()
						return
					}
					time.Sleep(15 * time.Millisecond)
					ttDefaultImage(rw, r, req)
				}
			})
			sc, err := e.svc.Start(context.Background(), lib.ID)
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-hit:
			case <-time.After(10 * time.Second):
				t.Fatal("no image request arrived")
			}
			if !slow {
				time.Sleep(40 * time.Millisecond)
			}
			start := time.Now()
			if err := e.svc.Cancel(context.Background(), sc.ID); err != nil {
				t.Fatal(err)
			}
			got := e.waitScan(sc.ID)
			if got.State != scanfw.Cancelled && !(got.State == scanfw.Done && !slow) {
				t.Errorf("state %s (%s)", got.State, got.Error)
			}
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("cancel took %v", d)
			}
			e.w.set(func(w *ttWorker) { w.imageFn = nil })
			e.integrity("cancel mid artwork") // rows have files, no tmp files, no strays
			e.tr.CloseIdleConnections()
			ttSettle(t, base)
			e.scan(lib.ID)
			e.integrity("artwork follow-up")
		})
	}
}

// TestWorkerCancelRandomTimes cancels at many moments of a scan that is
// mostly apply work and requires the invariants to hold each time, and the
// outcome to be "cancelled" (or "done" if the cancel came too late).
func TestWorkerCancelRandomTimes(t *testing.T) {
	e, lib := ttMoviesEnv(t, 250)
	e.w.set(func(w *ttWorker) {
		w.imageFn = func(rw http.ResponseWriter, r *http.Request, req worker.ImageRequest) {
			time.Sleep(time.Millisecond)
			ttDefaultImage(rw, r, req)
		}
	})
	failedByCancel := ""
	for i := 0; i < 22; i++ {
		sc, err := e.svc.Start(context.Background(), lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Duration(i*4) * time.Millisecond)
		_ = e.svc.Cancel(context.Background(), sc.ID)
		got := e.waitScan(sc.ID)
		switch got.State {
		case scanfw.Cancelled, scanfw.Done:
		case scanfw.Failed:
			if failedByCancel == "" {
				failedByCancel = got.Error
			}
		default:
			t.Fatalf("round %d: state %s", i, got.State)
		}
		e.integrity(fmt.Sprintf("cancel round %d", i))
		// Make the next round do work again.
		e.rm("films/Film 0 (2000)")
		e.put("films/Film 0 (2000)/Film 0 (2000).mkv", fmt.Sprint(i))
	}
	e.scan(lib.ID)
	e.integrity("after cancel rounds")
	if failedByCancel != "" {
		t.Errorf("a cancelled scan ended in state failed instead of cancelled: %q", failedByCancel)
	}
}

func TestWorkerImageGarbage(t *testing.T) {
	type tc struct {
		name   string
		image  func(rw http.ResponseWriter, r *http.Request, req worker.ImageRequest)
		expect func(t ttErrorf, e *ttEnv, sc scanfw.Scan)
	}
	img := func(mod func(req worker.ImageRequest, res *worker.ImageResult)) func(http.ResponseWriter, *http.Request, worker.ImageRequest) {
		return func(rw http.ResponseWriter, _ *http.Request, req worker.ImageRequest) {
			res := worker.ImageResult{SourceWidth: 100, SourceHeight: 100}
			for _, w := range req.Widths {
				res.Images = append(res.Images, worker.Image{Width: w, Height: w / 2, JPEG: ttJPEGSized(w, w/2, "x")})
			}
			mod(req, &res)
			_ = json.NewEncoder(rw).Encode(res)
		}
	}
	noArt := func(t ttErrorf, e *ttEnv, sc scanfw.Scan) {
		if n := e.num(`SELECT count(*) FROM artwork`); n != 0 {
			t.Errorf("artwork rows = %d, want 0", n)
		}
		if !ttReportHas(e.entries(sc.ID), CodeArtworkFailed, "") {
			t.Errorf("no artwork_failed entry:\n%s", ttCodes(e.entries(sc.ID)))
		}
	}
	tests := []tc{
		{name: "zero images", image: img(func(_ worker.ImageRequest, r *worker.ImageResult) { r.Images = nil }), expect: noArt},
		{name: "one image of three", image: img(func(_ worker.ImageRequest, r *worker.ImageResult) { r.Images = r.Images[:1] }), expect: noArt},
		{name: "four images of three", image: img(func(_ worker.ImageRequest, r *worker.ImageResult) { r.Images = append(r.Images, r.Images[0]) }), expect: noArt},
		{name: "html instead of jpeg", image: img(func(_ worker.ImageRequest, r *worker.ImageResult) {
			for i := range r.Images {
				r.Images[i].JPEG = []byte("<html><script>alert(1)</script></html>")
			}
		}), expect: noArt},
		{name: "empty jpeg", image: img(func(_ worker.ImageRequest, r *worker.ImageResult) { r.Images[0].JPEG = nil }), expect: noArt},
		{name: "negative and absurd dimensions", image: img(func(_ worker.ImageRequest, r *worker.ImageResult) {
			r.Images[2].Width, r.Images[2].Height = -5, 1<<40
		}), expect: func(t ttErrorf, e *ttEnv, sc scanfw.Scan) {
			if n := e.num(`SELECT count(*) FROM artwork WHERE width<=0 OR height<=0 OR width>100000 OR height>100000`); n != 0 {
				t.Errorf("%d artwork rows with absurd dimensions were stored", n)
			}
		}},
		{name: "two megabyte images", image: img(func(_ worker.ImageRequest, r *worker.ImageResult) {
			big := append(ttJPEG("big")[:4:4], make([]byte, 2<<20)...)
			for i := range r.Images {
				r.Images[i].JPEG = big
			}
		}), expect: func(t ttErrorf, e *ttEnv, sc scanfw.Scan) {
			if n := e.num(`SELECT count(*) FROM artwork`); n != 0 {
				t.Errorf("a 2 MiB 'thumbnail' was accepted (%d rows)", n)
			}
		}},
	}
	for _, c := range tests {
		t.Run(c.name, func(t *testing.T) {
			e := ttNew(t)
			e.put("films/Heat (1995)/Heat (1995).mkv", "h")
			lib := e.mkLib("Films", library.KindMovies, "films")
			e.w.set(func(w *ttWorker) { w.imageFn = c.image })
			sc := e.startWait(lib.ID)
			if sc.State != scanfw.Done {
				t.Fatalf("scan %s: %s", sc.State, sc.Error)
			}
			e.integrity(c.name)
			c.expect(t, e, sc)
		})
	}
}

func TestWorkerProbeAbsurdValues(t *testing.T) {
	t.Run("negative numbers", func(t *testing.T) {
		e := ttNew(t)
		e.put("films/Heat (1995)/Heat (1995).mkv", "h")
		lib := e.mkLib("Films", library.KindMovies, "films")
		e.w.set(func(w *ttWorker) {
			w.probeFn = func(rw http.ResponseWriter, _ *http.Request, _ worker.ProbeRequest) {
				_ = json.NewEncoder(rw).Encode(worker.ProbeResult{Container: "mkv", DurationMS: -5000, BitRate: -1, Size: -1,
					Video: []worker.VideoStream{{Width: -1, Height: -1, FrameRate: -3}}})
			}
		})
		e.scan(lib.ID)
		if n := e.num(`SELECT count(*) FROM media_files WHERE duration_ms<0 OR bit_rate<0`); n != 0 {
			t.Errorf("negative duration/bit rate stored")
		}
		if n := e.num(`SELECT count(*) FROM items WHERE runtime_ms<0`); n != 0 {
			t.Errorf("negative runtime on an item")
		}
		e.integrity("negative")
	})
	t.Run("long strings", func(t *testing.T) {
		e := ttNew(t)
		e.put("films/Heat (1995)/Heat (1995).mkv", "h")
		lib := e.mkLib("Films", library.KindMovies, "films")
		huge := strings.Repeat("Ä", 50<<10) // 100 KiB each
		e.w.set(func(w *ttWorker) {
			w.probeFn = func(rw http.ResponseWriter, _ *http.Request, _ worker.ProbeRequest) {
				_ = json.NewEncoder(rw).Encode(worker.ProbeResult{Container: huge, FormatLongName: huge,
					Video: []worker.VideoStream{{Codec: "h264", Title: huge}}, Tags: map[string]string{"title": huge, "genre": huge}})
			}
		})
		sc := e.scan(lib.ID)
		if sc.State != scanfw.Done {
			t.Fatalf("%s", sc.Error)
		}
		cl := e.num(`SELECT length(container) FROM media_files`)
		tl := e.num(`SELECT length(title) FROM items WHERE kind='movie'`)
		if cl > 1<<10 || tl > 1<<10 {
			t.Errorf("worker strings stored unbounded: container column %d chars, item title %d chars", cl, tl)
		}
		e.integrity("long strings")
	})
	t.Run("probe result over the store's cap", func(t *testing.T) {
		// library.SetProbeResult refuses probe JSON over MaxProbeBytes. One
		// such file must not fail the scan (and the next 31 files of its
		// batch, and every later scan).
		e, lib := ttMoviesEnv(t, 5)
		huge := strings.Repeat("x", 600<<10)
		e.w.set(func(w *ttWorker) {
			w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
				if strings.Contains(req.Path, "Film 2 ") {
					_ = json.NewEncoder(rw).Encode(worker.ProbeResult{Container: "mkv", Tags: map[string]string{"a": huge, "b": huge}})
					return
				}
				ttDefaultProbe(rw, r, req)
			}
		})
		sc := e.startWait(lib.ID)
		if sc.State != scanfw.Done {
			t.Errorf("a probe result over the store's %d byte cap failed the scan: %q", library.MaxProbeBytes, sc.Error)
		}
	})
	t.Run("twenty thousand streams", func(t *testing.T) {
		e := ttNew(t)
		e.put("films/Heat (1995)/Heat (1995).mkv", "h")
		lib := e.mkLib("Films", library.KindMovies, "films")
		const n = 20000
		e.w.set(func(w *ttWorker) {
			w.probeFn = func(rw http.ResponseWriter, _ *http.Request, _ worker.ProbeRequest) {
				io.WriteString(rw, `{"container":"mkv","duration_ms":1000,"video":[`+strings.TrimSuffix(strings.Repeat("{},", n), ",")+`]}`)
			}
		})
		sc := e.startWait(lib.ID)
		if sc.State != scanfw.Done {
			t.Fatalf("a probe response of %d empty streams failed the scan: %q", n, sc.Error)
		}
		if stored := e.num(`SELECT coalesce(length(probe),0) FROM media_files`); stored > 4*3*n {
			t.Logf("INFO: %d byte response stored as %d bytes (x%d)", 3*n, stored, stored/(3*n))
		}
	})
	t.Run("response over the client limit", func(t *testing.T) {
		e, lib := ttMoviesEnv(t, 3)
		e.w.set(func(w *ttWorker) {
			w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
				if strings.Contains(req.Path, "Film 1 ") {
					io.WriteString(rw, `{"container":"mkv","tags":{"x":"`+strings.Repeat("A", 9<<20)+`"}}`)
					return
				}
				ttDefaultProbe(rw, r, req)
			}
		})
		sc := e.startWait(lib.ID)
		if sc.State != scanfw.Done {
			t.Fatalf("one oversized probe answer failed the scan: %q", sc.Error)
		}
		if !ttReportHas(e.entries(sc.ID), scanfw.CodeProbeFailed, "films/Film 1 (2001)/Film 1 (2001).mkv") {
			t.Errorf("oversized answer not reported as probe_failed:\n%s", ttCodes(e.entries(sc.ID)))
		}
	})
}

// TestWorkerFileChangesBetweenWalkAndProbe covers the three races.
func TestWorkerFileVanishesBeforeProbe(t *testing.T) {
	e, lib := ttMoviesEnv(t, 3)
	e.w.set(func(w *ttWorker) {
		w.before = func(kind, path string) {
			if kind == "probe" && strings.Contains(path, "Film 1 ") {
				os.RemoveAll(e.abs("films/Film 1 (2001)"))
			}
		}
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			if _, err := os.Stat(e.abs(req.Path)); err != nil {
				ttErr(rw, 404, worker.CodeNotFound, "gone")
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	sc := e.scan(lib.ID)
	if n := e.itemCount(lib.ID); n != 2 {
		t.Errorf("items = %d, want 2", n)
	}
	if !ttReportHas(e.entries(sc.ID), scanfw.CodeProbeFailed, "films/Film 1 (2001)/Film 1 (2001).mkv") {
		t.Errorf("vanished file not reported:\n%s", ttCodes(e.entries(sc.ID)))
	}
	e.integrity("vanished before probe")
	// And the scans after it settle: the file is gone for good.
	e.scan(lib.ID)
	e.scan(lib.ID)
	e.integrity("vanished settles")
	if e.itemCount(lib.ID) != 2 {
		t.Errorf("items = %d", e.itemCount(lib.ID))
	}
}

func TestWorkerFolderRemovedMidScan(t *testing.T) {
	e, lib := ttMoviesEnv(t, 6)
	var once atomic.Bool
	e.w.set(func(w *ttWorker) {
		w.before = func(kind, path string) {
			if kind == "probe" && once.CompareAndSwap(false, true) {
				os.RemoveAll(e.abs("films"))
			}
		}
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			if _, err := os.Stat(e.abs(req.Path)); err != nil {
				ttErr(rw, 404, worker.CodeNotFound, "gone")
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	sc := e.startWait(lib.ID)
	if sc.State != scanfw.Done && sc.State != scanfw.Failed {
		t.Errorf("state %s", sc.State)
	}
	e.integrity("folder removed mid scan")
	// The folder is gone now: the next scans must not wipe or crash.
	sc = e.scan(lib.ID)
	if !ttReportHas(e.entries(sc.ID), scanfw.CodeFolderUnavailable, "films") {
		t.Errorf("no folder_unavailable:\n%s", ttCodes(e.entries(sc.ID)))
	}
	e.integrity("folder gone")
}

// TestWorkerReplacedFileFailingProbeKeepsWatchState is the data-loss
// reproducer: a known movie's file is replaced by a copy the worker cannot
// read (still being copied, or corrupt). The item and every user's state
// must survive until the file is readable again.
func TestWorkerReplacedFileFailingProbeKeepsWatchState(t *testing.T) {
	m := newMovieEnv(t)
	heat := m.ids["Heat (1995)"]
	m.put("films/Action/Heat (1995)/Heat (1995).mkv", "half-copied upgrade, partial data")
	m.touch("films/Action/Heat (1995)/Heat (1995).mkv", time.Now().Add(time.Hour))
	m.w.set(func(w *ttWorker) {
		w.probeFn = func(rw http.ResponseWriter, r *http.Request, req worker.ProbeRequest) {
			if strings.Contains(req.Path, "Heat (1995)") {
				ttErr(rw, 422, worker.CodeFailed, "invalid data found")
				return
			}
			ttDefaultProbe(rw, r, req)
		}
	})
	m.scan(m.lib.ID)
	if m.num(`SELECT count(*) FROM items WHERE id=?`, heat) == 0 {
		t.Fatalf("a known movie whose replaced file failed its probe was removed (decision 1)")
	}
	if m.num(`SELECT count(*) FROM media_files WHERE item_id=?`, heat) != 1 {
		t.Errorf("the file that failed its probe was detached from its movie")
	}
	m.wantWatched(m.user, heat, int64(1000+len("Heat (1995)")), "after failed re-probe")
}

// ttErrorf is what an expectation needs of a test.
type ttErrorf interface {
	Errorf(format string, args ...any)
}
