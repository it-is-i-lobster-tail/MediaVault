package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// The relying party of the test servers. It is decoupled from the test
// server's own address (127.0.0.1, which WebAuthn refuses as an RP id).
const (
	testRPID   = "mediavault.test"
	testOrigin = "https://mediavault.test"
)

// recMailer records the codes a test server would mail.
type recMailer struct {
	mu      sync.Mutex
	codes   map[string]string
	nothing int
}

func (m *recMailer) SendSignInCode(to, code string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.codes == nil {
		m.codes = map[string]string{}
	}
	m.codes[to] = code
}

func (m *recMailer) SendNothing() {
	m.mu.Lock()
	m.nothing++
	m.mu.Unlock()
}

func (m *recMailer) code(to string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.codes[strings.ToLower(to)]
}

// signInMethods gives a test server's auth service email codes (recorded
// by e.mail), passkeys for testRPID and a short pairing poll interval.
func signInMethods(t *testing.T, e *env, cfg *auth.Config) {
	t.Helper()
	e.mail = &recMailer{}
	cfg.Mailer = e.mail
	pk, err := passkey.New(passkey.Config{RPID: testRPID, RPName: "MediaVault", Origin: testOrigin})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Passkeys = pk
	cfg.PairInterval = 50 * time.Millisecond
}

func cliDevice(m map[string]any, name string) map[string]any {
	m["device_name"], m["device_platform"] = name, "cli"
	return m
}

// emailLogin signs in a user with an email address through the HTTP API.
func (e *env) emailLogin(email, device string) coregen.TokenSet {
	e.t.Helper()
	var sr coregen.EmailStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": email}), 202, &sr)
	var ts coregen.TokenSet
	e.mustJSON(e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{
		"request_id": sr.RequestID, "email": email, "code": e.mail.code(strings.ToLower(email)),
	}, device)), 200, &ts)
	return ts
}

func (e *env) emailUser(email string) auth.User {
	e.t.Helper()
	u, err := e.auth.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: email, Email: email})
	if err != nil {
		e.t.Fatal(err)
	}
	return u
}

// registrationBody answers creation options with a software authenticator.
func registrationBody(t *testing.T, a *passkeytest.Authenticator, start coregen.PasskeyRegistrationStartResponse, name string) map[string]any {
	t.Helper()
	ch, _ := passkeytest.Unb64(start.Options.Challenge)
	uh, _ := passkeytest.Unb64(start.Options.UserID)
	r, err := a.Create(start.Options.RpID, ch, uh)
	if err != nil {
		t.Fatal(err)
	}
	b := map[string]any{"ceremony_id": start.CeremonyID, "credential": map[string]any{
		"id": passkeytest.B64(r.CredentialID), "client_data_json": passkeytest.B64(r.ClientDataJSON),
		"attestation_object": passkeytest.B64(r.AttestationObject), "transports": r.Transports,
		"authenticator_attachment": "platform",
	}}
	if name != "" {
		b["name"] = name
	}
	return b
}

// assertionBody answers request options with a software authenticator.
func assertionBody(t *testing.T, a *passkeytest.Authenticator, start coregen.PasskeySignInStartResponse, device string) map[string]any {
	t.Helper()
	ch, _ := passkeytest.Unb64(start.Options.Challenge)
	as, err := a.Get(start.Options.RpID, ch)
	if err != nil {
		t.Fatal(err)
	}
	return cliDevice(map[string]any{"ceremony_id": start.CeremonyID, "credential": map[string]any{
		"id": passkeytest.B64(as.CredentialID), "client_data_json": passkeytest.B64(as.ClientDataJSON),
		"authenticator_data": passkeytest.B64(as.AuthenticatorData), "signature": passkeytest.B64(as.Signature),
		"user_handle": passkeytest.B64(as.UserHandle),
	}}, device)
}

func (e *env) registerPasskey(tok, name string) (*passkeytest.Authenticator, coregen.Passkey) {
	e.t.Helper()
	a, err := passkeytest.New(testOrigin)
	if err != nil {
		e.t.Fatal(err)
	}
	var st coregen.PasskeyRegistrationStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkeys/register/start", tok, nil), 200, &st)
	var pk coregen.Passkey
	e.mustJSON(e.do("POST", "/core/v1/auth/passkeys/register/finish", tok, registrationBody(e.t, a, st, name)), 201, &pk)
	return a, pk
}

