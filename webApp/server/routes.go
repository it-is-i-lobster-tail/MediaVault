package console

import (
	"net/url"
	"regexp"
	"strings"
)

// Parameter kinds for path segments and query values. Every value that ends
// up in an upstream URL has been matched against one of these.
var (
	reLabel  = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	reHex32  = regexp.MustCompile(`^[0-9a-f]{32}$`)
	reCursor = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)
	reLimit  = regexp.MustCompile(`^(100|[1-9][0-9]?)$`)
	reTState = regexp.MustCompile(`^(queued|running|done|failed|cancelled)$`)
	reDState = regexp.MustCompile(`^(queued|transcoding|ready|failed|stale)$`)
	reUUID   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// reSearch: printable text without control characters, at most 200 runes
// (checked separately); the API applies its own rules too.
func validSearch(s string) bool {
	if len(s) > 800 {
		return false
	}
	n := 0
	for _, c := range s {
		if c < 0x20 || c == 0x7f || c == 0xfffd {
			return false
		}
		n++
	}
	return n <= 200
}

type valueCheck func(string) bool

func re(r *regexp.Regexp) valueCheck { return r.MatchString }

// Route is one allow-listed browser operation. Browser path /api<Path> maps
// to upstream /v1<Path>; the console never takes an upstream host, scheme or
// path prefix from the request.
type Route struct {
	Method string
	Path   string                // segments; {label}, {hex} are parameters
	Query  map[string]valueCheck // allowed query parameters (each at most once)
	Body   bool                  // a JSON body is allowed (and required)
	Idem   bool                  // Idempotency-Key is forwarded
}

var pageQuery = map[string]valueCheck{"cursor": re(reCursor), "limit": re(reLimit)}

func withPage(m map[string]valueCheck) map[string]valueCheck {
	out := map[string]valueCheck{"cursor": re(reCursor), "limit": re(reLimit)}
	for k, v := range m {
		out[k] = v
	}
	return out
}

// Routes is the console's complete upstream surface: the admin operations
// the screens use plus GET /me. Manual device binding (POST /admin/devices)
// is deliberately absent; enrollment codes replace it in the console.
var Routes = []Route{
	{Method: "GET", Path: "/me"},
	{Method: "GET", Path: "/admin/status"},
	{Method: "GET", Path: "/admin/metrics"},
	{Method: "GET", Path: "/admin/security"},
	{Method: "GET", Path: "/admin/system"},
	{Method: "GET", Path: "/admin/scans"},
	{Method: "GET", Path: "/admin/libraries"},
	{Method: "POST", Path: "/admin/libraries/{label}/scan"},
	{Method: "GET", Path: "/admin/libraries/{label}/unmatched", Query: pageQuery},
	{Method: "POST", Path: "/admin/libraries/{label}/links", Body: true},
	{Method: "GET", Path: "/admin/accounts"},
	{Method: "POST", Path: "/admin/accounts", Body: true},
	{Method: "GET", Path: "/admin/accounts/{label}"},
	{Method: "PATCH", Path: "/admin/accounts/{label}", Body: true},
	{Method: "PUT", Path: "/admin/accounts/{label}/grants", Body: true},
	{Method: "GET", Path: "/admin/devices", Query: map[string]valueCheck{"account_id": re(reLabel)}},
	{Method: "DELETE", Path: "/admin/devices/{hex}"},
	{Method: "GET", Path: "/admin/enrollments", Query: map[string]valueCheck{"account_id": re(reLabel)}},
	{Method: "POST", Path: "/admin/enrollments", Body: true},
	{Method: "DELETE", Path: "/admin/enrollments/{hex}"},
	{Method: "GET", Path: "/admin/transcodes/settings"},
	{Method: "PUT", Path: "/admin/transcodes/settings", Body: true},
	{Method: "POST", Path: "/admin/transcodes/clear", Body: true},
	{Method: "GET", Path: "/admin/transcodes", Query: withPage(map[string]valueCheck{"state": re(reTState)})},
	{Method: "GET", Path: "/admin/downloads", Query: withPage(map[string]valueCheck{"account": re(reLabel), "device": re(reHex32), "state": re(reDState)})},
	{Method: "GET", Path: "/admin/audit", Query: withPage(map[string]valueCheck{"q": validSearch})},
	{Method: "GET", Path: "/admin/podcast-sources"},
	{Method: "GET", Path: "/admin/podcast-runs"},
	{Method: "GET", Path: "/admin/podcasts/sources"},
	{Method: "POST", Path: "/admin/podcasts/sources", Body: true, Idem: true},
	{Method: "DELETE", Path: "/admin/podcasts/sources/{label}"},
	{Method: "GET", Path: "/admin/episodes/{hex}/editions"},
	{Method: "POST", Path: "/admin/episodes/{hex}/edition", Body: true},
}

