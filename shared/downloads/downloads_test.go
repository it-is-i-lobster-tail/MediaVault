package downloads

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/transcodetest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

type repView struct {
	Profile        string  `json:"profile"`
	Ready          bool    `json:"ready"`
	ExactBytes     *int64  `json:"bytes"`
	SHA256         *string `json:"sha256"`
	EstimatedBytes int64   `json:"estimated_bytes"`
	Codec          string  `json:"codec"`
	Container      string  `json:"container"`
	MIME           string  `json:"mime_type"`
	URL            string  `json:"url"`
}
type itemView struct {
	TrackID         string    `json:"track_id"`
	MediaRevision   string    `json:"media_revision"`
	Representations []repView `json:"representations"`
}
type bookView struct {
	BookID        string      `json:"book_id"`
	Tracks        []itemView  `json:"tracks"`
	Totals        []bookTotal `json:"totals"`
	LiveStreaming bool        `json:"live_streaming"`
}

// fileState etc. come from the package's own Download/File types; the
// unexported fields stay empty after decoding.

func bookItem(id, profile string) string {
	return `{"items":[{"kind":"book","id":"` + id + `","profile":"` + profile + `"}]}`
}

func created(t *testing.T, w *httptest.ResponseRecorder) Download {
	t.Helper()
	v := decode[struct{ Downloads []Download }](t, w)
	if len(v.Downloads) != 1 {
		t.Fatalf("created %s", w.Body)
	}
	return v.Downloads[0]
}

