package introspect

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

var secret = []byte(strings.Repeat("s", MinSecret))

type fakeDir struct {
	calls atomic.Int32
	fail  atomic.Bool
}

func (f *fakeDir) Authenticate(_ context.Context, tok string) (auth.Principal, error) {
	f.calls.Add(1)
	if f.fail.Load() {
		return auth.Principal{}, errors.New("database down")
	}
	switch tok {
	case "good":
		return auth.Principal{UserID: "u1", DeviceID: "d1", SessionID: "s1", IsAdmin: true, SignInMethod: auth.SignInOIDC}, nil
	case "old":
		return auth.Principal{}, auth.ErrTokenExpired
	}
	return auth.Principal{}, auth.ErrUnauthenticated
}

func setup(t *testing.T) (*fakeDir, *httptest.Server, *Client) {
	t.Helper()
	dir := &fakeDir{}
	h, err := Handler(dir, secret)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewClient(srv.URL, secret, nil)
	if err != nil {
		t.Fatal(err)
	}
	return dir, srv, c
}

func TestCheck(t *testing.T) {
	_, _, c := setup(t)
	ctx := context.Background()
	a, err := c.Check(ctx, "good")
	if err != nil || !a.Active || a.UserID != "u1" || a.DeviceID != "d1" || a.SessionID != "s1" || !a.IsAdmin || a.SignInMethod != auth.SignInOIDC {
		t.Fatalf("good: %+v %v", a, err)
	}
	if _, err := c.Check(ctx, "old"); !errors.Is(err, ErrExpired) || !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expired: %v", err)
	}
	if _, err := c.Check(ctx, "nope"); !errors.Is(err, ErrUnauthenticated) || errors.Is(err, ErrExpired) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestCacheBoundsRevocationDelay(t *testing.T) {
	dir, _, c := setup(t)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }
	ctx := context.Background()
	for range 3 {
		if _, err := c.Check(ctx, "good"); err != nil {
			t.Fatal(err)
		}
	}
	if n := dir.calls.Load(); n != 1 {
		t.Fatalf("%d lookups within the cache time, want 1", n)
	}
	now = now.Add(CacheFor)
	if _, err := c.Check(ctx, "good"); err != nil {
		t.Fatal(err)
	}
	if n := dir.calls.Load(); n != 2 {
		t.Fatalf("%d lookups after the cache time, want 2", n)
	}
}

func TestOutageIsNotCachedOrAccepted(t *testing.T) {
	dir, _, c := setup(t)
	ctx := context.Background()
	dir.fail.Store(true)
	_, err := c.Check(ctx, "good")
	if err == nil || errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("outage: %v, want an error that is not a verdict", err)
	}
	dir.fail.Store(false)
	if _, err := c.Check(ctx, "good"); err != nil {
		t.Fatalf("after the outage: %v", err)
	}
}

func TestHandlerRefusals(t *testing.T) {
	_, srv, _ := setup(t)
	do := func(method, path, authz, body string) int {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if authz != "" {
			req.Header.Set("Authorization", authz)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	good := "Bearer " + string(secret)
	cases := []struct {
		name                string
		method, path, authz string
		body                string
		want                int
	}{
		{"no secret", "POST", Path, "", `{"token":"good"}`, 401},
		{"wrong secret", "POST", Path, "Bearer " + strings.Repeat("x", MinSecret), `{"token":"good"}`, 401},
		{"secret prefix", "POST", Path, good[:len(good)-1], `{"token":"good"}`, 401},
		{"GET", "GET", Path, good, "", 405},
		{"other path", "POST", "/other", good, `{"token":"good"}`, 404},
		{"unknown field", "POST", Path, good, `{"token":"good","x":1}`, 400},
		{"empty token", "POST", Path, good, `{"token":""}`, 400},
		{"ok", "POST", Path, good, `{"token":"good"}`, 200},
	}
	for _, c := range cases {
		if got := do(c.method, c.path, c.authz, c.body); got != c.want {
			t.Errorf("%s: status %d, want %d", c.name, got, c.want)
		}
	}
}

func TestShortSecretRefused(t *testing.T) {
	short := secret[:MinSecret-1]
	if _, err := Handler(&fakeDir{}, short); err == nil {
		t.Error("Handler took a short secret")
	}
	if _, err := NewClient("http://x", short, nil); err == nil {
		t.Error("NewClient took a short secret")
	}
	if _, err := NewClient("ftp://x", secret, nil); err == nil {
		t.Error("NewClient took a non-http URL")
	}
}
