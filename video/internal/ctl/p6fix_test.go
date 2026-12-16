package ctl

import (
	"bytes"
	"net/http"
	"strings"
	"testing"
)

// S5: profile names follow a strict pattern and may not end in .passkey
// (in any case: macOS and Windows file names ignore case).
func TestP6ValidProfile(t *testing.T) {
	for _, ok := range []string{"default", "tv", "tv2", "Work.laptop", "a_b-c", "x.json", strings.Repeat("a", 64)} {
		if !validProfile(ok) {
			t.Errorf("%q refused", ok)
		}
	}
	for _, bad := range []string{"", ".x", "-x", "_x", "a/b", `a\b`, "..", "a b", "a\x00b", "ä", "default.passkey", "default.PassKey",
		"x.passkey", strings.Repeat("a", 65), "a:b"} {
		if validProfile(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// S3/S5: lookup and approve show where the request came from; an admin
// approving is warned that the device gets an admin session.
func TestP6PairApproveShowsDetailsAndWarnsAdmin(t *testing.T) {
	s := newFake(t)
	for _, verb := range []string{"lookup", "approve"} {
		s.mux.HandleFunc("POST /core/v1/auth/pair/"+verb, s.authed(func(w http.ResponseWriter, r *http.Request) {
			if verb == "approve" {
				w.WriteHeader(204)
				return
			}
			writeJSON(w, 200, map[string]any{"device_name": "Living room", "device_platform": "tvos", "requested_ip": "198.51.100.7",
				"requested_at": 1, "expires_at": 2})
		}))
	}
	if r := s.run("login"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if r := s.run("pair", "lookup", "ABCD-EFGH"); r.code != 0 || !strings.Contains(r.stdout, "198.51.100.7") {
		t.Errorf("lookup: %d %s", r.code, r.stdout)
	}
	r := s.run("pair", "approve", "ABCD-EFGH", "--yes")
	if r.code != 0 || !strings.Contains(r.stderr, "198.51.100.7") || strings.Contains(r.stderr, "admin session") {
		t.Errorf("approve as a user: %d %q", r.code, r.stderr)
	}
	s.mu.Lock()
	s.meAdmin = true
	s.mu.Unlock()
	r = s.run("pair", "approve", "ABCD-EFGH", "--yes")
	if r.code != 0 || !strings.Contains(r.stderr, "this gives the device an admin session") {
		t.Errorf("approve as an admin: %d %q", r.code, r.stderr)
	}
}

// S5: the output filter also drops bidi controls and line separators.
func TestP6ControlFilterBidi(t *testing.T) {
	var b bytes.Buffer
	f := &controlFilter{w: &b}
	_, _ = f.Write([]byte("a\u202eb\u2066c\u2069d\u200fe\u2028f\u2029g – h ✓\n"))
	if got := b.String(); got != "abcdefg – h ✓\n" {
		t.Fatalf("%q", got)
	}
}
