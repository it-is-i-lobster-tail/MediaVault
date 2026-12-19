package auth_test

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
)

func TestSecLinkingIsBySubjectNeverEmail(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	a := e.login("sub-A", map[string]any{"email": "Boss@Example.com", "email_verified": true, "name": "Boss"}, "")
	// An attacker controls a different subject at the issuer and asserts the
	// same, verified, email.
	b := e.login("sub-B", map[string]any{"email": "boss@example.com", "email_verified": true, "name": "Impostor"}, "")
	if a.UserID == b.UserID {
		t.Fatal("same email, different subject: accounts merged")
	}
	if _, err := e.s.Authenticate(ctx, b.AccessToken); err != nil {
		t.Fatal(err)
	}
	ua, _ := e.s.GetUser(ctx, a.UserID)
	ub, _ := e.s.GetUser(ctx, b.UserID)
	// The issuer's email is never copied (S1): neither user has one.
	if ua.Email != "" || ub.Email != "" {
		t.Fatalf("issuer email copied: %q %q", ua.Email, ub.Email)
	}
	if ua.DisplayName != "Boss" || ub.DisplayName != "Impostor" {
		t.Fatalf("names %q %q", ua.DisplayName, ub.DisplayName)
	}
	if e.userCount() != 2 {
		t.Fatalf("%d users", e.userCount())
	}
	// Returning with the same subject finds the same user even if the
	// issuer's email/name changed.
	a2 := e.login("sub-A", map[string]any{"email": "other@example.com", "email_verified": true, "name": "Renamed"}, "")
	if a2.UserID != a.UserID {
		t.Fatal("same subject yielded a different user")
	}
	if ua2, _ := e.s.GetUser(ctx, a.UserID); ua2.Email != "" {
		t.Fatalf("email silently changed by IdP claim: %q", ua2.Email)
	}
	if e.userCount() != 2 {
		t.Fatalf("%d users", e.userCount())
	}

	// A pre-created user with an email is NOT claimed by a sign-in that
	// presents that email under another subject.
	// A sign-in email and an OIDC subject together are refused (S1); the
	// pre-linked user has none, and another subject presenting the email
	// of an email-only user does not take it over either.
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Pre", Email: "pre@example.com", OIDCSubject: "sub-PRE"}); !errors.Is(err, auth.ErrEmailOIDCLinked) {
		t.Fatalf("email with oidc subject: %v", err)
	}
	pre, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Pre", OIDCSubject: "sub-PRE"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Mail", Email: "pre@example.com"}); err != nil {
		t.Fatal(err)
	}
	x := e.login("sub-X", map[string]any{"email": "pre@example.com", "email_verified": true}, "")
	if x.UserID == pre.ID {
		t.Fatal("pre-created user taken over by email match")
	}
	if p := e.login("sub-PRE", nil, ""); p.UserID != pre.ID {
		t.Fatal("pre-linked subject did not find its user")
	}
}

func TestSecLinkingIsPerIssuer(t *testing.T) {
	ctx := context.Background()
	e1 := newEnv(t, envOpts{})
	// A second issuer, same database, same subject string.
	is2 := oidctest.New()
	t.Cleanup(is2.Close)
	is2.Now = e1.clk.now
	cfg := auth.DefaultConfig()
	cfg.Issuer, cfg.ClientID, cfg.ClientSecret = is2.URL, is2.ClientID, is2.ClientSecret
	cfg.CallbackURL = "https://mediavault.example/auth/oidc/callback"
	cfg.Redirects = []string{"http://127.0.0.1/callback"}
	cfg.HTTPClient = is2.Client()
	s2, err := auth.New(e1.db, cfg, e1.clk.now, nil)
	if err != nil {
		t.Fatal(err)
	}
	e2 := &env{t: t, db: e1.db, s: s2, is: is2, clk: e1.clk}
	a := e1.login("same-sub", nil, "")
	b := e2.login("same-sub", nil, "")
	if a.UserID == b.UserID {
		t.Fatal("same subject at a different issuer mapped to the same user")
	}
	if _, err := e1.s.Authenticate(ctx, b.AccessToken); err != nil {
		t.Fatal(err) // sessions are not issuer-scoped; the token is valid in the shared DB
	}
}

