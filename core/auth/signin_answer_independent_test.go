package auth_test

import (
	"context"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// TestEverySignInPathReturnsItsUserAndDevice: the token set that comes out
// of email verify, passkey finish, pairing poll, refresh (and OIDC) carries
// the user and the device it was issued for, read in the issuing
// transaction, and nothing the service logs along the way holds a token, an
// email code or a pairing code.
func TestEverySignInPathReturnsItsUserAndDevice(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	var secrets []string
	check := func(name string, ts auth.TokenSet, userID, method string) {
		t.Helper()
		secrets = append(secrets, ts.AccessToken, ts.RefreshToken)
		if ts.User.ID != userID || ts.UserID != userID || ts.User.DisplayName == "" {
			t.Errorf("%s: user %+v", name, ts.User)
		}
		d := ts.Device
		if d.ID == "" || d.ID != ts.DeviceID || d.UserID != userID || !d.SignedIn || d.SignInMethod != method || d.Name == "" || d.CreatedAt == 0 || d.LastSeenAt == 0 {
			t.Errorf("%s: device %+v (token set device id %s)", name, d, ts.DeviceID)
		}
	}

	em := e.emailSignIn(t, "a@example.com", "laptop")
	check("email", em, ua.ID, auth.SignInEmail)
	secrets = append(secrets, e.m.last("a@example.com"))

	a, _ := registerPasskey(t, e.s, pa)
	pk, err := passkeySignIn(e.s, a)
	if err != nil {
		t.Fatal(err)
	}
	check("passkey", pk, ua.ID, auth.SignInPasskey)

	tv := auth.DeviceParams{Name: "TV", Platform: "tvos"}
	st, err := e.s.PairStart(ctx, tv, "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	secrets = append(secrets, st.DeviceCode, st.UserCode, strings.ReplaceAll(st.UserCode, "-", ""))
	if err := e.s.PairDecide(ctx, pa, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	e.c.add(auth.PairInterval)
	r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
	if err != nil || r.Status != auth.PairApproved {
		t.Fatal(r.Status, err)
	}
	check("pairing", r.Tokens, ua.ID, auth.SignInPairing)

	ref, err := e.s.Refresh(ctx, pk.RefreshToken, "192.0.2.5")
	if err != nil {
		t.Fatal(err)
	}
	check("refresh", ref, ua.ID, auth.SignInPasskey)
	if ref.Device.ID != pk.Device.ID {
		t.Errorf("refresh answered with device %s, the session's is %s", ref.Device.ID, pk.Device.ID)
	}
	// A replay is refused and logs the session, not the token.
	if _, err := e.s.Refresh(ctx, pk.RefreshToken, "192.0.2.5"); err == nil {
		t.Fatal("a rotated-out refresh token was accepted")
	}

	for _, s := range secrets {
		if s != "" && strings.Contains(e.logs.String(), s) {
			t.Errorf("the log carries a secret:\n%s", e.logs)
		}
	}
}
