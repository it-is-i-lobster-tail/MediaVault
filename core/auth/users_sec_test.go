package auth_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

func boolp(b bool) *bool { return &b }

// threeAdmins makes n pre-created enabled admins.
func (e *env) admins(n int) []auth.User {
	e.t.Helper()
	var out []auth.User
	for i := 0; i < n; i++ {
		u, err := e.s.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: fmt.Sprintf("admin%d", i), IsAdmin: true})
		if err != nil {
			e.t.Fatal(err)
		}
		out = append(out, u)
	}
	return out
}

func (e *env) activeAdmins() int {
	return e.count(`SELECT COUNT(*) FROM users WHERE is_admin = 1 AND disabled = 0`)
}

func TestSecLastAdminProtection(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ad := e.admins(2)

	// With two admins, one may go.
	if _, err := e.s.UpdateUser(ctx, ad[0].ID, auth.UserPatch{IsAdmin: boolp(false)}); err != nil {
		t.Fatalf("demote one of two: %v", err)
	}
	// Now ad[1] is the last.
	for name, fn := range map[string]func() error{
		"demote": func() error {
			_, err := e.s.UpdateUser(ctx, ad[1].ID, auth.UserPatch{IsAdmin: boolp(false)})
			return err
		},
		"disable": func() error {
			_, err := e.s.UpdateUser(ctx, ad[1].ID, auth.UserPatch{Disabled: boolp(true)})
			return err
		},
		"both": func() error {
			_, err := e.s.UpdateUser(ctx, ad[1].ID, auth.UserPatch{IsAdmin: boolp(false), Disabled: boolp(true)})
			return err
		},
		"delete": func() error { return e.s.DeleteUser(ctx, ad[1].ID) },
	} {
		err := fn()
		if !errors.Is(err, auth.ErrLastAdmin) || !errors.Is(err, auth.ErrConflict) {
			t.Errorf("%s last admin: %v", name, err)
		}
	}
	if e.activeAdmins() != 1 {
		t.Fatal("last admin lost")
	}
	// A refused change did nothing else either (name edit in the same patch).
	if _, err := e.s.UpdateUser(ctx, ad[1].ID, auth.UserPatch{DisplayName: ptr("renamed"), IsAdmin: boolp(false)}); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatal(err)
	}
	if u, _ := e.s.GetUser(ctx, ad[1].ID); u.DisplayName == "renamed" || !u.IsAdmin {
		t.Fatalf("partial application: %+v", u)
	}
	// Harmless changes to the last admin are fine, including no-ops.
	if _, err := e.s.UpdateUser(ctx, ad[1].ID, auth.UserPatch{DisplayName: ptr("ok"), IsAdmin: boolp(true), Disabled: boolp(false)}); err != nil {
		t.Fatal(err)
	}
	// A disabled admin does not count: with ad[1] enabled and ad[0] a
	// disabled admin, ad[1] is still the last one.
	if _, err := e.s.UpdateUser(ctx, ad[0].ID, auth.UserPatch{IsAdmin: boolp(true), Disabled: boolp(true)}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeleteUser(ctx, ad[1].ID); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("disabled admin counted as an admin: %v", err)
	}
	// Re-enabling the other admin as admin makes two again.
	if _, err := e.s.UpdateUser(ctx, ad[0].ID, auth.UserPatch{Disabled: boolp(false)}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.DeleteUser(ctx, ad[1].ID); err != nil {
		t.Fatalf("delete with another admin present: %v", err)
	}
	// Deleting or demoting a non-admin or disabled admin never trips.
	u, _ := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "plain"})
	if err := e.s.DeleteUser(ctx, u.ID); err != nil {
		t.Fatal(err)
	}
}

func ptr[T any](v T) *T { return &v }

