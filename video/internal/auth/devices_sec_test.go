package auth_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
)

func TestSecDeviceRevokeAuthorisation(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	_, admin := e.adminLogin("admin")
	a := e.login("alice", nil, "")
	b := e.login("bob", nil, "")
	pb := e.principal(b)

	// Bob cannot revoke Alice's device. The design answer is not-found (not
	// forbidden), so device ids cannot be probed.
	err := e.s.RevokeDevice(ctx, pb, a.DeviceID)
	if !errors.Is(err, auth.ErrNotFound) || errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("cross-user revoke: %v", err)
	}
	// Indistinguishable from a device that does not exist.
	err2 := e.s.RevokeDevice(ctx, pb, "00000000-0000-4000-8000-000000000000")
	if !errors.Is(err2, auth.ErrNotFound) || err.Error() != err2.Error() {
		t.Fatalf("existence oracle: %v vs %v", err, err2)
	}
	if _, err := e.s.Authenticate(ctx, a.AccessToken); err != nil {
		t.Fatalf("alice's session hurt by bob's attempt: %v", err)
	}
	if n := len(e.revokedEvents()); n != 0 {
		t.Fatalf("failed revoke fired hook %d times", n)
	}
	// Forged device ids (SQL-ish, empty) are plain not-found.
	for _, id := range []string{"", "' OR 1=1 --", "%", strings.Repeat("x", 10000)} {
		if err := e.s.RevokeDevice(ctx, pb, id); !errors.Is(err, auth.ErrNotFound) {
			t.Errorf("RevokeDevice(%q) = %v", id, err)
		}
	}
	// Admin can.
	if err := e.s.RevokeDevice(ctx, admin, a.DeviceID); err != nil {
		t.Fatalf("admin revoke: %v", err)
	}
	if _, err := e.s.Authenticate(ctx, a.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("revoked device's token: %v", err)
	}
	if _, err := e.s.Refresh(ctx, a.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("revoked device's refresh: %v", err)
	}
	if devs, _ := e.s.ListDevices(ctx, a.UserID); len(devs) != 0 {
		t.Fatalf("device still listed: %+v", devs)
	}
	// Owner can revoke their own; second time is not-found.
	if err := e.s.RevokeDevice(ctx, pb, b.DeviceID); err != nil {
		t.Fatal(err)
	}
	if err := e.s.RevokeDevice(ctx, pb, b.DeviceID); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("second revoke: %v", err)
	}
	// A principal with IsAdmin false but a made-up id for another user's
	// device gets nothing either.
	c := e.login("carol", nil, "")
	fake := auth.Principal{UserID: "someone-else", IsAdmin: false}
	if err := e.s.RevokeDevice(ctx, fake, c.DeviceID); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("fake principal: %v", err)
	}
}

func TestSecListDevicesIsPerUser(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	a := e.login("alice", nil, "")
	e.login("alice", nil, "")
	b := e.login("bob", nil, "")
	da, _ := e.s.ListDevices(ctx, a.UserID)
	db, _ := e.s.ListDevices(ctx, b.UserID)
	if len(da) != 2 || len(db) != 1 {
		t.Fatalf("alice has %d devices, bob %d", len(da), len(db))
	}
	for _, d := range da {
		if d.UserID != a.UserID || !d.SignedIn {
			t.Fatalf("alice's list holds %+v", d)
		}
	}
	if devs, err := e.s.ListDevices(ctx, "nobody"); err != nil || len(devs) != 0 {
		t.Fatalf("unknown user: %v %v", devs, err)
	}
}

