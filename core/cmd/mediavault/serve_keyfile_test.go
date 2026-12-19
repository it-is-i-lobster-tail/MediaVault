package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/servercmd"
)

// TestServeRefusesBadKeyFiles: `serve` with no key file, an empty, a
// malformed, a world-readable or a linked-to-world-readable one exits 2
// with one stderr line naming MEDIAVAULT_KEY_FILE, no key text, and no
// file made anywhere. serve is the shipped binary's, so this lives here.
func TestServeRefusesBadKeyFiles(t *testing.T) {
	base := t.TempDir()
	data, media, keys := filepath.Join(base, "data"), filepath.Join(base, "media"), filepath.Join(base, "keys")
	for _, d := range []string{data, media, keys} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	put := func(name string, b []byte, mode os.FileMode) string {
		p := filepath.Join(keys, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := vault.GenerateKeyFile()
	wide := put("wide", good, 0o644)
	link := filepath.Join(keys, "link")
	if err := os.Symlink(wide, link); err != nil {
		t.Fatal(err)
	}
	cases := map[string]string{
		"unset":          "",
		"empty":          put("empty", nil, 0o600),
		"malformed":      put("bad", []byte("not a key file\n"), 0o600),
		"world readable": wide,
		"link to wide":   link,
	}
	snap := func() string {
		var sb strings.Builder
		_ = filepath.Walk(base, func(p string, i os.FileInfo, _ error) error { sb.WriteString(p + i.Mode().String() + "\n"); return nil })
		return sb.String()
	}
	before := snap()
	for name, path := range cases {
		env := map[string]string{
			"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_MEDIA_ROOTS": "m=" + media, "MEDIAVAULT_KEY_FILE": path,
			"MEDIAVAULT_STORE": "fs", "MEDIAVAULT_STORE_DIR": t.TempDir(), "MEDIAVAULT_LISTEN": "127.0.0.1:0",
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
		lines := strings.Split(strings.TrimSpace(errOut), "\n")
		if code != 2 || len(lines) != 1 || !strings.Contains(lines[0], "MEDIAVAULT_KEY_FILE") || out != "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", name, code, out, errOut)
		}
		for _, l := range strings.Split(strings.TrimSpace(string(good)), "\n")[1:] {
			if strings.Contains(errOut, l[strings.IndexByte(l, ' ')+1:]) {
				t.Errorf("%s: stderr holds key text", name)
			}
		}
	}
	if after := snap(); after != before {
		t.Fatalf("serve wrote files on refusal:\n%s", after)
	}
}
