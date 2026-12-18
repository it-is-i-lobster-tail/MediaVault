package ctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// profile is what mediavaultctl remembers between runs. The file holds tokens, so
// it is 0600 in a 0700 directory and never printed.
type profile struct {
	Server           string `json:"server"`
	AccessToken      string `json:"access_token,omitempty"`
	AccessExpiresAt  int64  `json:"access_expires_at,omitempty"`
	RefreshToken     string `json:"refresh_token,omitempty"`
	RefreshExpiresAt int64  `json:"refresh_expires_at,omitempty"`
	UserID           string `json:"user_id,omitempty"`
	UserName         string `json:"user_name,omitempty"`
	DeviceID         string `json:"device_id,omitempty"`
}

const (
	refreshSkew    = 60 * time.Second
	lockStaleAfter = 30 * time.Second
)

type store struct{ path string }

// validProfile reports whether name may name a profile: 1-64 of
// A-Z a-z 0-9 . _ -, starting with a letter or digit, and not ending in
// ".passkey" in any case (profile P keeps its key in P.passkey.json, so a
// profile named "P.passkey" would read, overwrite and delete P's key; the
// check ignores case because macOS and Windows file names do).
func validProfile(name string) bool {
	if name == "" || len(name) > 64 || strings.HasSuffix(strings.ToLower(name), ".passkey") {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '_' || r == '-'):
		default:
			return false
		}
	}
	return true
}

func (c *cmdCtx) store() (*store, error) {
	if !validProfile(c.g.profile) {
		return nil, usagef("invalid profile name %q: use 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit and not ending in .passkey", c.g.profile)
	}
	dir := c.env.ConfigDir
	if dir == "" {
		d, err := configDir(c.env.Getenv)
		if err != nil {
			return nil, err
		}
		dir = d
	}
	return &store{path: filepath.Join(dir, "mediavaultctl", c.g.profile+".json")}, nil
}

// configDir is where profiles live. An absolute XDG_CONFIG_HOME wins on every
// platform: os.UserConfigDir honours it only on Unix other than macOS, and a
// command-line tool that ignores it on a Mac surprises the people (and the
// scripts) that set it to keep tokens out of ~/Library.
func configDir(getenv func(string) string) (string, error) {
	if x := getenv("XDG_CONFIG_HOME"); x != "" && filepath.IsAbs(x) {
		return x, nil
	}
	d, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("config dir: %w", err)
	}
	return d, nil
}

