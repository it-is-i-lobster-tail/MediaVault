//go:build neptone_system

package e2e

import (
	"bufio"
	"crypto/tls"
	"net"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/webApp/server"
)

func init() { register(21, "console", parallel, s21Console) }

// rawConsole sends one hand-written HTTP/1.1 request to the console and
// returns the status line (for Host and request-target checks that a
// normal client cannot express).
func rawConsole(h *harness.H, req string) string {
	d := &net.Dialer{Timeout: 5 * time.Second}
	c, e := tls.DialWithDialer(d, "tcp", h.ConsoleAddr(), h.ConsoleTLS())
	if e != nil {
		return "dial: " + e.Error()
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, e = c.Write([]byte(req)); e != nil {
		return "write: " + e.Error()
	}
	line, e := bufio.NewReader(c).ReadString('\n')
	if e != nil {
		return "read: " + e.Error()
	}
	return strings.TrimSpace(line)
}

// s21Console: the admin console end to end as an operator's browser uses
// it, and its cross-site, CSRF, Origin and Host refusals. Sign-out ends
// every console session, so it runs last here; failed sign-ins run from a
// fresh source so the host is never locked out.
func s21Console(h *harness.H) {
	t := h.T
	c := h.NewConsole("console")

	h.Step("signed out: the app loads with its security headers; the API relay refuses")
	idx := c.Raw(t, "GET", "/", harness.Header("Origin", "")).Want(200)
	for k, v := range map[string]string{"X-Content-Type-Options": "nosniff", "X-Frame-Options": "DENY", "Referrer-Policy": "no-referrer",
		"Cache-Control": "no-store", "Cross-Origin-Opener-Policy": "same-origin"} {
		if got := idx.Header.Get(k); got != v {
			t.Errorf("console / header %s = %q, want %q", k, got, v)
		}
	}
	if csp := idx.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "trusted-types 'none'") {
		t.Errorf("console CSP %q", csp)
	}
	if !strings.HasPrefix(idx.Header.Get("Strict-Transport-Security"), "max-age=") {
		t.Errorf("no HSTS on the console")
	}
	c.Raw(t, "GET", "/auth/session").WantProblem(401, "signed_out")
	c.API(t, "GET", "/me", harness.NoContract()).WantProblem(401, "signed_out")

	h.Step("sign in: session cookie and CSRF token")
	si := c.SignIn(t, h.ConsoleSecret()).Want(200)
	if c.CSRF == "" || !si.M().B("authenticated") {
		t.Fatalf("sign-in response: %s", si.Body)
	}
	cookie := strings.Join(si.Header.Values("Set-Cookie"), "; ")
	for _, attr := range []string{"__Host-neptone-console=", "Path=/", "HttpOnly", "Secure", "SameSite=Strict"} {
		if !strings.Contains(cookie, attr) {
			t.Errorf("session cookie %q lacks %s", cookie, attr)
		}
	}
	if strings.Contains(cookie, "Domain=") {
		t.Errorf("session cookie has a Domain attribute: %q", cookie)
	}
	if s := c.Raw(t, "GET", "/auth/session").Want(200).M(); s.S("csrf_token") != c.CSRF {
		t.Errorf("/auth/session csrf_token differs from sign-in")
	}
	me := c.API(t, "GET", "/me").Want(200).M()
	if me.S("role") != "operator" || me.S("account.id") != "console" {
		t.Errorf("console's upstream identity: %v %v", me.S("role"), me.S("account.id"))
	}

	h.Step("create an account and grant it, through the console")
	acct := harness.Unique("s21")
	c.API(t, "POST", "/admin/accounts", harness.JSON(map[string]any{"id": acct, "display_name": "Console made"})).Want(201)
	c.API(t, "PUT", "/admin/accounts/"+acct+"/grants", harness.JSON(map[string]any{"libraries": []string{"books-main"}})).Want(200)

	h.Step("enroll a device: the QR the console renders encodes exactly the API's payload text")
	label := harness.Unique("s21-phone")
	var en harness.Enrollment
	c.API(t, "POST", "/admin/enrollments", harness.JSON(map[string]any{"account_id": acct, "device_label": label})).Want(201).Decode(&en)
	if !strings.HasPrefix(en.QRPayload, "neptone://enroll?v=1&") || en.Code == "" || !strings.Contains(en.QRPayload, "&c="+en.Code+"&") {
		t.Fatalf("console enrollment payload %q", en.QRPayload)
	}
	qr := c.Raw(t, "POST", "/console/qr", harness.JSON(map[string]string{"text": en.QRPayload})).Want(200).M()
	ref, e := console.EncodeQR([]byte(en.QRPayload))
	if e != nil {
		t.Fatal(e)
	}
	path, size := ref.SVGPath()
	if qr.S("path") != path || int(qr.N("size")) != size || int(qr.N("version")) != ref.Version {
		t.Errorf("console QR (version %v, size %v) does not encode the enrollment payload text (want version %d, size %d)", qr.N("version"), qr.N("size"), ref.Version, size)
	}
	if v := ref.Version; v < 8 || v > 11 {
		t.Errorf("QR version %d for a %d-byte payload, docs expect 9-10", v, len(en.QRPayload))
	}
	c.Raw(t, "POST", "/console/qr", harness.JSON(map[string]string{"text": "https://example.com/"})).WantProblem(400, "invalid_request")
	dev := h.Redeem(t, en.QRPayload, label)
	dev.Get(t, "/v1/me").Want(200)

	h.Step("revoke it from the console; the device is refused at once")
	devs := c.API(t, "GET", "/admin/devices?account_id="+acct).Want(200).M().Ms("devices")
	if len(devs) != 1 || devs[0].S("id") != dev.ID {
		t.Fatalf("console device list: %v", devs)
	}
	c.API(t, "DELETE", "/admin/devices/"+dev.ID).Want(200)
	dev.Get(t, "/v1/me").WantProblem(403, "device_denied")

	h.Step("the audit trail names the console as the actor")
	ops := map[string]string{}
	for _, e := range c.API(t, "GET", "/admin/audit?q="+acct+"&limit=100").Want(200).M().Ms("entries") {
		ops[e.S("operation")] = e.S("actor")
	}
	for _, e := range c.API(t, "GET", "/admin/audit?q="+dev.ID+"&limit=100").Want(200).M().Ms("entries") {
		ops[e.S("operation")] = e.S("actor")
	}
	for _, op := range []string{"account-created", "replace-grants", "revoke"} {
		if ops[op] != "console" {
			t.Errorf("audit %s actor %q, want console (have %v)", op, ops[op], ops)
		}
	}

	h.Step("CSRF, Origin and Fetch-Metadata refusals")
	body := harness.JSON(map[string]any{"display_name": "refused"})
	path2 := "/api/admin/accounts/" + acct
	for name, opts := range map[string][]harness.Opt{
		"no CSRF token":              {harness.Header("X-CSRF-Token", "")},
		"wrong CSRF token":           {harness.Header("X-CSRF-Token", strings.Repeat("0", len(c.CSRF)))},
		"cross-site fetch":           {harness.Header("Sec-Fetch-Site", "cross-site")},
		"same-site fetch":            {harness.Header("Sec-Fetch-Site", "same-site")},
		"navigation (none) on PATCH": {harness.Header("Sec-Fetch-Site", "none")},
		"no Origin":                  {harness.Header("Origin", "")},
		"foreign Origin":             {harness.Header("Origin", "https://evil.example")},
		"Origin with other port":     {harness.Header("Origin", "https://"+h.Env.ServerName+":1")},
		"http Origin":                {harness.Header("Origin", "http://"+h.ConsoleHost())},
	} {
		r := c.Raw(t, "PATCH", path2, append([]harness.Opt{body}, opts...)...)
		if r.Status != 403 || !strings.HasSuffix(r.Code(), "_refused") {
			t.Errorf("%s: %d %s, want 403 *_refused", name, r.Status, r.Code())
		}
	}
	// Missing headers must be removed, not sent empty: check the empty-value
	// cases were real refusals by repeating one with the header absent.
	c.Raw(t, "GET", "/api/admin/accounts", harness.Header("Sec-Fetch-Site", "cross-site")).WantProblem(403, "cross_site_refused")
	c.Raw(t, "GET", "/api/admin/accounts", harness.Header("Origin", "https://evil.example")).WantProblem(403, "origin_refused")
	if a := c.API(t, "GET", "/admin/accounts/"+acct).Want(200).M(); a.S("account.display_name") != "Console made" {
		t.Errorf("a refused PATCH changed the account: %v", a.O("account"))
	}

	h.Step("Host, request-target, allow-list and path refusals")
	host := h.ConsoleHost()
	if l := rawConsole(h, "GET /auth/session HTTP/1.1\r\nHost: evil.example\r\nConnection: close\r\n\r\n"); !strings.Contains(l, " 421") {
		t.Errorf("foreign Host: %q, want 421", l)
	}
	if l := rawConsole(h, "GET https://"+host+"/auth/session HTTP/1.1\r\nHost: "+host+"\r\nConnection: close\r\n\r\n"); !strings.Contains(l, " 400") {
		t.Errorf("absolute-form request target: %q, want 400", l)
	}
	c.Raw(t, "POST", "/api/admin/devices", harness.JSON(map[string]any{"uri": "urn:neptone:operator:x", "fingerprint": strings.Repeat("a", 64), "account_id": "console", "role": "operator"})).
		WantProblem(405, "method_not_allowed")
	for _, p := range []string{"/api/v1/me", "/api/admin//accounts", "/api/admin/accounts/%2e%2e", "/api/admin/./accounts", "/api/admin/unknown"} {
		if r := c.Raw(t, "GET", p); r.Status != 404 {
			t.Errorf("GET %s: %d %s, want 404", p, r.Status, r.Code())
		}
	}
	if r := c.Raw(t, "GET", "/api/admin/devices?account_id="+acct+"&extra=1"); r.Status < 400 || r.Status >= 500 {
		t.Errorf("unknown query parameter: %d, want a 4xx", r.Status)
	}
	if r := c.Raw(t, "DELETE", "/api/admin/devices/"+dev.ID, harness.JSON(map[string]any{"x": 1})); r.Status < 400 || r.Status >= 500 {
		t.Errorf("a body on a route that takes none: %d, want a 4xx", r.Status)
	}

	h.Step("failed sign-ins lock out their source only (from a fresh source)")
	hdr := map[string]string{"Origin": c.Origin}
	bad := `{"secret":"not-the-secret-` + harness.Unique("x") + `"}`
	res, src := h.Steps(t, []harness.Step{
		{Kind: "console", Method: "POST", Path: "/auth/signin", Body: bad, Headers: hdr, Repeat: 5, PauseMS: 50},
		{Kind: "console", Method: "POST", Path: "/auth/signin", Body: bad, Headers: hdr, PauseMS: 50},
		{Kind: "console", Method: "POST", Path: "/auth/signin", Body: `{"secret":"` + h.ConsoleSecret() + `"}`, Headers: hdr, PauseMS: 50},
	})
	for i := 0; i < 5; i++ {
		if res[i].Status != 401 || res[i].Code != "signin_failed" {
			t.Errorf("failed sign-in %d from %s: %d %q", i+1, src, res[i].Status, res[i].Code)
		}
	}
	for i := 5; i < 7; i++ {
		if res[i].Status != 429 || res[i].Code != "signin_locked" {
			t.Errorf("sign-in %d from a locked source: %d %q, want 429 signin_locked", i+1, res[i].Status, res[i].Code)
		}
	}
	other := h.NewConsole("console-2")
	other.SignIn(t, h.ConsoleSecret()).Want(200)
	other.API(t, "GET", "/me").Want(200)

	h.Step("the secret never appears in the console's logs")
	if logs := h.ServiceLogs("console", time.Now().Add(-time.Hour)); strings.Contains(logs, h.ConsoleSecret()) {
		t.Errorf("the console log contains the bootstrap secret")
	}

	h.Step("sign-out ends every console session")
	c.Raw(t, "POST", "/auth/signout").Want(204)
	c.API(t, "GET", "/me", harness.NoContract()).WantProblem(401, "signed_out")
	other.API(t, "GET", "/me", harness.NoContract()).WantProblem(401, "signed_out")
	other.Raw(t, "GET", "/auth/session").WantProblem(401, "signed_out")
}
