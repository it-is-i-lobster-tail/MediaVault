package console

import (
	"net/http"
	"net/url"
	"strings"
)

// CookieName is the session cookie. The __Host- prefix makes browsers insist
// on Secure, Path=/ and no Domain attribute, so a sibling host cannot set or
// overwrite it.
const CookieName = "__Host-neptone-console"

// CSRFHeader carries the per-session CSRF token on every state-changing call.
const CSRFHeader = "X-CSRF-Token"

// SessionCookie extracts the session id from the Cookie header(s). It is
// strict on purpose: the cookie must appear exactly once across all Cookie
// headers and its value must be a well-formed session id; anything else
// (duplicates from cookie tossing, quoting, oversized headers) means no
// session. Other cookies are ignored.
func SessionCookie(h http.Header) (string, bool) {
	found, value := 0, ""
	total := 0
	for _, line := range h.Values("Cookie") {
		total += len(line)
		if total > 8192 {
			return "", false
		}
		for part := range strings.SplitSeq(line, ";") {
			part = strings.TrimLeft(part, " \t")
			name, v, ok := strings.Cut(part, "=")
			if !ok || strings.TrimRight(name, " \t") != CookieName {
				continue
			}
			if name != CookieName {
				return "", false // whitespace before '=' is not a well-formed pair
			}
			found++
			value = strings.TrimRight(v, " \t")
		}
	}
	if found != 1 || !validSessionID(value) {
		return "", false
	}
	return value, true
}

// setSessionCookie issues the session cookie. Max-Age is the absolute
// lifetime; the server enforces both lifetimes regardless.
func setSessionCookie(w http.ResponseWriter, id string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: id, Path: "/", MaxAge: maxAge, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

func clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: CookieName, Value: "", Path: "/", MaxAge: -1, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
}

// Origins is the set of exact origins ("https://host[:port]") the console is
// served at. Requests must carry a Host header naming one of them.
type Origins struct {
	origins map[string]bool
	hosts   map[string]bool
}

// ParseOrigins accepts a comma-separated list of https origins.
func ParseOrigins(list string) (Origins, bool) {
	o := Origins{origins: map[string]bool{}, hosts: map[string]bool{}}
	for item := range strings.SplitSeq(list, ",") {
		item = strings.TrimSpace(item)
		u, e := url.Parse(item)
		if e != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Host != strings.ToLower(u.Host) {
			return Origins{}, false
		}
		o.origins["https://"+u.Host] = true
		o.hosts[u.Host] = true
	}
	return o, len(o.origins) > 0
}

// Host reports whether a Host header names this console (DNS rebinding and
// virtual-host confusion defense).
func (o Origins) Host(host string) bool { return o.hosts[strings.ToLower(host)] }

// Origin reports an exact origin match.
func (o Origins) Origin(origin string) bool { return o.origins[origin] }

// Refusal codes for cross-site and CSRF checks.
const (
	refuseCrossSite = "cross_site_refused"
	refuseOrigin    = "origin_refused"
	refuseCSRF      = "csrf_refused"
)

// fetchSiteOK applies Fetch Metadata: a browser marks every request with
// Sec-Fetch-Site; only same-origin (or none: typed in the address bar) is
// accepted. Clients that send no Fetch Metadata are judged by Origin alone.
func fetchSiteOK(r *http.Request, unsafe bool) bool {
	v := r.Header.Values("Sec-Fetch-Site")
	if len(v) > 1 {
		return false
	}
	if len(v) == 0 {
		return true
	}
	switch v[0] {
	case "same-origin":
		return true
	case "none":
		return !unsafe // a navigation, never a state change
	}
	return false
}

// checkUnsafe guards a state-changing request: Fetch Metadata, an exact
// Origin, and (when a session is given) the session's CSRF token in the
// X-CSRF-Token header. It returns a refusal code or "".
func (o Origins) checkUnsafe(r *http.Request, csrf string, needToken bool) string {
	if !fetchSiteOK(r, true) {
		return refuseCrossSite
	}
	origins := r.Header.Values("Origin")
	if len(origins) != 1 || !o.Origin(origins[0]) {
		return refuseOrigin
	}
	if needToken {
		t := r.Header.Values(CSRFHeader)
		if len(t) != 1 || csrf == "" || !ConstantTimeEqual(t[0], csrf) {
			return refuseCSRF
		}
	}
	return ""
}

// checkSafe guards a read: cross-site requests are refused even though the
// SameSite=Strict cookie would not be sent with them, and if an Origin is
// present it must be ours.
func (o Origins) checkSafe(r *http.Request) string {
	if !fetchSiteOK(r, false) {
		return refuseCrossSite
	}
	if origins := r.Header.Values("Origin"); len(origins) > 1 || len(origins) == 1 && !o.Origin(origins[0]) {
		return refuseOrigin
	}
	return ""
}

// isSafeMethod: GET and HEAD never change state anywhere in the console.
func isSafeMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }
