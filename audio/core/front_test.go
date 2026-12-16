package core_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
	"github.com/it-is-i-lobster-tail/mediavault/core/introspect"
)

// directory stands in for the account directory's token check.
type directory struct {
	down atomic.Bool
}

func (d *directory) lookup(_ context.Context, tok string) (introspect.Answer, error) {
	if d.down.Load() {
		return introspect.Answer{}, errors.New("down")
	}
	user, device, ok := strings.Cut(tok, "/")
	switch {
	case tok == "expired":
		return introspect.Answer{}, introspect.ErrExpired
	case !ok:
		return introspect.Answer{}, introspect.ErrUnauthenticated
	}
	return introspect.Answer{Active: true, UserID: user, DeviceID: device, SessionID: "s-" + device, SignInMethod: "oidc"}, nil
}

func frontFixture(t *testing.T) (*coretest.Fixture, *core.App, *directory) {
	t.Helper()
	f := coretest.New(t, func() []core.Module { return nil })
	dir := &directory{}
	secret := strings.Repeat("s", introspect.MinSecret)
	h, err := introspect.Handler(dir.lookup, []byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	file := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(file, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.App.Close()
	f.Config.Front = &core.FrontConfig{Listen: "127.0.0.1:0", IntrospectURL: srv.URL, SecretFile: file, TrustedProxies: []string{"10.9.0.0/16"}}
	return f, f.Open(t), dir
}

func bearer(a *core.App, method, path, tok string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return coretest.Serve(a.FrontHandler(), r)
}

func code(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return p.Code
}

func TestFrontTokens(t *testing.T) {
	f, a, dir := frontFixture(t)
	for _, c := range []struct {
		name, tok string
		status    int
		code      string
	}{
		{"no token", "", 401, "token_required"},
		{"unknown token", "nope", 401, "invalid_token"},
		{"expired token", "expired", 401, "token_expired"},
	} {
		if w := bearer(a, "GET", "/v1/libraries", c.tok); w.Code != c.status || code(t, w) != c.code {
			t.Errorf("%s: %d %s, want %d %s", c.name, w.Code, w.Body, c.status, c.code)
		}
	}
	// A certificate means nothing behind the front door.
	r := coretest.Request(f.Cert, "GET", "/v1/admin/status", "", nil)
	if w := coretest.Serve(a.FrontHandler(), r); w.Code != 401 {
		t.Errorf("certificate on the front listener: %d", w.Code)
	}

	// First use makes a listener account with no grants, as a new
	// account in the directory has no library access.
	tok := "user-a/dev-1"
	w := bearer(a, "GET", "/v1/libraries", tok)
	if w.Code != 200 || strings.Contains(w.Body.String(), "demo") {
		t.Fatalf("first use: %d %s", w.Code, w.Body)
	}
	if w := bearer(a, "GET", "/v1/admin/status", tok); w.Code != 403 || code(t, w) != "operator_required" {
		t.Errorf("admin route: %d %s", w.Code, w.Body)
	}
	if w := f.Req(a.Handler(), "PUT", "/v1/admin/accounts/user-a/grants", `{"libraries":["demo"]}`, nil); w.Code/100 != 2 {
		t.Fatalf("grant: %d %s", w.Code, w.Body)
	}
	if w := bearer(a, "GET", "/v1/libraries", tok); w.Code != 200 || !strings.Contains(w.Body.String(), "demo") {
		t.Fatalf("after grant: %d %s", w.Code, w.Body)
	}

	// A device id the directory gives another user is refused.
	if w := bearer(a, "GET", "/v1/libraries", "user-b/dev-1"); w.Code != 403 || code(t, w) != "device_denied" {
		t.Errorf("device of another account: %d %s", w.Code, w.Body)
	}

	// The operator's revocation here holds whatever the directory says.
	if w := f.Req(a.Handler(), "DELETE", "/v1/admin/devices/dev-1", "", nil); w.Code/100 != 2 {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	if w := bearer(a, "GET", "/v1/libraries", tok); w.Code != 403 || code(t, w) != "device_denied" {
		t.Errorf("revoked device: %d %s", w.Code, w.Body)
	}

	// So does disabling the account here.
	if w := bearer(a, "GET", "/v1/libraries", "user-a/dev-2"); w.Code != 200 {
		t.Fatalf("second device: %d %s", w.Code, w.Body)
	}
	if err := a.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE account_profiles SET disabled=1 WHERE account_id=?`, "user-a")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if w := bearer(a, "GET", "/v1/libraries", "user-a/dev-2"); w.Code != 403 || code(t, w) != "account_disabled" {
		t.Errorf("disabled account: %d %s", w.Code, w.Body)
	}

	// An operator account here never signs in as a listener.
	if w := bearer(a, "GET", "/v1/libraries", "operator/dev-9"); w.Code != 403 || code(t, w) != "device_denied" {
		t.Errorf("operator account: %d %s", w.Code, w.Body)
	}
	dir.down.Store(true)
	if w := bearer(a, "GET", "/v1/libraries", "user-c/dev-3"); w.Code != 503 || code(t, w) != "auth_unavailable" {
		t.Errorf("directory down: %d %s", w.Code, w.Body)
	}
}

func TestFrontClientAddress(t *testing.T) {
	_, a, _ := frontFixture(t)
	for _, c := range []struct {
		name, peer, xff string
		trusted         bool
	}{
		{"front door", "10.9.1.2:5000", "1.2.3.4, 203.0.113.7", true},
		{"other peer", "192.0.2.1:5000", "203.0.113.7", false},
	} {
		got := core.FrontClientAddr(a, c.peer, c.xff)
		want := c.peer
		if c.trusted {
			want = "203.0.113.7:0"
		}
		if got != want {
			t.Errorf("%s: %q, want %q", c.name, got, want)
		}
	}
}