func TestSecLastAdminConcurrentRaces(t *testing.T) {
	ctx := context.Background()
	actions := map[string]func(e *env, victim string) error{
		"demote": func(e *env, v string) error {
			_, err := e.s.UpdateUser(ctx, v, auth.UserPatch{IsAdmin: boolp(false)})
			return err
		},
		"disable": func(e *env, v string) error {
			_, err := e.s.UpdateUser(ctx, v, auth.UserPatch{Disabled: boolp(true)})
			return err
		},
		"delete": func(e *env, v string) error { return e.s.DeleteUser(ctx, v) },
	}
	for name, act := range actions {
		t.Run(name, func(t *testing.T) {
			for round := 0; round < 15; round++ {
				e := newEnv(t, envOpts{file: true})
				ad := e.admins(2)
				var wg sync.WaitGroup
				errs := make([]error, 2)
				start := make(chan struct{})
				for i := 0; i < 2; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						errs[i] = act(e, ad[1-i].ID) // each admin removes the other
					}()
				}
				close(start)
				wg.Wait()
				if n := e.activeAdmins(); n < 1 {
					t.Fatalf("round %d: %s left %d admins (errs %v)", round, name, n, errs)
				}
				ok := 0
				for _, err := range errs {
					switch {
					case err == nil:
						ok++
					case errors.Is(err, auth.ErrLastAdmin):
					default:
						t.Errorf("unexpected error %v", err)
					}
				}
				if ok != 1 {
					t.Fatalf("round %d: %d of 2 removals succeeded", round, ok)
				}
			}
		})
	}
	t.Run("many admins removed at once keep one", func(t *testing.T) {
		e := newEnv(t, envOpts{file: true})
		ad := e.admins(8)
		var wg sync.WaitGroup
		for _, a := range ad {
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = e.s.UpdateUser(ctx, a.ID, auth.UserPatch{IsAdmin: boolp(false)}) }()
		}
		wg.Wait()
		if e.activeAdmins() != 1 {
			t.Fatalf("%d admins left", e.activeAdmins())
		}
	})
}

func TestSecEmailUniquenessAndCaseFolding(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	a, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "A", Email: "  Alice@Example.COM "})
	if err != nil {
		t.Fatal(err)
	}
	if a.Email != "alice@example.com" {
		t.Fatalf("stored email %q", a.Email)
	}
	for _, dup := range []string{"alice@example.com", "ALICE@EXAMPLE.COM", " alice@Example.com\t"} {
		_, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "B", Email: dup})
		if !errors.Is(err, auth.ErrEmailTaken) || !errors.Is(err, auth.ErrConflict) {
			t.Errorf("duplicate %q: %v", dup, err)
		}
	}
	// Addresses are ASCII only (mail.ValidAddress, the sender's rule: no
	// SMTPUTF8), so there is no Unicode case folding to get wrong.
	for _, u := range []string{"É@x.example", "é@X.example", "a@exämple.com"} {
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "U", Email: u}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("non-ASCII address %q: %v", u, err)
		}
	}
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "E", Email: "E@x.example"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "e", Email: "e@X.example"}); !errors.Is(err, auth.ErrEmailTaken) {
		t.Errorf("case fold: %v", err)
	}
	if e.userCount() != 2 {
		t.Fatalf("%d users; failed creates leaked rows", e.userCount())
	}
	// Update conflicts.
	b, _ := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "B", Email: "b@example.com"})
	if _, err := e.s.UpdateUser(ctx, b.ID, auth.UserPatch{Email: ptr("Alice@example.com")}); !errors.Is(err, auth.ErrEmailTaken) {
		t.Fatalf("update to taken email: %v", err)
	}
	if got, _ := e.s.GetUser(ctx, b.ID); got.Email != "b@example.com" {
		t.Fatalf("email changed by failed update: %q", got.Email)
	}
	// Own email again (different case) is fine.
	if _, err := e.s.UpdateUser(ctx, b.ID, auth.UserPatch{Email: ptr("B@Example.com")}); err != nil {
		t.Fatalf("own email: %v", err)
	}
	// Clearing; many users without email.
	if got, err := e.s.UpdateUser(ctx, b.ID, auth.UserPatch{Email: ptr("")}); err != nil || got.Email != "" {
		t.Fatalf("clear: %+v %v", got, err)
	}
	for i := 0; i < 3; i++ {
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "n"}); err != nil {
			t.Fatalf("no-email user %d: %v", i, err)
		}
	}
	// Freed email can be reused.
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "C", Email: "b@example.com"}); err != nil {
		t.Fatalf("freed email: %v", err)
	}
	// Invalid.
	for _, bad := range []string{"nodomain", strings.Repeat("a", 250) + "@x.example"} {
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "D", Email: bad}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("email %.20q: %v", bad, err)
		}
	}
	// A failed multi-field update changes nothing and revokes nothing.
	e.adminLogin2(t)
	ts := e.login("victim", nil, "")
	e.resetRevoked()
	// (victim has an OIDC identity, so the email is refused as
	// ErrEmailOIDCLinked, a conflict like the taken address.)
	if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{Disabled: boolp(true), Email: ptr("alice@example.com")}); !errors.Is(err, auth.ErrConflict) {
		t.Fatal(err)
	}
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); err != nil {
		t.Fatalf("failed update disabled the user: %v", err)
	}
	if len(e.revokedEvents()) != 0 {
		t.Fatal("failed update fired revoke hooks")
	}
	// Garbage-ish email shapes.
	for _, weird := range []string{"@", "a b@c", "@@", "a@", "@b", "a@b@c", "a\x00@b", "a@\x01b"} {
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "W", Email: weird}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("email %q: %v", weird, err)
		}
	}
}

