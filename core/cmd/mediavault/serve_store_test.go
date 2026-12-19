package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/servercmd"
)

// TestServeRefusesBadStores: `serve` with a store it cannot use stops
// before it listens. A bad store directory or a missing store kind is a
// settings error (exit 2, one line naming the variable); an S3 store that
// refuses the secret key or has no such bucket fails the start-up check
// (exit 1, one line naming the variable, one store log line). Nothing
// printed names the bucket, the endpoint or a key, or quotes the store.
func TestServeRefusesBadStores(t *testing.T) {
	base := t.TempDir()
	data, media, keys := filepath.Join(base, "data"), filepath.Join(base, "media"), filepath.Join(base, "keys")
	for _, d := range []string{data, media, keys} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	keyFile := filepath.Join(keys, "keys")
	if err := os.WriteFile(keyFile, vault.GenerateKeyFile(), 0o600); err != nil {
		t.Fatal(err)
	}
	s3Keys := map[string]string{}
	for _, k := range []string{"ACCESS", "SECRET"} {
		p := filepath.Join(keys, k)
		if err := os.WriteFile(p, []byte("key-"+k+"-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		s3Keys["MEDIAVAULT_S3_"+k+"_KEY_FILE"] = p
	}
	wide := filepath.Join(base, "wide")
	if err := os.Mkdir(wide, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(wide, 0o770); err != nil {
		t.Fatal(err)
	}
	s3 := func(code string, status int) map[string]string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/xml")
			w.WriteHeader(status)
			// A message quoting the request, as some stores write.
			fmt.Fprintf(w, "<Error><Code>%s</Code><Message>quoted-message %s</Message><RequestId>r</RequestId></Error>", code, r.URL.Path)
		}))
		t.Cleanup(srv.Close)
		m := map[string]string{"MEDIAVAULT_STORE": "s3", "MEDIAVAULT_S3_ENDPOINT": srv.URL, "MEDIAVAULT_S3_REGION": "garage", "MEDIAVAULT_S3_BUCKET": "bucket-xyz"}
		for k, v := range s3Keys {
			m[k] = v
		}
		return m
	}
	cases := []struct {
		name  string
		store map[string]string
		code  int
		want  string
		check bool // the start-up check ran and logged its one line
	}{
		{"relative store dir", map[string]string{"MEDIAVAULT_STORE": "fs", "MEDIAVAULT_STORE_DIR": "store"}, 2, "MEDIAVAULT_STORE_DIR", false},
		{"group-writable store dir", map[string]string{"MEDIAVAULT_STORE": "fs", "MEDIAVAULT_STORE_DIR": wide}, 2, "MEDIAVAULT_STORE_DIR", false},
		{"no store kind", map[string]string{}, 2, "MEDIAVAULT_STORE", false},
		{"s3 wrong secret", s3("SignatureDoesNotMatch", 403), 1, "MEDIAVAULT_S3_SECRET_KEY_FILE", true},
		{"s3 no such bucket", s3("NoSuchBucket", 404), 1, "MEDIAVAULT_S3_BUCKET", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{
				"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_MEDIA_ROOTS": "m=" + media, "MEDIAVAULT_KEY_FILE": keyFile,
				"MEDIAVAULT_LISTEN": "127.0.0.1:0",
			}
			for k, v := range c.store {
				env[k] = v
			}
			// A refusal that regresses would serve until the test binary's
			// timeout; bounded, it exits 0 and fails the checks below.
			var o, e bytes.Buffer
			code := servercmd.Main(func(getenv func(string) string, stderr io.Writer) error {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				return runUntil(ctx, getenv, stderr)
			}, []string{"serve"}, func(k string) string { return env[k] }, &o, &e)
			out, errOut := o.String(), e.String()
			var refusals, storeLogs []string
			for _, l := range strings.Split(strings.TrimSpace(errOut), "\n") {
				switch {
				case strings.HasPrefix(l, "mediavault: "):
					refusals = append(refusals, l)
				case strings.Contains(l, "object store"):
					storeLogs = append(storeLogs, l)
				}
			}
			if code != c.code || out != "" || len(refusals) != 1 || !strings.HasPrefix(refusals[0], "mediavault: "+c.want+": ") {
				t.Fatalf("exit %d, stdout %q, stderr %q; want exit %d and one line naming %s", code, out, errOut, c.code, c.want)
			}
			if c.check && (len(storeLogs) != 1 || !strings.Contains(storeLogs[0], `"kind":"s3"`) || !strings.Contains(storeLogs[0], `"result":"failed"`)) {
				t.Fatalf("want one store log line, got %q", storeLogs)
			}
			secrets := []string{"bucket-xyz", "health/", "key-ACCESS-value", "key-SECRET-value", "quoted-message"}
			if ep := c.store["MEDIAVAULT_S3_ENDPOINT"]; ep != "" {
				secrets = append(secrets, strings.TrimPrefix(ep, "http://"))
			}
			for _, s := range secrets {
				if strings.Contains(errOut, s) {
					t.Errorf("stderr holds %q: %s", s, errOut)
				}
			}
		})
	}
}
