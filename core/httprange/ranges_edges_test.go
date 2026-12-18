package httprange

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

// edgeBuf is a body whose every byte differs from its neighbours, so a
// shifted or short read cannot pass by accident.
func edgeBuf(n int) []byte {
	b := make([]byte, n)
	rand.New(rand.NewSource(7)).Read(b)
	return b
}

func serveBuf(t *testing.T, method string, hdr http.Header, buf []byte, etag string, o RangeOptions) (*headerOnce, error) {
	t.Helper()
	r := httptest.NewRequest(method, "/", nil)
	r.Header = hdr
	w := &headerOnce{ResponseRecorder: httptest.NewRecorder()}
	err := ServeRange(w, r, int64(len(buf)), etag, o, func(br ByteRange) (io.ReadCloser, error) {
		if br.Start < 0 || br.Length < 1 || br.Start+br.Length > int64(len(buf)) {
			t.Fatalf("open asked for %+v of %d bytes", br, len(buf))
		}
		return io.NopCloser(bytes.NewReader(buf[br.Start:])), nil
	})
	return w, err
}

// TestRandomRangesAreExact compares the body of every answer with a slice
// of a known buffer, for ranges around and far past both ends.
func TestRandomRangesAreExact(t *testing.T) {
	const size = 1000
	buf := edgeBuf(size)
	rng := rand.New(rand.NewSource(1))
	pick := func() int64 {
		switch rng.Intn(4) {
		case 0:
			return int64(rng.Intn(size + 3))
		case 1:
			return int64(size - 2 + rng.Intn(5))
		case 2:
			return int64(rng.Intn(3))
		}
		return int64(rng.Intn(size * 3))
	}
	for i := 0; i < 3000; i++ {
		a, b := pick(), pick()
		var hdr string
		var wantStart, wantEnd int64 // inclusive; -1 end means 416
		switch rng.Intn(3) {
		case 0:
			if b < a {
				a, b = b, a
			}
			hdr = fmt.Sprintf("bytes=%d-%d", a, b)
			wantStart, wantEnd = a, min(b, size-1)
		case 1:
			hdr = fmt.Sprintf("bytes=%d-", a)
			wantStart, wantEnd = a, size-1
		default:
			hdr = fmt.Sprintf("bytes=-%d", a)
			wantStart, wantEnd = max(size-a, 0), size-1
			if a == 0 {
				wantStart = size
			}
		}
		if wantStart >= size {
			wantEnd = -1
		}
		w, err := serveBuf(t, "GET", http.Header{"Range": {hdr}}, buf, ETag("t"), RangeOptions{})
		if wantEnd < 0 {
			if !errors.Is(err, ErrRangeUnsatisfiable) || w.wrote {
				t.Fatalf("%s: err %v wrote %v", hdr, err, w.wrote)
			}
			if got := w.Header().Get("Content-Range"); got != "bytes */1000" {
				t.Fatalf("%s: Content-Range %q", hdr, got)
			}
			continue
		}
		if err != nil || w.Code != 206 {
			t.Fatalf("%s: %d %v", hdr, w.Code, err)
		}
		want := buf[wantStart : wantEnd+1]
		if !bytes.Equal(w.Body.Bytes(), want) {
			t.Fatalf("%s: body differs (%d bytes, want %d)", hdr, w.Body.Len(), len(want))
		}
		if cr := w.Header().Get("Content-Range"); cr != fmt.Sprintf("bytes %d-%d/%d", wantStart, wantEnd, size) {
			t.Fatalf("%s: Content-Range %q", hdr, cr)
		}
		if cl := w.Header().Get("Content-Length"); cl != strconv.Itoa(len(want)) {
			t.Fatalf("%s: Content-Length %q", hdr, cl)
		}
		if w.Header().Get("Accept-Ranges") != "bytes" {
			t.Fatalf("%s: no Accept-Ranges", hdr)
		}
	}
}

