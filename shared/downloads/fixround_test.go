package downloads

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

// serveAbortable serves a request and reports whether the handler aborted
// the response (http.ErrAbortHandler), as the server would by resetting the
// stream instead of ending the body cleanly.
func (f *fx) serveAbortable(method, path string, h map[string]string) (w *httptest.ResponseRecorder, aborted bool) {
	f.t.Helper()
	w = httptest.NewRecorder()
	defer func() {
		if v := recover(); v != nil {
			if v != http.ErrAbortHandler {
				panic(v)
			}
			aborted = true
		}
	}()
	f.h.ServeHTTP(w, audiocoretest.Request(f.leaf, method, path, "", h))
	return w, false
}

func (f *fx) downloadCount() int {
	f.t.Helper()
	var n int
	if e := f.app.Read().QueryRow("SELECT count(*) FROM audio_downloads WHERE device=?", f.device).Scan(&n); e != nil {
		f.t.Fatal(e)
	}
	return n
}

// D2: a multi-item create is all-or-nothing.
func TestCreateIsAtomic(t *testing.T) {
	f := newFx(t, nil, nil)
	book1, _ := f.addBook("One", mp3(128, 60_000))
	book2, _ := f.addBook("Two", mp3(128, 60_000))
	items := func(ids ...string) string {
		var parts []string
		for _, id := range ids {
			parts = append(parts, `{"kind":"book","id":"`+id+`","profile":"32"}`)
		}
		return `{"items":[` + strings.Join(parts, ",") + `]}`
	}
	// A missing item after a good one creates nothing.
	f.problem(f.as("POST", "/v1/me/downloads", items(book1, audiocore.NewID()), nil), 404, "not_found")
	if n := f.downloadCount(); n != 0 {
		t.Fatalf("%d downloads left behind by a failed request", n)
	}
	if calls := f.fake.Calls(); len(calls) != 0 {
		t.Fatalf("failed request started encodes %v", calls)
	}
	// Repeated items answer the same download.
	v := decode[struct{ Downloads []Download }](t, f.mustStatus(f.as("POST", "/v1/me/downloads", items(book1, book1), nil), 201))
	if len(v.Downloads) != 2 || v.Downloads[0].ID != v.Downloads[1].ID || f.downloadCount() != 1 {
		t.Fatalf("repeated item %+v", v.Downloads)
	}
	// Reaching the device limit part-way through creates nothing.
	if e := f.app.Write(t.Context(), func(tx *sql.Tx) error {
		for i := f.downloadCount(); i < maxDownloads-1; i++ {
			if _, e := tx.Exec("INSERT INTO audio_downloads(id,account,device,kind,item_id,profile,state,revision,created_ns,updated_ns) VALUES(?,?,?,?,?,?,?,?,?,?)",
				audiocore.NewID(), "listener", f.device, "book", audiocore.NewID(), "32", "ready", audiocore.NewID(), 1, 1); e != nil {
				return e
			}
		}
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	book3, _ := f.addBook("Three", mp3(128, 60_000))
	f.problem(f.as("POST", "/v1/me/downloads", items(book2, book3), nil), 409, "download_limit")
	if n := f.downloadCount(); n != maxDownloads-1 {
		t.Fatalf("limit hit mid-request left %d downloads, want %d", n, maxDownloads-1)
	}
	// An existing download does not count against the limit again.
	v = decode[struct{ Downloads []Download }](t, f.mustStatus(f.as("POST", "/v1/me/downloads", items(book1, book2), nil), 201))
	if len(v.Downloads) != 2 || f.downloadCount() != maxDownloads {
		t.Fatalf("at the limit %d", f.downloadCount())
	}
}

// List routes parse their query strictly.
func TestListQueriesAreStrict(t *testing.T) {
	f := newFx(t, nil, nil)
	for _, q := range []string{"bogus=1", "limit=%zz", "limit=5&limit=6", "state=ready;device=all", "=1"} {
		f.problem(f.as("GET", "/v1/me/downloads?"+q, "", nil), 400, "invalid_request")
		f.problem(f.op("GET", "/v1/admin/downloads?"+q, "", nil), 400, "invalid_request")
		f.problem(f.op("GET", "/v1/admin/transcodes?"+q, "", nil), 400, "invalid_request")
	}
	f.mustStatus(f.as("GET", "/v1/me/downloads?device=all&state=ready&limit=5", "", nil), 200)
	f.mustStatus(f.op("GET", "/v1/admin/downloads?state=ready&limit=5", "", nil), 200)
	f.mustStatus(f.op("GET", "/v1/admin/transcodes?state=failed&limit=5", "", nil), 200)
}

// D1: a deterministic encode failure is remembered for a while, and a live
// encoder that refuses before sending anything is a problem, never a 500.
func TestEncodeFailureRememberedAndLiveRefusal(t *testing.T) {
	f := newFx(t, nil, nil)
	book, tracks := f.addBook("Book", mp3(128, 60_000))
	audio := "/v1/tracks/" + tracks[0] + "/audio?profile=32"
	f.fake.FailNext(errors.New("ffmpeg: exit status 234: The bit rate 320000 bps is unsupported"))
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	f.eventually("failed", func() bool { return f.dl(v.ID).State == "failed" })
	if got := f.dl(v.ID); str(got.FailureCode) != "encode_failed" {
		t.Fatalf("failure %+v", got)
	}
	calls := len(f.fake.Calls())
	// Re-requesting does not run the same failing encode again.
	f.mustStatus(f.as("DELETE", "/v1/me/downloads/"+v.ID, "", nil), 204)
	v2 := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	if got := f.dl(v2.ID); got.State != "failed" || str(got.FailureCode) != "encode_failed" {
		t.Fatalf("remembered failure %+v", got)
	}
	f.problem(f.as("GET", audio, "", nil), 409, "encode_failed")
	if w := f.as("HEAD", audio, "", nil); w.Code != 409 {
		t.Fatalf("HEAD after failure %d", w.Code)
	}
	if n := len(f.fake.Calls()); n != calls {
		t.Fatalf("failing encode re-run %d times", n-calls)
	}
	// After the memory period the encode is tried again.
	old := audiotranscode.FailureMemory
	audiotranscode.FailureMemory = 0
	t.Cleanup(func() { audiotranscode.FailureMemory = old })
	f.fake.Gate = make(chan struct{})
	f.fake.LiveFn = func(ctx context.Context, req audiotranscode.EncodeRequest, out io.Writer) error {
		return errors.New("ffmpeg: exit status 234: encoder refused")
	}
	f.problem(f.as("GET", audio, "", nil), 409, "encode_failed")
	// Refusal of the live encoder is independent of when its queued
	// background fill starts. Check the call count after that worker runs.
	close(f.fake.Gate)
	f.eventually("background retry started", func() bool { return len(f.fake.Calls()) > calls })
	if n := len(f.fake.Calls()); n != calls+1 {
		t.Fatalf("encode not retried after the memory period (%d calls)", n-calls)
	}
}

// D7: live output that fails part-way aborts the response instead of ending
// it cleanly; output that fails before the first buffer is a problem.
func TestLiveFailureAbortsOrRefuses(t *testing.T) {
	f := newFx(t, nil, nil)
	_, tracks := f.addBook("Book", mp3(128, 600_000))
	audio := "/v1/tracks/" + tracks[0] + "/audio?profile=32"
	f.fake.Gate = make(chan struct{}) // hold the fills
	defer close(f.fake.Gate)
	for _, tc := range []struct {
		name  string
		bytes int
		err   error
	}{
		{"short then decode error", 100, fmt.Errorf("%w: 7540 ms of 20000 ms", audiotranscode.ErrLiveShort)},
		{"long then decode error", 200 << 10, fmt.Errorf("%w: 7540 ms of 20000 ms", audiotranscode.ErrLiveShort)},
		{"long then encoder exit", 200 << 10, errors.New("ffmpeg: exit status 1: Invalid data found")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.fake.LiveFn = func(ctx context.Context, req audiotranscode.EncodeRequest, out io.Writer) error {
				if _, e := out.Write(make([]byte, tc.bytes)); e != nil {
					return e
				}
				return tc.err
			}
			w, aborted := f.serveAbortable("GET", audio, nil)
			if tc.bytes < 32<<10 {
				if aborted {
					t.Fatal("aborted before committing")
				}
				var p struct{ Code string }
				_ = decodeInto(w.Body.Bytes(), &p)
				want := "encode_failed"
				if errors.Is(tc.err, audiotranscode.ErrLiveShort) {
					want = "output_verification_failed"
				}
				if w.Code != 409 || p.Code != want {
					t.Fatalf("got %d %s, want 409 %s", w.Code, w.Body, want)
				}
				return
			}
			if !aborted || w.Code != 200 {
				t.Fatalf("aborted=%t code=%d", aborted, w.Code)
			}
			if v := w.Header().Get(audiotranscode.HeaderReadyFinal); v == "ready" || v == "pending" {
				t.Fatalf("failed stream ended with trailer %q", v)
			}
		})
	}
}

// D6 and D4: HEAD never starts work; t=0 on a cached entry is that entry.
func TestHeadStartsNothingAndCachedTZero(t *testing.T) {
	f := newFx(t, nil, nil)
	src := mp3(128, 600_000)
	_, tracks := f.addBook("Book", src)
	audio := "/v1/tracks/" + tracks[0] + "/audio"
	for _, q := range []string{"?profile=32", "?profile=32&t=5", "?profile=32&t=0"} {
		w := f.mustStatus(f.as("HEAD", audio+q, "", nil), 200)
		if h := w.Header(); h.Get(audiotranscode.HeaderState) != "streaming" || h.Get(audiotranscode.HeaderReady) != "false" || h.Get("Accept-Ranges") != "none" || w.Body.Len() != 0 {
			t.Fatalf("HEAD %s: %v", q, h)
		}
	}
	f.problem(f.as("HEAD", audio+"?profile=32", "", map[string]string{"Range": "bytes=10-"}), 409, "representation_not_ready")
	time.Sleep(50 * time.Millisecond)
	if calls := f.fake.Calls(); len(calls) != 0 {
		t.Fatalf("HEAD started encodes %v", calls)
	}
	if v := decode[struct {
		Jobs []struct{ State string }
	}](t, f.mustStatus(f.op("GET", "/v1/admin/transcodes", "", nil), 200)); len(v.Jobs) != 0 {
		t.Fatalf("HEAD queued jobs %+v", v.Jobs)
	}
	// Fill it, then t=0 serves the cached file and says where it starts.
	f.mustStatus(f.as("GET", audio+"?profile=32", "", nil), 200)
	f.eventually("fill", func() bool { _, ok := f.cached(src, tracks[0], "32"); return ok })
	w := f.mustStatus(f.as("GET", audio+"?profile=32&t=0", "", nil), 200)
	if h := w.Header(); h.Get(audiotranscode.HeaderState) != "cached" || h.Get(audiotranscode.HeaderStart) != "0.000" || h.Get("Accept-Ranges") != "bytes" {
		t.Fatalf("cached t=0 %v", h)
	}
	w = f.mustStatus(f.as("GET", audio+"?profile=32", "", nil), 200)
	if w.Header().Get(audiotranscode.HeaderStart) != "" {
		t.Fatalf("cached without t %v", w.Header())
	}
	// HEAD with an offset on a cached entry reports a ready live stream.
	w = f.mustStatus(f.as("HEAD", audio+"?profile=32&t=5", "", nil), 200)
	if w.Header().Get(audiotranscode.HeaderReady) != "true" || w.Header().Get(audiotranscode.HeaderStart) != "5.000" {
		t.Fatalf("HEAD cached+t %v", w.Header())
	}
}

func decodeInto(b []byte, v any) error { return json.Unmarshal(b, v) }

// D3: a zero-length suffix range is 416 on every transcode-owned route:
// uncached and cached representations and download files.
func TestZeroLengthSuffixRange(t *testing.T) {
	f := newFx(t, nil, nil)
	src := mp3(128, 60_000)
	book, tracks := f.addBook("Book", src)
	audio := "/v1/tracks/" + tracks[0] + "/audio?profile=32"
	zero := map[string]string{"Range": "bytes=-0"}
	f.problem(f.as("GET", audio, "", zero), 416, "range_not_satisfiable")
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	f.eventually("ready", func() bool { return f.dl(v.ID).State == "ready" })
	f.problem(f.as("GET", audio, "", zero), 416, "range_not_satisfiable")
	file := f.dl(v.ID).Files[0]
	f.problem(f.as("GET", "/v1/me/downloads/"+v.ID+"/files/"+file.FileID, "", zero), 416, "range_not_satisfiable")
	f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID+"/files/"+file.FileID, "", map[string]string{"Range": "bytes=-1"}), 206)
}