func (f *fx) dl(id string) Download {
	return decode[Download](f.t, f.mustStatus(f.as("GET", "/v1/me/downloads/"+id, "", nil), 200))
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func profiles(v itemView) []string {
	var out []string
	for _, r := range v.Representations {
		out = append(out, r.Profile)
	}
	return out
}

func TestRepresentationsAndProfileStreaming(t *testing.T) {
	f := newFx(t, nil, nil)
	f.fake.Chunks = 3
	src := mp3(128, 600_000)
	book, tracks := f.addBook("Book", src, mp3(64, 60_000))
	w := f.mustStatus(f.as("GET", "/v1/books/"+book+"/representations", "", nil), 200)
	got := decode[bookView](t, w)
	if len(got.Tracks) != 2 || !slices.Equal(profiles(got.Tracks[0]), []string{"original", "64", "32", "24"}) || !slices.Equal(profiles(got.Tracks[1]), []string{"original", "32", "24"}) {
		t.Fatalf("book representations %+v", got)
	}
	orig := got.Tracks[0].Representations[0]
	if !orig.Ready || orig.ExactBytes == nil || *orig.SHA256 != got.Tracks[0].MediaRevision || !got.LiveStreaming || orig.Container != "mp3" ||
		orig.URL != "/v1/tracks/"+tracks[0]+"/audio?profile=original" {
		t.Fatalf("original entry %+v", orig)
	}
	if r := got.Tracks[0].Representations[1]; r.Ready || r.ExactBytes != nil || r.SHA256 != nil || r.Codec != "opus" || r.Container != "m4a" || r.MIME != "audio/mp4; codecs=opus" || r.EstimatedBytes < 64000/8*600 {
		t.Fatalf("uncached 64 entry %+v", r)
	}
	if len(got.Totals) != 4 || got.Totals[0].Profile != "original" || got.Totals[0].TotalTracks != 2 || got.Totals[0].ReadyTracks != 2 || got.Totals[1].TotalTracks != 1 {
		t.Fatalf("totals %+v", got.Totals)
	}
	audio := "/v1/tracks/" + tracks[0] + "/audio"
	// Validation.
	f.problem(f.as("GET", audio+"?profile=flac", "", nil), 400, "invalid_request")
	f.problem(f.as("GET", audio+"?profile=320", "", nil), 400, "invalid_request")
	f.problem(f.as("GET", audio+"?profile=64&profile=32", "", nil), 400, "invalid_request")
	f.problem(f.as("GET", audio+"?profile=64&t=1.2345", "", nil), 400, "invalid_request")
	f.problem(f.as("GET", audio+"?t=5", "", nil), 400, "t_requires_transcode")
	f.problem(f.as("GET", audio+"?profile=64&t=600", "", nil), 400, "start_out_of_range")
	f.problem(f.as("GET", "/v1/tracks/"+tracks[1]+"/audio?profile=64", "", nil), 409, "profile_unavailable")
	f.problem(f.as("GET", audio+"?profile=64", "", map[string]string{"Range": "bytes=0-1,4-5"}), 416, "single_range_only")
	// Original still goes through the module path unchanged.
	if w := f.as("GET", audio+"?profile=original", "", nil); w.Code != 200 || w.Header().Get("ETag") != httprange.ETag(got.Tracks[0].MediaRevision) ||
		w.Header().Get(audiotranscode.HeaderState) != "" && w.Header().Get(audiotranscode.HeaderState) != "cached" {
		t.Fatalf("original %d %v", w.Code, w.Header())
	}
	// Live: uncached profile from the start.
	f.fake.Gate = make(chan struct{}) // hold the background fill
	w = f.mustStatus(f.as("GET", audio+"?profile=32", "", nil), 200)
	if h := w.Header(); h.Get("Accept-Ranges") != "none" || h.Get("Content-Length") != "" || h.Get("ETag") != "" || h.Get(audiotranscode.HeaderState) != "streaming" ||
		h.Get(audiotranscode.HeaderReady) != "false" ||
		h.Get(audiotranscode.HeaderStart) != "0.000" || h.Get(audiotranscode.HeaderProfile) != "32" || h.Get("Content-Type") != "audio/mp4; codecs=opus" ||
		h.Get(audiotranscode.HeaderMediaRevision) != got.Tracks[0].MediaRevision || h.Get(audiotranscode.HeaderDuration) != "600000" || h.Get("Cache-Control") != "no-store" {
		t.Fatalf("live headers %v", h)
	}
	if !strings.HasPrefix(w.Body.String(), "LIVE 32 start=0\n") || w.Body.Len() != len("LIVE 32 start=0\n")+3*64<<10 {
		t.Fatalf("live body %q... (%d)", w.Body.String()[:20], w.Body.Len())
	}
	if w.Header().Get(audiotranscode.HeaderReadyFinal) != "pending" {
		t.Fatalf("trailer %v", w.Header())
	}
	// Time-based start.
	w = f.mustStatus(f.as("GET", audio+"?profile=32&t=12.5", "", nil), 200)
	if w.Header().Get(audiotranscode.HeaderStart) != "12.500" || !strings.HasPrefix(w.Body.String(), "LIVE 32 start=12500\n") {
		t.Fatalf("seek %v %q", w.Header(), w.Body.String()[:24])
	}
	// A byte range past 0 cannot be served before the entry exists.
	w = f.as("GET", audio+"?profile=32", "", map[string]string{"Range": "bytes=100-"})
	f.problem(w, 409, "representation_not_ready")
	if w.Header().Get("Retry-After") == "" {
		t.Fatalf("pending headers %v", w.Header())
	}
	// bytes=0-N (an AVPlayer probe) is the same as no range.
	f.mustStatus(f.as("GET", audio+"?profile=32", "", map[string]string{"Range": "bytes=0-1"}), 200)
	// One deduplicated fill despite four requests.
	close(f.fake.Gate)
	f.eventually("fill", func() bool { _, ok := f.cached(src, tracks[0], "32"); return ok })
	if calls := f.fake.Calls(); len(calls) != 1 {
		t.Fatalf("fills %v", calls)
	}
	ent, _ := f.cached(src, tracks[0], "32")
	w = f.mustStatus(f.as("GET", audio+"?profile=32", "", nil), 200)
	if h := w.Header(); h.Get("ETag") != httprange.ETag(ent.SHA256) || h.Get("Accept-Ranges") != "bytes" || h.Get(audiotranscode.HeaderState) != "cached" ||
		h.Get("Content-Length") != "4096" || h.Get("Content-Type") != ent.MIME {
		t.Fatalf("cached headers %v", h)
	}
	body := w.Body.Bytes()
	w = f.mustStatus(f.as("GET", audio+"?profile=32", "", map[string]string{"Range": "bytes=100-199", "If-Range": httprange.ETag(ent.SHA256)}), 206)
	if !bytes.Equal(w.Body.Bytes(), body[100:200]) {
		t.Fatal("range slice differs")
	}
	if w := f.mustStatus(f.as("GET", audio+"?profile=32", "", map[string]string{"Range": "bytes=100-199", "If-Range": `"stale"`}), 200); w.Body.Len() != 4096 {
		t.Fatal("If-Range mismatch must send the whole entry")
	}
	// A time offset on a cached entry streams live and says the entry is ready.
	w = f.mustStatus(f.as("GET", audio+"?profile=32&t=3", "", nil), 200)
	if w.Header().Get(audiotranscode.HeaderState) != "streaming" || w.Header().Get(audiotranscode.HeaderReady) != "true" || w.Header().Get("Accept-Ranges") != "none" {
		t.Fatalf("cached+t %v", w.Header())
	}
	f.mustStatus(f.as("GET", "/v1/tracks/"+tracks[0]+"/representations", "", nil), 404) // books list per-track entries
	// Ungranted principals see nothing.
	other, _ := f.x.Enroll(t, f.h, "stranger", "stranger")
	f.problem(f.req(other, "GET", audio+"?profile=32", "", nil), 404, "not_found")
	f.problem(f.req(other, "GET", "/v1/books/"+book+"/representations", "", nil), 404, "not_found")
}

func TestCachedRepresentationListed(t *testing.T) {
	f := newFx(t, nil, nil)
	src := mp3(128, 60_000)
	book, tracks := f.addBook("Book", src)
	f.mustStatus(f.as("GET", "/v1/tracks/"+tracks[0]+"/audio?profile=64", "", nil), 200)
	f.eventually("fill", func() bool { _, ok := f.cached(src, tracks[0], "64"); return ok })
	ent, _ := f.cached(src, tracks[0], "64")
	got := decode[bookView](t, f.mustStatus(f.as("GET", "/v1/books/"+book+"/representations", "", nil), 200))
	r := got.Tracks[0].Representations[1]
	if r.Profile != "64" || !r.Ready || r.ExactBytes == nil || *r.ExactBytes != ent.Size || *r.SHA256 != ent.SHA256 {
		t.Fatalf("cached entry %+v", r)
	}
}

func TestUncachedOriginalOnlyFlag(t *testing.T) {
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.UncachedOriginalOnly = true }, nil)
	src := mp3(128, 60_000)
	book, tracks := f.addBook("Book", src)
	f.problem(f.as("GET", "/v1/tracks/"+tracks[0]+"/audio?profile=64", "", nil), 409, "representation_not_ready")
	got := decode[bookView](t, f.mustStatus(f.as("GET", "/v1/books/"+book+"/representations", "", nil), 200))
	if got.LiveStreaming {
		t.Fatal("live streaming advertised with the fallback flag")
	}
	// The request still started background completion; then it is served.
	f.eventually("fill", func() bool { _, ok := f.cached(src, tracks[0], "64"); return ok })
	f.mustStatus(f.as("GET", "/v1/tracks/"+tracks[0]+"/audio?profile=64", "", nil), 200)
}

func TestNoTranscodeConfigOffersOriginalOnly(t *testing.T) {
	var mod *Module
	x := audiocoretest.New(t, func() []audiocore.Module { mod = New(); return []audiocore.Module{mod} })
	h := x.Handler()
	if w := x.Req(h, "GET", "/v1/admin/transcodes", "", nil); w.Code != 200 || !strings.Contains(w.Body.String(), `"available":false`) {
		t.Fatalf("admin view %d %s", w.Code, w.Body)
	}
	if mod.Service().Enabled() {
		t.Fatal("enabled without configuration")
	}
}

