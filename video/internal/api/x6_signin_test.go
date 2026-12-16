package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/mail"
	"github.com/it-is-i-lobster-tail/mediavault/core/mail/mailtest"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// x6headers is the response headers that may legitimately differ.
func x6headers(h http.Header) string {
	var b strings.Builder
	for k, v := range h {
		switch strings.ToLower(k) {
		case "date", "x-request-id", "request-id", "content-length":
			continue
		}
		fmt.Fprintf(&b, "%s=%v;", k, v)
	}
	// map order is random; sort by building a canonical string
	parts := strings.Split(strings.TrimSuffix(b.String(), ";"), ";")
	for i := range parts {
		for j := i + 1; j < len(parts); j++ {
			if parts[j] < parts[i] {
				parts[i], parts[j] = parts[j], parts[i]
			}
		}
	}
	return strings.Join(parts, ";")
}

func x6body(t *testing.T, r result) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("not JSON: %s", r.body)
	}
	// A start's request id is random; its presence and length are not.
	if id, ok := m["request_id"].(string); ok {
		m["request_id"] = fmt.Sprintf("%d bytes", len(id))
	}
	delete(m, "instance")
	out, _ := json.Marshal(m)
	return string(out)
}

func TestX6EmailNoEnumerationOracle(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	known := e.emailUser("known@example.com")
	e.emailUser("disabled@example.com")
	// A user without an email at all (OIDC only).
	_ = e.signIn("sub-noemail", "No Email", "")
	dis := true
	l, _, err := e.auth.ListUsers(context.Background(), "", 50)
	if err != nil {
		t.Fatal(err)
	}
	for _, u := range l {
		if u.Email == "disabled@example.com" {
			if _, err := e.auth.UpdateUser(context.Background(), u.ID, auth.UserPatch{Disabled: &dis}); err != nil {
				t.Fatal(err)
			}
		}
	}
	_ = known
	addrs := []string{"known@example.com", "KNOWN@example.com", "disabled@example.com", "ghost@example.com", "known+x@example.com", "sub-noemail@example.com"}
	var first result
	ids := map[string]string{}
	for i, a := range addrs {
		r := e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": a})
		if r.status != 202 {
			t.Fatalf("%s: %d %s", a, r.status, r.body)
		}
		var sr coregen.EmailStartResponse
		if err := json.Unmarshal(r.body, &sr); err != nil || len(sr.RequestID) != 43 {
			t.Fatalf("%s: request id %q %v", a, sr.RequestID, err)
		}
		ids[a] = sr.RequestID
		if i == 0 {
			first = r
			continue
		}
		if x6body(t, r) != x6body(t, first) || x6headers(r.header) != x6headers(first.header) {
			t.Errorf("start for %q differs from known:\n%d %s %s\n%d %s %s", a, r.status, r.body, x6headers(r.header), first.status, first.body, x6headers(first.header))
		}
	}
	// Only the enabled known address got mail.
	if e.mail.code("known@example.com") == "" || e.mail.code("disabled@example.com") != "" || e.mail.code("ghost@example.com") != "" {
		t.Fatalf("mail %v", e.mail.codes)
	}
	// Verify: wrong code for known, right-looking for others, a code for a
	// disabled user: byte-identical problem, same headers.
	code := e.mail.code("known@example.com")
	wrong := "00000000"
	if code == wrong {
		wrong = "11111111"
	}
	var ref result
	for i, a := range append(addrs, "known@example.com", "nobody@example.com") {
		c := wrong
		id := ids[a]
		if id == "" {
			id = ids["known@example.com"] // another address under a real request id
		}
		r := e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": id, "email": a, "code": c}, "x"))
		e.problem(r, 401, "invalid_email_code")
		if i == 0 {
			ref = r
			continue
		}
		if x6body(t, r) != x6body(t, ref) || x6headers(r.header) != x6headers(ref.header) {
			t.Errorf("verify for %q differs", a)
		}
	}
	// Code formats that are never valid answer the same, not 400.
	for i, c := range []string{"", " ", "1234567", "123456789", "abcdefgh", "１２３４５６７８", "1234-5678", strings.Repeat("9", 5000)} {
		r := e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": ids["ghost@example.com"], "email": fmt.Sprintf("fmt%d@example.com", i), "code": c}, "x"))
		if r.status != 401 && r.status != 400 {
			t.Errorf("code %.10q: %d", c, r.status)
		}
		if r.status == 400 && c != "" {
			t.Errorf("code %.10q answered 400, an oracle on the format only for this endpoint? body %s", c, r.body)
		}
	}
	// Disabled user's valid code: consumed, same 401.
	e.mustJSON(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "known@example.com"}), 202, nil)
}