func TestSecOneSessionPerDevice(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	first := e.login("alice", nil, "")
	second := e.login("alice", nil, first.DeviceID)
	if second.DeviceID != first.DeviceID {
		t.Fatalf("device id changed: %s -> %s", first.DeviceID, second.DeviceID)
	}
	if second.SessionID == first.SessionID {
		t.Fatal("session id reused")
	}
	if _, err := e.s.Authenticate(ctx, first.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("replaced session's access token: %v", err)
	}
	if _, err := e.s.Refresh(ctx, first.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("replaced session's refresh token: %v", err)
	}
	if _, err := e.s.Authenticate(ctx, second.AccessToken); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT COUNT(*) FROM sessions WHERE device_id = ?`, first.DeviceID); n != 1 {
		t.Fatalf("%d sessions on one device", n)
	}
	if n := e.count(`SELECT COUNT(*) FROM devices`); n != 1 {
		t.Fatalf("%d devices", n)
	}
	// Without a device id a second sign-in is a second device.
	third := e.login("alice", nil, "")
	if third.DeviceID == first.DeviceID {
		t.Fatal("sign-in without device id reused a device")
	}
	if _, err := e.s.Authenticate(ctx, second.AccessToken); err != nil {
		t.Fatalf("other device killed: %v", err)
	}
	// Device survives sign-out and can be re-used.
	if err := e.s.SignOut(ctx, e.principal(second)); err != nil {
		t.Fatal(err)
	}
	devs, _ := e.s.ListDevices(ctx, first.UserID)
	signedIn := 0
	for _, d := range devs {
		if d.SignedIn {
			signedIn++
		}
	}
	if len(devs) != 2 || signedIn != 1 {
		t.Fatalf("devices after sign-out: %+v", devs)
	}
	back := e.login("alice", nil, first.DeviceID)
	if back.DeviceID != first.DeviceID {
		t.Fatal("device not reused after sign-out")
	}
}

func TestSecDeviceIDOfAnotherUserIsNotTakenOver(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	alice := e.login("alice", nil, "")
	e.exec(`UPDATE devices SET name = 'Alice phone', platform = 'ios' WHERE id = ?`, alice.DeviceID)

	// Mallory (a separate IdP identity) claims Alice's device id.
	mallory := e.login("mallory", nil, alice.DeviceID)
	if mallory.DeviceID == alice.DeviceID {
		t.Fatal("device id of another user accepted")
	}
	if mallory.UserID == alice.UserID {
		t.Fatal("same user")
	}
	// Alice's session, device row and ownership are untouched.
	if _, err := e.s.Authenticate(ctx, alice.AccessToken); err != nil {
		t.Fatalf("alice's session replaced by mallory's sign-in: %v", err)
	}
	if n := len(e.revokedEvents()); n != 0 {
		t.Fatalf("hook fired %d times", n)
	}
	var owner, name, platform string
	if err := e.db.QueryRow(`SELECT user_id, name, platform FROM devices WHERE id = ?`, alice.DeviceID).Scan(&owner, &name, &platform); err != nil {
		t.Fatal(err)
	}
	if owner != alice.UserID || name != "Alice phone" || platform != "ios" {
		t.Fatalf("alice's device was modified: %s %s %s", owner, name, platform)
	}
	if devs, _ := e.s.ListDevices(ctx, mallory.UserID); len(devs) != 1 || devs[0].ID == alice.DeviceID {
		t.Fatalf("mallory's devices: %+v", devs)
	}
	// An unknown id is not adopted either: the server chooses ids.
	made := "11111111-2222-4333-8444-555555555555"
	m2 := e.login("mallory", nil, made)
	if m2.DeviceID == made {
		t.Fatal("client-chosen device id adopted")
	}
}

func TestSecDeviceFieldLimits(t *testing.T) {
	e := newEnv(t, envOpts{})
	_, ch := func() (string, string) { v, c := pkce(); return v, c }()
	ctx := context.Background()
	long := strings.Repeat("a", 129)
	base := auth.StartParams{RedirectURI: defaultRedirect, CodeChallenge: ch, CodeChallengeMethod: "S256", DeviceName: "x", DevicePlatform: "cli"}
	cases := map[string]func(*auth.StartParams){
		"empty name":      func(p *auth.StartParams) { p.DeviceName = "" },
		"blank name":      func(p *auth.StartParams) { p.DeviceName = "  \t " },
		"long name":       func(p *auth.StartParams) { p.DeviceName = long },
		"bad platform":    func(p *auth.StartParams) { p.DevicePlatform = "windows" },
		"upper platform":  func(p *auth.StartParams) { p.DevicePlatform = "IOS" },
		"empty platform":  func(p *auth.StartParams) { p.DevicePlatform = "" },
		"long version":    func(p *auth.StartParams) { p.AppVersion = strings.Repeat("1", 65) },
		"long device id":  func(p *auth.StartParams) { p.DeviceID = strings.Repeat("d", 65) },
		"long state":      func(p *auth.StartParams) { p.State = strings.Repeat("s", 513) },
		"empty redirect":  func(p *auth.StartParams) { p.RedirectURI = "" },
		"empty challenge": func(p *auth.StartParams) { p.CodeChallenge = "" },
	}
	for name, mut := range cases {
		p := base
		mut(&p)
		if _, err := e.s.OIDCStart(ctx, p); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := e.count(`SELECT COUNT(*) FROM oidc_flows`); n != 0 {
		t.Fatalf("%d flows recorded for rejected requests", n)
	}
}