func TestDedupeHoldsAndCancellation(t *testing.T) {
	f := newFx(t, nil, nil)
	src := mp3(128, 60_000)
	_, tracks := f.addBook("Book", src, src)
	f.fake.Started = make(chan string, 8)
	f.fake.Gate = make(chan struct{})
	ctx := context.Background()
	p := audiocoretest.Principal(f.t, f.app, "listener")
	ensure := func(track string) (string, func()) {
		ref := audiocore.MediaRef{Kind: audiocore.KindAudiobook, ID: track}
		m, e := f.app.ResolveMedia(ctx, p, ref)
		if e != nil {
			t.Fatal(e)
		}
		info, plan, e := f.svc().PlanFor(ctx, ref, m)
		if e != nil {
			t.Fatal(e)
		}
		rep, _ := audiotranscode.Find(plan, "64")
		key, rel, e := f.svc().Ensure(ctx, ref, "listener", m, info, rep, audiotranscode.PriorityDownload, true)
		if e != nil {
			t.Fatal(e)
		}
		return key, rel
	}
	k1, r1 := ensure(tracks[0])
	k2, r2 := ensure(tracks[1]) // same source digest: same key, same job
	if k1 != k2 {
		t.Fatal("identical sources must share a cache key")
	}
	<-f.fake.Started
	r1()
	r1() // idempotent
	if st, _ := f.svc().JobState(k1); st != "running" {
		t.Fatalf("job cancelled while still held: %s", st)
	}
	r2() // last hold: the running encode is cancelled
	f.eventually("cancel", func() bool { st, _ := f.svc().JobState(k1); return st == "" })
	if _, ok := f.svc().Cache.Peek(k1); ok {
		t.Fatal("cancelled job published")
	}
	var n int
	_ = f.app.Read().QueryRow("SELECT count(*) FROM transcode_jobs").Scan(&n)
	if n != 0 {
		t.Fatal("cancelled job stays persisted")
	}
	// A queued job is dropped without running.
	other := mp3(96, 30_000)
	_, more := f.addBook("Other", other, mp3(192, 30_000))
	ka, ra := ensure(more[0]) // runs (blocks on Gate)
	<-f.fake.Started
	kb, rb := ensure(more[1]) // queued behind it
	if st, _ := f.svc().JobState(kb); st != "queued" {
		t.Fatalf("second job %s", st)
	}
	rb()
	if st, _ := f.svc().JobState(kb); st != "" {
		t.Fatalf("released queued job still %s", st)
	}
	close(f.fake.Gate)
	f.eventually("first done", func() bool { _, ok := f.svc().Cache.Peek(ka); return ok })
	ra()
	if calls := f.fake.Calls(); len(calls) != 2 {
		t.Fatalf("encodes %v", calls)
	}
}

func TestQueueLimitPerAccount(t *testing.T) {
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.MaxQueuedPerAccount = 2 }, nil)
	f.fake.Gate = make(chan struct{})
	defer close(f.fake.Gate)
	// Occupy the only worker before the batch arrives. Until the worker
	// starts, even the first job counts against the two queued slots.
	first, _ := f.addBook("In progress", mp3(192, 60_000))
	f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(first, "64"), nil), 201)
	f.eventually("first encode started", func() bool { return len(f.fake.Calls()) == 1 })

	var srcs []audiotranscode.SourceInfo
	for i := range 4 {
		srcs = append(srcs, mp3(128+i, 60_000))
	}
	book, _ := f.addBook("Album-sized", srcs...)
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "64"), nil), 201))
	failed := 0
	for _, file := range v.Files {
		if file.State == "failed" && str(file.FailureCode) == "transcode_queue_full" {
			failed++
		}
	}
	// One running, two queued, the rest refused.
	// A file failed while others are still in progress: transcoding.
	if failed != 2 || v.State != "transcoding" || str(v.FailureCode) != "transcode_queue_full" {
		t.Fatalf("queue limit not applied: %+v", v)
	}
}

func TestFillSurvivesClientLeaving(t *testing.T) {
	f := newFx(t, nil, nil)
	src := mp3(128, 60_000)
	_, tracks := f.addBook("Book", src)
	f.fake.Chunks = -1
	f.fake.Gate = make(chan struct{})
	srv := f.server(f.leaf)
	resp, e := http.Get(srv.URL + "/v1/tracks/" + tracks[0] + "/audio?profile=24")
	if e != nil {
		t.Fatal(e)
	}
	buf := make([]byte, 100)
	if _, e = io.ReadFull(resp.Body, buf); e != nil {
		t.Fatal(e)
	}
	resp.Body.Close() // listener leaves mid-stream
	f.eventually("stream slot released", func() bool {
		return f.svc().AdminView("", 0, 100).Live["active"] == 0
	})
	close(f.fake.Gate)
	f.eventually("background completion", func() bool { _, ok := f.cached(src, tracks[0], "24"); return ok })
}

func TestLiveStreamLimit(t *testing.T) {
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.LiveStreams = 1 }, nil)
	_, tracks := f.addBook("Book", mp3(128, 60_000))
	f.fake.Chunks = -1
	f.fake.Gate = make(chan struct{})
	defer close(f.fake.Gate)
	srv := f.server(f.leaf)
	resp, e := http.Get(srv.URL + "/v1/tracks/" + tracks[0] + "/audio?profile=24")
	if e != nil || resp.StatusCode != 200 {
		t.Fatal(e, resp.StatusCode)
	}
	defer resp.Body.Close()
	f.problem(f.as("GET", "/v1/tracks/"+tracks[0]+"/audio?profile=32", "", nil), 429, "transcode_limit")
}

