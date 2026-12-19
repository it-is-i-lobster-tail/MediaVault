package main

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// prefixProbes is one request per service to its own API prefix that is
// not a 404 when the service is mounted: an anonymous request to a
// route that exists is a 401, one to a prefix nothing serves is a 404.
var prefixProbes = map[string][]string{
	"video":      {"/api/v1/me"},
	"music":      {"/v1/tracks/x/audio", "/v1/libraries"},
	"audiobooks": {"/v1/books"},
	"podcasts":   {"/v1/shows"},
}

// startServerFor starts the start-up path (runUntil) on a fresh SQLite or
// Postgres schema and returns its base URL; the server ends with the test.
func startServerFor(t *testing.T, audio *bool, podcasts, web bool) string {
	t.Helper()
	env := map[string]string{
		"MEDIAVAULT_DATA_DIR": t.TempDir(),
		"MEDIAVAULT_KEY_FILE": testKeyFile(t),
		"MEDIAVAULT_STORE":    "fs", "MEDIAVAULT_STORE_DIR": t.TempDir(),
		"MEDIAVAULT_MEDIA_ROOTS": "films=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_URL":   "http://127.0.0.1:1",
		"MEDIAVAULT_VIDEO_WATCH": "off",
	}
	postgresEnv(t, env)
	if audio != nil && *audio {
		cfg := audioConfig(t)
		if podcasts {
			d := t.TempDir()
			for _, sub := range []string{"staging", "store"} {
				if err := os.Mkdir(filepath.Join(d, sub), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			cfg.Podcasts = &audiocore.PodcastConfig{Staging: d + "/staging", Store: d + "/store", MaxBytes: 1 << 30,
				Sources: []audiocore.PodcastSource{{ID: "src", Library: "demo", Title: "Source"}}}
		}
		b, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(t.TempDir(), "audio.json")
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}
		env["MEDIAVAULT_AUDIO_CONFIG"] = file
	}
	if web {
		dir := t.TempDir()
		for _, name := range []string{"index.html", "admin/index.html"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte("pages"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		env["MEDIAVAULT_WEB_DIR"] = dir
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	env["MEDIAVAULT_LISTEN"] = ln.Addr().String()
	ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runUntil(ctx, func(k string) string { return env[k] }, io.Discard) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("runUntil: %v", err)
		}
	})
	base := "http://" + env["MEDIAVAULT_LISTEN"]
	for deadline := time.Now().Add(30 * time.Second); ; {
		res, err := http.Get(base + "/core/v1/server")
		if err == nil {
			res.Body.Close()
			return base
		}
		select {
		case err := <-done:
			done <- err // for the cleanup
			t.Fatalf("serve stopped: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("the server never answered")
		}
	}
}

func status(t *testing.T, url string) int {
	t.Helper()
	res, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	return res.StatusCode
}

// TestServerInfoServicesMatchWhatAnswers: for every combination of the
// audio configuration (with and without its podcasts section) and the web
// build, the services in the server info are exactly those whose own
// prefix answers, and no unlisted one does.
func TestServerInfoServicesMatchWhatAnswers(t *testing.T) {
	yes := true
	for _, c := range []struct {
		name                 string
		audio, podcasts, web bool
		wantServices         []string
	}{
		{"video only", false, false, false, []string{"video"}},
		{"audio only", true, true, false, []string{"video", "music", "audiobooks", "podcasts"}},
		{"audio without podcasts", true, false, false, []string{"video", "music", "audiobooks"}},
		{"web only", false, false, true, []string{"video", "web"}},
		{"audio and web", true, true, true, []string{"video", "music", "audiobooks", "podcasts", "web"}},
		{"audio without podcasts and web", true, false, true, []string{"video", "music", "audiobooks", "web"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var a *bool
			if c.audio {
				a = &yes
			}
			// The audio products answer once their configuration is
			// there, the podcasts only with their own section of it.
			base := startServerFor(t, a, c.podcasts, c.web)
			res, err := http.Get(base + "/core/v1/server")
			if err != nil {
				t.Fatal(err)
			}
			var info struct {
				Services []string `json:"services"`
			}
			err = json.NewDecoder(res.Body).Decode(&info)
			res.Body.Close()
			if err != nil || res.StatusCode != 200 {
				t.Fatalf("server info: %d %v", res.StatusCode, err)
			}
			if !slices.Equal(info.Services, c.wantServices) {
				t.Fatalf("services %v, want %v", info.Services, c.wantServices)
			}
			for svc, paths := range prefixProbes {
				listed := slices.Contains(info.Services, svc)
				for _, p := range paths {
					got := status(t, base+p)
					if listed && got == 404 {
						t.Errorf("%s is listed but %s answers 404", svc, p)
					}
					if !listed && got != 404 {
						t.Errorf("%s is not listed but %s answers %d", svc, p, got)
					}
				}
			}
			// The web app is the pages outside the APIs.
			if got, listed := status(t, base+"/admin/index.html"), slices.Contains(info.Services, "web"); listed != (got == 200) {
				t.Errorf("web listed %v but a page answers %d", listed, got)
			}
		})
	}
}
