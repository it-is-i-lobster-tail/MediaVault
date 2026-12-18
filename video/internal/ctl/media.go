package ctl

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// Signed media URLs (/api/v1/play/{play_session_id}/{token}/... and
// /api/v1/dl/{download_id}/{token}/...) authorise themselves. mediaFetcher
// is the only way mediavaultctl requests them: with the plain HTTP client,
// never through the session that adds the bearer token, never following a
// redirect, and only below the play session's or grant's own signed prefix
// on the server it is signed in to.

const (
	playPrefix = "/api/v1/play/"
	dlPrefix   = "/api/v1/dl/"
)

// tokenRE is the shape of the signature segment: unpadded base64url.
var tokenRE = regexp.MustCompile(`^[A-Za-z0-9_-]{16,512}$`)

// Caps on what is read from a signed URL.
const (
	maxMediaBody    = 64 << 20 // a segment, init segment or WebVTT file
	maxPlaylistBody = maxPlaylist
	// maxRenditions bounds the playlists one multivariant playlist makes
	// mediavaultctl fetch.
	maxRenditions = 64
	// maxSessionRequests bounds the signed requests made for one play
	// session (one fetcher): whatever its playlists say, a session costs a
	// bounded amount of work. A full `check playback` of the largest
	// session the playlist caps allow stays well under it.
	maxSessionRequests = 1000
	// maxDownloadRequests bounds the signed requests of one download
	// grant's fetch, which takes every segment of every rendition: the
	// most renditions times the most segments a playlist within its size
	// cap can list.
	maxDownloadRequests = maxRenditions * (maxPlaylistBody / 32)
)

type mediaFetcher struct {
	c        *cmdCtx
	hc       *http.Client
	base     string // the server base URL: scheme://host[:port][/path prefix], no trailing slash
	route    string // playPrefix or dlPrefix
	prefix   string // base + route + {id}/{token}/
	requests int    // signed requests made so far
	limit    int    // the most signed requests this fetcher makes
}

// newMediaFetcher checks a play session's url (a path to append to the
// server base URL, keeping the base's own path prefix) and returns a
// fetcher confined to its signed prefix.
func newMediaFetcher(c *cmdCtx, base string, sessionURL *string) (*mediaFetcher, string, error) {
	bu, err := url.Parse(base)
	if err != nil || bu.Scheme == "" || bu.Host == "" || bu.RawQuery != "" || bu.Fragment != "" {
		return nil, "", fmt.Errorf("server URL %q is not absolute", base)
	}
	if err := checkServerPath(strings.TrimRight(base, "/")); err != nil {
		return nil, "", err
	}
	if sessionURL == nil {
		return nil, "", errors.New("the play session has no url (it has ended)")
	}
	base = strings.TrimSuffix(bu.Scheme+"://"+bu.Host+bu.EscapedPath(), "/")
	return newFetcherAt(c, base, *sessionURL)
}

func newFetcherAt(c *cmdCtx, base, sessionURL string) (*mediaFetcher, string, error) {
	route, limit := playPrefix, maxSessionRequests
	if strings.HasPrefix(sessionURL, dlPrefix) {
		route, limit = dlPrefix, maxDownloadRequests
	}
	if !strings.HasPrefix(sessionURL, route) || strings.ContainsAny(sessionURL, "?#\\") || strings.Contains(sessionURL, "//") {
		return nil, "", fmt.Errorf("url %q is not a signed path below %s or %s", truncateText(redactPlayPath(sessionURL), 80), playPrefix, dlPrefix)
	}
	parts := strings.SplitN(strings.TrimPrefix(sessionURL, route), "/", 3)
	if len(parts) != 3 || !uuidRE.MatchString(parts[0]) || !tokenRE.MatchString(parts[1]) || relativeRef(parts[2]) != nil ||
		slices.Contains(strings.Split(parts[2], "/"), "..") {
		return nil, "", fmt.Errorf("url %q is not {id}/{token}/{resource}", truncateText(redactPlayPath(sessionURL), 80))
	}
	hc := *c.env.HTTPClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	m := &mediaFetcher{c: c, hc: &hc, base: base, route: route, prefix: base + route + parts[0] + "/" + parts[1] + "/", limit: limit}
	return m, base + sessionURL, nil
}

// resolve resolves a URI read from a playlist against the playlist's URL.
// Only a relative path is followed: no scheme, no host, no absolute path, no
// query, fragment, percent-escape or backslash (MediaVault's own playlists need
// none of them, and each is a way to point a player somewhere else). Dot
// segments are allowed, but the result must stay below the play session's
// signed prefix.
func (m *mediaFetcher) resolve(from, ref string) (string, error) {
	u, err := m.resolveRef(from, ref)
	return u, m.redact(err)
}

