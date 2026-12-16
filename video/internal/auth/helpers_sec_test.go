package auth_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

// Shared fixtures for the security suite. Test names in these files carry a
// "Sec" prefix so they never collide with auth_test.go.

type envOpts struct {
	file bool // use an on-disk WAL database (real lock contention)
	mut  func(*auth.Config)
	log  *slog.Logger
}

type revokedEv struct{ session, device string }

type env struct {
	t   *testing.T
	db  *sql.DB
	s   *auth.Service
	is  *oidctest.Issuer
	clk *clock

	mu      sync.Mutex
	revoked []revokedEv
	secrets []string
}

func newEnv(t *testing.T, o envOpts) *env {
	t.Helper()
	ctx := context.Background()
	var (
		d   *sql.DB
		err error
	)
	if o.file {
		d, err = db.Open(ctx, filepath.Join(t.TempDir(), "cuemarkd.db"))
	} else {
		d, err = db.OpenMemory(ctx)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	is := oidctest.New()
	t.Cleanup(is.Close)
	clk := &clock{t: time.UnixMilli(1_800_000_000_000)}
	is.Now = clk.now
	cfg := auth.DefaultConfig()
	cfg.Issuer = is.URL
	cfg.ClientID = is.ClientID
	cfg.ClientSecret = is.ClientSecret
	cfg.CallbackURL = "https://cuemarkd.example/auth/oidc/callback"
	cfg.Redirects = []string{"http://127.0.0.1/callback", "cuemarkd://auth"}
	cfg.HTTPClient = is.Client()
	if o.mut != nil {
		o.mut(&cfg)
	}
	s, err := auth.New(d, cfg, clk.now, o.log)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, db: d, s: s, is: is, clk: clk}
	s.OnSessionRevoked(func(sid, did string) {
		e.mu.Lock()
		e.revoked = append(e.revoked, revokedEv{sid, did})
		e.mu.Unlock()
	})
	return e
}

func (e *env) revokedEvents() []revokedEv {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]revokedEv(nil), e.revoked...)
}

func (e *env) resetRevoked() {
	e.mu.Lock()
	e.revoked = nil
	e.mu.Unlock()
}

func (e *env) track(s ...string) {
	e.mu.Lock()
	e.secrets = append(e.secrets, s...)
	e.mu.Unlock()
}

const defaultRedirect = "http://127.0.0.1:53111/callback"

// begin starts a sign-in and returns the client's PKCE verifier and the
// issuer URL.
func (e *env) begin(redirect, deviceID string) (verifier, authURL string, err error) {
	verifier, challenge := oidctest.PKCE()
	authURL, err = e.s.OIDCStart(context.Background(), auth.StartParams{
		RedirectURI: redirect, State: "cs", CodeChallenge: challenge, CodeChallengeMethod: "S256",
		DeviceName: "dev", DevicePlatform: "cli", DeviceID: deviceID,
	})
	if err == nil {
		if u, perr := url.Parse(authURL); perr == nil {
			e.track(u.Query().Get("state"))
		}
	}
	return verifier, authURL, err
}

// callback plays the browser at the issuer and then hands the issuer's
// redirect to cuemarkd. It returns cuemarkd's redirect to the client.
func (e *env) callback(authURL string) (*url.URL, error) {
	e.t.Helper()
	cb, err := e.is.Authorize(authURL)
	if err != nil {
		e.t.Fatalf("authorize: %v", err)
	}
	q := cb.Query()
	to, err := e.s.OIDCCallback(context.Background(), q.Get("state"), q.Get("code"), q.Get("error"))
	if err != nil {
		return nil, err
	}
	u, perr := url.Parse(to)
	if perr != nil {
		e.t.Fatalf("callback redirect %q: %v", to, perr)
	}
	if c := u.Query().Get("code"); c != "" {
		e.track(c)
	}
	return u, nil
}

