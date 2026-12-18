// Package websession lets a browser use the APIs without its scripts ever
// holding a token. A page asks for it with the X-MediaVault-Session header;
// the tokens a sign-in returns then travel only as HttpOnly cookies, and
// this package turns the cookie back into the Authorization header the
// APIs check. Nothing is stored: the cookie holds the same access token an
// app would keep in its keychain.
package websession

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// Header names the session a browser request belongs to. A cross-site page
// cannot send it without a CORS preflight, which the server never grants,
// so its presence is the proof a request came from our own pages.
const Header = "X-MediaVault-Session"

// The two sessions. They use different cookies, so signing in to one never
// signs the browser in to the other.
const (
	// Admin is the admin console's session.
	Admin = "admin"
	// App is the session of the media pages.
	App = "app"
)

const (
	refreshPath = "/core/v1/auth/refresh"
	signOutPath = "/core/v1/auth/sign-out"
	maxBody     = 1 << 20
)

// tokenPaths are the operations that answer with a token set.
var tokenPaths = map[string]bool{
	"/core/v1/auth/oidc/exchange":  true,
	"/core/v1/auth/email/verify":   true,
	"/core/v1/auth/passkey/finish": true,
	refreshPath:                    true,
}

// adminPrefixes are the admin routes of the product APIs. The media pages'
// session is never used for them.
var adminPrefixes = []string{"/api/v1/admin/", "/v1/admin/"}

func accessCookie(session string) string  { return "__Host-mv-" + session + "-access" }
func refreshCookie(session string) string { return "__Secure-mv-" + session + "-refresh" }

// Wrap returns next behind the browser session rules. Requests that carry
// neither the header nor a session cookie pass through untouched, so apps
// and the command-line client see no difference.
func Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session := r.Header.Get(Header)
		if session == "" {
			mediaRequest(w, r, next)
			return
		}
		if session != Admin && session != App {
			refuse(w, http.StatusBadRequest, "invalid_request", "unknown session")
			return
		}
		if len(r.Header.Values("Authorization")) != 0 {
			refuse(w, http.StatusBadRequest, "invalid_request", "a browser session request carries no Authorization header")
			return
		}
		if !sameOrigin(r) {
			refuse(w, http.StatusForbidden, "forbidden", "cross-site request")
			return
		}
		if session == App && adminPath(r.URL.Path) {
			refuse(w, http.StatusForbidden, "forbidden", "this operation needs the admin console's session")
			return
		}
		r = r.Clone(r.Context())
		r.Header.Del(Header)
		switch {
		case r.URL.Path == refreshPath:
			c, err := r.Cookie(refreshCookie(session))
			if err != nil || !auth.WellFormedToken(c.Value) {
				forget(w, session)
				refuse(w, http.StatusUnauthorized, "unauthenticated", "not signed in")
				return
			}
			body, _ := json.Marshal(map[string]string{"refresh_token": c.Value})
			r.Body = io.NopCloser(bytes.NewReader(body))
			r.ContentLength = int64(len(body))
			r.Header.Set("Content-Type", "application/json")
			issue(w, r, next, session)
		case tokenPaths[r.URL.Path]:
			issue(w, r, next, session)
		default:
			authorize(r, session)
			if r.URL.Path == signOutPath {
				// Whatever the server answers, this browser is signed out.
				forget(w, session)
			}
			next.ServeHTTP(w, r)
		}
	})
}