func TestSecUnverifiedEmailNotStored(t *testing.T) {
	ctx := context.Background()
	for name, claims := range map[string]map[string]any{
		"false":                     {"email": "a@example.com", "email_verified": false},
		"missing":                   {"email": "a@example.com"},
		"string false":              {"email": "a@example.com", "email_verified": "false"},
		"string garbage":            {"email": "a@example.com", "email_verified": "yes please"},
		"number":                    {"email": "a@example.com", "email_verified": 1},
		"null":                      {"email": "a@example.com", "email_verified": nil},
		"verified but empty email":  {"email": "", "email_verified": true},
		"verified non-string email": {"email": 5, "email_verified": true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, envOpts{})
			claims["sub"] = "s1"
			ts := e.login("s1", claims, "")
			u, _ := e.s.GetUser(ctx, ts.UserID)
			if u.Email != "" {
				t.Fatalf("email %q stored for unverified claim", u.Email)
			}
		})
	}
	// Verified is not stored either (S1): the issuer's email is never a
	// sign-in address.
	for name, v := range map[string]any{"bool": true, "string": "true"} {
		e := newEnv(t, envOpts{})
		ts := e.login("s1", map[string]any{"email": "  Mixed@Example.COM ", "email_verified": v}, "")
		u, _ := e.s.GetUser(ctx, ts.UserID)
		if u.Email != "" {
			t.Errorf("%s: email = %q", name, u.Email)
		}
	}
}

func TestSecAutoProvisionOff(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AutoProvision = false }})
	e.is.SetIdentity(map[string]any{"sub": "stranger", "email": "x@example.com", "email_verified": true})
	_, authURL, _ := e.begin(defaultRedirect, "")
	u, err := e.callback(authURL)
	if err != nil {
		t.Fatal(err)
	}
	failureRedirect(t, e, u, "access_denied")
	if e.userCount() != 0 {
		t.Fatal("user provisioned although AutoProvision is off")
	}
	if strings.Contains(u.String(), "provision") {
		t.Fatalf("redirect explains why: %s", u)
	}

	// Pre-linked subjects are admitted.
	pre, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Pre", OIDCSubject: "known"})
	if err != nil {
		t.Fatal(err)
	}
	ts := e.login("known", nil, "")
	if ts.UserID != pre.ID {
		t.Fatal("pre-linked user not found")
	}
	if e.userCount() != 1 {
		t.Fatalf("%d users", e.userCount())
	}
	// ...unless disabled.
	e.adminLogin2(t)
	tr := true
	if _, err := e.s.UpdateUser(ctx, pre.ID, auth.UserPatch{Disabled: &tr}); err != nil {
		t.Fatal(err)
	}
	e.is.SetIdentity(map[string]any{"sub": "known"})
	_, authURL, _ = e.begin(defaultRedirect, "")
	u, err = e.callback(authURL)
	if err != nil {
		t.Fatal(err)
	}
	failureRedirect(t, e, u, "access_denied")
}

// adminLogin2 creates an enabled admin without signing in, so that the last
// admin check does not interfere with a test.
func (e *env) adminLogin2(t *testing.T) {
	t.Helper()
	if _, err := e.s.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: "root", IsAdmin: true}); err != nil {
		t.Fatal(err)
	}
}

func TestSecDisabledUserCannotSignIn(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.adminLogin2(t)
	ts := e.login("u1", nil, "")
	tr := true
	if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{Disabled: &tr}); err != nil {
		t.Fatal(err)
	}
	e.is.SetIdentity(map[string]any{"sub": "u1"})
	_, authURL, _ := e.begin(defaultRedirect, "")
	u, err := e.callback(authURL)
	if err != nil {
		t.Fatal(err)
	}
	failureRedirect(t, e, u, "access_denied")
	if _, err := e.s.Refresh(ctx, ts.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("old refresh token of disabled user: %v", err)
	}
	// Re-enabling does not resurrect old tokens but sign-in works again.
	f := false
	if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{Disabled: &f}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("old token alive after re-enable: %v", err)
	}
	if again := e.login("u1", nil, ""); again.UserID != ts.UserID {
		t.Fatal("different user after re-enable")
	}
}

