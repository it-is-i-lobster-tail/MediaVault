package auth

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth/authdb"
)

// Error codes put in the client redirect's error= parameter. Details are
// logged, never sent.
const (
	RedirectErrAccessDenied = "access_denied"
	RedirectErrServer       = "server_error"
	RedirectErrUnavailable  = "temporarily_unavailable"
)

// discoveryRetry stops a down issuer from being hammered by every start
// request; callers in the meantime get ErrUnavailable.
const discoveryRetry = 5 * time.Second

// StartParams is what a client sends to begin a sign-in.
type StartParams struct {
	// RedirectURI is the client's own URI; it must be on Config.Redirects.
	RedirectURI string
	// State is opaque client state echoed back on the redirect.
	State string
	// CodeChallenge is the client's PKCE S256 challenge.
	CodeChallenge       string
	CodeChallengeMethod string // must be "S256"
	DeviceName          string
	DevicePlatform      string // ios | ipados | macos | tvos | cli | other
	AppVersion          string
	// DeviceID is the client's existing device id, if any. It is reused
	// (and its session replaced) only if it belongs to the user who signs in.
	DeviceID string
}

// CheckIssuer runs OIDC discovery now if it has not succeeded yet. Useful
// for a readiness log line at boot; failure is not fatal.
func (s *Service) CheckIssuer(ctx context.Context) error {
	_, err := s.providerFor(ctx)
	return err
}

func (s *Service) providerFor(ctx context.Context) (*oidc.Provider, error) {
	if s.cfg.Issuer == "" {
		return nil, ErrOIDCDisabled
	}
	s.oidcMu.Lock()
	defer s.oidcMu.Unlock()
	if s.provider != nil {
		return s.provider, nil
	}
	now := s.now()
	if !s.lastAttempt.IsZero() && now.Sub(s.lastAttempt) < discoveryRetry {
		return nil, fmt.Errorf("%w: issuer discovery failed recently: %v", ErrUnavailable, s.lastAttemptE)
	}
	s.lastAttempt = now
	dctx, cancel := context.WithTimeout(oidc.ClientContext(ctx, s.http), 10*time.Second)
	defer cancel()
	p, err := oidc.NewProvider(dctx, s.cfg.Issuer)
	if err != nil {
		s.lastAttemptE = err
		s.log.WarnContext(ctx, "auth: oidc discovery failed; will retry", "issuer", s.cfg.Issuer, "error", err)
		return nil, fmt.Errorf("%w: issuer discovery: %v", ErrUnavailable, err)
	}
	s.provider = p
	s.log.InfoContext(ctx, "auth: oidc issuer discovered", "issuer", s.cfg.Issuer)
	return p, nil
}

func (s *Service) oauthConfig(p *oidc.Provider) *oauth2.Config {
	scopes := []string{oidc.ScopeOpenID, "profile", "email"}
	for _, sc := range s.cfg.Scopes {
		if sc != "" && sc != oidc.ScopeOpenID && sc != "profile" && sc != "email" {
			scopes = append(scopes, sc)
		}
	}
	return &oauth2.Config{
		ClientID:     s.cfg.ClientID,
		ClientSecret: s.cfg.ClientSecret,
		Endpoint:     p.Endpoint(),
		RedirectURL:  s.cfg.CallbackURL,
		Scopes:       scopes,
	}
}