// mediaRequest handles a request without the header. Media elements
// (audio, video, img) cannot set one, so a same-origin GET may use the
// media pages' cookie; everything else goes through as it came.
func mediaRequest(w http.ResponseWriter, r *http.Request, next http.Handler) {
	if (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		len(r.Header.Values("Authorization")) == 0 &&
		r.Header.Get("Sec-Fetch-Site") == "same-origin" &&
		!adminPath(r.URL.Path) {
		if _, err := r.Cookie(accessCookie(App)); err == nil {
			r = r.Clone(r.Context())
			authorize(r, App)
		}
	}
	next.ServeHTTP(w, r)
}

func adminPath(p string) bool {
	for _, prefix := range adminPrefixes {
		if strings.HasPrefix(p, prefix) {
			return true
		}
	}
	return false
}

// authorize gives the request the session's access token, if the browser
// holds a well-formed one. Without it the API answers 401 as for anyone.
func authorize(r *http.Request, session string) {
	if c, err := r.Cookie(accessCookie(session)); err == nil && auth.WellFormedToken(c.Value) {
		r.Header.Set("Authorization", "Bearer "+c.Value)
	}
}

// sameOrigin refuses what a browser itself marks as coming from another
// site. The header already keeps other sites out; this is the second lock.
func sameOrigin(r *http.Request) bool {
	if s := r.Header.Get("Sec-Fetch-Site"); s != "" && s != "same-origin" {
		return false
	}
	if o := r.Header.Get("Origin"); o != "" {
		u, err := url.Parse(o)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			return false
		}
	}
	return true
}

// issue runs a token operation and moves the tokens of a 200 answer out of
// the body into cookies. The body keeps its shape with both tokens empty.
func issue(w http.ResponseWriter, r *http.Request, next http.Handler, session string) {
	rec := &recorder{header: http.Header{}, status: http.StatusOK}
	next.ServeHTTP(rec, r)
	out := rec.body.Bytes()
	if rec.status == http.StatusOK && !rec.overflow {
		var set map[string]json.RawMessage
		var access, refresh string
		var refreshExpires int64
		if json.Unmarshal(out, &set) == nil &&
			json.Unmarshal(set["access_token"], &access) == nil &&
			json.Unmarshal(set["refresh_token"], &refresh) == nil &&
			json.Unmarshal(set["refresh_expires_at"], &refreshExpires) == nil &&
			auth.WellFormedToken(access) && auth.WellFormedToken(refresh) {
			expires := time.UnixMilli(refreshExpires)
			// The access cookie outlives the access token on purpose: an
			// expired token is how the page learns to refresh.
			rec.header.Add("Set-Cookie", cookie(accessCookie(session), access, "/", expires))
			rec.header.Add("Set-Cookie", cookie(refreshCookie(session), refresh, refreshPath, expires))
			set["access_token"] = json.RawMessage(`""`)
			set["refresh_token"] = json.RawMessage(`""`)
			out, _ = json.Marshal(set)
		} else {
			// Never hand a script a body that may hold tokens.
			refuse(w, http.StatusBadGateway, "internal", "unexpected sign-in answer")
			return
		}
	}
	if rec.overflow {
		refuse(w, http.StatusBadGateway, "internal", "unexpected sign-in answer")
		return
	}
	if rec.status == http.StatusUnauthorized && r.URL.Path == refreshPath {
		for _, c := range expired(session) {
			rec.header.Add("Set-Cookie", c)
		}
	}
	h := w.Header()
	for k, v := range rec.header {
		h[k] = v
	}
	h.Del("Content-Length")
	w.WriteHeader(rec.status)
	_, _ = w.Write(out)
}

func cookie(name, value, path string, expires time.Time) string {
	c := http.Cookie{Name: name, Value: value, Path: path, Expires: expires, HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode}
	return c.String()
}

func expired(session string) []string {
	past := time.Unix(1, 0)
	return []string{cookie(accessCookie(session), "", "/", past), cookie(refreshCookie(session), "", refreshPath, past)}
}

func forget(w http.ResponseWriter, session string) {
	for _, c := range expired(session) {
		w.Header().Add("Set-Cookie", c)
	}
}

// refuse answers in the APIs' problem shape.
func refuse(w http.ResponseWriter, status int, code, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": http.StatusText(status), "status": status, "code": code, "detail": detail})
}

// recorder holds a token operation's answer until its tokens are moved.
type recorder struct {
	header   http.Header
	status   int
	body     bytes.Buffer
	overflow bool
}

func (r *recorder) Header() http.Header { return r.header }
func (r *recorder) WriteHeader(s int)   { r.status = s }
func (r *recorder) Write(p []byte) (int, error) {
	if r.body.Len()+len(p) > maxBody {
		r.overflow = true
		return len(p), nil
	}
	return r.body.Write(p)
}
