package api_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// TestSignedWorkerErrors: after a verified signed URL, a worker that breaks
// the protocol is a retryable 503 worker_unavailable, logged once at error
// level without the token; a rendition whose job fails again after the
// re-create is 422 playback_unsupported, and further requests for it are
// answered without asking the worker.
func TestSignedWorkerErrors(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	buf := &xSyncBuf{}
	roots := []config.Root{{Name: "films", Path: e.films}, {Name: "more", Path: e.media}}
	srv, err := api.New(api.Deps{
		Auth: e.auth, Access: access.New(e.f.DB, testKeys{}, nil), Library: e.f.Store, Scans: e.scans, Worker: fakeWorker{}, Playback: e.pb, Events: e.hub,
		Roots: roots, DataDir: e.dataDir, Version: "test", Services: videoOnly, OIDCEnabled: true, SchemaVersion: 1, Limits: noLimits(),
		Logger: slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	get := func(path string) (*http.Response, []byte) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp, b
	}
	wantProblem := func(what string, resp *http.Response, body []byte, status int, code string) {
		t.Helper()
		var p struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(body, &p)
		if resp.StatusCode != status || p.Code != code {
			t.Errorf("%s: %d %s, want %d %s", what, resp.StatusCode, body, status, code)
		}
	}

	ps := e.startPlay(alice.AccessToken, map[string]any{"media_file_id": e.f.MatrixFileIDs[1]})
	base := xBase(ps.URL)
	tok := xTok(base)
	if resp, b := get(base + "hls/v/media.m3u8"); resp.StatusCode != 200 {
		t.Fatalf("playlist: %d %s", resp.StatusCode, b)
	}

	// Protocol error.
	e.pw.SetErr(&worker.Error{Status: http.StatusFound, Code: worker.CodeProtocol, Message: "/v1/hls/jobs/x/init.mp4: the worker answered with a redirect"})
	start := len(buf.String())
	resp, b := get(base + "hls/v/init.mp4")
	wantProblem("protocol error", resp, b, http.StatusServiceUnavailable, "worker_unavailable")
	if resp.Header.Get("Retry-After") == "" {
		t.Error("protocol error: no Retry-After")
	}
	e.pw.SetErr(nil)
	logs := buf.String()[start:]
	var errLines []string
	for _, l := range strings.Split(logs, "\n") {
		// The access log line ("http request", level by status) is
		// separate: it names neither the error nor the path.
		if strings.Contains(l, `"level":"ERROR"`) && !strings.Contains(l, `"msg":"http request"`) {
			errLines = append(errLines, l)
		}
		if strings.Contains(l, `"level":"WARN"`) && strings.Contains(l, "protocol") {
			t.Errorf("protocol error also logged at warn level: %s", l)
		}
	}
	if len(errLines) != 1 || !strings.Contains(errLines[0], "protocol_error") {
		t.Errorf("want exactly one error-level line naming the protocol error, got %d:\n%s", len(errLines), logs)
	}
	if strings.Contains(logs, tok) || strings.Contains(logs, tok[:16]) {
		t.Errorf("the signed token appears in the log:\n%s", logs)
	}

	// The worker recovered: the same URL works again.
	if resp, b := get(base + "hls/v/init.mp4"); resp.StatusCode != 200 {
		t.Fatalf("init after recovery: %d %s", resp.StatusCode, b)
	}

	// A job that keeps failing.
	e.pw.SetJobErr(&worker.Error{Status: http.StatusUnprocessableEntity, Code: worker.CodeFailed, Message: "ffmpeg failed"})
	resp, b = get(base + "hls/v/3.m4s")
	wantProblem("failed job", resp, b, http.StatusUnprocessableEntity, "playback_unsupported")
	c := e.pw.Counts()
	for n := 4; n < 10; n++ {
		resp, b = get(base + "hls/v/" + strconv.Itoa(n) + ".m4s")
		wantProblem("failed rendition", resp, b, http.StatusUnprocessableEntity, "playback_unsupported")
	}
	if c2 := e.pw.Counts(); c2.Segment != c.Segment || len(c2.Created) != len(c.Created) {
		t.Errorf("a remembered failure still reached the worker: %d segment calls, %d creates",
			c2.Segment-c.Segment, len(c2.Created)-len(c.Created))
	}
	// Audio of the same session still plays.
	e.pw.SetJobErr(nil)
	if resp, b := get(base + "hls/a1/0.m4s"); resp.StatusCode != 200 {
		t.Errorf("audio segment: %d %s", resp.StatusCode, b)
	}
}
