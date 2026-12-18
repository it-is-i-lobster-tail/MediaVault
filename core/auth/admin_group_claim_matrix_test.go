package auth_test

import (
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// TestAdminGroupClaimShapes walks every shape the groups claim can take
// with an admin group configured: a readable claim decides, an unreadable
// or absent one changes nothing.
func TestAdminGroupClaimShapes(t *testing.T) {
	const grp = "mediavault-admins"
	absent := struct{}{}
	rows := []struct {
		name  string
		claim any // absent: the member is left out
		// wantAdmin is the admin status of a user who was admin before,
		// when a second admin exists.
		wantAdmin bool
		// warns is whether the token counts as "no usable groups claim".
		warns bool
	}{
		{"absent", absent, true, true},
		// null says no more than a missing claim: it decides nothing.
		{"null", nil, true, true},
		{"empty list", []string{}, false, false},
		{"list without the group", []string{"a", "b"}, false, false},
		{"list with the group", []string{"a", grp}, true, false},
		{"single string", grp, true, false},
		{"single other string", "other", false, false},
		// Matching is exact in both shapes: a single string is not trimmed.
		{"leading space as a string", " " + grp, false, false},
		{"trailing space as a string", grp + " ", false, false},
		{"list with a non-string", []any{grp, 7}, true, true},
		{"list of numbers", []any{1, 2}, true, true},
		{"a number", 7, true, true},
		{"nested object", map[string]any{"groups": []string{grp}}, true, true},
		{"keycloak path", []string{"/" + grp}, true, false},
		{"keycloak path as a string", "/" + grp, true, false},
		{"deeper path", []string{"/parent/" + grp}, false, false},
		{"other case", []string{strings.ToUpper(grp)}, false, false},
		{"leading space in a list", []string{" " + grp}, false, false},
		{"trailing space in a list", []string{grp + " "}, false, false},
		{"double slash", []string{"//" + grp}, false, false},
		{"empty string", "", true, true},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			logs := &lockedBuf{}
			e := newEnv(t, envOpts{
				mut: func(c *auth.Config) { c.AdminGroup = grp },
				log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
			})
			e.adminLogin("boss") // its token has no claim: spends the hour's warning
			e.clk.add(2 * time.Hour)
			if ts := e.login("member-sub", map[string]any{"groups": []string{grp}, "name": "Zed Zeta", "email": "zed@example.com"}, ""); !e.principal(ts).IsAdmin {
				t.Fatal("group membership did not grant admin")
			}
			mark := len(logs.String())
			extra := map[string]any{"name": "Zed Zeta", "email": "zed@example.com"}
			if r.claim != absent {
				extra["groups"] = r.claim
			}
			ts := e.login("member-sub", extra, "")
			if got := e.principal(ts).IsAdmin; got != r.wantAdmin {
				t.Errorf("admin after claim %v = %v, want %v", r.claim, got, r.wantAdmin)
			}
			// A new user with the same claim: admin only when it names the group.
			ts2 := e.login("fresh-sub", extra, "")
			if got := e.principal(ts2).IsAdmin; got != (r.wantAdmin && r.claim != absent && !r.warns) {
				t.Errorf("new user with claim %v admin = %v", r.claim, got)
			}
			after := logs.String()[mark:]
			n := strings.Count(after, "MEDIAVAULT_OIDC_GROUPS_CLAIM")
			if want := map[bool]int{true: 1, false: 0}[r.warns]; n != want {
				t.Errorf("%d missing-claim warnings, want %d (two sign-ins in one hour):\n%s", n, want, after)
			}
			for _, leak := range []string{"member-sub", "fresh-sub", "Zed", "zed@example.com", "mediavault-admins", "MEDIAVAULT-ADMINS"} {
				if strings.Contains(after, leak) {
					t.Errorf("the log carries %q:\n%s", leak, after)
				}
			}
		})
	}
}

// TestAdminGroupClaimNeverDemotesLastAdmin: even a readable claim that
// leaves the group cannot remove the only admin, and the missing-claim
// path leaves them alone too.
func TestAdminGroupClaimNeverDemotesLastAdmin(t *testing.T) {
	const grp = "mediavault-admins"
	e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.AdminGroup = grp }})
	if ts := e.login("only", map[string]any{"groups": []string{grp}}, ""); !e.principal(ts).IsAdmin {
		t.Fatal("not admin")
	}
	for i, claim := range []any{[]string{}, []string{"x"}, nil, "x"} {
		if ts := e.login("only", map[string]any{"groups": claim}, ""); !e.principal(ts).IsAdmin {
			t.Fatalf("claim %d (%v) demoted the last admin", i, claim)
		}
	}
}

// TestAdminGroupClaimWarningRate: the missing-claim warning is once an hour
// however many users sign in, and comes back after the hour.
func TestAdminGroupClaimWarningRate(t *testing.T) {
	logs := &lockedBuf{}
	e := newEnv(t, envOpts{
		mut: func(c *auth.Config) { c.AdminGroup = "g" },
		log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	count := func() int { return strings.Count(logs.String(), "MEDIAVAULT_OIDC_GROUPS_CLAIM") }
	for i := range 20 {
		e.login(fmt.Sprintf("s%d", i), nil, "")
	}
	if count() != 1 {
		t.Fatalf("%d warnings for 20 sign-ins, want 1", count())
	}
	e.clk.add(59 * time.Minute)
	e.login("late", nil, "")
	if count() != 1 {
		t.Fatalf("%d warnings at 59 minutes, want 1", count())
	}
	e.clk.add(2 * time.Minute)
	e.login("later", nil, "")
	if count() != 2 {
		t.Fatalf("%d warnings after the hour, want 2", count())
	}
}

// TestAdminGroupUnsetIgnoresClaims: with no admin group configured the
// groups claim never matters and nothing is warned about.
func TestAdminGroupUnsetIgnoresClaims(t *testing.T) {
	logs := &lockedBuf{}
	e := newEnv(t, envOpts{log: slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
	e.adminLogin("boss")
	if ts := e.login("u", map[string]any{"groups": []string{"admins", "/admins"}}, ""); e.principal(ts).IsAdmin {
		t.Fatal("a groups claim made a user admin with no admin group set")
	}
	if strings.Contains(logs.String(), "MEDIAVAULT_OIDC_GROUPS_CLAIM") {
		t.Errorf("a warning with no admin group set:\n%s", logs)
	}
}