func TestSecAdminGroup(t *testing.T) {
	ctx := context.Background()
	const grp = "mediavault-admins"
	isAdmin := func(e *env, ts auth.TokenSet) bool {
		t.Helper()
		return e.principal(ts).IsAdmin
	}
	t.Run("array grants and per-sign-in removal", func(t *testing.T) {
		e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
		// A second admin so that the last-admin rule is not at play.
		e.adminLogin("boss")
		ts := e.login("u1", map[string]any{"groups": []string{"x", grp}}, "")
		if !isAdmin(e, ts) {
			t.Fatal("group membership did not grant admin")
		}
		ts2 := e.login("u1", map[string]any{"groups": []string{"x"}}, "")
		if isAdmin(e, ts2) {
			t.Fatal("admin kept after leaving the group")
		}
		ts3 := e.login("u1", map[string]any{"groups": []string{grp}}, "")
		if !isAdmin(e, ts3) {
			t.Fatal("admin not regranted")
		}
	})
	t.Run("string claim", func(t *testing.T) {
		e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
		if ts := e.login("u1", map[string]any{"groups": grp}, ""); !isAdmin(e, ts) {
			t.Fatal("string claim did not grant admin")
		}
		if ts := e.login("u2", map[string]any{"groups": "other"}, ""); isAdmin(e, ts) {
			t.Fatal("wrong string group granted admin")
		}
	})
	t.Run("missing, null, empty and malformed claim", func(t *testing.T) {
		e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
		for i, claims := range []map[string]any{
			{}, {"groups": nil}, {"groups": []string{}}, {"groups": ""}, {"groups": 7},
			{"groups": []any{1, 2}}, {"groups": map[string]any{grp: true}}, {"groups": []any{[]string{grp}}},
		} {
			if ts := e.login("u"+string(rune('a'+i)), claims, ""); isAdmin(e, ts) {
				t.Errorf("claims %v granted admin", claims)
			}
		}
	})
	t.Run("lookalike group names", func(t *testing.T) {
		e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
		for i, g := range []string{"MediaVault-Admins", "mediavault-admins ", " mediavault-admins", "mediavault-admins-evil", "xmediavault-admins", "mediavault-admin", "mediavault-admins\x00"} {
			if ts := e.login("u"+string(rune('a'+i)), map[string]any{"groups": []string{g}}, ""); isAdmin(e, ts) {
				t.Errorf("group %q granted admin", g)
			}
		}
	})
	t.Run("custom claim name", func(t *testing.T) {
		e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp; c.GroupsClaim = "roles" }})
		if ts := e.login("u1", map[string]any{"groups": []string{grp}}, ""); isAdmin(e, ts) {
			t.Fatal("default claim honoured despite GroupsClaim=roles")
		}
		if ts := e.login("u2", map[string]any{"roles": []string{grp}}, ""); !isAdmin(e, ts) {
			t.Fatal("custom claim ignored")
		}
	})
	t.Run("no AdminGroup configured ignores groups and never changes admin", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		if ts := e.login("u1", map[string]any{"groups": []string{grp, "admin", "admins"}}, ""); isAdmin(e, ts) {
			t.Fatal("groups granted admin without AdminGroup")
		}
		// Admin set by hand survives sign-ins when AdminGroup is unset.
		adm, _ := e.adminLogin("boss")
		_ = adm
		if ts := e.login("boss", map[string]any{"groups": []string{}}, ""); !isAdmin(e, ts) {
			t.Fatal("manual admin removed by a sign-in without AdminGroup")
		}
	})
	t.Run("provisioning as admin on first sign-in", func(t *testing.T) {
		e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
		ts := e.login("u1", map[string]any{"groups": []string{grp}}, "")
		u, _ := e.s.GetUser(ctx, ts.UserID)
		if !u.IsAdmin {
			t.Fatalf("user = %+v", u)
		}
	})
	t.Run("new users start with no library access", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts := e.login("u1", nil, "")
		u, _ := e.s.GetUser(ctx, ts.UserID)
		ids, err := access.New(e.db, nil, nil).For(ctx, ts.UserID, 0)
		if err != nil || u.IsAdmin || !ids.View.Empty() {
			t.Fatalf("fresh user = %+v %v", u, ids)
		}
	})
	t.Run("group removal never demotes the last admin", func(t *testing.T) {
		e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
		e.login("u1", map[string]any{"groups": []string{grp}}, "")
		ts := e.login("u1", map[string]any{"groups": []string{}}, "")
		if !isAdmin(e, ts) {
			t.Fatal("the only admin was demoted by a sign-in")
		}
		// With a second admin, the issuer's decision applies again.
		e.login("u2", map[string]any{"groups": []string{grp}}, "")
		if ts := e.login("u1", map[string]any{"groups": []string{}}, ""); isAdmin(e, ts) {
			t.Fatal("group removal ignored although another admin exists")
		}
		if ts := e.login("u2", map[string]any{"groups": []string{}}, ""); !isAdmin(e, ts) {
			t.Fatal("the remaining admin was demoted")
		}
	})
}