func (e *env) passkeyLogin(a *passkeytest.Authenticator) result {
	e.t.Helper()
	var st coregen.PasskeySignInStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/start", "", nil), 200, &st)
	return e.do("POST", "/core/v1/auth/passkey/finish", "", assertionBody(e.t, a, st, "phone"))
}

// sameProblem: two problem answers that must be indistinguishable (all but
// the request id).
func sameProblem(t *testing.T, a, b result) {
	t.Helper()
	strip := func(r result) string {
		var m map[string]any
		if err := json.Unmarshal(r.body, &m); err != nil {
			t.Fatalf("not JSON: %s", r.body)
		}
		delete(m, "request_id")
		out, _ := json.Marshal(m)
		return string(out)
	}
	if a.status != b.status || strip(a) != strip(b) {
		t.Fatalf("answers differ:\n%d %s\n%d %s", a.status, a.body, b.status, b.body)
	}
}

func TestSignInMethodsInServerInfo(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	var si apigen.ServerInfo
	e.mustJSON(e.do("GET", "/api/v1/server", "", nil), 200, &si)
	if !si.SignIn.OIDC || !si.SignIn.Email || !si.SignIn.Passkey {
		t.Fatalf("sign_in %+v", si.SignIn)
	}
	off := newEnv(t, envOpts{limits: noLimits(), noEmail: true, noPasskeys: true})
	off.mustJSON(off.do("GET", "/api/v1/server", "", nil), 200, &si)
	if si.SignIn.Email || si.SignIn.Passkey {
		t.Fatalf("sign_in %+v", si.SignIn)
	}
	off.problem(off.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "a@example.com"}), 404, "email_disabled")
	off.problem(off.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"email": "a@example.com", "code": "12345678"}, "x")), 404, "email_disabled")
	off.problem(off.do("POST", "/core/v1/auth/passkey/start", "", nil), 404, "passkeys_disabled")
	tok := off.signIn("sub-x", "X", "")
	off.problem(off.do("POST", "/core/v1/auth/passkeys/register/start", tok.AccessToken, nil), 404, "passkeys_disabled")
}

func TestEmailSignInHTTP(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	u := e.emailUser("ada@example.com")
	ts := e.emailLogin("Ada@Example.com", "laptop")
	if ts.User.ID != u.ID || ts.Device.Name != "laptop" || ts.AccessToken == "" {
		t.Fatalf("tokens %+v", ts)
	}
	e.mustJSON(e.do("GET", "/core/v1/me", ts.AccessToken, nil), 200, nil)

	// The start answer has the same shape for an unknown address: only the
	// request id differs, and it is as long.
	known := e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "ada@example.com"})
	unknown := e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "nobody@example.com"})
	var ks, us coregen.EmailStartResponse
	if known.status != 202 || unknown.status != 202 || json.Unmarshal(known.body, &ks) != nil || json.Unmarshal(unknown.body, &us) != nil ||
		len(ks.RequestID) != 43 || len(us.RequestID) != 43 || ks.RequestID == us.RequestID ||
		strings.Replace(string(known.body), ks.RequestID, "", 1) != strings.Replace(string(unknown.body), us.RequestID, "", 1) {
		t.Fatalf("start answers differ: %d %s / %d %s", known.status, known.body, unknown.status, unknown.body)
	}
	// Every verify failure is the same 401.
	wrongCode := "00000000"
	if e.mail.code("ada@example.com") == wrongCode {
		wrongCode = "11111111"
	}
	a := e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": ks.RequestID, "email": "ada@example.com", "code": wrongCode}, "x"))
	b := e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": us.RequestID, "email": "nobody@example.com", "code": "12345678"}, "x"))
	c := e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": us.RequestID, "email": "never@example.com", "code": "12345678"}, "x"))
	d := e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": "nope", "email": "ada@example.com", "code": e.mail.code("ada@example.com")}, "x"))
	e.problem(a, 401, "invalid_email_code")
	sameProblem(t, a, b)
	sameProblem(t, a, c)
	sameProblem(t, a, d)
	// Without the request id the code is refused like any wrong one.
	sameProblem(t, a, e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"email": "ada@example.com", "code": e.mail.code("ada@example.com")}, "x")))
	// The right code under its request id works, from any client address.
	ok := e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": ks.RequestID, "email": "ada@example.com", "code": e.mail.code("ada@example.com")}, "y"))
	e.mustJSON(ok, 200, nil)
	if a.header.Get("WWW-Authenticate") != b.header.Get("WWW-Authenticate") {
		t.Fatal("headers differ")
	}
	// A malformed body is a 400, not an oracle.
	e.problem(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "a@example.com", "extra": 1}), 400, "invalid_request")
	e.problem(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "a\r\nBcc: x@example.com"}), 400, "invalid_request")
}

