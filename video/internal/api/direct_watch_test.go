package api_test

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
)

// bigDirectFile replaces the direct-play file with size bytes (sparse).
func (e *env) bigDirectFile(size int64) {
	e.t.Helper()
	p := filepath.Join(e.films, "The Matrix (1999)", "The Matrix (1999).mkv")
	if err := os.Truncate(p, size); err != nil {
		e.t.Fatal(err)
	}
}

// openDirect starts a direct-play download and reads its first byte.
func (e *env) openDirect(url string) *http.Response {
	e.t.Helper()
	resp, err := http.Get(e.ts.URL + url)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { resp.Body.Close() })
	if resp.StatusCode != 200 {
		e.t.Fatalf("direct play: %d", resp.StatusCode)
	}
	var one [1]byte
	if _, err := io.ReadFull(resp.Body, one[:]); err != nil {
		e.t.Fatal(err)
	}
	return resp
}

// readRest reads what is left within limit; it reports the bytes read and
// whether the body ended (cleanly or not) before the limit.
func readRest(t *testing.T, r io.Reader, limit time.Duration) (int64, bool) {
	t.Helper()
	type res struct{ n int64 }
	done := make(chan res, 1)
	go func() {
		n, _ := io.Copy(io.Discard, r)
		done <- res{n}
	}()
	select {
	case got := <-done:
		return got.n, true
	case <-time.After(limit):
		return 0, false
	}
}

const bigFile = 256 << 20

// TestDirectPlayStopsWhenSessionEnds: a direct-play response checks its
// play session every LiveCheck and stops once it has ended, even while
// the client is still downloading.
func TestDirectPlayStopsWhenSessionEnds(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), directPlay: api.DirectPlayOptions{Idle: 30 * time.Second, LiveCheck: 50 * time.Millisecond}})
	e.makePlayable()
	e.bigDirectFile(bigFile)
	_, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	resp := e.openDirect(ps.URL)
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 204, nil)
	time.Sleep(300 * time.Millisecond) // a slow reader: several live checks pass
	n, ended := readRest(t, resp.Body, 10*time.Second)
	if !ended {
		t.Fatal("the response did not end after its play session was stopped")
	}
	if n+1 >= bigFile {
		t.Fatalf("the whole file (%d bytes) went out after the session ended", n+1)
	}
}

// TestDirectPlayDropsStalledClient: a client that stops reading is
// dropped after Idle, while a session that stays live is not cut off by
// the live check.
func TestDirectPlayDropsStalledClient(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), directPlay: api.DirectPlayOptions{Idle: 200 * time.Millisecond, LiveCheck: 50 * time.Millisecond}})
	e.makePlayable()
	e.bigDirectFile(bigFile)
	_, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	resp := e.openDirect(ps.URL)
	time.Sleep(time.Second) // stalled well past Idle
	n, ended := readRest(t, resp.Body, 10*time.Second)
	if !ended || n+1 >= bigFile {
		t.Fatalf("a stalled client was not dropped: ended %v, %d bytes", ended, n+1)
	}
}

// TestDirectPlayKeepsFlowingDownload: a download that keeps reading runs
// past Idle and past many live checks to the end of the file.
func TestDirectPlayKeepsFlowingDownload(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), directPlay: api.DirectPlayOptions{Idle: 2 * time.Second, LiveCheck: 50 * time.Millisecond}})
	e.makePlayable()
	const size = 48 << 20
	e.bigDirectFile(size)
	_, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	resp := e.openDirect(ps.URL)
	// About 16 MiB/s: three seconds, longer than Idle, never stalled for
	// it.
	buf := make([]byte, 1<<20)
	total := int64(1)
	for {
		n, err := io.ReadFull(resp.Body, buf)
		total += int64(n)
		if err != nil {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if total != size {
		t.Fatalf("read %d of %d bytes", total, size)
	}
}

// TestCreatePreparing: a create that waits past PrepareWait for the
// keyframe index answers 503 preparing with Retry-After; once the index
// is built in the background, the same create succeeds.
func TestCreatePreparing(t *testing.T) {
	gate := make(chan struct{})
	e := newEnv(t, envOpts{limits: noLimits(), prepareWait: 50 * time.Millisecond, keyframesGate: gate})
	e.makePlayable()
	_, alice, _ := e.personas()
	body := map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[1], "capabilities": capsJSON()}
	r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body)
	e.problem(r, 503, "preparing")
	if r.header.Get("Retry-After") != "5" {
		t.Fatalf("Retry-After %q, want 5", r.header.Get("Retry-After"))
	}
	close(gate)
	deadline := time.Now().Add(5 * time.Second)
	for {
		r = e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body)
		if r.status == 201 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if r.status != 201 {
		t.Fatalf("create after the index was built: %d %.200s", r.status, r.body)
	}
	if n := len(e.pw.Counts().KeyframesReqs); n != 1 {
		t.Fatalf("%d keyframe calls, want 1", n)
	}
}