// TestOIDCAdminGroupClaimMissingKeepsStatus: with an admin group set, an ID
// token without the groups claim (Keycloak without a mapper on the ID
// token) neither demotes nor promotes, and the operator is told which
// setting to check, at most once an hour and without naming the user.
func TestOIDCAdminGroupClaimMissingKeepsStatus(t *testing.T) {
	const grp = "mediavault-admins"
	logs := &lockedBuf{}
	e := newEnv(t, envOpts{
		mut: func(c *auth.Config) { c.AdminGroup = grp },
		log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	// A second admin, so that the last-admin rule does not keep u1.
	e.adminLogin("boss")
	who := map[string]any{"name": "Alice Example", "email": "alice@example.com"}
	with := func(groups any) map[string]any {
		m := map[string]any{"groups": groups}
		for k, v := range who {
			m[k] = v
		}
		return m
	}
	if ts := e.login("u1", with([]string{grp}), ""); !e.principal(ts).IsAdmin {
		t.Fatal("group membership did not grant admin")
	}
	warnings := func() int { return strings.Count(logs.String(), "MEDIAVAULT_OIDC_GROUPS_CLAIM") }
	for range 3 {
		if ts := e.login("u1", who, ""); !e.principal(ts).IsAdmin {
			t.Fatal("an ID token without the groups claim demoted an admin")
		}
	}
	if ts := e.login("u2", who, ""); e.principal(ts).IsAdmin {
		t.Fatal("an ID token without the groups claim made a new user admin")
	}
	if n := warnings(); n != 1 {
		t.Fatalf("%d warnings naming MEDIAVAULT_OIDC_GROUPS_CLAIM in one hour, want 1:\n%s", n, logs)
	}
	for _, leak := range []string{"Alice", "alice@example.com", "u1", "u2"} {
		if strings.Contains(logs.String(), leak) {
			t.Errorf("the log names the user (%q):\n%s", leak, logs)
		}
	}
	e.clk.add(time.Hour)
	e.login("u1", who, "")
	if n := warnings(); n != 2 {
		t.Fatalf("%d warnings after an hour, want 2", n)
	}
	// A claim that is present but lists no admin group still decides.
	if ts := e.login("u1", with([]string{}), ""); e.principal(ts).IsAdmin {
		t.Fatal("an empty groups claim kept admin")
	}
}

// TestOIDCAdminGroupKeycloakFullPath: Keycloak's full group path "/name"
// matches the configured group "name"; other paths and spellings do not.
func TestOIDCAdminGroupKeycloakFullPath(t *testing.T) {
	const grp = "mediavault-admins"
	e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
	if ts := e.login("u1", map[string]any{"groups": []string{"/other", "/" + grp}}, ""); !e.principal(ts).IsAdmin {
		t.Fatal("the full path /" + grp + " did not grant admin")
	}
	for i, g := range []string{"//" + grp, "/parent/" + grp, "/" + grp + "/", grp + "/", "/" + grp + "/child", "/Mediavault-Admins", " /" + grp} {
		if ts := e.login("u"+string(rune('a'+i)), map[string]any{"groups": []string{g}}, ""); e.principal(ts).IsAdmin {
			t.Errorf("group %q granted admin", g)
		}
	}
}

func TestSecProfileClaimsAreBounded(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	long := strings.Repeat("é", 300)
	ts := e.login("u1", map[string]any{"name": long}, "")
	u, _ := e.s.GetUser(ctx, ts.UserID)
	if len(u.DisplayName) > 128 || len(u.DisplayName) == 0 {
		t.Fatalf("display name %d bytes", len(u.DisplayName))
	}
	if strings.ContainsRune(u.DisplayName, '�') {
		t.Fatal("truncation split a UTF-8 sequence")
	}
	ts = e.login("u2", map[string]any{"name": "   ", "preferred_username": "pu"}, "")
	if u, _ := e.s.GetUser(ctx, ts.UserID); u.DisplayName != "pu" {
		t.Fatalf("fallback name %q", u.DisplayName)
	}
	ts = e.login("u3", map[string]any{"name": 5}, "")
	if u, _ := e.s.GetUser(ctx, ts.UserID); u.DisplayName == "" {
		t.Fatal("empty display name")
	}
	// A maximal (255 byte) subject and an overlong email do not break
	// provisioning; the email is dropped. (Subjects over 255 bytes are
	// refused: see the broker tests.)
	ts = e.login(strings.Repeat("s", 255), map[string]any{"email": strings.Repeat("e", 300) + "@x.y", "email_verified": true}, "")
	if u, _ := e.s.GetUser(ctx, ts.UserID); u.Email != "" {
		t.Fatalf("OIDC-provisioned user stored with a %d byte email", len(u.Email))
	}
	ts = e.login("u4", map[string]any{"email": "a b@x.y", "email_verified": true}, "")
	if u, _ := e.s.GetUser(ctx, ts.UserID); u.Email != "" {
		t.Fatalf("invalid email %q stored", u.Email)
	}
}