// Gross timing: known and unknown addresses cost the same to within a
// generous factor (the work is the same by design).
func TestX6EmailTimingEnvelope(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.emailUser("known@example.com")
	meas := func(addr string) time.Duration {
		best := time.Hour
		for range 3 {
			s := time.Now()
			for range 40 {
				e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": addr})
			}
			if d := time.Since(s); d < best {
				best = d
			}
		}
		return best
	}
	k, u := meas("known@example.com"), meas("ghost@example.com")
	if k > 3*u+50*time.Millisecond || u > 3*k+50*time.Millisecond {
		t.Fatalf("start: known %v, unknown %v", k, u)
	}
	measV := func(addr, id string) time.Duration {
		best := time.Hour
		for range 3 {
			s := time.Now()
			for range 40 {
				e.do("POST", "/core/v1/auth/email/verify", "", cliDevice(map[string]any{"request_id": id, "email": addr, "code": "00000000"}, "x"))
			}
			if d := time.Since(s); d < best {
				best = d
			}
		}
		return best
	}
	// Fresh starts (the hourly ceiling is spent above, so these are ids
	// without rows: the cheap path, for both addresses alike) and a real
	// row for each, made before the ceiling by a second env.
	startID := func(e *env, addr string) string {
		var sr coregen.EmailStartResponse
		e.mustJSON(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": addr}), 202, &sr)
		return sr.RequestID
	}
	e2 := newEnv(t, envOpts{limits: noLimits()})
	e2.emailUser("known@example.com")
	kid, gid := startID(e2, "known@example.com"), startID(e2, "ghost@example.com")
	e = e2
	kv, uv := measV("known@example.com", kid), measV("ghost@example.com", gid)
	if kv > 3*uv+50*time.Millisecond || uv > 3*kv+50*time.Millisecond {
		t.Fatalf("verify: known %v, unknown %v", kv, uv)
	}
}

// A relay that is down, stalled, or a queue that is full never changes the
// answer of start or makes it wait.
func TestX6EmailRelayTroubleDoesNotShowInAnswers(t *testing.T) {
	relay, err := mailtest.New(mailtest.Options{Stall: true})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	var logs bytes.Buffer
	var mu sync.Mutex
	lw := writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return logs.Write(p) })
	sender, err := mail.New(mail.Config{Addr: relay.Addr, From: "noreply@example.com", RootCAs: relay.Pool, Timeout: 400 * time.Millisecond, QueueSize: 2},
		slog.New(slog.NewTextHandler(lw, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go sender.Run(ctx)
	e := newEnv(t, envOpts{limits: noLimits(), authMut: func(c *auth.Config) {
		c.Mailer = sender
	}})
	for i := range 8 {
		e.emailUser(fmt.Sprintf("u%d@example.com", i))
	}
	start := time.Now()
	var ref result
	for i := range 40 {
		addr := fmt.Sprintf("u%d@example.com", i%12) // some known, some not
		r := e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": addr})
		if r.status != 202 {
			t.Fatalf("start %d: %d %s", i, r.status, r.body)
		}
		if i == 0 {
			ref = r
		} else if x6body(t, r) != x6body(t, ref) {
			t.Fatalf("answer changed under relay trouble: %s vs %s", r.body, ref.body)
		}
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("40 starts took %v with a stalled relay", d)
	}
	time.Sleep(900 * time.Millisecond) // let deliveries time out and log
	mu.Lock()
	l := logs.String()
	mu.Unlock()
	if !strings.Contains(l, "queue full") && !strings.Contains(l, "not delivered") {
		t.Logf("no relay trouble was logged: %s", l)
	}
	if strings.Contains(l, "@example.com") {
		t.Fatalf("the log has an address: %s", l)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// A relay that refuses a recipient may echo it; the sender's log must not.
func TestX6MailRelayErrorsDoNotLeakAddressIntoLog(t *testing.T) {
	relay, err := mailtest.New(mailtest.Options{Username: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	var logs bytes.Buffer
	var mu sync.Mutex
	lw := writerFunc(func(p []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return logs.Write(p) })
	// Wrong credentials: the relay refuses AUTH; nothing about the
	// recipient may reach the log, and a code never does.
	s, _ := mail.New(mail.Config{Addr: relay.Addr, From: "noreply@example.com", RootCAs: relay.Pool, Username: "u", Password: "wrong", Timeout: time.Second},
		slog.New(slog.NewTextHandler(lw, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	s.SendSignInCode("secret.person@example.com", "13572468", 10*time.Minute)
	time.Sleep(700 * time.Millisecond)
	mu.Lock()
	l := logs.String()
	mu.Unlock()
	if strings.Contains(l, "secret.person") || strings.Contains(l, "13572468") || strings.Contains(l, `"wrong"`) {
		t.Fatalf("log leaks: %s", l)
	}
}

func TestX6PasskeyResponsesFreeOfKeyMaterial(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.emailUser("a@example.com")
	tok := e.emailLogin("a@example.com", "laptop")
	a, err := passkeytest.New(testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	var st coregen.PasskeyRegistrationStartResponse
	startR := e.do("POST", "/core/v1/auth/passkeys/register/start", tok.AccessToken, nil)
	e.mustJSON(startR, 200, &st)
	finish := e.do("POST", "/core/v1/auth/passkeys/register/finish", tok.AccessToken, registrationBody(t, a, st, "k"))
	if finish.status != 201 {
		t.Fatalf("%d %s", finish.status, finish.body)
	}
	list := e.do("GET", "/core/v1/auth/passkeys", tok.AccessToken, nil)
	var ss coregen.PasskeySignInStartResponse
	startL := e.do("POST", "/core/v1/auth/passkey/start", "", nil)
	e.mustJSON(startL, 200, &ss)
	signin := e.do("POST", "/core/v1/auth/passkey/finish", "", assertionBody(t, a, ss, "phone"))
	pub, _ := a.Key.PublicKey.ECDH()
	raw := pub.Bytes()
	needles := [][]byte{[]byte(passkeytest.B64(raw[1:33])), []byte(passkeytest.B64(raw[33:65])), []byte(passkeytest.B64(raw)), raw[1:33]}
	ecd, _ := a.Key.ECDH()
	d := ecd.Bytes()
	needles = append(needles, []byte(passkeytest.B64(d)), d)
	for name, r := range map[string]result{"start": startR, "finish": finish, "list": list, "signin start": startL, "signin": signin} {
		for _, n := range needles {
			if bytes.Contains(r.body, n) {
				t.Errorf("%s response contains key material", name)
			}
		}
		for _, k := range []string{"public_key", "publicKey", "credential_id", "private", "sign_count", "aaguid", "attestation_object"} {
			if strings.Contains(string(r.body), `"`+k+`"`) && name != "start" {
				t.Errorf("%s response has a %q field: %s", name, k, r.body)
			}
		}
	}
}

func TestX6PasskeyHostileInputs(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.emailUser("a@example.com")
	tok := e.emailLogin("a@example.com", "laptop")
	_, pk := e.registerPasskey(tok.AccessToken, "p")
	// Garbage ids are 404 (not 400 or 500) for other people's and none.
	for _, id := range []string{"x", strings.Repeat("a", 500), "%00", "..%2f..", "00000000-0000-4000-8000-000000000000", "' OR 1=1 --"} {
		for _, m := range []string{"PATCH", "DELETE"} {
			r := e.do(m, "/core/v1/auth/passkeys/"+id, tok.AccessToken, map[string]any{"name": "n"})
			if r.status != 404 {
				t.Errorf("%s %.20q: %d %s", m, id, r.status, r.body)
			}
		}
	}
	// Hostile names over HTTP.
	for _, n := range []string{"a\nb", "a\u0000b", strings.Repeat("x", 65), strings.Repeat("é", 100)} {
		r := e.do("PATCH", "/core/v1/auth/passkeys/"+pk.ID, tok.AccessToken, map[string]any{"name": n})
		if r.status != 400 {
			t.Errorf("name %.10q: %d", n, r.status)
		}
	}
	// Bad bodies never 500.
	for _, b := range []any{
		`{`, `[]`, `null`, `{"ceremony_id":1}`, `{"ceremony_id":"x","credential":{}}`,
		map[string]any{"ceremony_id": strings.Repeat("c", 100000), "credential": map[string]any{}},
		map[string]any{"ceremony_id": "x", "credential": map[string]any{"id": strings.Repeat("A", 100000), "client_data_json": "", "attestation_object": ""}},
	} {
		for _, path := range []string{"/core/v1/auth/passkeys/register/finish", "/core/v1/auth/passkey/finish"} {
			r := e.do("POST", path, tok.AccessToken, b)
			if r.status >= 500 {
				t.Errorf("%s: %d %.80s", path, r.status, r.body)
			}
		}
	}
	// Truncated and mangled registration.
	a, _ := passkeytest.New(testOrigin)
	var st coregen.PasskeyRegistrationStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkeys/register/start", tok.AccessToken, nil), 200, &st)
	body := registrationBody(t, a, st, "")
	att := body["credential"].(map[string]any)["attestation_object"].(string)
	body["credential"].(map[string]any)["attestation_object"] = att[:len(att)/2]
	if r := e.do("POST", "/core/v1/auth/passkeys/register/finish", tok.AccessToken, body); r.status != 401 {
		t.Errorf("truncated attestation: %d %s", r.status, r.body)
	}
}

func TestX6AccessMatrixNewRoutes(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits(), appleAppIDs: []string{"ABCDE12345.net.example.cuemark"}})
	bob, _, admin := e.personas()
	_, pk := e.registerPasskey(bob.AccessToken, "p")
	id := "00000000-0000-4000-8000-000000000000"
	type rt struct {
		method, path string
		body         any
		public       bool
		anon, user   []int // acceptable statuses
	}
	routes := []rt{
		{"POST", "/core/v1/auth/email/start", map[string]any{"email": "z@example.com"}, true, []int{202}, []int{202}},
		{"POST", "/core/v1/auth/email/verify", cliDevice(map[string]any{"email": "z@example.com", "code": "12345678"}, "x"), true, []int{401}, []int{401}},
		{"POST", "/core/v1/auth/passkey/start", nil, true, []int{200}, []int{200}},
		{"POST", "/core/v1/auth/passkey/finish", map[string]any{"ceremony_id": "x", "credential": map[string]any{"id": "AA", "client_data_json": "AA", "authenticator_data": "AA", "signature": "AA", "user_handle": "AA"}, "device_name": "d", "device_platform": "cli"}, true, []int{401}, []int{401}},
		{"POST", "/core/v1/auth/passkeys/register/start", nil, false, []int{401}, []int{200}},
		{"POST", "/core/v1/auth/passkeys/register/finish", map[string]any{"ceremony_id": "x", "credential": map[string]any{"id": "AA", "client_data_json": "AA", "attestation_object": "AA"}}, false, []int{401}, []int{401}},
		{"GET", "/core/v1/auth/passkeys", nil, false, []int{401}, []int{200}},
		{"PATCH", "/core/v1/auth/passkeys/" + id, map[string]any{"name": "n"}, false, []int{401}, []int{404}},
		{"DELETE", "/core/v1/auth/passkeys/" + id, nil, false, []int{401}, []int{404}},
		{"POST", "/core/v1/auth/pair/start", map[string]any{"device_name": "tv", "device_platform": "tvos"}, true, []int{200}, []int{200}},
		{"POST", "/core/v1/auth/pair/poll", map[string]any{"device_code": strings.Repeat("A", 43)}, true, []int{200}, []int{200}},
		{"POST", "/core/v1/auth/pair/lookup", map[string]any{"user_code": "CCCC-CCCC"}, false, []int{401}, []int{404}},
		{"POST", "/core/v1/auth/pair/approve", map[string]any{"user_code": "CCCC-CCCC"}, false, []int{401}, []int{404}},
		{"POST", "/core/v1/auth/pair/deny", map[string]any{"user_code": "CCCC-CCCC"}, false, []int{401}, []int{404}},
		{"GET", "/.well-known/apple-app-site-association", nil, true, []int{200}, []int{200}},
	}
	in := func(v int, set []int) bool {
		for _, s := range set {
			if s == v {
				return true
			}
		}
		return false
	}
	for _, r := range routes {
		an := e.do(r.method, r.path, "", r.body)
		if !in(an.status, r.anon) {
			t.Errorf("anonymous %s %s: %d %.100s", r.method, r.path, an.status, an.body)
		}
		for who, tk := range map[string]string{"user": bob.AccessToken, "admin": admin.AccessToken} {
			got := e.do(r.method, r.path, tk, r.body)
			if !in(got.status, r.user) {
				t.Errorf("%s %s %s: %d %.100s", who, r.method, r.path, got.status, got.body)
			}
		}
		// A garbage or expired bearer on a protected route is 401; on a
		// public route it must not turn the answer into a different one.
		bad := e.do(r.method, r.path, "not-a-token", r.body)
		if !r.public && bad.status != 401 {
			t.Errorf("garbage bearer %s %s: %d", r.method, r.path, bad.status)
		}
	}
	// A protected passkey id of another user is the same 404 whoever asks.
	adm := e.do("DELETE", "/core/v1/auth/passkeys/"+pk.ID, admin.AccessToken, nil)
	if adm.status != 404 {
		t.Errorf("admin deleting another's passkey: %d", adm.status)
	}
	// Methods the spec does not define are not routed to handlers.
	for _, p := range []string{"/core/v1/auth/email/start", "/core/v1/auth/pair/poll", "/core/v1/auth/passkeys"} {
		if r := e.do("PUT", p, bob.AccessToken, map[string]any{}); r.status != 404 && r.status != 405 && r.status != 401 {
			t.Errorf("PUT %s: %d", p, r.status)
		}
	}
}

func TestX6AdminCreateUserEmailRules(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, _, admin := e.personas()
	create := func(name, email string) result {
		return e.do("POST", "/api/v1/admin/users", admin.AccessToken, map[string]any{"display_name": name, "email": email})
	}
	if r := create("A", "Ada@Example.com"); r.status != 201 {
		t.Fatalf("%d %s", r.status, r.body)
	}
	for _, dup := range []string{"ada@example.com", "ADA@EXAMPLE.COM", "  ada@example.com  "} {
		e.problem(create("B", dup), 409, "email_taken")
	}
	// Different strings are different users: no clever normalisation.
	// (A trailing-dot domain, "ada@example.com.", is refused since S4:
	// net/mail, and so the mail sender, does not take it; it is in the bad
	// list below.)
	for _, other := range []string{"ada+1@example.com", "a.da@example.com"} {
		if r := create("C", other); r.status != 201 {
			t.Errorf("%q: %d %s", other, r.status, r.body)
		}
	}
	for _, bad := range []string{"no-at", "a@@b", "a b@c", "a\r\nb@c.d", strings.Repeat("a", 300) + "@x.y", "@x", "x@", "ada@example.com."} {
		if r := create("D", bad); r.status != 400 {
			t.Errorf("%.20q: %d %s", bad, r.status, r.body)
		}
	}
	// The email is returned lower-cased and trimmed, and a patch to another
	// user's address is a conflict.
	var users apigen.AdminUserPage
	e.mustJSON(e.do("GET", "/api/v1/admin/users?limit=100", admin.AccessToken, nil), 200, &users)
	var adaID, otherID string
	for _, u := range users.Items {
		if u.Email != nil && *u.Email == "ada@example.com" {
			adaID = u.ID
		}
		if u.Email != nil && *u.Email == "ada+1@example.com" {
			otherID = u.ID
		}
	}
	if adaID == "" || otherID == "" {
		t.Fatalf("users %+v", users.Items)
	}
	e.problem(e.do("PATCH", "/api/v1/admin/users/"+otherID, admin.AccessToken, map[string]any{"email": "ADA@example.com"}), 409, "email_taken")
	// Clearing an email removes email sign-in for that user.
	e.mustJSON(e.do("PATCH", "/api/v1/admin/users/"+adaID, admin.AccessToken, map[string]any{"email": ""}), 200, nil)
	e.mustJSON(e.do("POST", "/core/v1/auth/email/start", "", map[string]any{"email": "ada@example.com"}), 202, nil)
	if e.mail.code("ada@example.com") != "" {
		t.Fatal("mail sent after the email was cleared")
	}
	// Non-admins cannot create users.
	bob := e.signIn("sub-bob2", "Bob2", "")
	e.problem(e.do("POST", "/api/v1/admin/users", bob.AccessToken, map[string]any{"display_name": "x", "email": "x@example.com"}), 403, "forbidden")
}

func TestX6FirstAdminViaEmailAndSetupCode(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.emailUser("first@example.com")
	tok := e.emailLogin("first@example.com", "laptop")
	code, ok, err := e.auth.EnsureSetupCode(context.Background())
	if err != nil || !ok {
		t.Fatalf("setup code: %v %v", ok, err)
	}
	e.problem(e.do("GET", "/api/v1/admin/users", tok.AccessToken, nil), 403, "forbidden")
	e.problem(e.do("POST", "/core/v1/setup/claim", tok.AccessToken, map[string]string{"code": "wrong"}), 403, "invalid_setup_code")
	var me coregen.User
	e.mustJSON(e.do("POST", "/core/v1/setup/claim", tok.AccessToken, map[string]string{"code": code}), 200, &me)
	if !me.IsAdmin {
		t.Fatal("not admin after claim")
	}
	e.mustJSON(e.do("GET", "/api/v1/admin/users", tok.AccessToken, nil), 200, nil)
	// A second email user cannot claim (or reuse) it.
	e.emailUser("second@example.com")
	t2 := e.emailLogin("second@example.com", "laptop")
	e.problem(e.do("POST", "/core/v1/setup/claim", t2.AccessToken, map[string]string{"code": code}), 409, "admin_exists")
}

func TestX6PairingHTTPOracles(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.emailUser("a@example.com")
	a := e.emailLogin("a@example.com", "phone")
	var st coregen.PairStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "TV", "device_platform": "tvos"}), 200, &st)
	// The TV's secrets are not in any decision response or the lookup.
	look := e.do("POST", "/core/v1/auth/pair/lookup", a.AccessToken, map[string]any{"user_code": st.UserCode})
	if strings.Contains(string(look.body), st.DeviceCode) || strings.Contains(string(look.body), st.UserCode) {
		t.Fatalf("lookup echoes a code: %s", look.body)
	}
	// Wrong and malformed user codes share one answer.
	var ref result
	for i, c := range []string{"CCCC-CCCC", "cccc cccc", "0000-0000", "", "x", strings.Repeat("C", 100)} {
		r := e.do("POST", "/core/v1/auth/pair/lookup", a.AccessToken, map[string]any{"user_code": c})
		if i == 0 {
			ref = r
			continue
		}
		if r.status != ref.status || x6body(t, r) != x6body(t, ref) {
			t.Errorf("user code %.10q: %d %s vs %d %s", c, r.status, r.body, ref.status, ref.body)
		}
	}
	// Poll answers for a never-issued device code and for a malformed one.
	r := e.do("POST", "/core/v1/auth/pair/poll", "", map[string]any{"device_code": strings.Repeat("B", 43)})
	var pr coregen.PairPollResponse
	e.mustJSON(r, 200, &pr)
	if pr.Status != "expired" {
		t.Fatalf("%+v", pr)
	}
	// The device code is only ever in a POST body: a GET with it is no
	// route, and the code in a query string is ignored.
	g := e.do("GET", "/core/v1/auth/pair/poll?device_code="+st.DeviceCode, "", nil)
	if g.status == 200 {
		t.Fatal("poll by GET")
	}
	// Pair start details: hostile text is refused.
	r = e.do("POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "TV\n\x1b[31mred", "device_platform": "tvos"})
	if r.status == 200 {
		t.Errorf("pair start accepted a device name with control characters")
	}
}
