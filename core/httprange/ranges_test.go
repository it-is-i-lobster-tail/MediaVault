package httprange

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const rangeBody = "0123456789abcdefghijklmnopqrstuvwxyz" // 36 bytes

// headerOnce records whether the status line was written.
type headerOnce struct {
	*httptest.ResponseRecorder
	wrote bool
}

func (w *headerOnce) WriteHeader(code int) {
	w.wrote = true
	w.ResponseRecorder.WriteHeader(code)
}

func (w *headerOnce) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseRecorder.Write(b)
}

func serveRange(method string, hdr []string, body, etag string, o RangeOptions) (*headerOnce, int, error) {
	r := httptest.NewRequest(method, "/", nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Add(hdr[i], hdr[i+1])
	}
	w := &headerOnce{ResponseRecorder: httptest.NewRecorder()}
	opened := 0
	err := ServeRange(w, r, int64(len(body)), etag, o, func(br ByteRange) (io.ReadCloser, error) {
		opened++
		return io.NopCloser(strings.NewReader(body[br.Start : br.Start+br.Length])), nil
	})
	return w, opened, err
}

// TestServeRange carries the cases of the three parsers this replaced (the
// audio transport's, which agreed with http.ServeContent; the video
// download segment's, which needs If-Range and ignores bad ranges; the
// audio transcoder's start-of-range check) and the answers every caller
// relies on.
func TestServeRange(t *testing.T) {
	tag := ETag("abc")
	strict := RangeOptions{}
	segment := RangeOptions{IfRangeRequired: true, IgnoreBadRange: true}
	cases := []struct {
		name   string
		method string
		hdr    []string
		body   string
		o      RangeOptions
		status int   // 0: an error, nothing written
		err    error // with status 0
		from   int   // the body is body[from:to] (to 0: none)
		to     int
		cr     string
	}{
		{"whole", "GET", nil, rangeBody, strict, 200, nil, 0, 36, ""},
		{"first byte", "GET", []string{"Range", "bytes=0-0"}, rangeBody, strict, 206, nil, 0, 1, "bytes 0-0/36"},
		{"last byte", "GET", []string{"Range", "bytes=35-35"}, rangeBody, strict, 206, nil, 35, 36, "bytes 35-35/36"},
		{"open-ended", "GET", []string{"Range", "bytes=35-"}, rangeBody, strict, 206, nil, 35, 36, "bytes 35-35/36"},
		{"open from 0", "GET", []string{"Range", "bytes=0-"}, rangeBody, strict, 206, nil, 0, 36, "bytes 0-35/36"},
		{"suffix", "GET", []string{"Range", "bytes=-10"}, rangeBody, strict, 206, nil, 26, 36, "bytes 26-35/36"},
		{"suffix of all", "GET", []string{"Range", "bytes=-36"}, rangeBody, strict, 206, nil, 0, 36, "bytes 0-35/36"},
		{"suffix past the start", "GET", []string{"Range", "bytes=-1000"}, rangeBody, strict, 206, nil, 0, 36, "bytes 0-35/36"},
		{"end clamped", "GET", []string{"Range", "bytes=30-1000"}, rangeBody, strict, 206, nil, 30, 36, "bytes 30-35/36"},
		{"end at max int64", "GET", []string{"Range", "bytes=0-9223372036854775807"}, rangeBody, strict, 206, nil, 0, 36, "bytes 0-35/36"},
		{"whitespace", "GET", []string{"Range", "bytes= 3 - 4 "}, rangeBody, strict, 206, nil, 3, 5, "bytes 3-4/36"},
		{"unit case", "GET", []string{"Range", "Bytes=3-4"}, rangeBody, strict, 206, nil, 3, 5, "bytes 3-4/36"},
		{"past the end", "GET", []string{"Range", "bytes=36-"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"past the end, bounded", "GET", []string{"Range", "bytes=36-40"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"start at max int64", "GET", []string{"Range", "bytes=9223372036854775807-"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"empty suffix", "GET", []string{"Range", "bytes=-0"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"empty suffix, two zeros", "GET", []string{"Range", "bytes=-00"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"backwards", "GET", []string{"Range", "bytes=5-2"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"letters", "GET", []string{"Range", "bytes=a-b"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"overflow", "GET", []string{"Range", "bytes=99999999999999999999-"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"signed", "GET", []string{"Range", "bytes=+5-"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"no dash", "GET", []string{"Range", "bytes=5"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"double dash", "GET", []string{"Range", "bytes=--1"}, rangeBody, strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"several", "GET", []string{"Range", "bytes=0-1,5-6"}, rangeBody, strict, 0, ErrMultiRange, 0, 0, ""},
		{"trailing comma", "GET", []string{"Range", "bytes=0-1,"}, rangeBody, strict, 0, ErrMultiRange, 0, 0, ""},
		{"two field lines", "GET", []string{"Range", "bytes=0-1", "Range", "bytes=2-3"}, rangeBody, strict, 0, ErrMultiRange, 0, 0, ""},
		{"other unit ignored", "GET", []string{"Range", "items=0-1"}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"empty set ignored", "GET", []string{"Range", "bytes="}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"blank set ignored", "GET", []string{"Range", "bytes= "}, rangeBody, strict, 200, nil, 0, 36, ""},
		// If-Range: a strong tag equal to ours, nothing else.
		{"If-Range match", "GET", []string{"Range", "bytes=3-", "If-Range", tag}, rangeBody, strict, 206, nil, 3, 36, "bytes 3-35/36"},
		{"If-Range other tag", "GET", []string{"Range", "bytes=3-", "If-Range", `"other"`}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-Range weak", "GET", []string{"Range", "bytes=3-", "If-Range", "W/" + tag}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-Range date", "GET", []string{"Range", "bytes=3-", "If-Range", "Mon, 14 Dec 2026 10:00:00 GMT"}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-Range junk", "GET", []string{"Range", "bytes=3-", "If-Range", "junk"}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-Range mismatch hides a bad range", "GET", []string{"Range", "bytes=36-", "If-Range", `"other"`}, rangeBody, strict, 200, nil, 0, 36, ""},
		// Preconditions, in RFC 9110's order.
		{"If-None-Match", "GET", []string{"If-None-Match", tag}, rangeBody, strict, 304, nil, 0, 0, ""},
		{"If-None-Match weak", "GET", []string{"If-None-Match", "W/" + tag}, rangeBody, strict, 304, nil, 0, 0, ""},
		{"If-None-Match list", "GET", []string{"If-None-Match", `"x", ` + tag}, rangeBody, strict, 304, nil, 0, 0, ""},
		{"If-None-Match lines", "GET", []string{"If-None-Match", `"x"`, "If-None-Match", tag}, rangeBody, strict, 304, nil, 0, 0, ""},
		{"If-None-Match star", "GET", []string{"If-None-Match", "*"}, rangeBody, strict, 304, nil, 0, 0, ""},
		{"If-None-Match HEAD", "HEAD", []string{"If-None-Match", tag}, rangeBody, strict, 304, nil, 0, 0, ""},
		{"If-None-Match other", "GET", []string{"If-None-Match", `"x"`}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-None-Match malformed", "GET", []string{"If-None-Match", `abc`}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-None-Match beats a bad range", "GET", []string{"If-None-Match", tag, "Range", "bytes=99-"}, rangeBody, strict, 304, nil, 0, 0, ""},
		{"If-None-Match on PUT", "PUT", []string{"If-None-Match", tag}, rangeBody, strict, 0, ErrPreconditionFailed, 0, 0, ""},
		{"If-Match", "GET", []string{"If-Match", tag, "Range", "bytes=0-1"}, rangeBody, strict, 206, nil, 0, 2, "bytes 0-1/36"},
		{"If-Match list", "GET", []string{"If-Match", `"b", ` + tag}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-Match star", "GET", []string{"If-Match", "*"}, rangeBody, strict, 200, nil, 0, 36, ""},
		{"If-Match weak", "GET", []string{"If-Match", "W/" + tag}, rangeBody, strict, 0, ErrPreconditionFailed, 0, 0, ""},
		{"If-Match other", "GET", []string{"If-Match", `"b"`}, rangeBody, strict, 0, ErrPreconditionFailed, 0, 0, ""},
		{"If-Match before If-None-Match", "GET", []string{"If-Match", `"b"`, "If-None-Match", tag}, rangeBody, strict, 0, ErrPreconditionFailed, 0, 0, ""},
		// HEAD: the headers of the GET, no body.
		{"HEAD", "HEAD", nil, rangeBody, strict, 200, nil, 0, 0, ""},
		{"HEAD range", "HEAD", []string{"Range", "bytes=2-5"}, rangeBody, strict, 206, nil, 0, 0, "bytes 2-5/36"},
		// An empty representation is whole whatever the range, except an
		// empty suffix, which no representation satisfies.
		{"empty", "GET", nil, "", strict, 200, nil, 0, 0, ""},
		{"empty, range", "GET", []string{"Range", "bytes=0-"}, "", strict, 200, nil, 0, 0, ""},
		{"empty, suffix", "GET", []string{"Range", "bytes=-5"}, "", strict, 200, nil, 0, 0, ""},
		{"empty, empty suffix", "GET", []string{"Range", "bytes=-0"}, "", strict, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */0"},
		// A download segment: a range needs a matching If-Range, and a bad
		// or multi range gets the whole segment.
		{"segment range", "GET", []string{"Range", "bytes=3-", "If-Range", tag}, rangeBody, segment, 206, nil, 3, 36, "bytes 3-35/36"},
		{"segment suffix", "GET", []string{"Range", "bytes=-4", "If-Range", tag}, rangeBody, segment, 206, nil, 32, 36, "bytes 32-35/36"},
		{"segment without If-Range", "GET", []string{"Range", "bytes=3-"}, rangeBody, segment, 200, nil, 0, 36, ""},
		{"segment weak If-Range", "GET", []string{"Range", "bytes=3-", "If-Range", "W/" + tag}, rangeBody, segment, 200, nil, 0, 36, ""},
		{"segment date If-Range", "GET", []string{"Range", "bytes=3-", "If-Range", "Mon, 14 Dec 2026 10:00:00 GMT"}, rangeBody, segment, 200, nil, 0, 36, ""},
		{"segment several", "GET", []string{"Range", "bytes=0-1,3-4", "If-Range", tag}, rangeBody, segment, 200, nil, 0, 36, ""},
		{"segment backwards", "GET", []string{"Range", "bytes=5-2", "If-Range", tag}, rangeBody, segment, 200, nil, 0, 36, ""},
		{"segment letters", "GET", []string{"Range", "bytes=x-", "If-Range", tag}, rangeBody, segment, 200, nil, 0, 36, ""},
		{"segment overflow", "GET", []string{"Range", "bytes=99999999999999999999-", "If-Range", tag}, rangeBody, segment, 200, nil, 0, 36, ""},
		{"segment past the end", "GET", []string{"Range", "bytes=36-", "If-Range", tag}, rangeBody, segment, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
		{"segment empty suffix", "GET", []string{"Range", "bytes=-0", "If-Range", tag}, rangeBody, segment, 0, ErrRangeUnsatisfiable, 0, 0, "bytes */36"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w, opened, err := serveRange(c.method, c.hdr, c.body, tag, c.o)
			h := w.Header()
			if c.status == 0 {
				if !errors.Is(err, c.err) || w.wrote || opened != 0 {
					t.Fatalf("err %v, wrote %t, opened %d; want %v with nothing written", err, w.wrote, opened, c.err)
				}
				if h.Get("Content-Range") != c.cr || h.Get("Content-Length") != "" {
					t.Errorf("Content-Range %q, Content-Length %q", h.Get("Content-Range"), h.Get("Content-Length"))
				}
				return
			}
			if err != nil || w.Code != c.status {
				t.Fatalf("%d, %v; want %d", w.Code, err, c.status)
			}
			if h.Get("ETag") != tag {
				t.Errorf("ETag %q", h.Get("ETag"))
			}
			if h.Get("Content-Range") != c.cr {
				t.Errorf("Content-Range %q, want %q", h.Get("Content-Range"), c.cr)
			}
			var want string
			if c.to > 0 {
				want = c.body[c.from:c.to]
			}
			if w.Body.String() != want {
				t.Errorf("body %q, want %q", w.Body.String(), want)
			}
			switch {
			case c.status == 304:
				if h.Get("Content-Length") != "" || opened != 0 {
					t.Errorf("304 with Content-Length %q, opened %d", h.Get("Content-Length"), opened)
				}
			case c.method == "HEAD":
				// The length the GET would send.
				full := strings.TrimPrefix(c.cr, "bytes ")
				n := len(c.body)
				if a, b, ok := strings.Cut(strings.Split(full, "/")[0], "-"); ok && c.cr != "" {
					x, _ := strconv.Atoi(a)
					y, _ := strconv.Atoi(b)
					n = y - x + 1
				}
				if h.Get("Content-Length") != strconv.Itoa(n) || opened != 0 {
					t.Errorf("HEAD Content-Length %q (want %d), opened %d", h.Get("Content-Length"), n, opened)
				}
			default:
				if h.Get("Content-Length") != strconv.Itoa(len(want)) || h.Get("Accept-Ranges") != "bytes" {
					t.Errorf("Content-Length %q for %d bytes, Accept-Ranges %q", h.Get("Content-Length"), len(want), h.Get("Accept-Ranges"))
				}
			}
		})
	}
}

// TestServeRangeAgreesWithServeContent: in the strict mode the audio
// transport uses, every single range http.ServeContent answers with 416
// is ErrRangeUnsatisfiable here (so no plain-text 416 escapes), and every
// other is served the same; an empty suffix, which ServeContent answers
// with an empty 206, is refused, and an empty representation with a
// suffix range (ServeContent: a 206 "bytes 0--1/0") is a whole 200.
// ServeContent answers an empty representation's malformed range "4-2"
// with a 200 (it stops reading at the start); here it is 416.
func TestServeRangeAgreesWithServeContent(t *testing.T) {
	for _, size := range []int{0, 10} {
		for _, rng := range []string{"", "bytes=", "bytes= ", "bytes=0-", "bytes=9-", "bytes=10-", "bytes=30-40",
			"bytes=-2", "bytes=-0", "bytes=-20", "bytes=--1", "bytes=-", "bytes=4-2", "bytes=2-4", "bytes=2-x", "bytes=x-",
			"bytes=-1-", "bytes=5", "bytes= 3 - 4 ", "bytes=0-99", "bytes=-1"} {
			body := strings.Repeat("x", size)
			r := httptest.NewRequest("GET", "/", nil)
			if rng != "" {
				r.Header.Set("Range", rng)
			}
			ref := httptest.NewRecorder()
			http.ServeContent(ref, r, "a", time.Time{}, strings.NewReader(body))
			var hdr []string
			if rng != "" {
				hdr = []string{"Range", rng}
			}
			w, _, err := serveRange("GET", hdr, body, ETag("a"), RangeOptions{})
			switch {
			case rng == "bytes=-0":
				if !errors.Is(err, ErrRangeUnsatisfiable) {
					t.Errorf("size %d %q: %v, want unsatisfiable", size, rng, err)
				}
			case ref.Code == 416:
				if !errors.Is(err, ErrRangeUnsatisfiable) || w.Header().Get("Content-Range") != "bytes */"+strconv.Itoa(size) {
					t.Errorf("size %d %q: %v %q, ServeContent 416", size, rng, err, w.Header().Get("Content-Range"))
				}
			case size == 0 && malformed(rng):
				// ServeContent reads no further than a start past the end;
				// a malformed range is 416 whatever the size.
				if !errors.Is(err, ErrRangeUnsatisfiable) {
					t.Errorf("size 0 %q: %v, want unsatisfiable", rng, err)
				}
			case size == 0:
				if err != nil || w.Code != 200 || w.Body.Len() != 0 {
					t.Errorf("size 0 %q: %d %v", rng, w.Code, err)
				}
			default:
				if err != nil || w.Code != ref.Code || w.Body.String() != ref.Body.String() || w.Header().Get("Content-Range") != ref.Header().Get("Content-Range") {
					t.Errorf("size %d %q: %d %q %q, ServeContent %d %q %q", size, rng, w.Code, w.Body, w.Header().Get("Content-Range"),
						ref.Code, ref.Body, ref.Header().Get("Content-Range"))
				}
			}
		}
	}
}

func malformed(rng string) bool {
	_, _, err := ParseRange(http.Header{"Range": {rng}})
	return errors.Is(err, ErrRangeMalformed)
}

// TestParseRange pins what a caller that reads only where a range starts
// (the live transcoder) sees.
func TestParseRange(t *testing.T) {
	h := func(v ...string) http.Header { return http.Header{"Range": v} }
	for _, c := range []struct {
		h    http.Header
		spec RangeSpec
		ok   bool
		err  error
	}{
		{nil, RangeSpec{}, false, nil},
		{h("bytes=0-"), RangeSpec{0, -1}, true, nil},
		{h("bytes=0-1"), RangeSpec{0, 1}, true, nil},
		{h("bytes=100-"), RangeSpec{100, -1}, true, nil},
		{h("bytes=-500"), RangeSpec{-1, 500}, true, nil},
		{h("items=1-2"), RangeSpec{}, false, nil},
		{h("bytes"), RangeSpec{}, false, nil},
		{h("bytes="), RangeSpec{}, false, nil},
		{h("bytes=x-"), RangeSpec{}, false, ErrRangeMalformed},
		{h("bytes=5"), RangeSpec{}, false, ErrRangeMalformed},
		{h("bytes=-"), RangeSpec{}, false, ErrRangeMalformed},
		{h("bytes=0-1,5-6"), RangeSpec{}, false, ErrMultiRange},
		{h("bytes=0-1", "bytes=2-3"), RangeSpec{}, false, ErrMultiRange},
		{h("bytes=-0"), RangeSpec{}, false, ErrRangeUnsatisfiable},
		{h("bytes=-00"), RangeSpec{}, false, ErrRangeUnsatisfiable},
	} {
		spec, ok, err := ParseRange(c.h)
		if spec != c.spec || ok != c.ok || !errors.Is(err, c.err) || (err == nil) != (c.err == nil) {
			t.Errorf("%v: %+v %t %v, want %+v %t %v", c.h, spec, ok, err, c.spec, c.ok, c.err)
		}
	}
}

// TestServeRangeBodyFailures: a failure to open is answered by the caller
// (nothing written); a failure once the status line is out is
// ErrIncomplete, so the caller aborts instead of ending cleanly.
func TestServeRangeBodyFailures(t *testing.T) {
	broken := errors.New("chunk failed authentication")
	r := httptest.NewRequest("GET", "/", nil)
	w := &headerOnce{ResponseRecorder: httptest.NewRecorder()}
	err := ServeRange(w, r, 36, ETag("a"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) { return nil, broken })
	if err != broken || w.wrote || w.Header().Get("Content-Length") != "" || w.Header().Get("Accept-Ranges") != "" {
		t.Errorf("open failure: %v, wrote %t, %v", err, w.wrote, w.Header())
	}
	for name, rd := range map[string]io.Reader{
		"read error": io.MultiReader(strings.NewReader("0123"), iotestErr{broken}),
		"short body": strings.NewReader("0123"),
	} {
		w := &headerOnce{ResponseRecorder: httptest.NewRecorder()}
		closed := false
		err := ServeRange(w, r, 36, ETag("a"), RangeOptions{}, func(ByteRange) (io.ReadCloser, error) {
			return closer{rd, &closed}, nil
		})
		if !errors.Is(err, ErrIncomplete) || !w.wrote || w.Code != 200 || !closed {
			t.Errorf("%s: %v, wrote %t, %d, closed %t", name, err, w.wrote, w.Code, closed)
		}
		if name == "read error" && !errors.Is(err, broken) {
			t.Errorf("%s: %v does not carry the cause", name, err)
		}
	}
}

type iotestErr struct{ err error }

func (e iotestErr) Read([]byte) (int, error) { return 0, e.err }

type closer struct {
	io.Reader
	closed *bool
}

func (c closer) Close() error { *c.closed = true; return nil }

func TestETagLists(t *testing.T) {
	for _, c := range []struct {
		list         string
		strong, weak bool
	}{
		{`"a"`, true, true}, {`"b", "a"`, true, true}, {`"b","a"`, true, true}, {`*`, true, true},
		{`W/"a"`, false, true}, {`"b"`, false, false}, {`a`, false, false}, {`"a`, false, false},
		{`"b" junk, "a"`, false, false}, {`, ,"a"`, true, true}, {`"a,b", "a"`, true, true},
		// After "*" or a tag only whitespace, then a comma or the end; a
		// malformed list names nothing from the fault on.
		{`*abc`, false, false}, {`* , "x"`, true, true}, {`"a"junk`, false, false}, {`"a" "b"`, false, false},
		{`"a",,"b"`, true, true}, {`W/"a"x`, false, false}, {`W/`, false, false}, {`"x", *abc`, false, false},
	} {
		h := http.Header{"X": {c.list}}
		if got := listNames(h, "X", `"a"`, false, true); got != c.strong {
			t.Errorf("%s strong: %t", c.list, got)
		}
		if got := listNames(h, "X", `"a"`, true, true); got != c.weak {
			t.Errorf("%s weak: %t", c.list, got)
		}
	}
	if listNames(http.Header{"X": {`""`}}, "X", "", true, true) {
		t.Error("an empty validator matched")
	}
	// NamesTag: the wildcard names no revision; a named tag still counts.
	for list, want := range map[string]bool{`*`: false, `* , "x"`: false, `*, W/"a"`: true, `"x", "a"`: true, `"x"`: false} {
		h := http.Header{"If-None-Match": {list}}
		if got := NamesTag(h, `"a"`); got != want {
			t.Errorf("NamesTag %s: %t", list, got)
		}
		if got := NoneMatch(h, `"a"`); got != (want || strings.HasPrefix(list, "*")) {
			t.Errorf("NoneMatch %s: %t", list, got)
		}
	}
}

// FuzzParseRange: whatever the header, the parse and the resolved range
// stay inside the representation, and ServeRange never answers a
// multipart or out-of-bounds body.
func FuzzParseRange(f *testing.F) {
	for _, s := range []string{"bytes=0-", "bytes=0-1", "bytes=10-20", "bytes=-5", "bytes=-0", "bytes=5-2", "bytes=0-1,5-6",
		"bytes=", "bytes= 3 - 4 ", "items=1-2", "bytes=99999999999999999999-", "bytes=9223372036854775807-", "Bytes=1-", "bytes=--1", "bytes=+1-"} {
		f.Add(s, int64(36))
		f.Add(s, int64(0))
	}
	f.Fuzz(func(t *testing.T, s string, size int64) {
		if size < 0 || size > 1<<40 {
			return
		}
		spec, ok, err := ParseRange(http.Header{"Range": {s}})
		if err != nil && ok {
			t.Fatalf("%q: ok with %v", s, err)
		}
		if !ok {
			return
		}
		if spec.Start < -1 || spec.End < -1 || spec.Start == -1 && spec.End < 1 || spec.Start >= 0 && spec.End >= 0 && spec.End < spec.Start {
			t.Fatalf("%q: %+v", s, spec)
		}
		br, err := spec.Resolve(size)
		if err == nil && (br.Start < 0 || br.Length < 1 || br.Start+br.Length > size) {
			t.Fatalf("%q size %d: %+v", s, size, br)
		}
		if size <= 1<<16 {
			body := strings.Repeat("x", int(size))
			w, _, err := serveRange("GET", []string{"Range", s}, body, ETag("a"), RangeOptions{})
			if err == nil && (w.Body.Len() > int(size) || strings.HasPrefix(w.Header().Get("Content-Type"), "multipart/")) {
				t.Fatalf("%q: %d bytes, %q", s, w.Body.Len(), w.Header().Get("Content-Type"))
			}
		}
	})
}