func TestRevocationEndsLiveStreamAndClearsHoldings(t *testing.T) {
	f := newFx(t, nil, nil)
	book, tracks := f.addBook("Book", mp3(128, 60_000))
	f.fake.Chunks = -1
	f.fake.Gate = make(chan struct{})
	defer close(f.fake.Gate)
	dl := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	srv := f.server(f.leaf)
	resp, e := http.Get(srv.URL + "/v1/tracks/" + tracks[0] + "/audio?profile=24")
	if e != nil || resp.StatusCode != 200 {
		t.Fatal(e)
	}
	done := make(chan error, 1)
	go func() { _, e := io.Copy(io.Discard, resp.Body); done <- e }()
	f.x.SignOut(t, f.leaf)
	select {
	case e := <-done:
		if e == nil {
			t.Fatal("revoked stream ended like a complete body")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revocation did not end the live stream")
	}
	var n int
	_ = f.app.Read().QueryRow("SELECT count(*) FROM audio_downloads WHERE id=?", dl.ID).Scan(&n)
	if n != 0 {
		t.Fatal("revoked device still holds downloads")
	}
	if w := f.op("GET", "/v1/admin/downloads", "", nil); strings.Contains(w.Body.String(), dl.ID) {
		t.Fatal("admin view lists revoked holdings")
	}
	f.problem(f.as("GET", "/v1/me/downloads/"+dl.ID, "", nil), 401, "unauthenticated")
}

func TestDownloadLifecycle(t *testing.T) {
	f := newFx(t, nil, nil)
	f.fake.Size = 50_000
	src := mp3(128, 60_000)
	book, _ := f.addBook("Book", src, mp3(32, 30_000))
	f.fake.Gate = make(chan struct{})
	w := f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "64"), nil), 201)
	v := created(t, w)
	if len(v.Files) != 2 || v.Files[0].Profile != "64" || v.Files[1].Profile != "original" || v.Files[1].State != "ready" || v.DeviceID != f.device ||
		v.Kind != "book" || v.ItemID != book || v.Profile != "64" || v.FilesTotal != 2 || v.FilesReady != 1 || v.Bytes != nil {
		t.Fatalf("created %+v", v)
	}
	if v.Files[0].Kind != "book_track" || v.Files[0].Codec != "opus" || v.Files[0].Container != "m4a" || v.Files[0].BitrateKbps != 64 || v.Files[0].Ordinal != 0 ||
		v.Files[0].URL != "/v1/me/downloads/"+v.ID+"/files/"+v.Files[0].FileID || len(v.Files[0].MediaVersion) != 64 {
		t.Fatalf("file %+v", v.Files[0])
	}
	if v.State != "queued" && v.State != "transcoding" {
		t.Fatalf("state %s", v.State)
	}
	if *v.Files[1].Bytes != int64(len(transcodetest.Source(mp3(32, 30_000)))) || str(v.Files[1].SHA256) == "" {
		t.Fatalf("passthrough file %+v", v.Files[1])
	}
	file0 := "/v1/me/downloads/" + v.ID + "/files/" + v.Files[0].FileID
	nr := f.as("GET", file0, "", nil)
	f.problem(nr, 409, "download_not_ready")
	if nr.Header().Get("Retry-After") == "" {
		t.Fatal("not-ready file lacks Retry-After")
	}
	conf := func(fl File) string {
		return `{"files":[{"file_id":"` + fl.FileID + `","sha256":"` + str(fl.SHA256) + strings.Repeat("0", 64-len(str(fl.SHA256))) + `"}]}`
	}
	f.problem(f.as("POST", "/v1/me/downloads/"+v.ID+"/confirm", conf(v.Files[0]), nil), 409, "download_not_ready")
	// Long-poll: wakes when the transcode starts or finishes.
	tag := w.Header().Get("ETag")
	if tag != "" {
		t.Fatalf("201 carries no ETag; got %s", tag)
	}
	// Settle on transcoding first (the gate holds it there): a worker taking
	// the job after the tag is read would change the revision mid-poll.
	// A ready passthrough file plus a queued encode already yields the
	// aggregate state "transcoding". Wait for the actual worker transition.
	f.eventually("encoder running", func() bool { return f.dl(v.ID).Files[0].State == "transcoding" })
	cur := f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID, "", nil), 200)
	tag = cur.Header().Get("ETag")
	if tag != decode[Download](t, cur).ETag() {
		t.Fatal("ETag is not the revision")
	}
	f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID, "", map[string]string{"If-None-Match": tag}), 304)
	// An unchanged long poll ends with 304 after the wait.
	start := time.Now()
	f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=1", "", map[string]string{"If-None-Match": tag}), 304)
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("long poll returned early")
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		result <- f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=10", "", map[string]string{"If-None-Match": tag})
	}()
	time.Sleep(50 * time.Millisecond)
	close(f.fake.Gate)
	var got Download
	select {
	case w := <-result:
		got = decode[Download](t, f.mustStatus(w, 200))
	case <-time.After(8 * time.Second):
		t.Fatal("long-poll did not return")
	}
	for got.State != "ready" {
		w := f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=5", "", map[string]string{"If-None-Match": got.ETag()})
		if w.Code == 304 {
			continue
		}
		got = decode[Download](t, f.mustStatus(w, 200))
	}
	if got.Files[0].Bytes == nil || *got.Files[0].Bytes != 50_000 || len(str(got.Files[0].SHA256)) != 64 || got.Bytes == nil || got.FilesReady != 2 {
		t.Fatalf("ready file %+v", got)
	}
	// A stale If-None-Match returns at once.
	start = time.Now()
	f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=30", "", map[string]string{"If-None-Match": `"old"`}), 200)
	if time.Since(start) > time.Second {
		t.Fatal("changed download waited")
	}
	f.problem(f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=31", "", nil), 400, "invalid_request")
	// Resumable fetch: interrupted, then resumed with If-Range.
	if st := f.svc().Cache.Stats(); st.Pinned != 1 || st.PinnedBytes != 50_000 {
		t.Fatalf("ready was published without a pin: %+v", st)
	}
	sha := str(got.Files[0].SHA256)
	full := f.mustStatus(f.as("GET", file0, "", nil), 200)
	if full.Header().Get("ETag") != httprange.ETag(sha) || full.Header().Get("Content-Length") != "50000" || full.Header().Get(audiotranscode.HeaderState) != "cached" ||
		full.Header().Get(audiotranscode.HeaderProfile) != "64" {
		t.Fatalf("file headers %v", full.Header())
	}
	part1 := f.mustStatus(f.as("GET", file0, "", map[string]string{"Range": "bytes=0-12344"}), 206).Body.Bytes()
	part2 := f.mustStatus(f.as("GET", file0, "", map[string]string{"Range": "bytes=12345-", "If-Range": httprange.ETag(sha)}), 206).Body.Bytes()
	sum := sha256.Sum256(append(append([]byte{}, part1...), part2...))
	if hex.EncodeToString(sum[:]) != sha {
		t.Fatal("resumed download does not match the recorded digest")
	}
	f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID+"/files/"+got.Files[1].FileID, "", nil), 200)
	f.problem(f.as("GET", "/v1/me/downloads/"+v.ID+"/files/"+audiocore.NewID(), "", nil), 404, "not_found")
	// Ready, unconfirmed files are pinned; confirm checks digests and releases the pin.
	if st := f.svc().Cache.Stats(); st.Pinned != 1 || st.PinnedBytes != 50_000 {
		t.Fatalf("pins %+v", st)
	}
	bad := got.Files[0]
	wrong := strings.Repeat("e", 64)
	bad.SHA256 = &wrong
	f.problem(f.as("POST", "/v1/me/downloads/"+v.ID+"/confirm", conf(bad), nil), 409, "digest_mismatch")
	f.problem(f.as("POST", "/v1/me/downloads/"+v.ID+"/confirm", `{"files":[{"file_id":"`+audiocore.NewID()+`","sha256":"`+wrong+`"}]}`, nil), 404, "not_found")
	f.problem(f.as("POST", "/v1/me/downloads/"+v.ID+"/confirm", `{"files":[]}`, nil), 400, "invalid_request")
	c := decode[Download](t, f.mustStatus(f.as("POST", "/v1/me/downloads/"+v.ID+"/confirm", conf(got.Files[0]), nil), 200))
	if c.Files[0].ConfirmedAt == nil || c.Files[1].ConfirmedAt != nil || f.svc().Cache.Stats().Pinned != 0 || c.Revision == got.Revision {
		t.Fatalf("confirm %+v", c)
	}
	if strings.Contains(f.op("GET", "/v1/admin/downloads", "", nil).Body.String(), v.ID) {
		t.Fatal("unshared admin download")
	}
	f.x.Share(t, "admin", "demo", "tunes")
	admin := decode[struct {
		Downloads []AdminDownload `json:"downloads"`
		Next      string          `json:"next_cursor"`
	}](t, f.mustStatus(f.op("GET", "/v1/admin/downloads?device="+f.device, "", nil), 200))
	if len(admin.Downloads) != 1 || admin.Downloads[0].ConfirmedFiles != 1 || admin.Downloads[0].AccountID != "listener" || admin.Downloads[0].FilesReady != 2 {
		t.Fatalf("admin downloads %+v", admin)
	}
	f.mustStatus(f.op("GET", "/v1/admin/downloads?state=bogus", "", nil), 400)
	if a := decode[struct{ Downloads []AdminDownload }](t, f.op("GET", "/v1/admin/downloads?account=nobody", "", nil)); len(a.Downloads) != 0 {
		t.Fatal("account filter")
	}
	tr := decode[audiotranscode.AdminTranscodes](t, f.mustStatus(f.op("GET", "/v1/admin/transcodes?state=done", "", nil), 200))
	if tr.Workers != 1 || len(tr.Jobs) != 1 || tr.Jobs[0].State != "done" || tr.Jobs[0].Reason != "download" || tr.Jobs[0].Kind != "book_track" ||
		tr.Jobs[0].OutputBytes == nil || *tr.Jobs[0].OutputBytes != 50_000 || tr.Jobs[0].FinishedAt == nil || tr.Cache.Entries != 1 || tr.Cache.Limit == 0 {
		t.Fatalf("admin transcodes %+v", tr)
	}
	f.problem(f.as("GET", "/v1/admin/transcodes", "", nil), 403, "forbidden")
	list := decode[struct {
		Downloads []Download `json:"downloads"`
		Next      string     `json:"next_cursor"`
	}](t, f.mustStatus(f.as("GET", "/v1/me/downloads", "", nil), 200))
	if len(list.Downloads) != 1 || list.Downloads[0].Files != nil || list.Next != "" || list.Downloads[0].FilesTotal != 2 {
		t.Fatalf("list %+v", list)
	}
	f.mustStatus(f.as("GET", "/v1/me/downloads?state=ready&device=all&limit=100", "", nil), 200)
	f.problem(f.as("GET", "/v1/me/downloads?device=other", "", nil), 400, "invalid_request")
	f.problem(f.as("GET", "/v1/me/downloads?limit=0", "", nil), 400, "invalid_request")
	f.problem(f.as("GET", "/v1/me/downloads?cursor=..", "", nil), 400, "invalid_request")
	f.mustStatus(f.as("DELETE", "/v1/me/downloads/"+v.ID, "", nil), 204)
	f.problem(f.as("GET", "/v1/me/downloads/"+v.ID, "", nil), 404, "not_found")
	f.problem(f.as("DELETE", "/v1/me/downloads/"+v.ID, "", nil), 404, "not_found")
	var n int
	_ = f.app.Read().QueryRow("SELECT count(*) FROM download_files").Scan(&n)
	if n != 0 {
		t.Fatal("deleted download left files")
	}
}