func (s *store) load() (*profile, error) {
	b, err := os.ReadFile(s.path)
	if errors.Is(err, fs.ErrNotExist) {
		return &profile{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read profile: %w", err)
	}
	var p profile
	if err := json.Unmarshal(b, &p); err != nil {
		return nil, fmt.Errorf("read profile %s: %w", s.path, err)
	}
	return &p, nil
}

// save writes the profile atomically: a crash leaves the old or the new file,
// never a torn one (losing a rotated refresh token would end the session).
func (s *store) save(p *profile) error {
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := writeFileAtomic(s.path, b); err != nil {
		return fmt.Errorf("save profile: %w", err)
	}
	return nil
}

// writeFileAtomic writes b to path as a 0600 file in a 0700 directory,
// through a temporary file renamed into place.
func writeFileAtomic(path string, b []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".profile-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// lock takes an advisory lock so that two mediavaultctl processes do not both
// present the same refresh token (the second would revoke the session).
func (s *store) lock(ctx context.Context) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return nil, err
	}
	lp := s.path + ".lock"
	deadline := time.Now().Add(lockStaleAfter + 5*time.Second)
	for {
		f, err := os.OpenFile(lp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			fmt.Fprintf(f, "%d\n", os.Getpid())
			f.Close()
			return func() { os.Remove(lp) }, nil
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, fmt.Errorf("lock profile: %w", err)
		}
		if st, err := os.Stat(lp); err == nil && time.Since(st.ModTime()) > lockStaleAfter {
			os.Remove(lp)
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("lock profile: %s is held", lp)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// session is the HTTP layer under the generated client: it logs, attaches
// the access token, and refreshes it before expiry and once after a 401.
type session struct {
	c     *cmdCtx
	st    *store
	base  string // server base URL, no trailing slash
	mu    sync.Mutex
	prof  *profile
	anon  bool // never send a token
	plain *apigen.ClientWithResponses
	// plainCore is the core API (sign-in, accounts) without a token.
	plainCore *coregen.ClientWithResponses
}

func (c *cmdCtx) serverURL(p *profile) (string, error) {
	s := c.g.server
	if s == "" && p != nil {
		s = p.Server
	}
	if s == "" {
		return "", usagef("no server: use --server URL or MEDIAVAULT_CTL_SERVER")
	}
	s = strings.TrimRight(s, "/")
	if err := checkServerPath(s); err != nil {
		return "", err
	}
	return s, nil
}

// checkServerPath refuses a server URL whose path has a "." or ".." segment
// or an empty one ("//"). Such a base names a different path than it
// spells, so the signed media URLs built on it would never match the play
// session's prefix; it is refused when the profile is loaded or at login,
// not at the first playlist. An unparsable URL is left to the code that
// uses it.
func checkServerPath(base string) error {
	u, err := url.Parse(base)
	if err != nil {
		return nil
	}
	p := strings.TrimSuffix(u.EscapedPath(), "/")
	if p == "" {
		return nil
	}
	for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		dec, err := url.PathUnescape(seg)
		if err != nil {
			dec = seg
		}
		if seg == "" || dec == "." || dec == ".." {
			return usagef("server URL %q: its path must not contain \".\", \"..\" or empty (\"//\") segments", base)
		}
	}
	return nil
}

func (c *cmdCtx) session() (*session, error) {
	if c.sess != nil {
		return c.sess, nil
	}
	st, err := c.store()
	if err != nil {
		return nil, err
	}
	p, err := st.load()
	if err != nil {
		return nil, err
	}
	base, err := c.serverURL(p)
	if err != nil {
		return nil, err
	}
	s := &session{c: c, st: st, base: base, prof: p}
	s.plain, err = apigen.NewClientWithResponses(base+"/api/v1", apigen.WithHTTPClient(logDoer{c: c}))
	if err != nil {
		return nil, err
	}
	s.plainCore, err = coregen.NewClientWithResponses(base+coreBase, coregen.WithHTTPClient(logDoer{c: c}))
	if err != nil {
		return nil, err
	}
	c.sess = s
	return s, nil
}

// client returns the generated client for the signed-in profile.
func (c *cmdCtx) client() (*apigen.ClientWithResponses, error) {
	s, err := c.session()
	if err != nil {
		return nil, err
	}
	return apigen.NewClientWithResponses(s.base+"/api/v1", apigen.WithHTTPClient(s))
}

// coreBase is the core API's path: sign-in, the account and its devices.
const coreBase = "/core/v1"

// coreClient returns the generated core API client for the signed-in
// profile.
func (c *cmdCtx) coreClient() (*coregen.ClientWithResponses, error) {
	s, err := c.session()
	if err != nil {
		return nil, err
	}
	return coregen.NewClientWithResponses(s.base+coreBase, coregen.WithHTTPClient(s))
}

// anonCoreClient returns a core API client that never sends a token.
func (c *cmdCtx) anonCoreClient() (*coregen.ClientWithResponses, error) {
	s, err := c.session()
	if err != nil {
		return nil, err
	}
	return s.plainCore, nil
}

// anonClient returns a client that never sends a token.
func (c *cmdCtx) anonClient() (*apigen.ClientWithResponses, error) {
	s, err := c.session()
	if err != nil {
		return nil, err
	}
	return s.plain, nil
}

// token returns the access token to send, or "" when the profile has none or
// belongs to another server (tokens never go to a server they were not
// issued by).
func (s *session) token() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.anon || s.prof.AccessToken == "" || strings.TrimRight(s.prof.Server, "/") != s.base {
		return ""
	}
	return s.prof.AccessToken
}

// Do implements apigen.HttpRequestDoer.
func (s *session) Do(req *http.Request) (*http.Response, error) {
	return s.doWith(nil, req)
}

// doWith is Do with another HTTP client (nil: the environment's), for
// requests that must outlive the environment client's timeout. Every error
// it returns has the profile's tokens taken out.
func (s *session) doWith(hc *http.Client, req *http.Request) (*http.Response, error) {
	resp, err := s.doAuthed(hc, req)
	if err != nil {
		s.mu.Lock()
		secrets := []string{s.prof.AccessToken, s.prof.RefreshToken}
		s.mu.Unlock()
		return resp, redactError(err, secrets...)
	}
	return resp, nil
}

func (s *session) doAuthed(hc *http.Client, req *http.Request) (*http.Response, error) {
	tok := s.token()
	if tok != "" && time.Until(time.UnixMilli(s.prof.AccessExpiresAt)) < refreshSkew {
		if err := s.refresh(req.Context(), tok); err != nil {
			return nil, err
		}
		tok = s.token()
	}
	resp, err := s.send(hc, req, tok)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || tok == "" {
		return resp, err
	}
	// A passkey the server would not take is a 401 about the passkey, not
	// the token: a refresh would not help, and the ceremony is used up.
	if problemCode(resp) == "passkey_failed" {
		return resp, nil
	}
	if req.Body != nil && req.GetBody == nil {
		return resp, nil // cannot replay
	}
	resp.Body.Close()
	if err := s.refresh(req.Context(), tok); err != nil {
		return nil, err
	}
	return s.send(hc, req, s.token())
}

func (s *session) send(hc *http.Client, req *http.Request, tok string) (*http.Response, error) {
	r := req.Clone(req.Context())
	if req.GetBody != nil {
		b, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		r.Body = b
	}
	if tok != "" {
		r.Header.Set("Authorization", "Bearer "+tok)
	}
	return logDoer{c: s.c, hc: hc}.Do(r)
}

// refresh rotates the tokens unless another process already did. used is
// the access token the caller holds. The new refresh token is on disk before
// refresh returns, so it is persisted before any retried request is sent.
func (s *session) refresh(ctx context.Context, used string) error {
	unlock, err := s.st.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	p, err := s.st.load()
	if err != nil {
		return err
	}
	if p.AccessToken != "" && p.AccessToken != used && time.Until(time.UnixMilli(p.AccessExpiresAt)) > refreshSkew {
		s.setProfile(p)
		return nil
	}
	if p.RefreshToken == "" {
		return authError{"not signed in; run `mediavaultctl login`"}
	}
	r, err := s.plainCore.RefreshTokensWithResponse(ctx, coregen.RefreshRequest{RefreshToken: p.RefreshToken})
	if err := check(r, err); err != nil {
		var pe *ProblemError
		if errors.As(err, &pe) && pe.Status == http.StatusUnauthorized {
			p.AccessToken, p.RefreshToken, p.AccessExpiresAt, p.RefreshExpiresAt = "", "", 0, 0
			_ = s.st.save(p)
			s.setProfile(p)
			return authError{"session expired or revoked; run `mediavaultctl login`"}
		}
		return fmt.Errorf("refresh tokens: %w", err)
	}
	applyTokens(p, r.JSON200)
	if err := s.st.save(p); err != nil {
		return err
	}
	s.setProfile(p)
	return nil
}

func (s *session) setProfile(p *profile) {
	s.mu.Lock()
	s.prof = p
	s.mu.Unlock()
}

func applyTokens(p *profile, t *coregen.TokenSet) {
	p.AccessToken, p.AccessExpiresAt = t.AccessToken, t.AccessExpiresAt
	p.RefreshToken, p.RefreshExpiresAt = t.RefreshToken, t.RefreshExpiresAt
	if t.ServerTime > 0 {
		// Expiry is by the server's clock; keep it by ours so that a skewed
		// local clock neither refreshes constantly nor too late.
		skew := time.Now().UnixMilli() - t.ServerTime
		p.AccessExpiresAt += skew
		p.RefreshExpiresAt += skew
	}
	p.UserID, p.UserName, p.DeviceID = t.User.ID, t.User.DisplayName, t.Device.ID
}

// logDoer sends a request with the environment's client (or hc) and, with
// --verbose, logs method, path, status and duration (never headers, query
// or bodies). The path of a signed media URL carries its signature, so it
// is logged only up to the play session id.
type logDoer struct {
	c  *cmdCtx
	hc *http.Client
}

func (l logDoer) Do(req *http.Request) (*http.Response, error) {
	// A 429 means the request was not processed: wait as told and send it
	// again, a bounded number of times and for a bounded total wait (the
	// scripted checks make requests in bursts that a per-address limiter is
	// right to slow down, but a server that never lets up must not hold a
	// command for long).
	//
	// A 503 `preparing` is the same: the server is building what the
	// request needs (a keyframe index, subtitles) and asks to be asked
	// again; the same bounds apply. So is a 503 `worker_unavailable` for a
	// signed media GET: the worker may be at its transcode cap, which
	// frees as other transcodes stop. Elsewhere it is reported at once.
	var waited time.Duration
	for try := 1; ; try++ {
		resp, err := l.once(req)
		if err != nil || try >= maxRateRetries || (req.Body != nil && req.GetBody == nil) {
			return resp, err
		}
		what := "rate limited"
		switch resp.StatusCode {
		case http.StatusTooManyRequests:
		case http.StatusServiceUnavailable:
			code := problemCode(resp)
			switch {
			case code == "preparing":
				what = "preparing"
			case code == "worker_unavailable" && signedMediaGet(req):
				what = "unavailable (worker busy)"
			default:
				return resp, nil
			}
		default:
			return resp, nil
		}
		wait := retryAfter(resp.Header.Get("Retry-After"))
		if waited+wait > maxRateWait {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
			pe := problemFrom(resp.StatusCode, b).(*ProblemError)
			detail := fmt.Sprintf("still %s after waiting %s in total over %d attempts", what, waited, try)
			if pe.Problem.Detail != nil && *pe.Problem.Detail != "" {
				detail = *pe.Problem.Detail + "; " + detail
			}
			pe.Problem.Detail = &detail
			return nil, pe
		}
		waited += wait
		io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait):
		}
		if req.GetBody != nil {
			b, err := req.GetBody()
			if err != nil {
				return nil, err
			}
			req = req.Clone(req.Context())
			req.Body = b
		}
	}
}