func TestSecDisplayNameBounds(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	for _, bad := range []string{"", "   ", "\t\n", strings.Repeat("x", 129)} {
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: bad}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("create name %.10q: %v", bad, err)
		}
	}
	u, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: " " + strings.Repeat("x", 128) + " "})
	if err != nil || len(u.DisplayName) != 128 {
		t.Fatalf("128 bytes: %v %v", u.DisplayName, err)
	}
	for _, bad := range []string{"", " ", strings.Repeat("x", 129)} {
		if _, err := e.s.UpdateUser(ctx, u.ID, auth.UserPatch{DisplayName: &bad}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("update name %.10q: %v", bad, err)
		}
	}
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "x", OIDCSubject: "s"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "y", OIDCSubject: "s"}); !errors.Is(err, auth.ErrSubjectTaken) || !errors.Is(err, auth.ErrConflict) {
		t.Fatalf("duplicate subject: %v", err)
	}
	// Failed creates leave no orphans.
	if n := e.count(`SELECT COUNT(*) FROM users WHERE display_name = 'y'`); n != 0 {
		t.Fatalf("orphan user left by failed create: %d", n)
	}
	// Linking without an issuer is refused.
	off, _ := auth.New(e.db, auth.DefaultConfig(), nil, nil)
	if _, err := off.CreateUser(ctx, auth.CreateUserParams{DisplayName: "z", OIDCSubject: "s2"}); !errors.Is(err, auth.ErrInvalid) {
		t.Fatalf("subject without issuer: %v", err)
	}
}

func TestSecUnknownUsers(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	for _, id := range []string{"", "nope", "' OR 1=1", "00000000-0000-4000-8000-000000000000"} {
		if _, err := e.s.GetUser(ctx, id); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("GetUser(%q): %v", id, err)
		}
		if _, err := e.s.UpdateUser(ctx, id, auth.UserPatch{DisplayName: ptr("x")}); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("UpdateUser(%q): %v", id, err)
		}
		if err := e.s.DeleteUser(ctx, id); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("DeleteUser(%q): %v", id, err)
		}
		if err := e.s.SetLibraryAccess(ctx, id, true, nil); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("SetLibraryAccess(%q): %v", id, err)
		}
		if _, err := e.s.ListLibraryAccess(ctx, id); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("ListLibraryAccess(%q): %v", id, err)
		}
	}
}

func TestSecPrivilegeChangesApplyImmediately(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.admins(1)
	ts := e.login("u1", nil, "")
	if p := e.principal(ts); p.IsAdmin || p.AllLibraries {
		t.Fatalf("fresh principal %+v", p)
	}
	if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{IsAdmin: boolp(true), AllLibraries: boolp(true)}); err != nil {
		t.Fatal(err)
	}
	if p := e.principal(ts); !p.IsAdmin || !p.AllLibraries {
		t.Fatalf("promotion not visible: %+v", p)
	}
	// Demotion must bite on the very next request with the same token.
	if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{IsAdmin: boolp(false), AllLibraries: boolp(false)}); err != nil {
		t.Fatal(err)
	}
	if p := e.principal(ts); p.IsAdmin || p.AllLibraries {
		t.Fatalf("demotion not effective immediately: %+v", p)
	}
}

func TestSecDeleteUserCleansUpAndSubjectIsReprovisioned(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.admins(1)
	old := e.login("u1", nil, "")
	e.login("u1", nil, "") // second device
	if err := e.s.DeleteUser(ctx, old.UserID); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`SELECT COUNT(*) FROM devices WHERE user_id = '` + old.UserID + `'`,
		`SELECT COUNT(*) FROM sessions WHERE user_id = '` + old.UserID + `'`,
		`SELECT COUNT(*) FROM oidc_links WHERE user_id = '` + old.UserID + `'`,
		`SELECT COUNT(*) FROM user_library_access WHERE user_id = '` + old.UserID + `'`,
	} {
		if n := e.count(q); n != 0 {
			t.Errorf("%s = %d", q, n)
		}
	}
	if _, err := e.s.Refresh(ctx, old.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("refresh for deleted user: %v", err)
	}
	// The same subject signing in again is a brand new, unprivileged user.
	again := e.login("u1", nil, "")
	if again.UserID == old.UserID {
		t.Fatal("deleted user's id came back")
	}
	if p := e.principal(again); p.IsAdmin || p.AllLibraries {
		t.Fatalf("re-provisioned user has privileges: %+v", p)
	}
	// Old tokens stay dead.
	if _, err := e.s.Authenticate(ctx, old.AccessToken); err == nil {
		t.Fatal("old token alive")
	}
}

func TestSecListUsersPaging(t *testing.T) {
	ctx := context.Background()
	names := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			// Heavy duplicates plus tricky characters.
			switch i % 5 {
			case 0:
				out[i] = "same"
			case 1:
				out[i] = `quote"comma,[bracket]`
			case 2:
				out[i] = "Émile"
			case 3:
				out[i] = fmt.Sprintf("u%03d", i/5)
			default:
				out[i] = "same"
			}
		}
		return out
	}
	for _, n := range []int{0, 1, 2, 3, 7, 25} {
		e := newEnv(t, envOpts{})
		want := map[string]bool{}
		for _, nm := range names(n) {
			u, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: nm})
			if err != nil {
				t.Fatal(err)
			}
			want[u.ID] = true
		}
		for _, limit := range []int{1, 2, 3, n - 1, n, n + 1, 100} {
			if limit < 1 {
				continue
			}
			var got []auth.User
			cursor := ""
			for pages := 0; ; pages++ {
				if pages > n+2 {
					t.Fatalf("n=%d limit=%d: paging does not terminate", n, limit)
				}
				page, next, err := e.s.ListUsers(ctx, cursor, limit)
				if err != nil {
					t.Fatalf("n=%d limit=%d: %v", n, limit, err)
				}
				if len(page) > limit {
					t.Fatalf("page of %d for limit %d", len(page), limit)
				}
				if next != "" && len(page) != limit {
					t.Fatalf("short page %d/%d with a next cursor", len(page), limit)
				}
				got = append(got, page...)
				if next == "" {
					break
				}
				if len(page) == 0 {
					t.Fatal("empty page with next cursor")
				}
				cursor = next
			}
			if len(got) != n {
				t.Fatalf("n=%d limit=%d: got %d users", n, limit, len(got))
			}
			seen := map[string]bool{}
			for _, u := range got {
				if seen[u.ID] || !want[u.ID] {
					t.Fatalf("n=%d limit=%d: repeated or foreign user %s", n, limit, u.ID)
				}
				seen[u.ID] = true
			}
			if !sort.SliceIsSorted(got, func(i, j int) bool {
				if got[i].DisplayName != got[j].DisplayName {
					return got[i].DisplayName < got[j].DisplayName
				}
				return got[i].ID < got[j].ID
			}) {
				t.Fatalf("n=%d limit=%d: not ordered by (display_name, id)", n, limit)
			}
			// A final page that is exactly full must not advertise another.
			if n > 0 && n%limit == 0 {
				last, next, _ := e.s.ListUsers(ctx, cursorBefore(t, e, limit, n), limit)
				if next != "" || len(last) != limit {
					t.Fatalf("n=%d limit=%d: exact last page has next=%q len=%d", n, limit, next, len(last))
				}
			}
		}
	}

	t.Run("limit clamping", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		for i := 0; i < 503; i++ {
			if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: fmt.Sprintf("n%04d", i)}); err != nil {
				t.Fatal(err)
			}
		}
		for _, limit := range []int{0, -1, -1000, 501, 1 << 30} {
			page, next, err := e.s.ListUsers(ctx, "", limit)
			if err != nil || len(page) != 500 || next == "" {
				t.Fatalf("limit %d: %d users next=%q err=%v", limit, len(page), next, err)
			}
		}
	})

	t.Run("stable under concurrent inserts and deletes", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		var ids []string
		for i := 0; i < 10; i++ {
			u, _ := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: fmt.Sprintf("m%02d", i)})
			ids = append(ids, u.ID)
		}
		p1, next, _ := e.s.ListUsers(ctx, "", 4)
		// Delete the last item of page 1 (the cursor's own row) and insert
		// rows before and after it.
		if err := e.s.DeleteUser(ctx, p1[3].ID); err != nil {
			t.Fatal(err)
		}
		e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "a-before"})
		e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "zz-after"})
		seen := map[string]bool{}
		for _, u := range p1 {
			seen[u.ID] = true
		}
		cur := next
		for cur != "" {
			page, nx, err := e.s.ListUsers(ctx, cur, 4)
			if err != nil {
				t.Fatal(err)
			}
			for _, u := range page {
				if seen[u.ID] {
					t.Fatalf("repeat after concurrent change: %s", u.DisplayName)
				}
				seen[u.ID] = true
			}
			cur = nx
		}
		for _, id := range ids[4:] {
			if !seen[id] {
				t.Fatalf("user %s skipped", id)
			}
		}
	})
}