// OIDCStart validates the client's request, records the flow and returns the
// issuer's authorization URL for the client to open.
func (s *Service) OIDCStart(ctx context.Context, sp StartParams) (string, error) {
	if s.cfg.Issuer == "" {
		return "", ErrOIDCDisabled
	}
	if !s.RedirectAllowed(sp.RedirectURI) {
		return "", ErrRedirectNotAllowed
	}
	if sp.CodeChallengeMethod != "S256" || !validChallenge(sp.CodeChallenge) {
		return "", fmt.Errorf("%w: code_challenge must be an S256 challenge", ErrInvalid)
	}
	if len(sp.State) > 512 {
		return "", fmt.Errorf("%w: state too long", ErrInvalid)
	}
	dp := DeviceParams{Name: sp.DeviceName, Platform: sp.DevicePlatform, AppVersion: sp.AppVersion, DeviceID: sp.DeviceID}
	if err := dp.clean(); err != nil {
		return "", err
	}
	sp.DeviceName = dp.Name
	p, err := s.providerFor(ctx)
	if err != nil {
		return "", err
	}
	state, stateHash := newToken()
	nonce, _ := newToken()
	verifier := oauth2.GenerateVerifier()
	now := s.nowMS()
	if err := s.tx(ctx, func(q *authdb.Queries) error { return q.PurgeExpiredFlows(ctx, now) }); err != nil {
		s.log.WarnContext(ctx, "auth: purge expired oidc flows", "error", err)
	}
	if err := s.purgeExpiredSessions(ctx, now); err != nil {
		s.log.WarnContext(ctx, "auth: purge expired sessions", "error", err)
	}
	if err := s.tx(ctx, func(q *authdb.Queries) error {
		return q.InsertFlow(ctx, authdb.InsertFlowParams{
			StateHash: stateHash, Nonce: nonce, IdpVerifier: verifier,
			ClientRedirect: sp.RedirectURI, ClientState: sp.State, ClientChallenge: sp.CodeChallenge,
			DeviceName: sp.DeviceName, DevicePlatform: sp.DevicePlatform, AppVersion: sp.AppVersion,
			DeviceID: sp.DeviceID, ExpiresAt: now + FlowTTL.Milliseconds(),
		})
	}); err != nil {
		return "", fmt.Errorf("auth: record oidc flow: %w", err)
	}
	return s.oauthConfig(p).AuthCodeURL(state, oidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), nil
}

// OIDCCallback handles the issuer's redirect to MediaVault. It returns the URL to
// redirect the browser to: the client's redirect URI carrying either code=
// and state=, or error= and state=. A non-nil error with an empty URL means
// the state was unknown, used or expired (ErrBadFlowState) and there is no
// client to send the browser to.
func (s *Service) OIDCCallback(ctx context.Context, state, code, errParam string) (string, error) {
	if !wellFormedToken(state) {
		return "", ErrBadFlowState
	}
	var f authdb.OidcFlow
	err := s.tx(ctx, func(q *authdb.Queries) (err error) {
		f, err = q.TakeFlowByState(ctx, hashToken(state))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrBadFlowState
	}
	if err != nil {
		return "", fmt.Errorf("auth: load oidc flow: %w", err)
	}
	if f.ExpiresAt <= s.nowMS() {
		return "", ErrBadFlowState
	}
	fail := func(code string, why string, err error) (string, error) {
		s.log.WarnContext(ctx, "auth: oidc sign-in failed", "reason", why, "error", err)
		return clientRedirect(f.ClientRedirect, url.Values{"error": {code}, "state": {f.ClientState}}), nil
	}
	if errParam != "" {
		return fail(redirectErrFor(errParam), "issuer returned error", errors.New(truncate(errParam, maxIDInMessage)))
	}
	if code == "" {
		return fail(RedirectErrServer, "callback without code", nil)
	}
	p, err := s.providerFor(ctx)
	if err != nil {
		return fail(RedirectErrUnavailable, "issuer unavailable", err)
	}
	octx := oidc.ClientContext(ctx, s.http)
	tok, err := s.oauthConfig(p).Exchange(octx, code, oauth2.VerifierOption(f.IdpVerifier))
	if err != nil {
		return fail(RedirectErrServer, "code exchange", err)
	}
	raw, _ := tok.Extra("id_token").(string)
	if raw == "" {
		return fail(RedirectErrServer, "no id_token in token response", nil)
	}
	idt, err := p.Verifier(&oidc.Config{ClientID: s.cfg.ClientID, Now: s.now}).Verify(octx, raw)
	if err != nil {
		return fail(RedirectErrServer, "id token verification", err)
	}
	if subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(f.Nonce)) != 1 {
		return fail(RedirectErrServer, "nonce mismatch", nil)
	}
	// Accounts are keyed by (issuer, subject): a blank one would merge every
	// such token into one account.
	if strings.TrimSpace(idt.Issuer) == "" {
		return fail(RedirectErrServer, "id token has an empty issuer", nil)
	}
	if !validSubject(idt.Subject) {
		return fail(RedirectErrServer, "id token subject is empty or longer than 255 bytes",
			fmt.Errorf("subject length %d", len(idt.Subject)))
	}
	var claims map[string]json.RawMessage
	if err := idt.Claims(&claims); err != nil {
		return fail(RedirectErrServer, "id token claims", err)
	}
	id := parseIdentity(idt.Subject, claims, s.cfg.GroupsClaim)

	userID, err := s.signInUser(ctx, idt.Issuer, id)
	if err != nil {
		if errors.Is(err, ErrForbidden) {
			return fail(RedirectErrAccessDenied, err.Error(), nil)
		}
		return fail(RedirectErrServer, "find or create user", err)
	}

	loginCode, loginHash := newToken()
	_, rowKey := newToken()
	if err := s.tx(ctx, func(q *authdb.Queries) error {
		return q.InsertLoginCode(ctx, authdb.InsertLoginCodeParams{
			StateHash: rowKey, ClientRedirect: f.ClientRedirect, ClientState: f.ClientState,
			ClientChallenge: f.ClientChallenge, DeviceName: f.DeviceName, DevicePlatform: f.DevicePlatform,
			AppVersion: f.AppVersion, DeviceID: f.DeviceID, LoginCodeHash: loginHash,
			UserID: sql.NullString{String: userID, Valid: true}, ExpiresAt: s.nowMS() + LoginCodeTTL.Milliseconds(),
		})
	}); err != nil {
		return fail(RedirectErrServer, "record login code", err)
	}
	return clientRedirect(f.ClientRedirect, url.Values{"code": {loginCode}, "state": {f.ClientState}}), nil
}