// D5: the failure codes are a closed set, and the contract and the docs list
// exactly the codes the server can emit.
func TestFailureCodesMatchSpec(t *testing.T) {
	spec, e := os.ReadFile("../audiocore/api/neptone.yaml")
	if e != nil {
		t.Fatal(e)
	}
	docs, e := os.ReadFile("../../media/audiotranscode/docs/transcoding.md")
	if e != nil {
		t.Fatal(e)
	}
	enums := func(marker string) [][]string {
		var out [][]string
		re := regexp.MustCompile(`failure_code: \{type: string, nullable: true, enum: \[([^\]]*)\], description: '` + regexp.QuoteMeta(marker))
		for _, m := range re.FindAllSubmatch(spec, -1) {
			list := strings.Split(string(m[1]), ", ")
			slices.Sort(list)
			out = append(out, list)
		}
		return out
	}
	want := append(append([]string{}, staleCodes...), failedCodes...)
	slices.Sort(want)
	files := enums("Why a file is")
	if len(files) != 3 {
		t.Fatalf("found %d download failure_code enums, want 3", len(files))
	}
	for _, got := range files {
		if !slices.Equal(got, want) {
			t.Fatalf("spec download failure codes %v, server %v", got, want)
		}
	}
	jobs := enums("Why a failed job failed")
	wantJobs := slices.Sorted(slices.Values(audiotranscode.JobFailureCodes))
	if len(jobs) != 1 || !slices.Equal(jobs[0], wantJobs) {
		t.Fatalf("spec job failure codes %v, server %v", jobs, wantJobs)
	}
	for _, c := range append(want, wantJobs...) {
		if !strings.Contains(string(docs), "`"+c+"`") {
			t.Errorf("media/audiotranscode/docs/transcoding.md does not list %s", c)
		}
	}
	for _, c := range want {
		if st, got := outcome(c); got != c || (st == "stale") != slices.Contains(staleCodes, c) {
			t.Errorf("outcome(%s) = %s %s", c, st, got)
		}
	}
	for in, out := range map[string]string{"media_unavailable": "item_removed", "transcode_failed": "encode_failed", "": "encode_failed", "weird": "encode_failed"} {
		if _, got := outcome(in); got != out {
			t.Errorf("outcome(%q) = %s, want %s", in, got, out)
		}
	}
}
