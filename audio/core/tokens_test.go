package core_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
)

// directory stands in for the account directory's token check.
type directory struct {
	down atomic.Bool
}

func (d *directory) check(_ context.Context, tok string) (core.TokenOwner, error) {
	if d.down.Load() {
		return core.TokenOwner{}, errors.New("down")
	}
	user, device, ok := strings.Cut(tok, "/")
	switch {
	case tok == "expired":
		return core.TokenOwner{}, core.ErrTokenExpired
	case !ok:
		return core.TokenOwner{}, core.ErrTokenInvalid
	}
	return core.TokenOwner{UserID: user, DeviceID: device}, nil
}

func tokenFixture(t *testing.T) (*coretest.Fixture, *core.App, *directory, http.Handler) {
	t.Helper()
	f := coretest.New(t, func() []core.Module { return nil })
	dir := &directory{}
	return f, f.App, dir, f.App.TokenHandler(dir.check)
}

func bearer(h http.Handler, method, path, tok string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return coretest.Serve(h, r)
}

func code(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var p struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return p.Code
}

func TestTokenHandler(t *testing.T) {
	f, a, dir, h := tokenFixture(t)
	for _, c := range []struct {
		name, tok string
		status    int
		code      string
	}{
		{"no token", "", 401, "token_required"},
		{"unknown token", "nope", 401, "invalid_token"},
		{"expired token", "expired", 401, "token_expired"},
	} {
		if w := bearer(h, "GET", "/v1/libraries", c.tok); w.Code != c.status || code(t, w) != c.code {
			t.Errorf("%s: %d %s, want %d %s", c.name, w.Code, w.Body, c.status, c.code)
		}
	}
	// A certificate means nothing to the token handler.
	r := coretest.Request(f.Cert, "GET", "/v1/admin/status", "", nil)
	if w := coretest.Serve(h, r); w.Code != 401 {
		t.Errorf("certificate on the token handler: %d", w.Code)
	}

	// First use makes a listener account with no grants, as a new
	// account in the directory has no library access.
	tok := "user-a/dev-1"
	w := bearer(h, "GET", "/v1/libraries", tok)
	if w.Code != 200 || strings.Contains(w.Body.String(), "demo") {
		t.Fatalf("first use: %d %s", w.Code, w.Body)
	}
	if w := bearer(h, "GET", "/v1/admin/status", tok); w.Code != 403 || code(t, w) != "operator_required" {
		t.Errorf("admin route: %d %s", w.Code, w.Body)
	}
	if w := f.Req(a.Handler(), "PUT", "/v1/admin/accounts/user-a/grants", `{"libraries":["demo"]}`, nil); w.Code/100 != 2 {
		t.Fatalf("grant: %d %s", w.Code, w.Body)
	}
	if w := bearer(h, "GET", "/v1/libraries", tok); w.Code != 200 || !strings.Contains(w.Body.String(), "demo") {
		t.Fatalf("after grant: %d %s", w.Code, w.Body)
	}

	// A device id the directory gives another user is refused.
	if w := bearer(h, "GET", "/v1/libraries", "user-b/dev-1"); w.Code != 403 || code(t, w) != "device_denied" {
		t.Errorf("device of another account: %d %s", w.Code, w.Body)
	}

	// The operator's revocation here holds whatever the directory says.
	if w := f.Req(a.Handler(), "DELETE", "/v1/admin/devices/dev-1", "", nil); w.Code/100 != 2 {
		t.Fatalf("revoke: %d %s", w.Code, w.Body)
	}
	if w := bearer(h, "GET", "/v1/libraries", tok); w.Code != 403 || code(t, w) != "device_denied" {
		t.Errorf("revoked device: %d %s", w.Code, w.Body)
	}

	// So does disabling the account here.
	if w := bearer(h, "GET", "/v1/libraries", "user-a/dev-2"); w.Code != 200 {
		t.Fatalf("second device: %d %s", w.Code, w.Body)
	}
	if err := a.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE account_profiles SET disabled=1 WHERE account_id=?`, "user-a")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if w := bearer(h, "GET", "/v1/libraries", "user-a/dev-2"); w.Code != 403 || code(t, w) != "account_disabled" {
		t.Errorf("disabled account: %d %s", w.Code, w.Body)
	}

	// An operator account here never signs in as a listener.
	if w := bearer(h, "GET", "/v1/libraries", "operator/dev-9"); w.Code != 403 || code(t, w) != "device_denied" {
		t.Errorf("operator account: %d %s", w.Code, w.Body)
	}
	dir.down.Store(true)
	if w := bearer(h, "GET", "/v1/libraries", "user-c/dev-3"); w.Code != 503 || code(t, w) != "auth_unavailable" {
		t.Errorf("directory down: %d %s", w.Code, w.Body)
	}
}
