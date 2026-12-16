package auth_test

import (
	"context"
	"errors"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func setup(t *testing.T, mut func(*auth.Config)) (*auth.Service, *oidctest.Issuer, *clock) {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	is := oidctest.New()
	t.Cleanup(is.Close)
	cfg := auth.DefaultConfig()
	cfg.Issuer = is.URL
	cfg.ClientID = is.ClientID
	cfg.ClientSecret = is.ClientSecret
	cfg.CallbackURL = "https://cuemarkd.example/auth/oidc/callback"
	cfg.Redirects = []string{"http://127.0.0.1/callback", "cuemarkd://auth"}
	cfg.HTTPClient = is.Client()
	if mut != nil {
		mut(&cfg)
	}
	c := &clock{t: time.Now()}
	s, err := auth.New(d, cfg, c.now, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s, is, c
}

// signIn runs the whole broker flow and returns the tokens.
func signIn(t *testing.T, s *auth.Service, is *oidctest.Issuer, deviceID string) auth.TokenSet {
	t.Helper()
	ctx := context.Background()
	verifier, challenge := oidctest.PKCE()
	authURL, err := s.OIDCStart(ctx, auth.StartParams{
		RedirectURI: "http://127.0.0.1:53111/callback", State: "client-state",
		CodeChallenge: challenge, CodeChallengeMethod: "S256",
		DeviceName: "laptop", DevicePlatform: "cli", DeviceID: deviceID,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	cb, err := is.Authorize(authURL)
	if err != nil {
		t.Fatalf("authorize: %v", err)
	}
	q := cb.Query()
	to, err := s.OIDCCallback(ctx, q.Get("state"), q.Get("code"), q.Get("error"))
	if err != nil {
		t.Fatalf("callback: %v", err)
	}
	u, _ := url.Parse(to)
	if u.Host != "127.0.0.1:53111" || u.Query().Get("state") != "client-state" || u.Query().Get("code") == "" {
		t.Fatalf("callback redirect = %s", to)
	}
	ts, err := s.OIDCExchange(ctx, u.Query().Get("code"), verifier, "192.0.2.1")
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	// The login code is single use.
	if _, err := s.OIDCExchange(ctx, u.Query().Get("code"), verifier, "192.0.2.1"); !errors.Is(err, auth.ErrBadLoginCode) {
		t.Fatalf("second exchange: %v", err)
	}
	return ts
}

func TestOIDCFlow(t *testing.T) {
	ctx := context.Background()
	s, is, _ := setup(t, func(c *auth.Config) { c.AdminGroup = "cuemarkd-admins" })
	is.SetIdentity(map[string]any{"sub": "alice", "preferred_username": "alice", "email": "Alice@Example.com",
		"email_verified": true, "groups": []string{"cuemarkd-admins"}})

	ts := signIn(t, s, is, "")
	p, err := s.Authenticate(ctx, ts.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	if p.UserID != ts.UserID || p.DeviceID != ts.DeviceID || !p.IsAdmin || p.AllLibraries {
		t.Fatalf("principal = %+v", p)
	}
	u, err := s.GetUser(ctx, p.UserID)
	if err != nil {
		t.Fatal(err)
	}
	// S1: the issuer's email claim is never copied to the user (an email
	// on a user is a sign-in address only an admin sets).
	if u.DisplayName != "alice" || u.Email != "" {
		t.Fatalf("user = %+v", u)
	}

	// Another admin, so that leaving the group demotes alice (the last
	// admin is never demoted by a sign-in).
	if _, err := s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "boss", IsAdmin: true}); err != nil {
		t.Fatal(err)
	}

	// Same subject, same device: same user, same device, old session replaced.
	var revoked []string
	s.OnSessionRevoked(func(sid, _ string) { revoked = append(revoked, sid) })
	is.SetIdentity(map[string]any{"sub": "alice", "groups": []string{}})
	ts2 := signIn(t, s, is, ts.DeviceID)
	if ts2.UserID != ts.UserID || ts2.DeviceID != ts.DeviceID || ts2.SessionID == ts.SessionID {
		t.Fatalf("second sign-in: %+v vs %+v", ts2, ts)
	}
	if len(revoked) != 1 || revoked[0] != ts.SessionID {
		t.Fatalf("revoked = %v", revoked)
	}
	if _, err := s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("old token: %v", err)
	}
	p2, err := s.Authenticate(ctx, ts2.AccessToken)
	if err != nil || p2.IsAdmin {
		t.Fatalf("group removal should clear admin: %+v %v", p2, err)
	}

	// A redirect not on the list is refused; the loopback rule is port-only.
	_, ch := oidctest.PKCE()
	for _, bad := range []string{"http://127.0.0.1:1/other", "http://localhost:5/callback", "cuemarkd://auth2", "https://127.0.0.1/callback"} {
		_, err := s.OIDCStart(ctx, auth.StartParams{RedirectURI: bad, CodeChallenge: ch, CodeChallengeMethod: "S256", DeviceName: "x", DevicePlatform: "cli"})
		if !errors.Is(err, auth.ErrRedirectNotAllowed) {
			t.Errorf("redirect %q: %v", bad, err)
		}
	}
}

func TestRefreshRotationAndReuse(t *testing.T) {
	ctx := context.Background()
	s, is, clk := setup(t, nil)
	ts := signIn(t, s, is, "")

	var revoked []string
	s.OnSessionRevoked(func(sid, _ string) { revoked = append(revoked, sid) })

	clk.add(16 * time.Minute)
	if _, err := s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("expired access token: %v", err)
	}
	ts2, err := s.Refresh(ctx, ts.RefreshToken, "192.0.2.2")
	if err != nil {
		t.Fatal(err)
	}
	if ts2.RefreshToken == ts.RefreshToken || ts2.SessionID != ts.SessionID {
		t.Fatalf("not rotated: %+v", ts2)
	}
	if _, err := s.Authenticate(ctx, ts2.AccessToken); err != nil {
		t.Fatal(err)
	}
	// Presenting the rotated-out refresh token revokes the session.
	if _, err := s.Refresh(ctx, ts.RefreshToken, "192.0.2.3"); !errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("reuse: %v", err)
	}
	if len(revoked) != 1 || revoked[0] != ts.SessionID {
		t.Fatalf("revoked = %v", revoked)
	}
	if _, err := s.Authenticate(ctx, ts2.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("access after reuse: %v", err)
	}
	if _, err := s.Refresh(ctx, ts2.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("refresh after reuse: %v", err)
	}
}