func TestDownloadListPaging(t *testing.T) {
	f := newFx(t, nil, nil)
	for i := range 5 {
		b, _ := f.addBook("Book "+string(rune('A'+i)), mp3(128+i, 10_000))
		created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(b, "original"), nil), 201))
	}
	seen := map[string]bool{}
	cursor := ""
	pages := 0
	for {
		path := "/v1/me/downloads?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		pg := decode[struct {
			Downloads []Download `json:"downloads"`
			Next      string     `json:"next_cursor"`
		}](t, f.mustStatus(f.as("GET", path, "", nil), 200))
		pages++
		for _, d := range pg.Downloads {
			if seen[d.ID] {
				t.Fatal("duplicate across pages")
			}
			seen[d.ID] = true
		}
		if pg.Next == "" {
			break
		}
		cursor = pg.Next
	}
	if len(seen) != 5 || pages != 3 {
		t.Fatalf("paged %d downloads in %d pages", len(seen), pages)
	}
	// The sibling device of the same account sees them only with device=all.
	sibling, _ := f.x.Enroll(t, f.h, "sibling", "listener")
	if l := decode[struct{ Downloads []Download }](t, f.req(sibling, "GET", "/v1/me/downloads", "", nil)); len(l.Downloads) != 0 {
		t.Fatal("device=self lists another device's downloads")
	}
	if l := decode[struct{ Downloads []Download }](t, f.req(sibling, "GET", "/v1/me/downloads?device=all", "", nil)); len(l.Downloads) != 5 {
		t.Fatal("device=all")
	}
}

