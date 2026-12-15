package console

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"golang.org/x/oauth2"
)

// Local discovery, token exchange and key distribution. No external identity
// provider, test-only bypass for signature verification, or production secret.
func TestNamedOperator(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must(t, err)
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, nil)
	must(t, err)
	mux := http.NewServeMux()
	idp := httptest.NewTLSServer(mux)
	defer idp.Close()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]string{"issuer": idp.URL, "authorization_endpoint": idp.URL + "/authorize", "token_endpoint": idp.URL + "/token", "jwks_uri": idp.URL + "/keys"})
	})
	mux.HandleFunc("/keys", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, Use: "sig", Algorithm: "ES256"}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		client, secret, ok := r.BasicAuth()
		code := strings.Split(r.FormValue("code"), ".")
		if !ok || client != "console" || secret != "test-secret" || len(code) != 3 || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != code[1] {
			t.Error("invalid token exchange")
			w.WriteHeader(400)
			return
		}
		now := time.Now().Unix()
		claims := map[string]any{"iss": idp.URL, "aud": "console", "sub": "123", "nonce": code[0], "iat": now, "exp": now + 60, "auth_time": now, "acr": "passkey-mfa"}
		switch code[2] {
		case "weak":
			claims["acr"] = "password"
		case "unknown":
			claims["sub"] = "unlisted"
		case "stale":
			claims["auth_time"] = now - 600
		case "nonce":
			claims["nonce"] = "invalid"
		case "issuer":
			claims["iss"] = "https://other.invalid"
		case "audience":
			claims["aud"] = "other"
		case "expired":
			claims["exp"] = now - 10
		case "azp":
			claims["azp"] = "other"
		}
		b, _ := json.Marshal(claims)
		signed, err := signer.Sign(b)
		if err != nil {
			t.Error(err)
			return
		}
		raw, err := signed.CompactSerialize()
		if err != nil {
			t.Error(err)
			return
		}
		if code[2] == "signature" {
			raw += "bad"
		}
		writeJSON(w, 200, map[string]string{"token_type": "Bearer", "access_token": "unused", "id_token": raw})
	})
	cfg := providerConfig{Issuer: idp.URL, ClientID: "console", ClientSecret: "test-secret", ACR: "passkey-mfa", Operators: map[string]string{"123": "alice"}}
	path := filepath.Join(t.TempDir(), "oidc.json")
	data, _ := json.Marshal(cfg)
	must(t, os.WriteFile(path, data, 0600))
	e := newEnv(t, func(c *Config) {
		c.Secret = Secret{}
		c.OIDCConfig = path
		c.oidcTransport = idp.Client().Transport
		// Exercise every independent signed-claim failure from a single browser.
		c.Limiter.FreeFailures = 12
	})
	if e.s.sessions.Config().Absolute != time.Hour {
		t.Fatal("named session lifetime")
	}
	if r, _ := e.req("POST", "/auth/signin", `{"secret":"`+testSecret+`"}`, nil, nil); r.StatusCode != 404 {
		t.Fatal("bootstrap route still enabled")
	}
	if r, _ := e.req("GET", "/auth/session", "", nil, nil); r.Header.Get("X-Console-Auth") != "oidc" {
		t.Fatal("missing sign-in method")
	}
	if r, _ := e.req("POST", "/auth/login", "", nil, map[string]string{"Origin": "https://evil.invalid"}); r.StatusCode != 403 {
		t.Fatal("login CSRF")
	}
	for _, scenario := range []string{"weak", "unknown", "stale", "nonce", "issuer", "audience", "expired", "azp", "signature", "valid"} {
		r, b := e.req("POST", "/auth/login", "", nil, nil)
		var v struct{ Redirect string }
		must(t, json.Unmarshal(b, &v))
		u, err := url.Parse(v.Redirect)
		must(t, err)
		q := u.Query()
		if u.String() == "" || q.Get("acr_values") != cfg.ACR || q.Get("max_age") != "0" || q.Get("redirect_uri") != e.origin+"/auth/callback" || q.Get("code_challenge_method") != "S256" {
			t.Fatal("bad authorization request")
		}
		cookie := r.Cookies()[0]
		if !cookie.HttpOnly || !cookie.Secure || cookie.SameSite != http.SameSiteLaxMode {
			t.Fatal("bad flow cookie")
		}
		headers := map[string]string{"Cookie": flowCookie + "=" + cookie.Value, "Sec-Fetch-Site": "cross-site"}
		callback := "/auth/callback?code=" + q.Get("nonce") + "." + q.Get("code_challenge") + "." + scenario + "&state=" + q.Get("state")
		if resp, _ := e.req("GET", callback+"bad", "", nil, headers); resp.StatusCode != 403 {
			t.Fatal("state mismatch accepted")
		}
		resp, _ := e.req("GET", callback, "", nil, headers)
		if replay, _ := e.req("GET", callback, "", nil, headers); replay.StatusCode != 403 {
			t.Fatal("callback replay accepted")
		}
		if scenario != "valid" {
			if resp.StatusCode != 401 || e.s.sessions.Count() != 0 {
				t.Fatalf("%s: %d", scenario, resp.StatusCode)
			}
			continue
		}
		if resp.StatusCode != 303 || resp.Header.Get("Location") != "/" {
			t.Fatalf("callback %d", resp.StatusCode)
		}
		a := &auth{}
		for _, c := range resp.Cookies() {
			if c.Name == CookieName {
				a.cookie = c.Value
			}
		}
		_, b = e.req("GET", "/auth/session", "", a, nil)
		var info sessionInfo
		must(t, json.Unmarshal(b, &info))
		if info.Operator != "alice" {
			t.Fatalf("operator %q", info.Operator)
		}
		a.csrf, a.tag = info.CSRFToken, info.SessionTag
		e.req("GET", "/api/admin/status", "", a, map[string]string{"X-Neptone-Console-Operator": "forged"})
		if e.api.last(t).Header.Get("X-Neptone-Console-Operator") != "alice" {
			t.Fatal("wrong upstream actor")
		}
		checkRevocation(t, e, a)
	}
	// Hold all exchange slots. No authorization code may reach the issuer.
	for {
		release, ok := e.s.limiter.Slot()
		if !ok {
			break
		}
		defer release()
	}
	response, body := e.req("POST", "/auth/login", "", nil, nil)
	var redirect struct{ Redirect string }
	must(t, json.Unmarshal(body, &redirect))
	loc, err := url.Parse(redirect.Redirect)
	must(t, err)
	cb := "/auth/callback?code=disposable&state=" + loc.Query().Get("state")
	headers := map[string]string{"Cookie": flowCookie + "=" + response.Cookies()[0].Value}
	if r, _ := e.req("GET", cb, "", nil, headers); r.StatusCode != 429 || r.Header.Get("Retry-After") == "" {
		t.Fatalf("busy callback %d", r.StatusCode)
	}
	if r, _ := e.req("GET", cb, "", nil, headers); r.StatusCode != 403 {
		t.Fatal("busy flow reused")
	}
	if strings.Contains(e.logText(), "test-secret") || strings.Contains(e.logText(), "?code=") {
		t.Fatal("credentials in logs")
	}
}