// problemCode returns the code of a problem response, "" if it is none. It
// reads the (small) body and puts it back, so the caller can still read it.
func problemCode(resp *http.Response) string {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(b))
	var p struct {
		Code string `json:"code"`
	}
	if json.Unmarshal(b, &p) != nil {
		return ""
	}
	return p.Code
}

// signedMediaGet reports whether req fetches a signed media URL.
func signedMediaGet(req *http.Request) bool {
	return (req.Method == http.MethodGet || req.Method == http.MethodHead) &&
		(strings.Contains(req.URL.Path, playPrefix) || strings.Contains(req.URL.Path, dlPrefix))
}

// maxRateRetries bounds the attempts of one request answered with 429 (or
// a retried 503), and maxRateWait the total time one request waits for
// Retry-After.
const (
	maxRateRetries = 8
	maxRateWait    = 60 * time.Second
)

// retryAfter reads a Retry-After of delay seconds, clamped to 1-30 s.
func retryAfter(v string) time.Duration {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 {
		n = 1
	}
	return time.Duration(min(n, 30)) * time.Second
}

func (l logDoer) once(req *http.Request) (*http.Response, error) {
	start := time.Now()
	hc := l.hc
	if hc == nil {
		hc = l.c.env.HTTPClient
	}
	// No redirect is ever followed, whatever the method: a request, its
	// body, the Authorization header and a refresh token go to the
	// configured origin or nowhere.
	nc := *hc
	nc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := nc.Do(req)
	if l.c.g.verbose {
		d := time.Since(start).Round(time.Millisecond)
		path := redactPlayPath(req.URL.Path)
		if err != nil {
			fmt.Fprintf(l.c.env.Stderr, "%s %s error %s\n", req.Method, path, d)
		} else {
			fmt.Fprintf(l.c.env.Stderr, "%s %s %d %s\n", req.Method, path, resp.StatusCode, d)
		}
	}
	if err == nil && isRedirect(resp.StatusCode) {
		loc := resp.Header.Get("Location")
		resp.Body.Close()
		return nil, redirectError(req.URL, resp.StatusCode, loc)
	}
	return resp, err
}