func TestDownloadValidationAndIdempotency(t *testing.T) {
	f := newFx(t, nil, nil)
	book, _ := f.addBook("Book", mp3(128, 60_000))
	for _, body := range []string{``, `{}`, `{"items":[]}`, bookItem("x", "999"), bookItem("x", ""), `{"items":[{"kind":"chapter","id":"x","profile":"original"}]}`,
		bookItem("../x", "original"), `{"items":[{"kind":"book","id":"` + book + `","profile":"original"}],"extra":1}`} {
		f.problem(f.as("POST", "/v1/me/downloads", body, nil), 400, "invalid_request")
	}
	f.problem(f.as("POST", "/v1/me/downloads", bookItem(book, "original"), map[string]string{"Idempotency-Key": "not-a-uuid"}), 400, "invalid_request")
	f.problem(f.as("POST", "/v1/me/downloads", bookItem(audiocore.NewID(), "original"), nil), 404, "not_found")
	f.problem(f.as("POST", "/v1/me/downloads", `{"items":[{"kind":"album","id":"a1","profile":"original"}]}`, nil), 404, "not_found") // no music expander here
	key := map[string]string{"Idempotency-Key": "0190f3c4-8a2b-7c3d-9e4f-123456789abc"}
	w1 := f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), key), 201)
	w2 := f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), key), 201)
	if w2.Header().Get("Idempotent-Replayed") != "true" || w1.Header().Get("Idempotent-Replayed") != "" || w1.Body.String() != w2.Body.String() {
		t.Fatalf("replay %v %s", w2.Header(), w2.Body)
	}
	f.problem(f.as("POST", "/v1/me/downloads", bookItem(book, "24"), key), 422, "idempotency_key_reused")
	// Without a key, the same item and profile on this device is the same download.
	a := created(t, w1)
	b := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	if a.ID != b.ID {
		t.Fatal("duplicate download for the same item and profile")
	}
	c := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "original"), nil), 201))
	if c.ID == a.ID || c.State != "ready" || c.Files[0].Profile != "original" {
		t.Fatalf("original download %+v", c)
	}
	// Several items: one download each, in request order.
	two := decode[struct{ Downloads []Download }](t, f.mustStatus(f.as("POST", "/v1/me/downloads",
		`{"items":[{"kind":"book","id":"`+book+`","profile":"original"},{"kind":"book","id":"`+book+`","profile":"24"}]}`, nil), 201))
	if len(two.Downloads) != 2 || two.Downloads[0].ID != c.ID || two.Downloads[1].Profile != "24" {
		t.Fatalf("multi-item %+v", two)
	}
	// DELETE replays with the same key return 204 again.
	dk := map[string]string{"Idempotency-Key": "4b1f3c4d-8a2b-4c3d-9e4f-123456789abc"}
	f.mustStatus(f.as("DELETE", "/v1/me/downloads/"+c.ID, "", dk), 204)
	if w := f.mustStatus(f.as("DELETE", "/v1/me/downloads/"+c.ID, "", dk), 204); w.Header().Get("Idempotent-Replayed") != "true" {
		t.Fatal("delete replay")
	}
	f.problem(f.as("DELETE", "/v1/me/downloads/"+c.ID, "", nil), 404, "not_found")
}

func TestCheckAccessAccounts(t *testing.T) {
	f := newFx(t, nil, nil)
	ctx := t.Context()
	book, _ := f.addBook("Book", mp3(128, 60_000))
	other, _ := f.x.Enroll(t, f.h, "other", "other")
	f.x.Share(t, "other", "demo")
	for _, caller := range []*audiocoretest.Caller{f.leaf, other} {
		f.mustStatus(f.req(caller, "POST", "/v1/me/downloads", bookItem(book, "original"), nil), 201)
	}
	// Simulate missing media for both owners. Only a rechecked file
	// will turn stale. Read state directly since delivery also rechecks.
	if err := f.app.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE download_files SET item_id='gone'")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		change          access.Change
		listener, other bool
	}{
		{access.Change{}, false, false},
		{access.Change{UserIDs: []string{"absent", "listener"}}, true, false},
		{access.Change{Everyone: true}, true, true},
	} {
		if err := f.mod.CheckAccess(ctx, tc.change); err != nil {
			t.Fatal(err)
		}
		for user, want := range map[string]bool{"listener": tc.listener, "other": tc.other} {
			var stale bool
			if err := f.app.Read().QueryRowContext(ctx, "SELECT f.state='stale' FROM download_files f JOIN audio_downloads d ON d.id=f.download_id WHERE d.account=?", user).Scan(&stale); err != nil {
				t.Fatal(err)
			}
			if stale != want {
				t.Fatal("wrong set of downloads rechecked")
			}
		}
	}
}

