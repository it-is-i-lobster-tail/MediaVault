package console

import (
	"bytes"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
)

const (
	// MaxRequestBody matches the API's own 16 KiB JSON body limit.
	MaxRequestBody = 16 << 10
	// MaxResponseBody bounds what the console relays from the API.
	MaxResponseBody = 4 << 20
)

var (
	reRequestID  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	reRetryAfter = regexp.MustCompile(`^[0-9]{1,6}$`)
)

// SessionHeader carries a hash prefix of the console session to the API, so
// API-side logs can be correlated with the console's own log. It is derived
// from the session id; the browser cannot set it.
const SessionHeader = "X-Neptone-Console-Session"

// proxy relays one allow-listed operation. The upstream request is built from
// scratch: method and path from the matched route, the canonical query, and
// only Accept, Content-Type, Content-Length, Idempotency-Key (when the route
// takes one) and the console session tag and operator. No browser header, cookie or
// credential is forwarded; no upstream header other than Content-Type,
// X-Request-ID and Retry-After is relayed.
func (s *Server) proxy(w http.ResponseWriter, r *http.Request, sess Session) (string, int) {
	rest := strings.TrimPrefix(r.URL.EscapedPath(), "/api")
	rt, upPath, upQuery, res := match(r.Method, rest, r.URL.RawQuery)
	switch res {
	case notFound:
		return "", problem(w, 404, "not_found")
	case badMethod:
		w.Header().Set("Allow", allowedMethods(rest))
		return "", problem(w, 405, "method_not_allowed")
	case badQuery:
		return rt.Method + " " + rt.Path, problem(w, 400, "invalid_request")
	}
	label := rt.Method + " " + rt.Path
	segs, _ := splitPath(rest)
	if kind, id := selfTarget(rt.Method, segs); kind != "" {
		{
			// The console must not disable, regrant or revoke itself: the
			// API refuses it too (self_lockout), but the relay never asks.
			acct, dev, e := s.identity(r.Context())
			if e != nil {
				s.log.Warn("upstream_error", "route", label, "error", e.Error())
				return label, problem(w, 502, "upstream_unavailable")
			}
			if kind == "account" && id == acct || kind == "device" && id == dev {
				return label, problem(w, 409, "self_lockout")
			}
		}
	}
	var body []byte
	if rt.Body {
		mt, _, e := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if e != nil || mt != "application/json" || len(r.Header.Values("Content-Type")) != 1 {
			return label, problem(w, 415, "unsupported_media_type")
		}
		if r.ContentLength > MaxRequestBody {
			// Do not wait for (or drain) a body we will not read.
			w.Header().Set("Connection", "close")
			return label, problem(w, 413, "request_too_large")
		}
		body, e = io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBody))
		if e != nil {
			var mb *http.MaxBytesError
			if errors.As(e, &mb) {
				return label, problem(w, 413, "request_too_large")
			}
			return label, problem(w, 400, "invalid_request")
		}
		if len(body) == 0 {
			return label, problem(w, 400, "invalid_request")
		}
	} else if r.ContentLength > 0 || len(r.TransferEncoding) > 0 {
		// Bodies on GET/DELETE are refused rather than silently dropped.
		return label, problem(w, 400, "invalid_request")
	}
	target := s.up.BaseURL() + upPath
	if upQuery != "" {
		target += "?" + upQuery
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, e := http.NewRequestWithContext(r.Context(), rt.Method, target, rd)
	if e != nil {
		return label, problem(w, 500, "internal_error")
	}
	req.Header = http.Header{}
	req.Header.Set("Accept", "application/json")
	req.Header.Set(SessionHeader, sess.Tag) // recorded in API audit rows
	if sess.Operator != "" {
		req.Header.Set("X-Neptone-Console-Operator", sess.Operator)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		req.ContentLength = int64(len(body))
	}
	if rt.Idem {
		if v := r.Header.Values("Idempotency-Key"); len(v) == 1 && reUUID.MatchString(v[0]) {
			req.Header.Set("Idempotency-Key", v[0])
		} else if len(v) > 0 {
			return label, problem(w, 400, "invalid_request")
		}
	}
	resp, e := s.up.Client().Do(req)
	if e != nil {
		s.log.Warn("upstream_error", "route", label, "error", e.Error())
		return label, problem(w, 502, "upstream_unavailable")
	}
	defer resp.Body.Close()
	if resp.ContentLength > MaxResponseBody {
		return label, problem(w, 502, "upstream_response_too_large")
	}
	data, e := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBody+1))
	if e != nil {
		return label, problem(w, 502, "upstream_unavailable")
	}
	if len(data) > MaxResponseBody {
		return label, problem(w, 502, "upstream_response_too_large")
	}
	h := w.Header()
	if rid := resp.Header.Get("X-Request-ID"); reRequestID.MatchString(rid) {
		h.Set("X-Request-ID", rid)
	}
	if ra := resp.Header.Get("Retry-After"); reRetryAfter.MatchString(ra) {
		h.Set("Retry-After", ra)
	}
	if len(data) > 0 {
		mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if mt != "application/json" {
			return label, problem(w, 502, "upstream_bad_content_type")
		}
		h.Set("Content-Type", "application/json")
	}
	status := resp.StatusCode
	if status < 200 || status > 599 || status >= 300 && status < 400 {
		return label, problem(w, 502, "upstream_unexpected_status")
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
	return label, status
}

func allowedMethods(rest string) string {
	segs, ok := splitPath(rest)
	if !ok {
		return ""
	}
	var m []string
	for _, rt := range Routes {
		if segmentsMatch(rt.Path, segs) {
			m = append(m, rt.Method)
		}
	}
	return strings.Join(m, ", ")
}