// OIDCExchange redeems a login code with the client's PKCE verifier and
// starts a session on the client's device. The code is single use: a wrong
// verifier burns it.
func (s *Service) OIDCExchange(ctx context.Context, loginCode, codeVerifier, ip string) (TokenSet, error) {
	if !wellFormedToken(loginCode) || !validVerifier(codeVerifier) {
		return TokenSet{}, ErrBadLoginCode
	}
	// Deleted outside the session transaction so that a failed attempt
	// still burns the code.
	var f authdb.OidcFlow
	err := s.tx(ctx, func(q *authdb.Queries) (err error) {
		f, err = q.TakeFlowByLoginCode(ctx, hashToken(loginCode))
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return TokenSet{}, ErrBadLoginCode
	}
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: load login code: %w", err)
	}
	if f.ExpiresAt <= s.nowMS() || !f.UserID.Valid {
		return TokenSet{}, ErrBadLoginCode
	}
	sum := sha256.Sum256([]byte(codeVerifier))
	want := base64.RawURLEncoding.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(want), []byte(f.ClientChallenge)) != 1 {
		return TokenSet{}, ErrBadLoginCode
	}
	var (
		ts       TokenSet
		replaced []ended
		after    []func()
	)
	err = s.txq(ctx, func(q *authdb.Queries, tx *sql.Tx) error {
		u, err := q.GetUser(ctx, f.UserID.String)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrBadLoginCode
		}
		if err != nil {
			return err
		}
		if u.Disabled != 0 {
			return ErrBadLoginCode
		}
		ts, replaced, after, err = s.startSession(ctx, q, tx, u.ID, DeviceParams{
			Name: f.DeviceName, Platform: f.DevicePlatform, AppVersion: f.AppVersion, DeviceID: f.DeviceID,
		}, ip, SignInOIDC)
		return err
	})
	if errors.Is(err, ErrBadLoginCode) {
		return TokenSet{}, err
	}
	if err != nil {
		return TokenSet{}, fmt.Errorf("auth: exchange: %w", err)
	}
	s.finish(after, replaced...)
	return ts, nil
}

type identity struct {
	subject string
	name    string
	groups  []string
	// hasGroups is whether the token carried a readable groups claim. An
	// issuer that leaves the claim out (Keycloak without a groups mapper
	// on the ID token) says nothing about membership.
	hasGroups bool
}

// groupsClaimWarnInterval spaces the warning about ID tokens without the
// groups claim: every OIDC sign-in would repeat it.
const groupsClaimWarnInterval = time.Hour

func parseIdentity(sub string, c map[string]json.RawMessage, groupsClaim string) identity {
	id := identity{subject: sub}
	str := func(k string) string {
		var v string
		if raw, ok := c[k]; ok {
			_ = json.Unmarshal(raw, &v)
		}
		return strings.TrimSpace(v)
	}
	id.name = str("name")
	if id.name == "" {
		id.name = str("preferred_username")
	}
	// The issuer's text becomes a display name shown in lists and on
	// terminals: control and format characters are dropped.
	id.name = truncate(strings.TrimSpace(stripText(id.name)), 128)
	if id.name == "" {
		id.name = "User"
	}
	// null says no more than a missing claim. Group names are compared
	// exactly in both shapes, so a single string is not trimmed.
	if raw, ok := c[groupsClaim]; ok && strings.TrimSpace(string(raw)) != "null" {
		var (
			list []string
			one  string
		)
		switch {
		case json.Unmarshal(raw, &list) == nil:
			id.groups, id.hasGroups = list, true
		case json.Unmarshal(raw, &one) == nil && one != "":
			id.groups, id.hasGroups = []string{one}, true
		}
	}
	return id
}