func TestDownloadAuthorization(t *testing.T) {
	f := newFx(t, nil, nil)
	book, _ := f.addBook("Book", mp3(128, 60_000))
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "original"), nil), 201))
	file := "/v1/me/downloads/" + v.ID + "/files/" + v.Files[0].FileID
	other, _ := f.x.Enroll(t, f.h, "other", "other")
	f.x.Share(t, "other", "demo", "tunes")
	sibling, _ := f.x.Enroll(t, f.h, "sibling", "listener") // same account, other device
	for _, path := range []string{"/v1/me/downloads/" + v.ID, file} {
		f.problem(f.req(other, "GET", path, "", nil), 404, "not_found")
		f.problem(f.req(sibling, "GET", path, "", nil), 404, "not_found")
	}
	confirm := `{"files":[{"file_id":"` + v.Files[0].FileID + `","sha256":"` + str(v.Files[0].SHA256) + `"}]}`
	f.problem(f.req(other, "POST", "/v1/me/downloads/"+v.ID+"/confirm", confirm, nil), 404, "not_found")
	f.problem(f.req(other, "DELETE", "/v1/me/downloads/"+v.ID, "", nil), 404, "not_found")
	if l := decode[struct{ Downloads []Download }](t, f.req(other, "GET", "/v1/me/downloads?device=all", "", nil)); len(l.Downloads) != 0 {
		t.Fatal("other account lists the download")
	}
	stranger, _ := f.x.Enroll(t, f.h, "stranger", "stranger")
	f.problem(f.req(stranger, "POST", "/v1/me/downloads", bookItem(book, "original"), nil), 404, "not_found")
	// A removed grant makes the download stale (delete local copies); the
	// file is no longer served even after the grant returns.
	f.x.Share(t, "listener")
	got := f.dl(v.ID)
	if got.State != "stale" || str(got.Files[0].FailureCode) != "access_revoked" {
		t.Fatalf("after grant removal %+v", got)
	}
	f.problem(f.as("GET", file, "", nil), 409, "media_revision_changed")
	f.x.Share(t, "listener", "demo", "tunes")
	f.problem(f.as("GET", file, "", nil), 409, "media_revision_changed")
	// Requesting again makes a fresh download.
	again := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "original"), nil), 201))
	if again.ID == v.ID || again.State != "ready" {
		t.Fatalf("re-request %+v", again)
	}
}

func TestDownloadStaleWhenSourceChanges(t *testing.T) {
	f := newFx(t, nil, nil)
	book, tracks := f.addBook("Book", mp3(128, 60_000))
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "64"), nil), 201))
	f.eventually("ready", func() bool { return f.dl(v.ID).State == "ready" })
	f.replaceTrack(tracks[0], mp3(160, 61_000))
	got := f.dl(v.ID)
	if got.State != "stale" || got.Files[0].State != "stale" || str(got.Files[0].FailureCode) != "media_revision_changed" || got.Files[0].Bytes != nil {
		t.Fatalf("after re-import %+v", got)
	}
	f.problem(f.as("GET", "/v1/me/downloads/"+v.ID+"/files/"+v.Files[0].FileID, "", nil), 409, "media_revision_changed")
	var state string
	_ = f.app.Read().QueryRow("SELECT state FROM audio_downloads WHERE id=?", v.ID).Scan(&state)
	if state != "stale" {
		t.Fatal("stale not persisted")
	}
	if f.svc().Cache.Stats().Pinned != 0 {
		t.Fatal("stale file keeps its pin")
	}
	if l := decode[struct{ Downloads []Download }](t, f.as("GET", "/v1/me/downloads?state=stale", "", nil)); len(l.Downloads) != 1 {
		t.Fatal("state filter")
	}
}

func TestEvictedReadyFileIsRemade(t *testing.T) {
	f := newFx(t, nil, nil)
	book, _ := f.addBook("Book", mp3(128, 60_000))
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "24"), nil), 201))
	var ready Download
	f.eventually("ready", func() bool {
		ready = f.dl(v.ID)
		return ready.State == "ready"
	})
	var key string
	_ = f.app.Read().QueryRow("SELECT cache_key FROM download_files WHERE download_id=?", v.ID).Scan(&key)
	f.svc().Cache.Pin(key, false) // the operator's eviction ignores pins only via Remove
	if !f.svc().Cache.Remove(key) {
		t.Fatal("remove")
	}
	if got := f.dl(v.ID); got.State == "ready" {
		t.Fatal("evicted file still ready")
	}
	f.eventually("remade", func() bool { return f.dl(v.ID).State == "ready" })
	if again := f.dl(v.ID); str(again.Files[0].SHA256) != str(ready.Files[0].SHA256) {
		t.Fatal("remade output differs (fake output is deterministic)")
	}
}

func TestRestartRequeuesUnfinishedJobs(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan string, 4)
	slow := &transcodetest.Fake{Gate: gate, Started: started}
	f := newFx(t, nil, slow)
	src := mp3(128, 60_000)
	book, tracks := f.addBook("Book", src)
	dl := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	f.mustStatus(f.as("GET", "/v1/tracks/"+tracks[0]+"/audio?profile=24&t=1", "", nil), 200) // a stream fill too
	<-started
	// A partial output exists while the API stops mid-transcode.
	partial := filepath.Join(f.cache, "tmp", "leftover.m4a")
	_ = os.WriteFile(partial, []byte("partial"), 0600)
	var rows int
	_ = f.app.Read().QueryRow("SELECT count(*) FROM transcode_jobs").Scan(&rows)
	if rows != 2 {
		t.Fatalf("persisted jobs %d", rows)
	}
	fast := &transcodetest.Fake{}
	f.restart(fast)
	if _, e := os.Stat(partial); !os.IsNotExist(e) {
		t.Fatal("partial output survived the restart")
	}
	f.eventually("requeued jobs finish", func() bool {
		_, a := f.cached(src, tracks[0], "32")
		_, b := f.cached(src, tracks[0], "24")
		return a && b
	})
	f.eventually("download ready", func() bool {
		return f.dl(dl.ID).State == "ready"
	})
	f.eventually("finished jobs unpersisted", func() bool {
		_ = f.app.Read().QueryRow("SELECT count(*) FROM transcode_jobs").Scan(&rows)
		return rows == 0
	})
	if calls := fast.Calls(); len(calls) != 2 {
		t.Fatalf("requeued encodes %v", calls)
	}
	close(gate)
}