// loginCode runs start+callback and returns the verifier and the login code.
func (e *env) loginCode(redirect, deviceID string) (verifier, code string) {
	e.t.Helper()
	v, authURL, err := e.begin(redirect, deviceID)
	if err != nil {
		e.t.Fatalf("start: %v", err)
	}
	u, err := e.callback(authURL)
	if err != nil {
		e.t.Fatalf("callback: %v", err)
	}
	code = u.Query().Get("code")
	if code == "" {
		e.t.Fatalf("no login code in %s", u)
	}
	return v, code
}

// login signs in as the given identity (sub plus extra claims).
func (e *env) login(sub string, extra map[string]any, deviceID string) auth.TokenSet {
	e.t.Helper()
	claims := map[string]any{"sub": sub}
	for k, v := range extra {
		claims[k] = v
	}
	e.is.SetIdentity(claims)
	v, code := e.loginCode(defaultRedirect, deviceID)
	ts, err := e.s.OIDCExchange(context.Background(), code, v, "192.0.2.1")
	if err != nil {
		e.t.Fatalf("exchange: %v", err)
	}
	e.track(ts.AccessToken, ts.RefreshToken)
	return ts
}

func (e *env) principal(ts auth.TokenSet) auth.Principal {
	e.t.Helper()
	p, err := e.s.Authenticate(context.Background(), ts.AccessToken)
	if err != nil {
		e.t.Fatalf("authenticate: %v", err)
	}
	return p
}

// adminLogin pre-creates an admin linked to sub and signs in as them.
func (e *env) adminLogin(sub string) (auth.TokenSet, auth.Principal) {
	e.t.Helper()
	if _, err := e.s.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: sub, IsAdmin: true, OIDCSubject: sub}); err != nil {
		e.t.Fatal(err)
	}
	ts := e.login(sub, nil, "")
	return ts, e.principal(ts)
}

func (e *env) userCount() int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) exec(query string, args ...any) {
	e.t.Helper()
	if _, err := e.db.Exec(query, args...); err != nil {
		e.t.Fatal(err)
	}
}

// secretVariants returns the byte forms a raw secret could be stored in.
func secretVariants(s string) [][]byte {
	out := [][]byte{[]byte(s), []byte(strings.ToLower(s)), []byte(strings.ReplaceAll(s, "-", ""))}
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil && len(b) >= 16 {
		out = append(out, b, []byte(hex.EncodeToString(b)), []byte(strings.ToUpper(hex.EncodeToString(b))))
	}
	return out
}

// assertNoSecretsInDB scans every column of every table for the raw secrets.
func (e *env) assertNoSecretsInDB(extra ...string) {
	e.t.Helper()
	e.mu.Lock()
	needles := append(append([]string(nil), e.secrets...), extra...)
	e.mu.Unlock()
	tables, err := db.Tables(context.Background(), e.db)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, tbl := range tables {
		r, err := e.db.Query(`SELECT * FROM "` + tbl + `"`)
		if err != nil {
			e.t.Fatal(err)
		}
		cols, _ := r.Columns()
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			if err := r.Scan(ptrs...); err != nil {
				e.t.Fatal(err)
			}
			for i, v := range vals {
				var raw []byte
				switch x := v.(type) {
				case string:
					raw = []byte(x)
				case []byte:
					raw = x
				default:
					continue
				}
				for _, n := range needles {
					if n == "" {
						continue
					}
					for _, variant := range secretVariants(n) {
						if len(variant) > 0 && bytes.Contains(raw, variant) {
							e.t.Errorf("raw secret %q... found in %s.%s", n[:min(6, len(n))], tbl, cols[i])
						}
					}
				}
			}
		}
		r.Close()
	}
}

// rtFunc adapts a function to http.RoundTripper.
type rtFunc func(*http.Request) (*http.Response, error)

func (f rtFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type lockedWriter struct {
	mu sync.Mutex
	w  interface{ Write([]byte) (int, error) }
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func pkce() (string, string) { return oidctest.PKCE() }