// match resolves a request against Routes. rawPath is the escaped request
// path below /api and rawQuery the raw query string. It returns the route,
// the upstream path (rebuilt from validated segments) and the canonical
// upstream query, or a refusal: notFound (no such operation), badMethod (the
// path exists with another method) or badQuery.
type matchResult int

const (
	matched matchResult = iota
	notFound
	badMethod
	badQuery
)

func match(method, rawPath, rawQuery string) (*Route, string, string, matchResult) {
	segs, ok := splitPath(rawPath)
	if !ok {
		return nil, "", "", notFound
	}
	var pathHit bool
	for i := range Routes {
		rt := &Routes[i]
		if !segmentsMatch(rt.Path, segs) {
			continue
		}
		pathHit = true
		if rt.Method != method {
			continue
		}
		q, ok := canonicalQuery(rt, rawQuery)
		if !ok {
			return rt, "", "", badQuery
		}
		return rt, "/v1/" + strings.Join(segs, "/"), q, matched
	}
	if pathHit {
		return nil, "", "", badMethod
	}
	return nil, "", "", notFound
}

// splitPath accepts only "/seg/seg..." where every segment is non-empty and
// made of [a-z0-9-] (labels, hex ids and the fixed words). Percent-escapes,
// dot segments, empty segments (//), a trailing slash, backslashes and
// anything outside ASCII are refused outright, so there is nothing to decode
// or normalize and no second interpretation of the path upstream.
func splitPath(p string) ([]string, bool) {
	if len(p) < 2 || len(p) > 300 || p[0] != '/' {
		return nil, false
	}
	segs := strings.Split(p[1:], "/")
	if len(segs) > 6 {
		return nil, false
	}
	for _, s := range segs {
		if s == "" || len(s) > 64 {
			return nil, false
		}
		for i := 0; i < len(s); i++ {
			c := s[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return nil, false
			}
		}
	}
	return segs, true
}

func segmentsMatch(pattern string, segs []string) bool {
	ps := strings.Split(pattern[1:], "/")
	if len(ps) != len(segs) {
		return false
	}
	for i, p := range ps {
		switch p {
		case "{label}":
			if !reLabel.MatchString(segs[i]) {
				return false
			}
		case "{hex}":
			if !reHex32.MatchString(segs[i]) {
				return false
			}
		default:
			if p != segs[i] {
				return false
			}
		}
	}
	return true
}

// canonicalQuery parses the raw query strictly (no duplicate keys, no
// unknown keys, no ';' separators, every value checked) and re-encodes it.
func canonicalQuery(rt *Route, raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	if len(raw) > 2048 || strings.Contains(raw, ";") {
		return "", false
	}
	v, e := url.ParseQuery(raw)
	if e != nil {
		return "", false
	}
	out := url.Values{}
	for k, vals := range v {
		check, ok := rt.Query[k]
		if !ok || len(vals) != 1 || !check(vals[0]) {
			return "", false
		}
		out.Set(k, vals[0])
	}
	return out.Encode(), true
}