func (m *mediaFetcher) resolveRef(from, ref string) (string, error) {
	if err := relativeRef(ref); err != nil {
		return "", err
	}
	fu, err := url.Parse(from)
	if err != nil {
		return "", err
	}
	u := fu.ResolveReference(&url.URL{Path: ref})
	s := u.String()
	if !strings.HasPrefix(s, m.prefix) || len(s) == len(m.prefix) {
		return "", fmt.Errorf("URI %q leaves the %s signed prefix", truncateText(ref, 60), m.owner())
	}
	return s, nil
}

// relativeRef checks the shape resolve accepts.
func relativeRef(ref string) error {
	switch {
	case ref == "":
		return errors.New("empty URI")
	case len(ref) > 1024:
		return fmt.Errorf("URI of %d bytes", len(ref))
	case ref[0] == '/':
		return fmt.Errorf("URI %q is not relative", truncateText(ref, 60))
	}
	for _, c := range []byte(ref) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '_' || c == '-' || c == '~' || c == '/') {
			return fmt.Errorf("URI %q is not a plain relative path", truncateText(ref, 60))
		}
	}
	return nil
}

// signedPath turns a URL the API handed out (a path such as a subtitle
// track's url) into a URL below the server base URL, refusing anything that is
// not below the play session's signed prefix.
func (m *mediaFetcher) signedPath(p string) (string, error) {
	u, err := m.signedPathOf(p)
	return u, m.redact(err)
}

func (m *mediaFetcher) signedPathOf(p string) (string, error) {
	pfx := strings.TrimPrefix(m.prefix, m.base)
	if !strings.HasPrefix(p, pfx) || len(p) == len(pfx) {
		return "", fmt.Errorf("url %q is not below the %s signed prefix", truncateText(p, 60), m.owner())
	}
	if err := relativeRef(p[len(pfx):]); err != nil {
		return "", err
	}
	if slices.Contains(strings.Split(p[len(pfx):], "/"), "..") {
		return "", fmt.Errorf("url %q climbs out of the signed prefix", truncateText(p, 60))
	}
	return m.base + p, nil
}

// owner names what the fetcher's signed prefix belongs to, for errors.
func (m *mediaFetcher) owner() string {
	if m.route == dlPrefix {
		return "download grant's"
	}
	return "play session's"
}

// get requests a signed URL with the given headers (never Authorization)
// and reads at most limit bytes of the body. It is the only function that
// performs signed requests, and every error it returns has passed through
// redact: a transport error's text names the whole URL, signature included.
//
// A download grant's route holds a request whose answer is not ready (a
// grant preparing, an encode behind, a busy worker) for longer than the
// client's timeout may be; Apple's downloader gives up on such a request
// and asks again, and so does this, up to dlTimeoutRetries times per
// resource.
func (m *mediaFetcher) get(method, u string, hdr map[string]string, limit int64) (*http.Response, []byte, error) {
	for try := 0; ; try++ {
		resp, b, err := m.request(method, u, hdr, limit)
		if err != nil && m.route == dlPrefix && try < dlTimeoutRetries && isTimeout(err) && m.c.ctx.Err() == nil {
			if m.c.g.verbose {
				fmt.Fprintf(m.c.env.Stderr, "mediavaultctl: %s timed out while the server held it; asking again\n", m.short(u))
			}
			continue
		}
		return resp, b, m.redact(err)
	}
}

// dlTimeoutRetries bounds how often one download resource is asked for
// again after a timeout: with the default 2-minute client timeout, longer
// than the route's own longest hold (10 minutes).
const dlTimeoutRetries = 8

// isTimeout reports whether err is a client-side timeout (the client's
// Timeout, while waiting for the answer or reading its body).
func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// redact takes the signature of this fetcher and of any other signed path
// out of an error's text.
func (m *mediaFetcher) redact(err error) error {
	tok := strings.TrimSuffix(strings.TrimPrefix(m.prefix, m.base+m.route), "/")
	if _, t, ok := strings.Cut(tok, "/"); ok {
		tok = t
	} else {
		tok = ""
	}
	return redactError(err, tok)
}