func TestEmailRateLimitsHTTP(t *testing.T) {
	lim := api.Limits{EmailStart: auth.NewLimiter(time.Minute, 3, 0, nil), EmailVerify: auth.NewLimiter(time.Minute, 3, 0, nil)}
	e := newEnv(t, envOpts{limits: &lim})
	// Per IP: different addresses from one client.
	for i := range 3 {
		e.mustJSON(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": strings.Repeat("a", i+1) + "@example.com"}), 202, nil)
	}
	r := e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "z@example.com"})
	e.problem(r, 429, "rate_limited")
	if r.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After")
	}
	for range 3 {
		e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"email": "q@example.com", "code": "1"}, "x"))
	}
	e.problem(e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"email": "q@example.com", "code": "1"}, "x")), 429, "rate_limited")

	// No limit per address: past the per-IP limit nothing answers 429,
	// whatever is done to one address (its silent ceilings answer 202).
	e2 := newEnv(t, envOpts{limits: noLimits()})
	e2.emailUser("ada@example.com")
	for _, addr := range []string{"ada@example.com", "ghost@example.com"} {
		for range 40 {
			e2.mustJSON(e2.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": addr}), 202, nil)
		}
	}
}

func TestPasskeyHTTP(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	alice := e.emailUser("alice@example.com")
	aTok := e.emailLogin("alice@example.com", "laptop")
	e.emailUser("bob@example.com")
	bTok := e.emailLogin("bob@example.com", "laptop")

	var st coregen.PasskeyRegistrationStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkeys/register/start", aTok.AccessToken, nil), 200, &st)
	o := st.Options
	if o.RpID != testRPID || o.ResidentKey != "required" || o.UserVerification != "preferred" || o.Attestation != "none" ||
		len(o.Algorithms) == 0 || o.TimeoutMs != 300000 || o.UserID != passkeytest.B64([]byte(alice.ID)) || o.UserName != "alice@example.com" {
		t.Fatalf("creation options %+v", o)
	}
	a, err := passkeytest.New(testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	// Bob cannot finish Alice's ceremony.
	e.problem(e.do("POST", "/core/v1/auth/passkeys/register/finish", bTok.AccessToken, registrationBody(t, a, st, "")), 401, "passkey_failed")
	// The ceremony was used up by that attempt.
	e.problem(e.do("POST", "/core/v1/auth/passkeys/register/finish", aTok.AccessToken, registrationBody(t, a, st, "")), 401, "passkey_failed")
	// Bad base64 is a 400 naming the field.
	e.mustJSON(e.do("POST", "/core/v1/auth/passkeys/register/start", aTok.AccessToken, nil), 200, &st)
	bad := registrationBody(t, a, st, "")
	bad["credential"].(map[string]any)["attestation_object"] = "***"
	if r := e.problem(e.do("POST", "/core/v1/auth/passkeys/register/finish", aTok.AccessToken, bad), 400, "invalid_request"); r.Detail == nil || !strings.Contains(*r.Detail, "attestation_object") {
		t.Fatalf("detail %v", r.Detail)
	}

	a, pk := e.registerPasskey(aTok.AccessToken, "Alice's phone")
	if pk.Name != "Alice's phone" || pk.LastUsedAt != nil || !pk.UserVerified {
		t.Fatalf("passkey %+v", pk)
	}
	b, _ := e.registerPasskey(bTok.AccessToken, "")

	var ts coregen.TokenSet
	e.mustJSON(e.passkeyLogin(a), 200, &ts)
	if ts.User.ID != alice.ID || ts.Device.Name != "phone" {
		t.Fatalf("passkey sign-in %+v", ts.User)
	}
	e.mustJSON(e.passkeyLogin(b), 200, &ts)
	if ts.User.ID == alice.ID {
		t.Fatal("bob signed in as alice")
	}

	// A's credential presented with B's user handle.
	var ls coregen.PasskeySignInStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/start", "", nil), 200, &ls)
	body := assertionBody(t, a, ls, "x")
	body["credential"].(map[string]any)["user_handle"] = passkeytest.B64([]byte(ts.User.ID))
	e.problem(e.do("POST", "/core/v1/auth/passkey/finish", "", body), 401, "passkey_failed")
	// Replay of a finished ceremony.
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/start", "", nil), 200, &ls)
	body = assertionBody(t, a, ls, "x")
	e.mustJSON(e.do("POST", "/core/v1/auth/passkey/finish", "", body), 200, nil)
	replay := e.do("POST", "/core/v1/auth/passkey/finish", "", body)
	e.problem(replay, 401, "passkey_failed")
	// Wrong origin and a regressed counter answer the same.
	a.Origin = "https://evil.test"
	sameProblem(t, replay, e.passkeyLogin(a))
	a.Origin = testOrigin
	a.SignCount = 0
	sameProblem(t, replay, e.passkeyLogin(a))

	// List, rename and delete own passkeys only.
	var page coregen.PasskeyPage
	e.mustJSON(e.do("GET", "/core/v1/auth/passkeys", aTok.AccessToken, nil), 200, &page)
	if len(page.Items) != 1 || page.Items[0].ID != pk.ID || page.Items[0].LastUsedAt == nil {
		t.Fatalf("list %+v", page)
	}
	e.mustJSON(e.do("GET", "/core/v1/auth/passkeys", bTok.AccessToken, nil), 200, &page)
	if len(page.Items) != 1 || page.Items[0].ID == pk.ID {
		t.Fatalf("bob's list %+v", page)
	}
	e.problem(e.do("PATCH", "/core/v1/auth/passkeys/"+pk.ID, bTok.AccessToken, map[string]any{"name": "mine"}), 404, "not_found")
	e.problem(e.do("DELETE", "/core/v1/auth/passkeys/"+pk.ID, bTok.AccessToken, nil), 404, "not_found")
	e.problem(e.do("PATCH", "/core/v1/auth/passkeys/"+pk.ID, aTok.AccessToken, map[string]any{"name": " "}), 400, "invalid_request")
	var renamed coregen.Passkey
	e.mustJSON(e.do("PATCH", "/core/v1/auth/passkeys/"+pk.ID, aTok.AccessToken, map[string]any{"name": "Work laptop"}), 200, &renamed)
	if renamed.Name != "Work laptop" {
		t.Fatalf("renamed %+v", renamed)
	}
	if r := e.do("DELETE", "/core/v1/auth/passkeys/"+pk.ID, aTok.AccessToken, nil); r.status != 204 {
		t.Fatalf("delete %d %s", r.status, r.body)
	}
	a.SignCount = 1000
	e.problem(e.passkeyLogin(a), 401, "passkey_failed")
}

func TestPairingHTTP(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	alice := e.emailUser("alice@example.com")
	aTok := e.emailLogin("alice@example.com", "phone")
	e.emailUser("bob@example.com")
	bTok := e.emailLogin("bob@example.com", "phone")

	var st coregen.PairStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "Living room", "device_platform": "tvos", "app_version": "1.2"}), 200, &st)
	if len(st.UserCode) != 9 || st.ExpiresInMs != 600000 || st.IntervalMs != 50 || len(st.DeviceCode) != 43 {
		t.Fatalf("start %+v", st)
	}
	poll := func() result {
		return e.do("POST", "/core/v1/auth/pair/poll", "", map[string]any{"device_code": st.DeviceCode})
	}
	var pr coregen.PairPollResponse
	e.mustJSON(poll(), 200, &pr)
	if pr.Status != "pending" || pr.Tokens != nil {
		t.Fatalf("poll %+v", pr)
	}
	r := poll()
	e.problem(r, 429, "rate_limited")
	if r.header.Get("Retry-After") == "" {
		t.Fatal("no Retry-After on a fast poll")
	}
	var req coregen.PairRequest
	e.mustJSON(e.do("POST", "/core/v1/auth/pair/lookup", aTok.AccessToken, map[string]any{"user_code": strings.ToLower(st.UserCode)}), 200, &req)
	if req.DeviceName != "Living room" || req.DevicePlatform != "tvos" || req.AppVersion == nil || *req.AppVersion != "1.2" {
		t.Fatalf("lookup %+v", req)
	}
	if r := e.do("POST", "/core/v1/auth/pair/approve", aTok.AccessToken, map[string]any{"user_code": st.UserCode}); r.status != 204 {
		t.Fatalf("approve %d %s", r.status, r.body)
	}
	e.problem(e.do("POST", "/core/v1/auth/pair/deny", bTok.AccessToken, map[string]any{"user_code": st.UserCode}), 404, "invalid_pairing_code")
	time.Sleep(60 * time.Millisecond)
	e.mustJSON(poll(), 200, &pr)
	if pr.Status != "approved" || pr.Tokens == nil || pr.Tokens.User.ID != alice.ID || pr.Tokens.Device.Name != "Living room" || pr.Tokens.Device.ID == aTok.Device.ID {
		t.Fatalf("approved %+v", pr)
	}
	e.mustJSON(e.do("GET", "/core/v1/me", pr.Tokens.AccessToken, nil), 200, nil)
	// Delivered once.
	time.Sleep(60 * time.Millisecond)
	pr = coregen.PairPollResponse{}
	e.mustJSON(poll(), 200, &pr)
	if pr.Status != "expired" || pr.Tokens != nil {
		t.Fatalf("second delivery %+v", pr)
	}

	// Denied.
	e.mustJSON(e.do("POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "TV", "device_platform": "tvos"}), 200, &st)
	if r := e.do("POST", "/core/v1/auth/pair/deny", bTok.AccessToken, map[string]any{"user_code": st.UserCode}); r.status != 204 {
		t.Fatalf("deny %d", r.status)
	}
	e.mustJSON(poll(), 200, &pr)
	if pr.Status != "denied" {
		t.Fatalf("denied %+v", pr)
	}
	// Malformed device code.
	e.problem(e.do("POST", "/core/v1/auth/pair/poll", "", map[string]any{"device_code": "nope"}), 400, "invalid_request")

	// Wrong codes: Bob is limited, Alice still pairs.
	e.mustJSON(e.do("POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "TV", "device_platform": "tvos"}), 200, &st)
	// Bob's deny of the decided code above was his first miss.
	for range 9 {
		e.problem(e.do("POST", "/core/v1/auth/pair/lookup", bTok.AccessToken, map[string]any{"user_code": "CCCC-CCCC"}), 404, "invalid_pairing_code")
	}
	e.problem(e.do("POST", "/core/v1/auth/pair/approve", bTok.AccessToken, map[string]any{"user_code": st.UserCode}), 429, "rate_limited")
	// The pairing survives the guesses (auth tests check that another
	// user on another address is not limited).
	var n int
	if err := e.f.DB.QueryRowContext(context.Background(), "SELECT count(*) FROM pairings WHERE state = 'pending'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("pending pairings %d %v", n, err)
	}
}

func TestAppleAppSiteAssociation(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.problem(e.do("GET", "/.well-known/apple-app-site-association", "", nil), 404, "not_found")
	e2 := newEnv(t, envOpts{limits: noLimits(), appleAppIDs: []string{"ABCDE12345.net.example.cuemark"}})
	r := e2.do("GET", "/.well-known/apple-app-site-association", "", nil)
	if r.status != 200 || r.header.Get("Content-Type") != "application/json" || r.header.Get("Location") != "" {
		t.Fatalf("aasa %d %v", r.status, r.header)
	}
	var doc struct {
		WebCredentials struct {
			Apps []string `json:"apps"`
		} `json:"webcredentials"`
	}
	if err := json.Unmarshal(r.body, &doc); err != nil || len(doc.WebCredentials.Apps) != 1 || doc.WebCredentials.Apps[0] != "ABCDE12345.net.example.cuemark" {
		t.Fatalf("aasa body %s", r.body)
	}
	if h := e2.do("HEAD", "/.well-known/apple-app-site-association", "", nil); h.status != 200 || len(h.body) != 0 {
		t.Fatalf("HEAD %d", h.status)
	}
	if e2.srv.Routes()[api.AASAPattern] != api.ClassPublic {
		t.Fatal("aasa route not public in the route table")
	}
	e2.problem(e2.do("POST", "/.well-known/apple-app-site-association", "", nil), http.StatusUnauthorized, "unauthenticated")
}