// isRedirect reports whether a status asks the client to go elsewhere (304
// Not Modified is an answer, not a redirect).
func isRedirect(status int) bool {
	return status >= 300 && status <= 399 && status != http.StatusNotModified
}

// redirectError names where a redirect pointed by scheme and host only: the
// rest of a Location may carry a signature or other secret.
func redirectError(from *url.URL, status int, loc string) error {
	where := "no Location"
	if u, err := url.Parse(loc); loc != "" && err == nil {
		u = from.ResolveReference(u)
		where = u.Scheme + "://" + u.Host
	} else if loc != "" {
		where = "an unreadable Location"
	}
	return fmt.Errorf("the server answered HTTP %d, a redirect to %s; mediavaultctl does not follow redirects: "+
		"fix the server URL in the profile (sign in again with --server set to the address the API answers on)", status, where)
}

// redactPlayPath hides the signature of a signed media path
// (/api/v1/play/{id}/{token}/... or /api/v1/dl/{id}/{token}/...): it is a
// credential for the play session or download grant.
func redactPlayPath(p string) string {
	prefix := playPrefix
	i := strings.Index(p, prefix)
	if i < 0 {
		prefix = dlPrefix
		i = strings.Index(p, prefix)
	}
	if i < 0 {
		return p
	}
	rest := p[i+len(prefix):]
	id, rest, ok := strings.Cut(rest, "/")
	if !ok {
		return p
	}
	_, res, _ := strings.Cut(rest, "/")
	return p[:i] + prefix + id + "/[token]/" + res
}

// playPathRE matches the signature segment of a signed media path.
var playPathRE = regexp.MustCompile(`(/api/v1/(?:play|dl)/[^/\s"'?#]*/)[^/\s"'?#]+`)

// redactedError carries an error whose text had credentials taken out. It
// unwraps to the original so that errors.Is still sees context errors; its
// own text is the only one mediavaultctl prints.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// redactError returns err with every signed media path's signature and
// every given secret replaced, or err itself when there was nothing to take
// out. A transport error (*url.Error) names the whole URL, signature
// included.
func redactError(err error, secrets ...string) error {
	if err == nil {
		return nil
	}
	msg := playPathRE.ReplaceAllString(err.Error(), "${1}[token]")
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "[redacted]")
		}
	}
	if msg == err.Error() {
		return err
	}
	return &redactedError{msg: msg, err: err}
}