func (m *mediaFetcher) request(method, u string, hdr map[string]string, limit int64) (*http.Response, []byte, error) {
	most := m.limit
	if most == 0 {
		most = maxSessionRequests
	}
	if m.requests >= most {
		return nil, nil, fmt.Errorf("more than %d signed requests: the playlists order more work than any MediaVault session or download needs", most)
	}
	m.requests++
	if !strings.HasPrefix(u, m.prefix) {
		return nil, nil, fmt.Errorf("refusing to fetch %q outside the signed prefix", truncateText(u, 80))
	}
	req, err := http.NewRequestWithContext(m.c.ctx, method, u, nil)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range hdr {
		if strings.EqualFold(k, "Authorization") {
			return nil, nil, errors.New("refusing to send Authorization to a signed URL")
		}
		req.Header.Set(k, v)
	}
	resp, err := logDoer{c: m.c, hc: m.hc}.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return resp, nil, fmt.Errorf("read %s: %w", redactPlayPath(req.URL.Path), err)
	}
	if int64(len(b)) > limit {
		return resp, nil, fmt.Errorf("%s: body over %d bytes", redactPlayPath(req.URL.Path), limit)
	}
	return resp, b, nil
}

// getOK is get that wants a 200.
func (m *mediaFetcher) getOK(u string, limit int64) (*http.Response, []byte, error) {
	resp, b, err := m.get("GET", u, nil, limit)
	if err != nil {
		return resp, b, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp, b, fmt.Errorf("GET %s: HTTP %d", m.short(u), resp.StatusCode)
	}
	return resp, b, nil
}

// short names a signed URL without its signature.
func (m *mediaFetcher) short(u string) string {
	return strings.TrimPrefix(u, m.prefix)
}

// rendition is one media playlist reached from a multivariant playlist.
type rendition struct {
	kind string // video, audio or subtitles
	name string
	url  string
	hdr  http.Header // of the playlist response
	pl   *hlsMediaPlaylist
}

// walkHLS fetches the multivariant playlist and every media playlist it
// names, each once.
func (m *mediaFetcher) walkHLS(masterURL string) (*hlsMaster, []rendition, error) {
	_, b, err := m.getOK(masterURL, maxPlaylistBody)
	if err != nil {
		return nil, nil, err
	}
	master, err := parseMaster(b)
	if err != nil {
		return nil, nil, fmt.Errorf("multivariant playlist: %w", err)
	}
	if n := len(master.Variants) + len(master.Media); n > maxRenditions {
		return nil, nil, fmt.Errorf("multivariant playlist names %d renditions, more than %d", n, maxRenditions)
	}
	var out []rendition
	seen := map[string]bool{}
	add := func(kind, name, ref string) error {
		u, err := m.resolve(masterURL, ref)
		if err != nil {
			return err
		}
		if seen[u] {
			return nil
		}
		seen[u] = true
		resp, b, err := m.getOK(u, maxPlaylistBody)
		if err != nil {
			return err
		}
		pl, err := parseMediaPlaylist(b)
		if err != nil {
			return fmt.Errorf("%s playlist %s: %w", kind, m.short(u), err)
		}
		out = append(out, rendition{kind: kind, name: name, url: u, hdr: resp.Header, pl: pl})
		return nil
	}
	for _, v := range master.Variants {
		if err := add("video", v.Attrs["RESOLUTION"], v.URI); err != nil {
			return master, out, err
		}
	}
	for _, md := range master.Media {
		if md.URI == "" {
			continue
		}
		kind := strings.ToLower(md.Type)
		if kind != "audio" && kind != "subtitles" {
			return master, out, fmt.Errorf("multivariant playlist: rendition of TYPE %q", truncateText(md.Type, 20))
		}
		if err := add(kind, md.Name, md.URI); err != nil {
			return master, out, err
		}
	}
	return master, out, nil
}

// segmentPicks are the indexes `check playback` fetches: first, middle,
// last.
func segmentPicks(n int) []int {
	switch {
	case n <= 0:
		return nil
	case n <= 3:
		out := make([]int, n)
		for i := range out {
			out[i] = i
		}
		return out
	}
	return []int{0, n / 2, n - 1}
}

// isWebVTT reports whether b starts like a WebVTT file.
func isWebVTT(b []byte) bool {
	b = bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))
	return bytes.HasPrefix(b, []byte("WEBVTT")) && (len(b) == 6 || b[6] == '\n' || b[6] == '\r' || b[6] == ' ' || b[6] == '\t')
}

// boxType returns the type of the first ISO BMFF box, or "".
func boxType(b []byte) string {
	if len(b) < 8 {
		return ""
	}
	return string(b[4:8])
}