func TestDiskFullRetriesOnceThenFailsCleanly(t *testing.T) {
	f := newFx(t, nil, nil)
	src := mp3(128, 60_000)
	book, tracks := f.addBook("Book", src, mp3(127, 60_000))
	f.fake.FailNext(audiotranscode.ErrNoSpace)
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	f.eventually("ready after one retry", func() bool { return f.dl(v.ID).Files[0].State == "ready" })
	m := f.app.Metrics.Snapshot()["counters"].(map[string]uint64)
	if m["transcode_disk_full"] < 1 {
		t.Fatal("disk-full not counted")
	}
	// Both attempts fail: the file fails with disk_full and the API stays up.
	f.fake.FailNext(audiotranscode.ErrNoSpace, audiotranscode.ErrNoSpace, audiotranscode.ErrNoSpace, audiotranscode.ErrNoSpace)
	v2 := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "24"), nil), 201))
	f.eventually("failed", func() bool { return f.dl(v2.ID).State == "failed" })
	got := f.dl(v2.ID)
	if str(got.FailureCode) != "disk_full" {
		t.Fatalf("download failure code %+v", got)
	}
	for _, file := range got.Files {
		if file.State == "failed" && str(file.FailureCode) != "disk_full" {
			t.Fatalf("failure code %+v", file)
		}
	}
	f.mustStatus(f.as("GET", "/v1/books/"+book, "", nil), 200)
	f.mustStatus(f.as("GET", "/v1/tracks/"+tracks[0]+"/audio", "", nil), 200)
	if ents, _ := os.ReadDir(filepath.Join(f.cache, "tmp")); len(ents) != 0 {
		t.Fatal("failed encodes left temp files")
	}
}

// Concurrent streams, downloads, deletes and representation reads; run
// with -race.
func TestConcurrentStreamsAndDownloads(t *testing.T) {
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.Workers = 3; c.LiveStreams = 8; c.CacheMaxBytes = 1 << 20 }, nil)
	f.fake.Chunks = 2
	var srcs []audiotranscode.SourceInfo
	for i := range 6 {
		srcs = append(srcs, mp3(128+i, 60_000))
	}
	book, tracks := f.addBook("Book", srcs...)
	srv := f.server(f.leaf)
	var wg sync.WaitGroup
	errs := make(chan error, 64)
	for i := range 4 {
		wg.Go(func() {
			for j := range 3 {
				resp, e := http.Get(srv.URL + "/v1/tracks/" + tracks[(i+j)%len(tracks)] + "/audio?profile=" + []string{"24", "32", "64"}[j])
				if e != nil {
					errs <- e
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != 200 && resp.StatusCode != 206 && resp.StatusCode != 429 {
					errs <- errors.New(resp.Status)
				}
			}
		})
		wg.Go(func() {
			w := f.as("POST", "/v1/me/downloads", bookItem(book, []string{"24", "32", "64", "original"}[i]), nil)
			if w.Code != 201 {
				errs <- errors.New(w.Body.String())
				return
			}
			v := created(t, w)
			_ = f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=1", "", nil)
			_ = f.as("GET", "/v1/books/"+book+"/representations", "", nil)
			if i%2 == 0 {
				_ = f.as("DELETE", "/v1/me/downloads/"+v.ID, "", nil)
			}
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
	f.eventually("queue drains", func() bool {
		v := f.svc().AdminView("", 0, 100)
		return v.Running == 0 && v.Queued == 0
	})
	if st := f.svc().Cache.Stats(); st.Bytes > st.Cap {
		t.Fatalf("cache over cap %+v", st)
	}
}

// A gated worker keeps another job queued until the promotion commits.
// A failed journal write must not publish a phantom job.
func TestDurableJobAdmissionAndPromotion(t *testing.T) {
	f := newFx(t, func(c *audiocore.TranscodeConfig) { c.Workers = 1 }, nil)
	f.fake.Gate = make(chan struct{})
	defer close(f.fake.Gate)
	_, tracks := f.addBook("Journal", mp3(128, 60000), mp3(160, 60000))
	svc := f.svc()
	ctx := context.Background()
	submit := func(i int, prio audiotranscode.Priority) (string, error) {
		ref := audiocore.MediaRef{Kind: audiocore.KindAudiobook, ID: tracks[i]}
		media, err := f.app.ResolveMedia(ctx, audiocoretest.Principal(f.t, f.app, "listener"), ref)
		if err != nil {
			t.Fatal(err)
		}
		src, plan, err := svc.PlanFor(ctx, ref, media)
		if err != nil {
			t.Fatal(err)
		}
		rep, ok := audiotranscode.Find(plan, "24")
		if !ok {
			t.Fatal("missing profile")
		}
		key, _, err := svc.Ensure(ctx, ref, "listener", media, src, rep, prio, false)
		return key, err
	}
	exec := func(q string) {
		if err := f.app.Write(ctx, func(tx *sql.Tx) error { _, err := tx.Exec(q); return err }); err != nil {
			t.Fatal(err)
		}
	}
	create, drop := audiocoretest.FailingTrigger(audiocoretest.DB(f.app.C), "fail_enqueue", "BEFORE INSERT ON transcode_jobs", "", "journal unavailable")
	for _, q := range create {
		exec(q)
	}
	if _, err := submit(0, audiotranscode.PriorityDownload); err == nil {
		t.Fatal("admitted undurable job")
	}
	for _, q := range drop {
		exec(q)
	}
	first, err := submit(0, audiotranscode.PriorityDownload)
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if state, _ := svc.JobState(first); state == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not start")
		}
		time.Sleep(time.Millisecond)
	}
	key, err := submit(1, audiotranscode.PriorityDownload)
	if err != nil {
		t.Fatal(err)
	}
	if k, err := submit(1, audiotranscode.PriorityFill); err != nil || k != key {
		t.Fatalf("promotion key=%q err=%v", k, err)
	}
	var n, priority int
	if err := f.app.Read().QueryRow("SELECT count(*),max(priority) FROM transcode_jobs WHERE key=?", key).Scan(&n, &priority); err != nil || n != 1 || priority != int(audiotranscode.PriorityFill) {
		t.Fatalf("journal n=%d priority=%d err=%v", n, priority, err)
	}
}
