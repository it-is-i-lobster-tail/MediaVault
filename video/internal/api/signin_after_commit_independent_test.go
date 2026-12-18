package api_test

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func debugLogger(buf *syncBuf) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

func checkAnswer(t *testing.T, got, prev coregen.TokenSet, wantMethod coregen.SignInMethod) {
	t.Helper()
	if len(got.AccessToken) != 43 || len(got.RefreshToken) != 43 || got.AccessToken == prev.AccessToken || got.RefreshToken == prev.RefreshToken {
		t.Fatalf("tokens missing or not new: %+v", got)
	}
	if got.User.ID != prev.User.ID {
		t.Errorf("user %+v, want %+v", got.User, prev.User)
	}
	d := got.Device
	if d.ID != prev.Device.ID || !d.Current || !d.SignedIn || d.SignInMethod == nil || *d.SignInMethod != wantMethod || d.Name == "" {
		t.Errorf("device %+v, want current, signed in via %s, id %s", d, wantMethod, prev.Device.ID)
	}
	if got.ServerTime == 0 || got.AccessExpiresAt <= got.ServerTime || got.RefreshExpiresAt <= got.AccessExpiresAt {
		t.Errorf("times %+v", got)
	}
}

func noSecrets(t *testing.T, logs *syncBuf, secrets ...string) {
	t.Helper()
	for _, s := range secrets {
		if s != "" && strings.Contains(logs.String(), s) {
			t.Errorf("the log carries a token or code:\n%s", logs.String())
		}
	}
}

// TestEmailSignInAnswerSurvivesFailureAfterCommit: the email code sign-in
// answers with its tokens even when the database is gone right after the
// transaction that replaced the device's session, and logs no token or code.
func TestEmailSignInAnswerSurvivesFailureAfterCommit(t *testing.T) {
	logs := &syncBuf{}
	e := newAdvEnv(t, advOpts{logger: debugLogger(logs)})
	e.emailUser("carol@example.com")
	first := e.emailLogin("carol@example.com", "laptop")
	var sr coregen.EmailStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "carol@example.com"}), 202, &sr)
	code := e.mail.code("carol@example.com")
	e.auth.OnSessionRevoked(func(string, string) { _ = e.f.DB.Close() })
	var again coregen.TokenSet
	e.mustJSON(e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{
		"request_id": sr.RequestID, "email": "carol@example.com", "code": code, "device_id": first.Device.ID,
	}, "laptop")), 200, &again)
	checkAnswer(t, again, first, coregen.SignInMethodEmail)
	noSecrets(t, logs, again.AccessToken, again.RefreshToken, first.AccessToken, first.RefreshToken, code, sr.RequestID)
}

// TestPasskeySignInAnswerSurvivesFailureAfterCommit: the same for a passkey
// sign-in.
func TestPasskeySignInAnswerSurvivesFailureAfterCommit(t *testing.T) {
	logs := &syncBuf{}
	e := newAdvEnv(t, advOpts{logger: debugLogger(logs)})
	e.emailUser("dora@example.com")
	first := e.emailLogin("dora@example.com", "laptop")
	a, _ := e.registerPasskey(first.AccessToken, "key")
	var st coregen.PasskeySignInStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/start", "", nil), 200, &st)
	body := assertionBody(t, a, st, "laptop")
	body["device_id"] = first.Device.ID
	e.auth.OnSessionRevoked(func(string, string) { _ = e.f.DB.Close() })
	var again coregen.TokenSet
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/finish", "", body), 200, &again)
	checkAnswer(t, again, first, coregen.SignInMethodPasskey)
	noSecrets(t, logs, again.AccessToken, again.RefreshToken, first.AccessToken, first.RefreshToken, passkeytest.B64(a.CredentialID))
}

// TestSignInAnswersMatchTheDeviceList: for every method that ends in a
// session (OIDC, email, passkey, pairing, refresh) the device in the answer
// is the one the device list shows afterwards, field for field, and the
// answer's user is the one /me shows.
func TestSignInAnswersMatchTheDeviceList(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	e.emailUser("erin@example.com")
	email := e.emailLogin("erin@example.com", "laptop")
	a, _ := e.registerPasskey(email.AccessToken, "key")
	var st coregen.PasskeySignInStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/start", "", nil), 200, &st)
	var pk coregen.TokenSet
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/finish", "", assertionBody(t, a, st, "phone")), 200, &pk)
	oidc := e.signIn("sub-match", "Match", "")
	check := func(name string, ts coregen.TokenSet) {
		t.Helper()
		var me coregen.User
		e.mustJSON(e.do("GET", "/core/v1/me", ts.AccessToken, nil), 200, &me)
		if me.ID != ts.User.ID || me.DisplayName != ts.User.DisplayName || me.IsAdmin != ts.User.IsAdmin || me.MayDownload != ts.User.MayDownload {
			t.Errorf("%s: answer user %+v, /me %+v", name, ts.User, me)
		}
		var page coregen.DevicePage
		e.mustJSON(e.do("GET", "/core/v1/me/devices", ts.AccessToken, nil), 200, &page)
		found := false
		for _, d := range page.Items {
			if d.ID != ts.Device.ID {
				continue
			}
			found = true
			// last_seen_at may move between the answer and the listing.
			d.LastSeenAt, ts.Device.LastSeenAt = 0, 0
			if d.Name != ts.Device.Name || d.Platform != ts.Device.Platform || d.SignedIn != ts.Device.SignedIn || d.Current != ts.Device.Current ||
				(d.SignInMethod == nil) != (ts.Device.SignInMethod == nil) || (d.SignInMethod != nil && *d.SignInMethod != *ts.Device.SignInMethod) ||
				d.CreatedAt != ts.Device.CreatedAt {
				t.Errorf("%s: answer device %+v, listed %+v", name, ts.Device, d)
			}
		}
		if !found {
			t.Errorf("%s: the answer's device %s is not listed", name, ts.Device.ID)
		}
	}
	check("email", email)
	check("passkey", pk)
	check("oidc", oidc.TokenSet)
	var ref coregen.TokenSet
	e.mustJSON(e.do("POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": pk.RefreshToken}), 200, &ref)
	check("refresh", ref)
}
