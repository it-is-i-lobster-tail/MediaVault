package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

type xSyncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *xSyncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *xSyncBuf) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// TestXNoSecretsInLogs: a second server over the same state, logging at
// debug level, serves a whole playback session including failures; no
// access token, refresh token, signed token or signature, and no signed
// URL appears in any log line.
func TestXNoSecretsInLogs(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	buf := &xSyncBuf{}
	roots := []config.Root{{Name: "films", Path: t.TempDir()}, {Name: "more", Path: e.media}}
	srv, err := api.New(api.Deps{
		Auth: e.auth, Access: access.New(e.f.DB, testKeys{}, nil), Library: e.f.Store, Scans: e.scans, Worker: fakeWorker{}, Playback: e.pb, Events: e.hub,
		Roots: roots, DataDir: e.dataDir, Version: "test", Services: videoOnly, OIDCEnabled: true, SchemaVersion: 1, Limits: noLimits(),
		Logger: slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug, AddSource: true})),
	})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()
	do := func(method, path, tok string, body any, hdr ...string) (int, []byte) {
		var rd io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rd = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, ts.URL+path, rd)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	var ps playSession
	st, b := do("POST", "/api/v1/playback/sessions", alice.AccessToken, map[string]any{"item_id": e.f.MatrixID, "capabilities": capsJSON(), "prefer": "hls", "media_file_id": e.f.MatrixFileIDs[1]})
	if st != 201 {
		t.Fatalf("create: %d %s", st, b)
	}
	_ = json.Unmarshal(b, &ps)
	base := xBase(ps.URL)
	tok := xTok(base)
	do("GET", ps.URL, "", nil)
	do("GET", base+"hls/v/0.m4s", "", nil)
	do("GET", base+"hls/v/9999.m4s", "", nil)
	do("GET", base+"hls/nope", "", nil)
	do("GET", "/api/v1/play/"+xID(base)+"/"+strings.Repeat("A", 54)+"/hls/master.m3u8", "", nil)
	do("GET", base+"hls/v/0.m4s", "", nil, "Range", "bytes=0-1", "Authorization", "Bearer garbage-"+alice.AccessToken[:10])
	do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken, map[string]any{"position_ms": 5000, "state": "playing"})
	do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken, `{bad`)
	do("POST", "/api/v1/playback/sessions/"+ps.ID+"/refresh", alice.AccessToken, nil)
	do("GET", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil)
	do("GET", "/api/v1/playback/sessions/"+ps.ID, "bad-"+alice.AccessToken, nil)
	do("PUT", "/api/v1/items/"+e.f.MatrixID+"/progress", alice.AccessToken, map[string]any{"position_ms": -1})
	do("POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": alice.RefreshToken})
	do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil)
	do("GET", base+"hls/v/0.m4s", "", nil)
	// A worker outage while creating.
	logs := buf.String()
	if len(logs) < 100 {
		t.Fatalf("expected access logs, got %q", logs)
	}
	for label, secret := range map[string]string{
		"access token": alice.AccessToken, "refresh token": alice.RefreshToken, "signed token": tok, "play url": ps.URL,
		"url path":          "/api/v1/play/" + xID(base) + "/" + tok,
		"partial bearer":    alice.AccessToken[:20],
		"partial token":     tok[:20],
		"play session id/t": xID(base) + "/" + tok[:10],
	} {
		if secret != "" && strings.Contains(logs, secret) {
			i := strings.Index(logs, secret)
			lo := max(0, i-150)
			t.Errorf("%s appears in the logs: ...%s...", label, logs[lo:min(len(logs), i+len(secret)+50)])
		}
	}
	if strings.Contains(logs, "Authorization") && strings.Contains(logs, "Bearer ") {
		t.Error("an Authorization header value was logged")
	}
}
