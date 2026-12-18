// Package oidctest is a fake OIDC issuer for tests: discovery, JWKS, an
// authorize endpoint that signs in a preset identity without any UI, and a
// token endpoint that checks PKCE and returns an RS256 ID token. It is a
// normal (non-test) package so end-to-end tests can import it; production
// code must not.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"time"
)

// Issuer is a running fake issuer. Create it with New and Close it when done.
type Issuer struct {
	// URL is the issuer identifier and base URL.
	URL          string
	ClientID     string
	ClientSecret string

	srv *httptest.Server
	key *rsa.PrivateKey
	kid string

	mu      sync.Mutex
	claims  map[string]any // identity for the next authorize
	denyErr string
	codes   map[string]grant
	// Now is the clock used for iat/exp; defaults to time.Now.
	Now func() time.Time
	// TamperNonce, when set, makes ID tokens carry a wrong nonce.
	TamperNonce bool

	knobs Knobs
}

// Knobs are extra ways to make the issuer misbehave, for negative tests.
type Knobs struct {
	// WrongKey signs ID tokens with a key that is not in the JWKS (the kid
	// still names the published key).
	WrongKey bool
	// AlgNone returns an unsigned ID token with alg "none".
	AlgNone bool
	// Mutate, if set, edits the final ID token claims just before signing
	// (change aud, iss, exp, sub, delete nonce, ...).
	Mutate func(claims map[string]any)
}

// SetKnobs replaces the issuer's misbehaviour settings.
func (is *Issuer) SetKnobs(k Knobs) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.knobs = k
}

type grant struct {
	claims      map[string]any
	nonce       string
	challenge   string
	redirectURI string
}

// New starts a fake issuer with client id "mediavault" and secret "secret", and
// a default identity with subject "user-1".
func New() *Issuer {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	is := &Issuer{
		ClientID: "mediavault", ClientSecret: "secret",
		key: key, kid: "k1", codes: map[string]grant{}, Now: time.Now,
		claims: map[string]any{"sub": "user-1", "name": "Test User", "email": "test@example.com", "email_verified": true},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", is.discovery)
	mux.HandleFunc("GET /jwks", is.jwks)
	mux.HandleFunc("GET /authorize", is.authorize)
	mux.HandleFunc("POST /token", is.token)
	is.srv = httptest.NewServer(mux)
	is.URL = is.srv.URL
	return is
}

// Close stops the server.
func (is *Issuer) Close() { is.srv.Close() }

// Client returns an HTTP client for talking to the issuer.
func (is *Issuer) Client() *http.Client { return is.srv.Client() }

// SetIdentity sets the claims of the identity the next authorize signs in.
// "sub" is required; iss, aud, iat, exp and nonce are filled in.
func (is *Issuer) SetIdentity(claims map[string]any) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.claims = claims
}

// Deny makes the next authorize redirect back with error=code (one shot).
func (is *Issuer) Deny(code string) {
	is.mu.Lock()
	defer is.mu.Unlock()
	is.denyErr = code
}

// Authorize plays the browser: it GETs authURL (the URL MediaVault's OIDCStart
// returned) and returns the redirect target the issuer sent, i.e. MediaVault's
// callback URL with code and state (or error).
func (is *Issuer) Authorize(authURL string) (*url.URL, error) {
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Get(authURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		return nil, fmt.Errorf("oidctest: authorize returned %s", resp.Status)
	}
	return url.Parse(resp.Header.Get("Location"))
}

// PKCE returns a fresh S256 verifier and challenge, as a client would make.
func PKCE() (verifier, challenge string) {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	verifier = base64.RawURLEncoding.EncodeToString(b)
	return verifier, S256(verifier)
}

// S256 returns the PKCE S256 challenge of verifier.
func S256(verifier string) string {
	h := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func (is *Issuer) discovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                is.URL,
		"authorization_endpoint":                is.URL + "/authorize",
		"token_endpoint":                        is.URL + "/token",
		"jwks_uri":                              is.URL + "/jwks",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (is *Issuer) jwks(w http.ResponseWriter, _ *http.Request) {
	pub := is.key.PublicKey
	writeJSON(w, http.StatusOK, map[string]any{"keys": []map[string]any{{
		"kty": "RSA", "alg": "RS256", "use": "sig", "kid": is.kid,
		"n": base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}}})
}

func (is *Issuer) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirect, err := url.Parse(q.Get("redirect_uri"))
	if err != nil || q.Get("client_id") != is.ClientID || q.Get("response_type") != "code" {
		http.Error(w, "bad authorize request", http.StatusBadRequest)
		return
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "pkce required", http.StatusBadRequest)
		return
	}
	is.mu.Lock()
	deny := is.denyErr
	is.denyErr = ""
	claims := is.claims
	out := redirect.Query()
	out.Set("state", q.Get("state"))
	if deny != "" {
		out.Set("error", deny)
	} else {
		code := randString()
		is.codes[code] = grant{claims: claims, nonce: q.Get("nonce"), challenge: q.Get("code_challenge"), redirectURI: q.Get("redirect_uri")}
		out.Set("code", code)
	}
	is.mu.Unlock()
	redirect.RawQuery = out.Encode()
	http.Redirect(w, r, redirect.String(), http.StatusFound)
}

func (is *Issuer) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		tokenError(w, "invalid_request")
		return
	}
	id, secret, ok := r.BasicAuth()
	if !ok {
		id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
	}
	if id != is.ClientID || secret != is.ClientSecret {
		tokenError(w, "invalid_client")
		return
	}
	if r.PostForm.Get("grant_type") != "authorization_code" {
		tokenError(w, "unsupported_grant_type")
		return
	}
	is.mu.Lock()
	g, ok := is.codes[r.PostForm.Get("code")]
	delete(is.codes, r.PostForm.Get("code"))
	tamper := is.TamperNonce
	knobs := is.knobs
	is.mu.Unlock()
	if !ok || g.redirectURI != r.PostForm.Get("redirect_uri") || S256(r.PostForm.Get("code_verifier")) != g.challenge {
		tokenError(w, "invalid_grant")
		return
	}
	now := is.Now()
	claims := map[string]any{}
	for k, v := range g.claims {
		claims[k] = v
	}
	claims["iss"] = is.URL
	claims["aud"] = is.ClientID
	claims["iat"] = now.Unix()
	claims["exp"] = now.Add(5 * time.Minute).Unix()
	claims["nonce"] = g.nonce
	if tamper {
		claims["nonce"] = "tampered"
	}
	if knobs.Mutate != nil {
		knobs.Mutate(claims)
	}
	var idToken string
	var err error
	switch {
	case knobs.AlgNone:
		idToken, err = signNone(claims)
	case knobs.WrongKey:
		other, kerr := rsa.GenerateKey(rand.Reader, 2048)
		if kerr != nil {
			panic(kerr)
		}
		idToken, err = is.signWith(other, claims)
	default:
		idToken, err = is.sign(claims)
	}
	if err != nil {
		tokenError(w, "server_error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": randString(), "token_type": "Bearer", "expires_in": 300, "id_token": idToken,
	})
}

func (is *Issuer) sign(claims map[string]any) (string, error) { return is.signWith(is.key, claims) }

func signNone(claims map[string]any) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "none", "typ": "JWT"})
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body) + ".", nil
}

func (is *Issuer) signWith(key *rsa.PrivateKey, claims map[string]any) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT", "kid": is.kid})
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(body)
	h := sha256.Sum256([]byte(input))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
	if err != nil {
		return "", err
	}
	return input + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func randString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func tokenError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