// cursorBefore returns the cursor that leads to the last page when n%limit==0.
func cursorBefore(t *testing.T, e *env, limit, n int) string {
	t.Helper()
	cursor := ""
	for i := 0; i < n/limit-1; i++ {
		_, next, err := e.s.ListUsers(context.Background(), cursor, limit)
		if err != nil {
			t.Fatal(err)
		}
		cursor = next
	}
	return cursor
}

func TestSecTamperedCursors(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	for i := 0; i < 6; i++ {
		e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: fmt.Sprintf("c%d", i)})
	}
	_, good, _ := e.s.ListUsers(ctx, "", 2)
	if good == "" {
		t.Fatal("no cursor")
	}
	enc := func(v any) string { return auth.EncodeCursor(v) }
	bad := map[string]string{
		"not base64":      "!!!!",
		"padded":          good + "==",
		"standard b64":    strings.NewReplacer("-", "+", "_", "/").Replace(good) + "+/",
		"empty json":      enc(map[string]any{}),
		"null":            enc(nil),
		"string":          enc("x"),
		"number":          enc(7),
		"one element":     enc([]string{"a"}),
		"three elements":  enc([]string{"a", "b", "c"}),
		"numbers":         enc([]int{1, 2}),
		"nested":          enc([]any{[]string{"a"}, "b"}),
		"object":          enc(map[string]string{"display_name": "a", "id": "b"}),
		"truncated":       good[:len(good)-3],
		"garbage suffix":  good + "AAAA",
		"too long":        strings.Repeat("A", 1025),
		"huge":            strings.Repeat("A", 1<<20),
		"invalid utf8":    "_-8",
		"sql injection":   enc([]string{"x' OR '1'='1", "y"}) + "!",
		"unicode":         "é",
		"whitespace":      " " + good,
		"json then extra": auth.EncodeCursor([]string{"a", "b"}) + auth.EncodeCursor([]string{"a", "b"}),
	}
	for name, c := range bad {
		page, next, err := e.s.ListUsers(ctx, c, 10)
		if !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("%s: err=%v page=%d next=%q", name, err, len(page), next)
			continue
		}
		msg := err.Error()
		for _, leak := range []string{"json", "base64", "illegal", "unexpected", "cannot unmarshal", "sql", "decode", "byte"} {
			if strings.Contains(strings.ToLower(msg), leak) {
				t.Errorf("%s: error leaks %q: %s", name, leak, msg)
			}
		}
	}
	// Syntactically valid but forged cursors are harmless: keyset position
	// only, nothing is revealed that a plain listing would not show.
	all, _, _ := e.s.ListUsers(ctx, "", 100)
	for _, k := range [][]string{{"", ""}, {"zzzz", "zzzz"}, {"c2", "\x00"}, {"c2", strings.Repeat("9", 500)}} {
		page, next, err := e.s.ListUsers(ctx, enc(k), 100)
		if err != nil {
			t.Fatalf("forged valid cursor %v: %v", k, err)
		}
		if len(page) > len(all) || next != "" {
			t.Fatalf("forged cursor %v: %d users next %q", k, len(page), next)
		}
	}
	// Every single-byte corruption of a real cursor either errors cleanly or
	// returns a plain (possibly different) page. Never a panic or a non-
	// invalid-argument error.
	raw := []byte(good)
	for i := range raw {
		for _, repl := range []byte{'A', '_', '-', '=', 0, '"', 0xff} {
			mut := append([]byte(nil), raw...)
			mut[i] = repl
			_, _, err := e.s.ListUsers(ctx, string(mut), 3)
			if err != nil && !errors.Is(err, auth.ErrInvalid) {
				t.Fatalf("mutation %d/%q: %v", i, repl, err)
			}
		}
	}
}

