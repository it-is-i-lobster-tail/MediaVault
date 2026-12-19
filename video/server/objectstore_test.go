package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// logBuffer collects log lines that server goroutines may still be
// writing while the test reads them.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// refusingS3 answers every request with one S3 error, as a store does
// when it rejects the request's credentials, bucket or time.
func refusingS3(t *testing.T, status int, code string, date time.Time) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !date.IsZero() {
			w.Header().Set("Date", date.UTC().Format(http.TimeFormat))
		}
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(status)
		// A message quoting the request, as some stores write.
		fmt.Fprintf(w, "<Error><Code>%s</Code><Message>quoted-message %s</Message><RequestId>r</RequestId></Error>", code, r.URL.Path)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestStartRefusesABadStore: a store that refuses the secret key, the
// bucket, the access key or the clock stops Start with one line naming
// the setting, and logs one line with the kind and the result. Neither
// names the bucket or the key, nor quotes the store.
func TestStartRefusesABadStore(t *testing.T) {
	cases := []struct {
		name, code, want string
		status           int
		date             time.Time
	}{
		{"wrong secret", "SignatureDoesNotMatch", "MEDIAVAULT_S3_SECRET_KEY_FILE", 403, time.Time{}},
		{"unknown bucket", "NoSuchBucket", "MEDIAVAULT_S3_BUCKET", 404, time.Time{}},
		{"unknown access key", "InvalidAccessKeyId", "MEDIAVAULT_S3_ACCESS_KEY_FILE", 403, time.Time{}},
		{"wrong region", "AuthorizationHeaderMalformed", "MEDIAVAULT_S3_REGION", 400, time.Time{}},
		{"clock skew", "RequestTimeTooSkewed", "MEDIAVAULT_S3_ENDPOINT", 403, time.Now().Add(time.Hour)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv := refusingS3(t, c.status, c.code, c.date)
			e := newKeyEnv(t)
			e.env["MEDIAVAULT_KEY_FILE"] = testKeyFile(t)
			e.env["MEDIAVAULT_STORE"] = "s3"
			delete(e.env, "MEDIAVAULT_STORE_DIR")
			e.env["MEDIAVAULT_S3_ENDPOINT"] = srv.URL
			e.env["MEDIAVAULT_S3_REGION"] = "garage"
			e.env["MEDIAVAULT_S3_BUCKET"] = "bucket-xyz"
			for _, k := range []string{"ACCESS", "SECRET"} {
				p := filepath.Join(e.base, "keys", k)
				if err := os.WriteFile(p, []byte("key-"+k+"-value\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				e.env["MEDIAVAULT_S3_"+k+"_KEY_FILE"] = p
			}
			cfg, err := LoadConfig(e.getenv)
			if err != nil {
				t.Fatal(err)
			}
			var logs logBuffer
			_, err = Start(context.Background(), cfg, "test", logging.New(&logs, slog.LevelInfo, "json", "test"), nil, []coregen.ServiceName{coregen.ServiceNameVideo})
			lines := logging.Lines(err)
			if len(lines) != 1 || !strings.HasPrefix(lines[0], c.want+": ") || !strings.Contains(lines[0], c.code) {
				t.Fatalf("want one line naming %s, got %q", c.want, lines)
			}
			var failed []string
			for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				if strings.Contains(l, "object store") {
					failed = append(failed, l)
				}
			}
			if len(failed) != 1 || !strings.Contains(failed[0], `"kind":"s3"`) || !strings.Contains(failed[0], `"result":"failed"`) {
				t.Fatalf("want one store log line, got %q", failed)
			}
			for _, s := range []string{"bucket-xyz", "health/", "key-ACCESS-value", "key-SECRET-value", srv.URL, "quoted-message"} {
				if strings.Contains(lines[0]+failed[0], s) {
					t.Errorf("the error or the log line holds %q: %s | %s", s, lines[0], failed[0])
				}
			}
			if !c.date.IsZero() {
				// The skew is measured against the clock when the answer
				// arrives, so a slow run reads a little less than the hour.
				var line struct {
					SkewMS *int64 `json:"clock_skew_ms"`
				}
				if err := json.Unmarshal([]byte(failed[0]), &line); err != nil {
					t.Fatal(err)
				}
				if line.SkewMS == nil || (time.Duration(*line.SkewMS)*time.Millisecond+time.Hour).Abs() > time.Minute {
					t.Errorf("the log line lacks a clock skew near -1h: %s", failed[0])
				}
			}
		})
	}
}

// TestStartWithAStoreDown: a store that cannot be reached stops Start,
// naming the endpoint setting.
func TestStartWithAStoreDown(t *testing.T) {
	srv := refusingS3(t, 500, "InternalError", time.Time{})
	srv.Close()
	e := newKeyEnv(t)
	e.env["MEDIAVAULT_KEY_FILE"] = testKeyFile(t)
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Store = config.Store{Kind: config.StoreS3, Endpoint: srv.URL, Region: "garage", Bucket: "bucket-xyz",
		AccessKey: config.NewSecret("a"), SecretKey: config.NewSecret("s")}
	_, err = Start(context.Background(), cfg, "test", slog.New(slog.DiscardHandler), nil, []coregen.ServiceName{coregen.ServiceNameVideo})
	lines := logging.Lines(err)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "MEDIAVAULT_S3_ENDPOINT: ") || strings.Contains(lines[0], "bucket-xyz") {
		t.Fatalf("got %q", lines)
	}
}

// TestStartChecksAndSyncsTheStore: a good fs store passes the check
// (ready afterwards), and the server exposes it, the library keys and
// the blob catalog.
func TestStartChecksAndSyncsTheStore(t *testing.T) {
	e := newKeyEnv(t)
	e.env["MEDIAVAULT_KEY_FILE"] = testKeyFile(t)
	e.env["MEDIAVAULT_MEDIA_URL"] = "http://127.0.0.1:1"
	e.env["MEDIAVAULT_VIDEO_WATCH"] = "off"
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var logs logBuffer
	s, err := Start(ctx, cfg, "test", slog.New(slog.NewJSONHandler(&logs, nil)), nil, []coregen.ServiceName{coregen.ServiceNameVideo})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); s.Close(context.Background()) }()
	if s.Store() == nil || s.LibraryKeys() == nil || s.Blobs() == nil {
		t.Fatal("the store, the keys or the blobs are not reachable")
	}
	if err := s.Store().Ready(ctx); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `"msg":"object store ready","kind":"fs","result":"ok"`) {
		t.Fatalf("no store line: %s", logs.String())
	}
	st, err := os.Stat(cfg.Store.Dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("store dir %v %v", st, err)
	}
}
