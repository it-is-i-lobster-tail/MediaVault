package e2e

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func (st *stack) editProfile(t *testing.T, profile string, f func(m map[string]any)) {
	t.Helper()
	b, err := os.ReadFile(st.profilePath(profile))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	f(m)
	b, _ = json.Marshal(m)
	if err := os.WriteFile(st.profilePath(profile), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func stepTokens(t *testing.T, st *stack) {
	if r := st.login("c", "sub-carol", "Carol Tokens", "carol laptop"); r.code != 0 {
		t.Fatalf("login C: %s", r)
	}
	p0, _ := st.readProfile("c")
	if p0.AccessToken == "" || p0.RefreshToken == "" {
		t.Fatalf("profile c has no tokens: %+v", p0)
	}

	t.Run("expired access token refreshes before the request", func(t *testing.T) {
		st.t = t
		st.editProfile(t, "c", func(m map[string]any) { m["access_expires_at"] = 1 })
		r := st.ctl("c", "--verbose", "whoami")
		if r.code != 0 {
			t.Fatalf("whoami with an expired token: %s", r)
		}
		if !strings.Contains(r.err, "POST /core/v1/auth/refresh 200") {
			t.Errorf("no refresh in the request log:\n%s", r.err)
		}
		p1, _ := st.readProfile("c")
		if p1.RefreshToken == p0.RefreshToken || p1.AccessToken == p0.AccessToken {
			t.Errorf("tokens were not rotated in the profile")
		}
		p0 = p1
	})

	var oldRefresh string
	t.Run("corrupt access token refreshes after a 401", func(t *testing.T) {
		st.t = t
		oldRefresh = p0.RefreshToken
		st.editProfile(t, "c", func(m map[string]any) { m["access_token"] = "corrupted-" + randHex(8) })
		r := st.ctl("c", "--verbose", "whoami")
		if r.code != 0 {
			t.Fatalf("whoami with a corrupt access token: %s", r)
		}
		if !strings.Contains(r.err, "GET /core/v1/me 401") || !strings.Contains(r.err, "POST /core/v1/auth/refresh 200") {
			t.Errorf("expected 401, refresh, retry in the log:\n%s", r.err)
		}
		p1, _ := st.readProfile("c")
		if p1.RefreshToken == oldRefresh {
			t.Error("refresh token not rotated")
		}
	})

	t.Run("replayed refresh token revokes the session", func(t *testing.T) {
		st.t = t
		r := st.rawAPI("", "POST", "/core/v1/auth/refresh", map[string]string{"refresh_token": oldRefresh})
		if r.status != 401 || !strings.Contains(string(r.body), "session_revoked") {
			t.Fatalf("replay of the old refresh token: %d %s", r.status, r.body)
		}
		// The access token the profile holds died with the session.
		cur, _ := st.readProfile("c")
		if r := st.rawAPI(cur.AccessToken, "GET", "/core/v1/me", nil); r.status != 401 {
			t.Errorf("access token still works after the session was revoked: %d", r.status)
		}
		// Even the newest refresh token is dead.
		if r := st.rawAPI("", "POST", "/core/v1/auth/refresh", map[string]string{"refresh_token": cur.RefreshToken}); r.status != 401 {
			t.Errorf("newest refresh token still works: %d %s", r.status, r.body)
		}
		res := st.ctl("c", "whoami")
		if res.code != 3 {
			t.Errorf("whoami after revocation: exit %d, want 3 (auth)\n%s", res.code, res)
		}
		if strings.Contains(res.err, "goroutine") {
			t.Errorf("stack trace in stderr: %s", res.err)
		}
		if after, _ := st.readProfile("c"); after.AccessToken != "" || after.RefreshToken != "" {
			t.Errorf("profile still holds tokens after a failed refresh")
		}
		res = st.ctl("c", "libraries")
		if res.code != 3 {
			t.Errorf("libraries after revocation: exit %d, want 3", res.code)
		}
	})

	t.Run("unknown refresh token", func(t *testing.T) {
		st.t = t
		r := st.rawAPI("", "POST", "/core/v1/auth/refresh", map[string]string{"refresh_token": randHex(32)})
		if r.status != 401 || !strings.Contains(string(r.body), `"unauthenticated"`) {
			t.Errorf("unknown refresh token: %d %s", r.status, r.body)
		}
	})

	t.Run("logout", func(t *testing.T) {
		st.t = t
		if r := st.login("c", "sub-carol", "Carol Tokens", "carol laptop"); r.code != 0 {
			t.Fatalf("login C again: %s", r)
		}
		p, _ := st.readProfile("c")
		if res := st.ctl("c", "logout"); res.code != 0 {
			t.Fatalf("logout: %s", res)
		}
		if _, err := os.Stat(st.profilePath("c")); err == nil {
			t.Error("profile file still exists after logout")
		}
		if r := st.rawAPI(p.AccessToken, "GET", "/core/v1/me", nil); r.status != 401 {
			t.Errorf("access token works after logout: %d", r.status)
		}
		if r := st.rawAPI("", "POST", "/core/v1/auth/refresh", map[string]string{"refresh_token": p.RefreshToken}); r.status != 401 {
			t.Errorf("refresh token works after logout: %d", r.status)
		}
		if res := st.ctl("c", "whoami"); res.code != 3 {
			t.Errorf("whoami after logout: exit %d, want 3\n%s", res.code, res)
		}
	})

	t.Run("signed-out device is listed as signed out", func(t *testing.T) {
		st.t = t
		// Decision: devices keep their history; signed_in tells which ones
		// have a live session. Carol's earlier sign-ins on this profile were
		// each ended (sign-out or refresh-token replay).
		st.login("c", "sub-carol", "Carol Tokens", "carol tablet")
		var devs pageOf[struct {
			ID       string `json:"id"`
			Name     string `json:"name"`
			Current  bool   `json:"current"`
			SignedIn *bool  `json:"signed_in"`
		}]
		st.ctlJSON("c", &devs, "devices")
		live := 0
		for _, d := range devs.Items {
			if d.SignedIn == nil {
				t.Fatalf("device %s has no signed_in field", d.ID)
			}
			if *d.SignedIn {
				live++
				if !d.Current {
					t.Errorf("device %q is signed in but not the current one", d.Name)
				}
			}
		}
		if live != 1 || len(devs.Items) < 2 {
			t.Errorf("want exactly 1 signed-in device among the listed history, got %d of %d: %+v", live, len(devs.Items), devs.Items)
		}
		st.ctl("c", "logout")
	})

	t.Run("devices", func(t *testing.T) {
		st.t = t
		st.login("d", "sub-dave", "Dave Devices", "dave laptop")
		st.login("d2", "sub-dave", "Dave Devices", "dave phone")
		var devs pageOf[struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Current bool   `json:"current"`
		}]
		st.ctlJSON("d", &devs, "devices")
		if len(devs.Items) != 2 {
			t.Fatalf("D has %d devices: %+v", len(devs.Items), devs.Items)
		}
		var other, mine string
		for _, d := range devs.Items {
			if d.Current {
				mine = d.Name
			} else {
				other = d.ID
			}
		}
		if mine != "dave laptop" || other == "" {
			t.Fatalf("current device %q, other %q", mine, other)
		}
		// B (not admin, not the owner) cannot revoke D's device.
		if res := st.ctl("b", "devices", "revoke", other); res.code == 0 {
			t.Errorf("B revoked D's device: %s", res)
		}
		if res := st.ctl("d", "devices", "revoke", other); res.code != 0 {
			t.Fatalf("devices revoke: %s", res)
		}
		if res := st.ctl("d2", "whoami"); res.code != 3 {
			t.Errorf("revoked device still works or wrong exit code: %s", res)
		}
		if res := st.ctl("d", "whoami"); res.code != 0 {
			t.Errorf("the other device broke: %s", res)
		}
		st.ctl("d", "logout")
	})

	t.Run("admin revokes B's device", func(t *testing.T) {
		st.t = t
		var devs pageOf[struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}]
		st.ctlJSON("a", &devs, "admin", "devices", st.ids["B"])
		if len(devs.Items) != 1 || devs.Items[0].Name != "bob phone" {
			t.Fatalf("B's devices: %+v", devs.Items)
		}
		if res := st.ctl("a", "admin", "device", "revoke", devs.Items[0].ID); res.code != 0 {
			t.Fatalf("admin device revoke: %s", res)
		}
		if res := st.ctl("b", "whoami"); res.code != 3 {
			t.Errorf("B after revocation: exit %d\n%s", res.code, res)
		}
		// B signs in again; library access survived.
		if r := st.login("b", "sub-bob", "Bob Viewer", "bob phone"); r.code != 0 {
			t.Fatalf("login B again: %s", r)
		}
		var me user
		st.ctlJSON("b", &me, "whoami")
		if me.ID != st.ids["B"] {
			t.Errorf("B signed in as a different user: %s vs %s", me.ID, st.ids["B"])
		}
		if out := st.mustCtl("b", "libraries").out; !strings.Contains(out, "Movies") {
			t.Errorf("B lost the Movies grant: %s", out)
		}
	})
}