func TestSecDecodeCursorRoundTrip(t *testing.T) {
	for _, k := range [][]string{{"a", "b"}, {"", ""}, {"é \"\\", "\x00\x01"}, {strings.Repeat("x", 300), "id"}} {
		c := auth.EncodeCursor(k)
		if strings.ContainsAny(c, "+/=") {
			t.Fatalf("cursor %q is not base64url without padding", c)
		}
		var got []string
		if len(c) > 1024 {
			continue
		}
		if err := auth.DecodeCursor(c, &got); err != nil || len(got) != 2 || got[0] != k[0] || got[1] != k[1] {
			t.Fatalf("round trip of %q: %q %v", k, got, err)
		}
	}
	var dst []string
	if err := auth.DecodeCursor(strings.Repeat("A", 1025), &dst); err == nil {
		t.Fatal("over-long cursor accepted")
	}
}

func TestSecSetLibraryAccess(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	u, _ := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "u"})
	other, _ := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "other"})
	var libs []string
	for _, n := range []string{"L1", "L2", "L3"} {
		l, err := accesstest.CreateLibrary(ctx, e.db, n, "movies", nil)
		if err != nil {
			t.Fatal(err)
		}
		libs = append(libs, l.ID)
	}
	// The lists come back in id order, so L1 to L3 are the ids sorted.
	slices.Sort(libs)
	L1, L2, L3 := libs[0], libs[1], libs[2]
	if err := e.s.SetLibraryAccess(ctx, u.ID, false, []string{L1, L2, L1}); err != nil {
		t.Fatalf("duplicates in list: %v", err)
	}
	ids, _ := e.s.ListLibraryAccess(ctx, u.ID)
	if fmt.Sprint(ids) != fmt.Sprint([]string{L1, L2}) {
		t.Fatalf("ids = %v", ids)
	}
	// Unknown ids are ErrInvalid and change nothing at all (atomic).
	for _, bad := range [][]string{{"nope"}, {L3, "nope"}, {"nope", L3}, {""}, {"L1'; DROP TABLE users;--"}, {strings.Repeat("L", 10000)}} {
		err := e.s.SetLibraryAccess(ctx, u.ID, true, bad)
		if !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("ids %.20q: %v", fmt.Sprint(bad), err)
		}
		ids, _ = e.s.ListLibraryAccess(ctx, u.ID)
		if got, _ := e.s.GetUser(ctx, u.ID); fmt.Sprint(ids) != fmt.Sprint([]string{L1, L2}) || got.AllLibraries {
			t.Fatalf("failed SetLibraryAccess changed state: %v all=%v", ids, got.AllLibraries)
		}
	}
	// Error text does not echo attacker input unbounded.
	err := e.s.SetLibraryAccess(ctx, u.ID, false, []string{strings.Repeat("L", 10000)})
	if err != nil && len(err.Error()) > 2000 {
		t.Fatalf("SetLibraryAccess error echoes %d bytes", len(err.Error()))
	}
	// Replace semantics, all_libraries flag, clearing.
	if err := e.s.SetLibraryAccess(ctx, u.ID, true, []string{L3}); err != nil {
		t.Fatal(err)
	}
	ids, _ = e.s.ListLibraryAccess(ctx, u.ID)
	if got, _ := e.s.GetUser(ctx, u.ID); fmt.Sprint(ids) != fmt.Sprint([]string{L3}) || !got.AllLibraries {
		t.Fatalf("replace: %v %+v", ids, got)
	}
	if err := e.s.SetLibraryAccess(ctx, u.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	ids, _ = e.s.ListLibraryAccess(ctx, u.ID)
	if got, _ := e.s.GetUser(ctx, u.ID); len(ids) != 0 || got.AllLibraries {
		t.Fatalf("clear: %v %+v", ids, got)
	}
	// Other users unaffected.
	if ids, _ := e.s.ListLibraryAccess(ctx, other.ID); len(ids) != 0 {
		t.Fatalf("other user's grants: %v", ids)
	}
	// Deleting a library drops the grant (cascade).
	e.s.SetLibraryAccess(ctx, u.ID, false, []string{L1})
	e.exec(`DELETE FROM libraries WHERE id = ?`, L1)
	if ids, _ := e.s.ListLibraryAccess(ctx, u.ID); len(ids) != 0 {
		t.Fatalf("grant survives library deletion: %v", ids)
	}
}