// signInUser finds or creates the user linked to (issuer, subject) and
// applies the admin-group rule. Returns ErrForbidden for refused sign-ins.
func (s *Service) signInUser(ctx context.Context, issuer string, id identity) (string, error) {
	isMember := false
	for _, g := range id.groups {
		// Keycloak's group mapper writes the full path ("/admins") unless
		// told otherwise; a top-level group matches either spelling.
		if s.cfg.AdminGroup != "" && (g == s.cfg.AdminGroup || g == "/"+s.cfg.AdminGroup) {
			isMember = true
		}
	}
	// Without the claim the token says nothing about membership: admin
	// status stays as it is (a new user starts without it).
	syncAdmin := s.cfg.AdminGroup != "" && id.hasGroups
	if s.cfg.AdminGroup != "" && !id.hasGroups && s.groupsWarn.Allow("groups") == nil {
		s.log.WarnContext(ctx, "auth: an ID token has no groups claim, so admin status was left unchanged; "+
			"check MEDIAVAULT_OIDC_GROUPS_CLAIM and that the issuer adds the claim to the ID token",
			"groups_claim", s.cfg.GroupsClaim)
	}
	var userID string
	err := s.tx(ctx, func(q *authdb.Queries) error {
		now := s.nowMS()
		uid, err := q.GetOIDCLink(ctx, authdb.GetOIDCLinkParams{Issuer: issuer, Subject: id.subject})
		switch {
		case err == nil:
			u, err := q.GetUser(ctx, uid)
			if err != nil {
				return err
			}
			if u.Disabled != 0 {
				return fmt.Errorf("%w: user disabled", ErrForbidden)
			}
			userID = uid
			if !syncAdmin || (u.IsAdmin != 0) == isMember {
				return nil
			}
			if !isMember {
				// The issuer decides, except that a sign-in never leaves
				// the instance without an admin (UpdateUser refuses the
				// same with ErrLastAdmin).
				n, err := q.CountActiveAdmins(ctx)
				if err != nil {
					return err
				}
				if n <= 1 {
					s.log.WarnContext(ctx, "auth: user left the admin group but is the last admin; keeping admin", "user_id", uid)
					return nil
				}
			}
			return q.SetUserAdmin(ctx, authdb.SetUserAdminParams{IsAdmin: b2i(isMember), UpdatedAt: now, ID: uid})
		case !errors.Is(err, sql.ErrNoRows):
			return err
		}
		if !s.cfg.AutoProvision {
			return fmt.Errorf("%w: unknown subject and auto-provisioning is off", ErrForbidden)
		}
		// The issuer's email claim is not copied: an address on a user is a
		// sign-in address (email codes), and only an admin sets one, for
		// accounts without an OIDC identity. The issuer stays in charge of
		// how its users sign in.
		userID = db.NewID()
		if err := q.InsertUser(ctx, authdb.InsertUserParams{
			ID: userID, DisplayName: id.name, IsAdmin: b2i(isMember), MayDownload: 1,
			CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return q.InsertOIDCLink(ctx, authdb.InsertOIDCLinkParams{Issuer: issuer, Subject: id.subject, UserID: userID, CreatedAt: now})
	})
	if err != nil {
		return "", err
	}
	return userID, nil
}

// RedirectAllowed reports whether uri may receive login codes: an exact
// match with Config.Redirects, or, for the loopback entries
// http://127.0.0.1/callback and http://[::1]/callback, the same URI with any
// port. Non-canonical spellings are refused before matching: a fragment or
// any '#', an empty query marker ("?" with nothing after it), userinfo, and
// for the loopback rule a scheme not written "http", a zero-padded or
// out-of-range port.
func (s *Service) RedirectAllowed(uri string) bool {
	if uri == "" || len(uri) > 2048 || strings.Contains(uri, "#") {
		return false
	}
	u, err := url.Parse(uri)
	if err != nil || u.ForceQuery || u.User != nil {
		return false
	}
	for _, r := range s.cfg.Redirects {
		if uri == r {
			return true
		}
	}
	if !strings.HasPrefix(uri, "http://") || u.RawQuery != "" || u.Opaque != "" {
		return false
	}
	host, port := u.Hostname(), u.Port()
	if host != "127.0.0.1" && host != "::1" {
		return false
	}
	if port != "" && !canonicalPort(port) {
		return false
	}
	bare := "http://" + u.Host
	if port != "" {
		bare = strings.TrimSuffix(bare, ":"+port)
	}
	bare += u.EscapedPath()
	for _, r := range s.cfg.Redirects {
		if (r == "http://127.0.0.1/callback" || r == "http://[::1]/callback") && bare == r {
			return true
		}
	}
	return false
}

// canonicalPort accepts 1-65535 written in decimal without leading zeros.
func canonicalPort(p string) bool {
	if p == "" || p[0] == '0' || len(p) > 5 {
		return false
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

func validRedirectEntry(r string) bool {
	if strings.Contains(r, "#") {
		return false
	}
	u, err := url.Parse(r)
	return err == nil && u.Scheme != "" && !u.ForceQuery && u.User == nil && (u.Host != "" || u.Opaque != "" || u.Path != "")
}

// redirectErrFor maps the issuer's error= parameter onto the codes sent to
// the client; anything unrecognised is a server error.
func redirectErrFor(idpErr string) string {
	switch idpErr {
	case "access_denied":
		return RedirectErrAccessDenied
	case "temporarily_unavailable", "server_error":
		return RedirectErrUnavailable
	default:
		return RedirectErrServer
	}
}

func clientRedirect(base string, add url.Values) string {
	u, err := url.Parse(base)
	if err != nil { // validated at start; cannot happen
		return base
	}
	q := u.Query()
	for k, vs := range add {
		if k == "state" && vs[0] == "" {
			continue
		}
		q[k] = vs
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func validChallenge(c string) bool {
	if len(c) != 43 {
		return false
	}
	b, err := base64.RawURLEncoding.DecodeString(c)
	return err == nil && len(b) == 32
}

// validVerifier checks RFC 7636's verifier syntax: 43-128 unreserved chars.
func validVerifier(v string) bool {
	if len(v) < 43 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~') {
			return false
		}
	}
	return true
}

// maxIDInMessage bounds caller-supplied text (ids, issuer errors) quoted in
// error messages and logs.
const maxIDInMessage = 64

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && n < len(s) && s[n]&0xc0 == 0x80 {
		n--
	}
	return s[:n]
}
