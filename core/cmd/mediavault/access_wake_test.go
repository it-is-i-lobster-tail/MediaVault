package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	video "github.com/it-is-i-lobster-tail/mediavault/video/server"
)

// TestAccessChangeWakesTheEdgePoll: the edge link shares the server's one
// access service, so an access change made through the server's API (a
// library deleted) ends a waiting policy poll at once, well before the
// poll's own one-second recheck would have seen it.
func TestAccessChangeWakesTheEdgePoll(t *testing.T) {
	env := map[string]string{
		"MEDIAVAULT_DATA_DIR":    t.TempDir(),
		"MEDIAVAULT_KEY_FILE":    testKeyFile(t),
		"MEDIAVAULT_MEDIA_ROOTS": "films=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_URL":   "http://127.0.0.1:1",
		"MEDIAVAULT_VIDEO_WATCH": "off",
		"MEDIAVAULT_STORE":       "fs",
		"MEDIAVAULT_STORE_DIR":   t.TempDir(),
	}
	if db.TestPostgresURL() != "" {
		dsn, drop, err := db.NewTestPostgresSchema(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(drop)
		file := filepath.Join(t.TempDir(), "postgres-url")
		if err := os.WriteFile(file, []byte(dsn), 0o600); err != nil {
			t.Fatal(err)
		}
		env["MEDIAVAULT_DATABASE"], env["MEDIAVAULT_POSTGRES_URL_FILE"] = "postgres", file
	}
	vcfg, err := video.LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	ts := signIn(t, vcfg, true)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, vcfg, nil, nil, nil, slog.New(slog.DiscardHandler)) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("serve: %v", err)
		}
	})

	call := func(method, path, tok string, body any, hdr ...string) (*http.Response, []byte) {
		t.Helper()
		var r io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		}
		req, _ := http.NewRequest(method, base+path, r)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, b
	}
	want := func(res *http.Response, b []byte, status int, v any) {
		t.Helper()
		if res.StatusCode != status {
			t.Fatalf("%s %s: %d %s", res.Request.Method, res.Request.URL.Path, res.StatusCode, b)
		}
		if v != nil {
			if err := json.Unmarshal(b, v); err != nil {
				t.Fatal(err)
			}
		}
	}

	var created struct {
		Code string `json:"code"`
	}
	res, b := call("POST", "/core/v1/admin/edges", ts.AccessToken, map[string]any{"name": "edge", "object_url": "https://objects.example"})
	want(res, b, 201, &created)
	var enrolled struct {
		Credential string `json:"credential"`
	}
	res, b = call("POST", "/edge/v1/enrol", "", map[string]any{"code": created.Code, "version": "test"})
	want(res, b, 200, &enrolled)
	var lib struct {
		ID string `json:"id"`
	}
	res, b = call("POST", "/core/v1/libraries", ts.AccessToken, map[string]any{"name": "Films", "kind": "movies"})
	want(res, b, 201, &lib)

	res, b = call("GET", "/edge/v1/policy?wait_ms=0", enrolled.Credential, nil)
	want(res, b, 200, nil)
	tag := res.Header.Get("ETag")
	type answer struct {
		status int
		tag    string
		at     time.Time
	}
	polled := make(chan answer, 1)
	go func() {
		req, _ := http.NewRequest("GET", base+"/edge/v1/policy?wait_ms=20000", nil)
		req.Header.Set("Authorization", "Bearer "+enrolled.Credential)
		req.Header.Set("If-None-Match", tag)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			polled <- answer{}
			return
		}
		_, _ = io.Copy(io.Discard, res.Body)
		res.Body.Close()
		polled <- answer{res.StatusCode, res.Header.Get("ETag"), time.Now()}
	}()
	// Just after one of the poll's rechecks, so the next is a second away.
	time.Sleep(1100 * time.Millisecond)
	changed := time.Now()
	res, b = call("DELETE", "/core/v1/libraries/"+lib.ID, ts.AccessToken, nil)
	if res.StatusCode != 204 && res.StatusCode != 200 {
		t.Fatalf("delete library: %d %s", res.StatusCode, b)
	}
	a := <-polled
	if a.status != 200 || a.tag == tag {
		t.Fatalf("the poll answered %d %s (was %s)", a.status, a.tag, tag)
	}
	if took := a.at.Sub(changed); took > 500*time.Millisecond {
		t.Fatalf("the access change reached the poll after %v: not woken by the server's access service", took)
	}
}