func checkRevocation(t *testing.T, e *env, a *auth) {
	t.Helper()
	ownID, own := e.s.sessions.create(e.clock.Now(), "alice")
	otherID, other := e.s.sessions.create(e.clock.Now(), "bob")
	r, b := e.req("GET", "/auth/sessions", "", a, nil)
	if r.StatusCode != 200 || !strings.Contains(string(b), own.Tag) || strings.Contains(string(b), other.Tag) || strings.Contains(string(b), own.CSRF) {
		t.Fatal("session visibility")
	}
	post := func(tag string, headers map[string]string) int {
		r, _ := e.req("POST", "/auth/sessions", `{"tag":"`+tag+`"}`, a, headers)
		return r.StatusCode
	}
	if post(own.Tag, map[string]string{CSRFHeader: "-"}) != 403 || post(other.Tag, nil) != 404 || post(own.Tag, nil) != 204 {
		t.Fatal("revocation checks")
	}
	if _, ok := e.s.sessions.Lookup(ownID, e.clock.Now(), false); ok {
		t.Fatal("revoked session active")
	}
	if r, _ := e.req("POST", "/auth/signout", "", a, nil); r.StatusCode != 204 {
		t.Fatal("signout")
	}
	if _, ok := e.s.sessions.Lookup(otherID, e.clock.Now(), false); !ok || e.s.sessions.Count() != 1 {
		t.Fatal("signout scope")
	}
}

func TestFlowExpiry(t *testing.T) {
	n := &namedAccess{flows: map[string]loginFlow{}}
	now := time.Now()
	key, _ := n.begin(now, "test")
	if _, ok := n.pop(key, n.flows[key].state, now.Add(flowTTL)); ok {
		t.Fatal("expired login accepted")
	}
}

func TestNamedFlowBudget(t *testing.T) {
	n := &namedAccess{flows: map[string]loginFlow{}}
	now := time.Now()
	source := loginSource("2001:db8:3:4::1")
	for range maxPendingPerSource {
		if key, _ := n.begin(now, source); key == "" {
			t.Fatal("unexpected refusal")
		}
	}
	if key, _ := n.begin(now, loginSource("2001:db8:3:4::2")); key != "" {
		t.Fatal("accepted excess flow in one prefix")
	}
	if key, _ := n.begin(now, loginSource("2001:db8:3:5::1")); key == "" {
		t.Fatal("independent source blocked")
	}
	if key, _ := n.begin(now.Add(flowTTL), source); key == "" || len(n.flows) != 1 {
		t.Fatal("expired capacity not recovered")
	}
	if loginSource("::ffff:192.0.2.9") != loginSource("192.0.2.9") {
		t.Fatal("alias has independent budget")
	}
}

func TestNamedAccessFailClosed(t *testing.T) {
	origins, _ := ParseOrigins("https://console.test")
	secret, err := NewSecret([]byte(testSecret))
	must(t, err)
	path := filepath.Join(t.TempDir(), "oidc.json")
	if _, err := New(Config{Origins: origins, OIDCConfig: path, Secret: secret}); err == nil || !strings.Contains(err.Error(), "either") {
		t.Fatal("mixed auth modes")
	}
	if _, err := New(Config{Origins: origins, OIDCConfig: path}); err == nil {
		t.Fatal("missing OIDC file")
	}
	for _, bad := range []string{
		`{"issuer":"http://localhost","client_id":"c","client_secret":"s","acr":"mfa","operators":{"123":"alice"}}`,
		`{"issuer":"https://localhost","client_id":"c","client_secret":"s","operators":{"123":"alice"}}`,
		`{"issuer":"https://localhost","client_id":"c","client_secret":"s","acr":"mfa","operators":{"123":"alice","456":"alice"}}`,
	} {
		must(t, os.WriteFile(path, []byte(bad), 0600))
		if _, err := New(Config{Origins: origins, OIDCConfig: path}); err == nil || err.Error() != "invalid OIDC configuration" {
			t.Fatalf("invalid OIDC config: %v", err)
		}
	}
}