func TestSetupCodeAndLastAdmin(t *testing.T) {
	ctx := context.Background()
	s, is, _ := setup(t, nil)
	ts := signIn(t, s, is, "")
	p, _ := s.Authenticate(ctx, ts.AccessToken)

	code, ok, err := s.EnsureSetupCode(ctx)
	if err != nil || !ok || len(code) < 8 {
		t.Fatalf("setup code %q %v %v", code, ok, err)
	}
	if err := s.ClaimAdmin(ctx, p, "WRONG-CODE"); !errors.Is(err, auth.ErrBadSetupCode) {
		t.Fatalf("wrong code: %v", err)
	}
	if err := s.ClaimAdmin(ctx, p, code); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if err := s.ClaimAdmin(ctx, p, code); !errors.Is(err, auth.ErrAdminExists) {
		t.Fatalf("second claim: %v", err)
	}
	if _, ok, _ := s.EnsureSetupCode(ctx); ok {
		t.Fatal("setup code issued while an admin exists")
	}
	f := false
	if _, err := s.UpdateUser(ctx, p.UserID, auth.UserPatch{IsAdmin: &f}); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("demote last admin: %v", err)
	}
	if err := s.DeleteUser(ctx, p.UserID); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("delete last admin: %v", err)
	}
	if _, err := s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Bob", IsAdmin: true, OIDCSubject: "bob"}); err != nil {
		t.Fatal(err)
	}
	var revoked int
	s.OnSessionRevoked(func(string, string) { revoked++ })
	tr := true
	if _, err := s.UpdateUser(ctx, p.UserID, auth.UserPatch{Disabled: &tr}); err != nil {
		t.Fatal(err)
	}
	if revoked != 1 {
		t.Fatalf("disable revoked %d sessions", revoked)
	}
	if _, err := s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("disabled user: %v", err)
	}
	users, next, err := s.ListUsers(ctx, "", 1)
	if err != nil || len(users) != 1 || next == "" {
		t.Fatalf("page 1: %v %q %v", users, next, err)
	}
	users2, next2, err := s.ListUsers(ctx, next, 1)
	if err != nil || len(users2) != 1 || next2 != "" || users2[0].ID == users[0].ID {
		t.Fatalf("page 2: %v %q %v", users2, next2, err)
	}
}