// TestParseEdgeForms pins what the helper does with the forms a client or
// a hostile caller can write.
func TestParseEdgeForms(t *testing.T) {
	tooBig := "9223372036854775808"
	for _, c := range []struct {
		hdr  string
		spec RangeSpec
		ok   bool
		err  error
	}{
		{"bytes=0-0", RangeSpec{0, 0}, true, nil},
		{"bytes=007-009", RangeSpec{7, 9}, true, nil},
		{"bytes=9223372036854775807-", RangeSpec{9223372036854775807, -1}, true, nil},
		{"bytes=0-9223372036854775807", RangeSpec{0, 9223372036854775807}, true, nil},
		{"bytes=-9223372036854775807", RangeSpec{-1, 9223372036854775807}, true, nil},
		{"bytes=" + tooBig + "-", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=0-" + tooBig, RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=-" + tooBig, RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=-0", RangeSpec{}, false, ErrRangeUnsatisfiable},
		{"bytes=-000", RangeSpec{}, false, ErrRangeUnsatisfiable},
		{"bytes=5-4", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=-5-", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=--5", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=+1-2", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=0x10-", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=1_0-", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=-", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=5", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=1-2-3", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=1 2-3", RangeSpec{}, false, ErrRangeMalformed},
		{"bytes=\u0661-", RangeSpec{}, false, ErrRangeMalformed}, // Arabic-Indic digit
		{"bytes=1-2,", RangeSpec{}, false, ErrMultiRange},
		{"bytes=,", RangeSpec{}, false, ErrMultiRange},
		{"bytes=0-1,0-1", RangeSpec{}, false, ErrMultiRange},
		{"  bytes=1-2  ", RangeSpec{1, 2}, true, nil},
		{"bytes= 1 - 2 ", RangeSpec{1, 2}, true, nil},
		{"\tbytes=\t1-", RangeSpec{1, -1}, true, nil},
		{"BYTES=1-2", RangeSpec{1, 2}, true, nil},
		{"bytes =1-2", RangeSpec{}, false, nil}, // a unit that is not exactly "bytes"
		{"bytes", RangeSpec{}, false, nil},
		{"bytes=", RangeSpec{}, false, nil},
		{"bytes=  ", RangeSpec{}, false, nil},
		{"", RangeSpec{}, false, nil},
		{"items=0-5", RangeSpec{}, false, nil},
		{"=0-5", RangeSpec{}, false, nil},
		{"bytes=0-5\x00", RangeSpec{}, false, ErrRangeMalformed},
	} {
		h := http.Header{}
		h["Range"] = []string{c.hdr}
		spec, ok, err := ParseRange(h)
		if spec != c.spec || ok != c.ok || !errors.Is(err, c.err) || (c.err == nil) != (err == nil) {
			t.Errorf("%q: got %+v %v %v, want %+v %v %v", c.hdr, spec, ok, err, c.spec, c.ok, c.err)
		}
	}
	h := http.Header{"Range": {"bytes=0-1", "bytes=2-3"}}
	if _, ok, err := ParseRange(h); ok || !errors.Is(err, ErrMultiRange) {
		t.Errorf("two field lines: %v %v", ok, err)
	}
	if _, ok, err := ParseRange(http.Header{}); ok || err != nil {
		t.Errorf("no field: %v %v", ok, err)
	}
}

// TestResolveNeverEscapes drives Resolve with extreme specs and sizes.
func TestResolveNeverEscapes(t *testing.T) {
	const m = int64(9223372036854775807)
	for _, size := range []int64{0, 1, 2, 1000, m - 1, m} {
		for _, s := range []RangeSpec{{0, 0}, {0, m}, {m, -1}, {m, m}, {-1, m}, {-1, 1}, {size, -1}, {size - 1, -1}, {max(size-1, 0), m}, {1, 1}} {
			br, err := s.Resolve(size)
			if err != nil {
				if !errors.Is(err, ErrRangeUnsatisfiable) {
					t.Fatalf("%+v/%d: %v", s, size, err)
				}
				continue
			}
			if br.Start < 0 || br.Length < 1 || br.Length > size-br.Start {
				t.Errorf("%+v of %d resolved to %+v", s, size, br)
			}
		}
	}
}

// TestEmptyBodyEveryForm: a zero-length representation answers 200 with
// Content-Length 0 and never calls open, whatever the Range says; a
// "bytes=-0" and a malformed range keep their 416 (the helper's order
// reads the range before the size).
func TestEmptyBodyEveryForm(t *testing.T) {
	for _, rng := range []string{"bytes=0-", "bytes=0-0", "bytes=5-9", "bytes=-5", "items=1-2", "bytes=", "bytes=-0", "bytes=x", "bytes=1-2,3-4"} {
		for _, method := range []string{"GET", "HEAD"} {
			r := httptest.NewRequest(method, "/", nil)
			r.Header.Set("Range", rng)
			w := &headerOnce{ResponseRecorder: httptest.NewRecorder()}
			opened := false
			err := ServeRange(w, r, 0, ETag("e"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) {
				opened = true
				return nil, errors.New("must not open")
			})
			if opened {
				t.Errorf("%s %q: open called for an empty body", method, rng)
			}
			switch rng {
			case "bytes=-0":
				if !errors.Is(err, ErrRangeUnsatisfiable) || w.wrote {
					t.Errorf("%s %q: %v wrote=%v", method, rng, err, w.wrote)
				}
			case "bytes=x":
				if !errors.Is(err, ErrRangeUnsatisfiable) || w.wrote {
					t.Errorf("%s %q: %v wrote=%v", method, rng, err, w.wrote)
				}
			case "bytes=1-2,3-4":
				if !errors.Is(err, ErrMultiRange) || w.wrote {
					t.Errorf("%s %q: %v wrote=%v", method, rng, err, w.wrote)
				}
			default:
				if err != nil || w.Code != 200 || w.Body.Len() != 0 || w.Header().Get("Content-Length") != "0" || w.Header().Get("Content-Range") != "" {
					t.Errorf("%s %q: %d %v len=%d cl=%q cr=%q", method, rng, w.Code, err, w.Body.Len(), w.Header().Get("Content-Length"), w.Header().Get("Content-Range"))
				}
			}
		}
	}
}

// TestHeadNeverOpens: a HEAD carries the headers of the GET and no body,
// and does not read the object.
func TestHeadNeverOpens(t *testing.T) {
	buf := edgeBuf(100)
	for _, c := range []struct {
		rng, cr string
		code    int
	}{{"", "", 200}, {"bytes=10-19", "bytes 10-19/100", 206}, {"bytes=-5", "bytes 95-99/100", 206}} {
		r := httptest.NewRequest("HEAD", "/", nil)
		if c.rng != "" {
			r.Header.Set("Range", c.rng)
		}
		w := &headerOnce{ResponseRecorder: httptest.NewRecorder()}
		err := ServeRange(w, r, 100, ETag("e"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) {
			t.Error("open called for HEAD")
			return io.NopCloser(bytes.NewReader(buf)), nil
		})
		if err != nil || w.Code != c.code || w.Body.Len() != 0 || w.Header().Get("Content-Range") != c.cr {
			t.Errorf("HEAD %q: %d %v body=%d cr=%q", c.rng, w.Code, err, w.Body.Len(), w.Header().Get("Content-Range"))
		}
		wantLen := "100"
		if c.cr != "" {
			wantLen = map[string]string{"bytes 10-19/100": "10", "bytes 95-99/100": "5"}[c.cr]
		}
		if w.Header().Get("Content-Length") != wantLen {
			t.Errorf("HEAD %q: Content-Length %q, want %s", c.rng, w.Header().Get("Content-Length"), wantLen)
		}
	}
}

// TestConditionalEdges covers the validators the callers rely on.
func TestConditionalEdges(t *testing.T) {
	buf := edgeBuf(100)
	tag := ETag("abc")
	type want struct {
		code int
		err  error
		body int // -1: do not check
	}
	for _, c := range []struct {
		name string
		hdr  [][2]string
		opt  RangeOptions
		want want
	}{
		{"if-range current strong", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", tag}}, RangeOptions{}, want{206, nil, 10}},
		{"if-range stale", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", `"zzz"`}}, RangeOptions{}, want{200, nil, 100}},
		{"if-range weak of current", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", "W/" + tag}}, RangeOptions{}, want{200, nil, 100}},
		{"if-range date", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", "Wed, 21 Oct 2015 07:28:00 GMT"}}, RangeOptions{}, want{200, nil, 100}},
		{"if-range current, range past end", [][2]string{{"Range", "bytes=100-"}, {"If-Range", tag}}, RangeOptions{}, want{416, ErrRangeUnsatisfiable, -1}},
		{"if-range stale, range past end is ignored", [][2]string{{"Range", "bytes=100-"}, {"If-Range", `"zzz"`}}, RangeOptions{}, want{200, nil, 100}},
		{"if-range stale, bad range is ignored", [][2]string{{"Range", "bytes=zz"}, {"If-Range", `"zzz"`}}, RangeOptions{}, want{200, nil, 100}},
		{"if-range unquoted tag text", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", "abc"}}, RangeOptions{}, want{200, nil, 100}},
		{"if-range with surrounding space", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", " " + tag + " "}}, RangeOptions{}, want{-1, nil, -1}},
		{"required: no if-range", [][2]string{{"Range", "bytes=10-19"}}, RangeOptions{IfRangeRequired: true}, want{200, nil, 100}},
		{"required: no if-range, past end", [][2]string{{"Range", "bytes=100-"}}, RangeOptions{IfRangeRequired: true}, want{200, nil, 100}},
		{"required: no if-range, -0", [][2]string{{"Range", "bytes=-0"}}, RangeOptions{IfRangeRequired: true}, want{200, nil, 100}},
		{"required: current", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", tag}}, RangeOptions{IfRangeRequired: true}, want{206, nil, 10}},
		{"required: stale", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", `"zzz"`}}, RangeOptions{IfRangeRequired: true}, want{200, nil, 100}},
		{"required: weak", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", "W/" + tag}}, RangeOptions{IfRangeRequired: true}, want{200, nil, 100}},
		{"required: date", [][2]string{{"Range", "bytes=10-19"}, {"If-Range", "Wed, 21 Oct 2015 07:28:00 GMT"}}, RangeOptions{IfRangeRequired: true}, want{200, nil, 100}},
		{"required: current, bad range, ignore", [][2]string{{"Range", "bytes=5-2"}, {"If-Range", tag}}, RangeOptions{IfRangeRequired: true, IgnoreBadRange: true}, want{200, nil, 100}},
		{"required: current, multi, ignore", [][2]string{{"Range", "bytes=1-2,4-5"}, {"If-Range", tag}}, RangeOptions{IfRangeRequired: true, IgnoreBadRange: true}, want{200, nil, 100}},
		{"required: current, -0, ignore still 416", [][2]string{{"Range", "bytes=-0"}, {"If-Range", tag}}, RangeOptions{IfRangeRequired: true, IgnoreBadRange: true}, want{416, ErrRangeUnsatisfiable, -1}},
		{"bad range, default", [][2]string{{"Range", "bytes=5-2"}}, RangeOptions{}, want{416, ErrRangeUnsatisfiable, -1}},
		{"multi, default", [][2]string{{"Range", "bytes=1-2,4-5"}}, RangeOptions{}, want{0, ErrMultiRange, -1}},
		{"multi lines, default", [][2]string{{"Range", "bytes=1-2"}, {"Range", "bytes=4-5"}}, RangeOptions{}, want{0, ErrMultiRange, -1}},
		{"multi, ignore", [][2]string{{"Range", "bytes=1-2,4-5"}}, RangeOptions{IgnoreBadRange: true}, want{200, nil, 100}},
		{"other unit", [][2]string{{"Range", "items=1-2"}}, RangeOptions{}, want{200, nil, 100}},
		{"none-match current", [][2]string{{"If-None-Match", tag}}, RangeOptions{}, want{304, nil, 0}},
		{"none-match weak current", [][2]string{{"If-None-Match", "W/" + tag}}, RangeOptions{}, want{304, nil, 0}},
		{"none-match star", [][2]string{{"If-None-Match", "*"}}, RangeOptions{}, want{304, nil, 0}},
		{"none-match list", [][2]string{{"If-None-Match", `"x", ` + tag + `, "y"`}}, RangeOptions{}, want{304, nil, 0}},
		{"none-match lines", [][2]string{{"If-None-Match", `"x"`}, {"If-None-Match", tag}}, RangeOptions{}, want{304, nil, 0}},
		{"none-match stale", [][2]string{{"If-None-Match", `"x"`}}, RangeOptions{}, want{200, nil, 100}},
		{"none-match prefix of tag", [][2]string{{"If-None-Match", `"ab"`}}, RangeOptions{}, want{200, nil, 100}},
		{"none-match beats range", [][2]string{{"If-None-Match", tag}, {"Range", "bytes=0-9"}}, RangeOptions{}, want{304, nil, 0}},
		{"none-match beats bad range", [][2]string{{"If-None-Match", tag}, {"Range", "bytes=-0"}}, RangeOptions{}, want{304, nil, 0}},
		{"none-match stale, range", [][2]string{{"If-None-Match", `"x"`}, {"Range", "bytes=0-9"}}, RangeOptions{}, want{206, nil, 10}},
		{"match current", [][2]string{{"If-Match", tag}}, RangeOptions{}, want{200, nil, 100}},
		{"match star", [][2]string{{"If-Match", "*"}}, RangeOptions{}, want{200, nil, 100}},
		{"match stale", [][2]string{{"If-Match", `"x"`}}, RangeOptions{}, want{0, ErrPreconditionFailed, -1}},
		{"match weak current", [][2]string{{"If-Match", "W/" + tag}}, RangeOptions{}, want{0, ErrPreconditionFailed, -1}},
		{"match list with current", [][2]string{{"If-Match", `"x", ` + tag}}, RangeOptions{}, want{200, nil, 100}},
		{"match garbage", [][2]string{{"If-Match", "abc"}}, RangeOptions{}, want{0, ErrPreconditionFailed, -1}},
		{"match beats range", [][2]string{{"If-Match", `"x"`}, {"Range", "bytes=0-9"}}, RangeOptions{}, want{0, ErrPreconditionFailed, -1}},
		{"match before none-match", [][2]string{{"If-Match", `"x"`}, {"If-None-Match", tag}}, RangeOptions{}, want{0, ErrPreconditionFailed, -1}},
	} {
		hdr := http.Header{}
		for _, kv := range c.hdr {
			hdr.Add(kv[0], kv[1])
		}
		w, err := serveBuf(t, "GET", hdr, buf, tag, c.opt)
		if c.want.code == -1 {
			continue
		}
		if !errors.Is(err, c.want.err) || (err == nil) != (c.want.err == nil) {
			t.Errorf("%s: err %v, want %v", c.name, err, c.want.err)
			continue
		}
		if err != nil {
			if w.wrote {
				t.Errorf("%s: wrote a status with %v", c.name, err)
			}
			continue
		}
		if w.Code != c.want.code || c.want.body >= 0 && w.Body.Len() != c.want.body {
			t.Errorf("%s: %d with %d bytes, want %d with %d", c.name, w.Code, w.Body.Len(), c.want.code, c.want.body)
		}
		if w.Header().Get("ETag") != tag {
			t.Errorf("%s: ETag %q", c.name, w.Header().Get("ETag"))
		}
	}
}

// TestNoneMatchOnUnsafeMethod: a matching If-None-Match on a method other
// than GET or HEAD is a 412, never a 304.
func TestNoneMatchOnUnsafeMethod(t *testing.T) {
	buf := edgeBuf(10)
	w, err := serveBuf(t, "POST", http.Header{"If-None-Match": {ETag("a")}}, buf, ETag("a"), RangeOptions{})
	if !errors.Is(err, ErrPreconditionFailed) || w.wrote {
		t.Fatalf("%v wrote=%v", err, w.wrote)
	}
}

// TestNotModifiedKeepsCacheFields: the 304 carries the ETag and the cache
// fields the caller set, and drops the entity's own.
func TestNotModifiedKeepsCacheFields(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("If-None-Match", ETag("a"))
	w := httptest.NewRecorder()
	w.Header().Set("Cache-Control", "private, max-age=60")
	w.Header().Set("Content-Type", "audio/flac")
	err := ServeRange(w, r, 10, ETag("a"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) { return nil, errors.New("no") })
	h := w.Header()
	if err != nil || w.Code != 304 || h.Get("Cache-Control") == "" || h.Get("ETag") != ETag("a") || h.Get("Content-Type") != "" || h.Get("Content-Length") != "" || w.Body.Len() != 0 {
		t.Fatalf("%d %v %v", w.Code, err, h)
	}
}

// failWriter fails after n bytes, as a client that went away does, and
// counts status lines.
type failWriter struct {
	h       http.Header
	n       int
	got     int
	headers []int
}

func (f *failWriter) Header() http.Header { return f.h }
func (f *failWriter) WriteHeader(c int)   { f.headers = append(f.headers, c) }
func (f *failWriter) Write(b []byte) (int, error) {
	if f.got+len(b) > f.n {
		k := f.n - f.got
		f.got = f.n
		return k, errors.New("broken pipe")
	}
	f.got += len(b)
	return len(b), nil
}

// TestFailuresAreNeverSuccess: an open error, a short source and a client
// that leaves are errors, and at most one status line goes out.
func TestFailuresAreNeverSuccess(t *testing.T) {
	buf := edgeBuf(100)
	openErr := errors.New("disk gone")

	r := httptest.NewRequest("GET", "/", nil)
	w := &failWriter{h: http.Header{}, n: 1 << 20}
	err := ServeRange(w, r, 100, ETag("a"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) { return nil, openErr })
	if !errors.Is(err, openErr) || errors.Is(err, ErrIncomplete) || len(w.headers) != 0 {
		t.Errorf("open error: %v headers %v", err, w.headers)
	}

	for _, short := range []int{0, 1, 59} {
		r = httptest.NewRequest("GET", "/", nil)
		w = &failWriter{h: http.Header{}, n: 1 << 20}
		err = ServeRange(w, r, 100, ETag("a"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(buf[:short])), nil
		})
		if !errors.Is(err, ErrIncomplete) || !errors.Is(err, io.ErrUnexpectedEOF) || len(w.headers) != 1 {
			t.Errorf("short %d: %v headers %v", short, err, w.headers)
		}
	}

	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Range", "bytes=10-89")
	w = &failWriter{h: http.Header{}, n: 5}
	closed := false
	err = ServeRange(w, r, 100, ETag("a"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) {
		return closeSpy{bytes.NewReader(buf[10:]), &closed}, nil
	})
	if !errors.Is(err, ErrIncomplete) || len(w.headers) != 1 || w.headers[0] != 206 || !closed {
		t.Errorf("client gone: %v headers %v closed %v", err, w.headers, closed)
	}

	// A source with more bytes than the range is cut at the range.
	r = httptest.NewRequest("GET", "/", nil)
	r.Header.Set("Range", "bytes=0-9")
	rec := httptest.NewRecorder()
	err = ServeRange(rec, r, 100, ETag("a"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(buf)), nil
	})
	if err != nil || rec.Body.Len() != 10 {
		t.Errorf("long source: %v %d bytes", err, rec.Body.Len())
	}
}

type closeSpy struct {
	io.Reader
	closed *bool
}

func (c closeSpy) Close() error { *c.closed = true; return nil }

// TestListEdges: malformed validator lists.
func TestListEdges(t *testing.T) {
	tag := ETag("a")
	for _, c := range []struct {
		list string
		want bool
	}{
		{tag, true}, {"W/" + tag, true}, {`"b","a"`, true}, {`"b",` + tag, true}, {`,,` + tag, true},
		{`"b" ` + tag, true}, // space instead of a comma: lenient, documented here
		{`"unterminated`, false}, {`"b", "unterminated, ` + tag, false}, {"", false}, {"a", false},
		{"*", true}, {" * ", true}, {`"b", *`, true},
		{"W/", false}, {`W/"a`, false}, {"\"a\x00\"", false},
	} {
		if got := NoneMatch(http.Header{"If-None-Match": {c.list}}, tag); got != c.want {
			t.Errorf("If-None-Match %q: %v, want %v", c.list, got, c.want)
		}
	}
	if NoneMatch(http.Header{"If-None-Match": {`""`}}, "") {
		t.Error(`empty tag matched ""`)
	}
}

// TestClientLeavesMidBody runs a real connection: the reader hangs up
// after a few bytes and the handler must see ErrIncomplete, with one
// status line and nothing logged by net/http about a second one.
func TestClientLeavesMidBody(t *testing.T) {
	buf := edgeBuf(8 << 20)
	got := make(chan error, 1)
	var logs bytes.Buffer
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- ServeRange(w, r, int64(len(buf)), ETag("big"), RangeOptions{}, func(br ByteRange) (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(buf[br.Start:])), nil
		})
	}))
	srv.Config.ErrorLog = log.New(&logs, "", 0)
	srv.Start()
	defer srv.Close()

	req, _ := http.NewRequest("GET", srv.URL, nil)
	req.Header.Set("Range", "bytes=100-")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 206 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	first := make([]byte, 16)
	if _, err := io.ReadFull(resp.Body, first); err != nil || !bytes.Equal(first, buf[100:116]) {
		t.Fatalf("first bytes: %v", err)
	}
	resp.Body.Close()
	select {
	case err := <-got:
		if !errors.Is(err, ErrIncomplete) {
			t.Fatalf("handler saw %v, want ErrIncomplete", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("handler did not notice the client leaving")
	}
	if strings.Contains(logs.String(), "superfluous") {
		t.Fatalf("second status line: %s", logs.String())
	}
}
