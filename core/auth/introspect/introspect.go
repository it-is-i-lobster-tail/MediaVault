// Package introspect lets a service that does not hold the account
// directory check an access token with the one that does: the video
// server answers on a private listener, the audio services ask.
//
// The token goes in a POST body, never a URL. The caller proves itself
// with a shared secret of at least 32 bytes, compared in constant time.
// Answers are cached by the token's SHA-256 for at most CacheFor, so
// signing out or disabling an account takes effect within that time.
package introspect

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// Path is where the answering service serves Handler.
const Path = "/internal/v1/introspect"

// MinSecret is the shortest shared secret either side accepts.
const MinSecret = 32

// CacheFor bounds how long a client trusts an answer.
const CacheFor = 10 * time.Second

// maxEntries bounds the client's cache; past it the cache is emptied,
// which costs only fresh lookups.
const maxEntries = 10000

// ErrUnauthenticated is a token the directory does not accept: unknown,
// revoked or its account disabled.
var ErrUnauthenticated = errors.New("introspect: token not accepted")

// ErrExpired is a known access token past its expiry: the client should
// refresh. It wraps ErrUnauthenticated.
var ErrExpired = fmt.Errorf("%w: expired", ErrUnauthenticated)

// Authenticator is what Handler needs of the account directory.
type Authenticator interface {
	Authenticate(ctx context.Context, accessToken string) (auth.Principal, error)
}

// Answer is a lookup's result. Active is false for a token the
// directory does not accept; then Expired tells a known one past its
// expiry from the rest, and no other field is set.
type Answer struct {
	Active       bool   `json:"active"`
	Expired      bool   `json:"expired,omitempty"`
	UserID       string `json:"user_id,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	IsAdmin      bool   `json:"is_admin,omitempty"`
	SignInMethod string `json:"sign_in_method,omitempty"`
}

type request struct {
	Token string `json:"token"`
}

// Handler answers POST Path for callers holding secret.
func Handler(a Authenticator, secret []byte) (http.Handler, error) {
	if len(secret) < MinSecret {
		return nil, fmt.Errorf("introspect: the shared secret must be at least %d bytes", MinSecret)
	}
	want := "Bearer " + string(secret)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != Path {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(want)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req request
		dec := json.NewDecoder(io.LimitReader(r.Body, 4<<10))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil || req.Token == "" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var ans Answer
		p, err := a.Authenticate(r.Context(), req.Token)
		switch {
		case errors.Is(err, auth.ErrTokenExpired):
			ans.Expired = true
		case errors.Is(err, auth.ErrUnauthenticated):
		case err != nil:
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		default:
			ans = Answer{Active: true, UserID: p.UserID, DeviceID: p.DeviceID, SessionID: p.SessionID, IsAdmin: p.IsAdmin, SignInMethod: p.SignInMethod}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		_ = json.NewEncoder(w).Encode(ans)
	}), nil
}

// Client asks a Handler.
type Client struct {
	url    string
	secret string
	hc     *http.Client
	now    func() time.Time

	mu    sync.Mutex
	cache map[[32]byte]entry
}

type entry struct {
	answer Answer
	until  time.Time
}

// NewClient asks the service at base (scheme and host, e.g.
// http://video:8081) with secret. hc nil means a client with a 5 s
// timeout that follows no redirects.
func NewClient(base string, secret []byte, hc *http.Client) (*Client, error) {
	if len(secret) < MinSecret {
		return nil, fmt.Errorf("introspect: the shared secret must be at least %d bytes", MinSecret)
	}
	if !strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://") {
		return nil, fmt.Errorf("introspect: %q is not an http or https URL", base)
	}
	if hc == nil {
		hc = &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	return &Client{url: strings.TrimSuffix(base, "/") + Path, secret: string(secret), hc: hc, now: time.Now, cache: map[[32]byte]entry{}}, nil
}

// Check returns the token's principal (Active set), ErrExpired,
// ErrUnauthenticated, or another error when the directory could not be
// asked (never cached).
func (c *Client) Check(ctx context.Context, token string) (Answer, error) {
	key := sha256.Sum256([]byte(token))
	now := c.now()
	c.mu.Lock()
	e, hit := c.cache[key]
	c.mu.Unlock()
	if hit && now.Before(e.until) {
		return result(e.answer)
	}
	body, _ := json.Marshal(request{Token: token})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return Answer{}, fmt.Errorf("introspect: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+c.secret)
	res, err := c.hc.Do(req)
	if err != nil {
		return Answer{}, fmt.Errorf("introspect: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return Answer{}, fmt.Errorf("introspect: status %d", res.StatusCode)
	}
	e = entry{until: now.Add(CacheFor)}
	dec := json.NewDecoder(io.LimitReader(res.Body, 16<<10))
	if err := dec.Decode(&e.answer); err != nil || (e.answer.Active && (e.answer.UserID == "" || e.answer.DeviceID == "")) {
		return Answer{}, fmt.Errorf("introspect: malformed answer")
	}
	if !e.answer.Active {
		e.answer = Answer{Expired: e.answer.Expired}
	}
	c.mu.Lock()
	if len(c.cache) >= maxEntries {
		clear(c.cache)
	}
	c.cache[key] = e
	c.mu.Unlock()
	return result(e.answer)
}

func result(a Answer) (Answer, error) {
	switch {
	case a.Active:
		return a, nil
	case a.Expired:
		return Answer{}, ErrExpired
	default:
		return Answer{}, ErrUnauthenticated
	}
}
