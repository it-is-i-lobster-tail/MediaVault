package api_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// advOpts configures newAdvEnv beyond what newEnv offers.
type advOpts struct {
	limits         *api.Limits
	trustedProxies []string
	worker         fakeWorker
	// roots replace the default two roots (films, more) when set.
	roots []config.Root
	// logger and now, when set, are the server's.
	logger *slog.Logger
	now    func() time.Time
	// keys, when set, is the library key store.
	keys access.LibraryKeys
	// clock, when set, is the access service's clock; wire runs on the
	// access service before the server is built (title resolvers).
	clock func() time.Time
	wire  func(*access.Service)
}

func (o advOpts) libraryKeys() access.LibraryKeys {
	if o.keys == nil {
		return testKeys{}
	}
	return o.keys
}

// testKeys makes no library keys.
type testKeys struct{}

func (testKeys) Ensure(context.Context, *sql.Tx, string) error { return nil }

func (testKeys) PutObject(context.Context, string) error { return nil }

// newAdvEnv is newEnv with trusted proxies, a worker error and custom roots.
func newAdvEnv(t *testing.T, o advOpts) *env {
	t.Helper()
	f := librarytest.Seed(t)
	is := oidctest.New()
	t.Cleanup(is.Close)
	e := &env{t: t, f: f, is: is, dataDir: t.TempDir(), media: t.TempDir(), scans: &fakeScans{store: f.Store}}
	var h http.Handler = http.NotFoundHandler()
	e.ts = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r) }))
	e.ts.Config.ConnContext = api.ConnContext // as core/cmd/mediavault wires it
	e.ts.Start()
	t.Cleanup(e.ts.Close)
	cfg := auth.DefaultConfig()
	cfg.Issuer, cfg.ClientID, cfg.ClientSecret = is.URL, is.ClientID, is.ClientSecret
	cfg.CallbackURL = e.ts.URL + "/core/v1/auth/oidc/callback"
	cfg.Redirects = []string{config.DefaultRedirect}
	cfg.HTTPClient = is.Client()
	signInMethods(t, e, &cfg)
	var err error
	if e.auth, err = auth.New(f.DB, cfg, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(e.media, "Movies", "Alien (1979)"), 0o755); err != nil {
		t.Fatal(err)
	}
	roots := o.roots
	if roots == nil {
		roots = []config.Root{{Name: "films", Path: t.TempDir()}, {Name: "more", Path: e.media}}
	}
	var proxies []netip.Prefix
	for _, p := range o.trustedProxies {
		proxies = append(proxies, netip.MustParsePrefix(p))
	}
	lim := o.limits
	if lim == nil {
		lim = noLimits()
	}
	e.playbackDeps(roots)
	e.acc = access.New(f.DB, o.libraryKeys(), o.clock)
	if o.wire != nil {
		o.wire(e.acc)
	}
	e.srv, err = api.New(api.Deps{
		Auth: e.auth, Access: e.acc, Library: f.Store, Scans: e.scans, Worker: o.worker, Playback: e.pb, Events: e.hub,
		Roots: roots, DataDir: e.dataDir, TrustedProxies: proxies,
		Version: "test", Services: videoOnly, OIDCEnabled: true, SchemaVersion: 1, Limits: lim, Logger: o.logger, Now: o.now,
	})
	if err != nil {
		t.Fatal(err)
	}
	h = e.srv.Handler()
	return e
}

// rawResult is a response read off a raw connection.
type rawResult struct {
	status int
	header http.Header
	body   []byte
	closed bool // no HTTP response at all
}

// rawRequest sends bytes exactly as given (no client normalisation) and reads
// one response. The caller writes the whole request, including the blank
// line.
func rawRequest(t testing.TB, e *env, req string, method string) rawResult {
	t.Helper()
	addr := strings.TrimPrefix(e.ts.URL, "http://")
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, req); err != nil {
		return rawResult{closed: true}
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: method})
	if err != nil {
		return rawResult{closed: true}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return rawResult{status: resp.StatusCode, header: resp.Header, body: b}
}

// rawLine builds "METHOD target HTTP/1.1" plus headers.
func rawLine(e *env, method, target string, hdr ...string) string {
	host := strings.TrimPrefix(e.ts.URL, "http://")
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\n", method, target)
	hasHost := false
	for i := 0; i+1 < len(hdr); i += 2 {
		if strings.EqualFold(hdr[i], "Host") {
			hasHost = true
		}
	}
	if !hasHost {
		fmt.Fprintf(&b, "Host: %s\r\n", host)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		fmt.Fprintf(&b, "%s: %s\r\n", hdr[i], hdr[i+1])
	}
	b.WriteString("Connection: close\r\n\r\n")
	return b.String()
}

// leakRE matches text that must never reach a client.
var leakRE = regexp.MustCompile(`(?i)(sqlite|sql logic|no such (table|column)|constraint failed|syntax error|goroutine \d|\.go:\d+|runtime error|panic|/home/|/tmp/|/var/|/etc/passwd|os\.Root|cannot unmarshal|json: |strconv\.|invalid character|unexpected end of|unexpected EOF|reflect\.|nil pointer|stack trace)`)

// problemChecker verifies that every error response follows the rules and
// keeps a tally of the codes it has seen.
type problemChecker struct {
	t     testing.TB
	codes map[string]bool
	mu    sync.Mutex
	seen  map[string]int
}

func newProblemChecker(t testing.TB) *problemChecker {
	return &problemChecker{t: t, codes: loadSpec(t).problemCodes(t), seen: map[string]int{}}
}

// check validates one response. label identifies the request in messages.
func (pc *problemChecker) check(label string, status int, hdr http.Header, body []byte) (code string) {
	pc.t.Helper()
	if status < 400 {
		return ""
	}
	if ct := hdr.Get("Content-Type"); ct != "application/problem+json" {
		pc.t.Errorf("%s: %d with Content-Type %q, want application/problem+json (body %.120q)", label, status, ct, body)
		return ""
	}
	var p struct {
		Type      string `json:"type"`
		Title     string `json:"title"`
		Status    int    `json:"status"`
		Code      string `json:"code"`
		Detail    string `json:"detail"`
		RequestID string `json:"request_id"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		pc.t.Errorf("%s: problem body: %v: %.200q", label, err, body)
		return ""
	}
	pc.mu.Lock()
	pc.seen[p.Code]++
	pc.mu.Unlock()
	switch {
	case p.Status != status:
		pc.t.Errorf("%s: problem status %d, HTTP status %d", label, p.Status, status)
	case p.Code == "" || p.Title == "" || p.Type == "":
		pc.t.Errorf("%s: incomplete problem %+v", label, p)
	case !pc.codes[p.Code]:
		pc.t.Errorf("%s: undocumented problem code %q (status %d)", label, p.Code, status)
	case p.RequestID == "" || p.RequestID != hdr.Get("X-Request-Id"):
		pc.t.Errorf("%s: request_id %q vs X-Request-Id %q", label, p.RequestID, hdr.Get("X-Request-Id"))
	}
	// 501 not_implemented is an operation specified ahead of its handler.
	if status >= 500 && status != http.StatusServiceUnavailable && (status != http.StatusNotImplemented || p.Code != "not_implemented") {
		pc.t.Errorf("%s: server error %d %s", label, status, body)
	}
	if m := leakRE.FindString(string(body)); m != "" {
		pc.t.Errorf("%s: response leaks internals (%q): %s", label, m, body)
	}
	if status == http.StatusTooManyRequests && hdr.Get("Retry-After") == "" {
		pc.t.Errorf("%s: 429 without Retry-After", label)
	}
	return p.Code
}

// doRaw sends a request through the plain client and checks problems.
func (pc *problemChecker) call(e *env, label, method, path, token string, body any, hdr map[string]string) result {
	pc.t.Helper()
	r := e.doHeaders(method, path, token, body, hdr)
	pc.check(label, r.status, r.header, r.body)
	return r
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

const (
	msMin = int64(1577836800000) // 2020-01-01
	msMax = int64(4102444800000) // 2100-01-01
)

// validate checks v (decoded with UseNumber) against a spec schema and
// returns every violation. Extra properties, missing required ones, wrong
// types, bad enums, non-UUID ids and implausible times are all violations.
func (s *spec) validate(schema map[string]any, v any, path string, errs *[]string) {
	schema = s.resolve(schema)
	if schema == nil {
		*errs = append(*errs, path+": unresolvable schema")
		return
	}
	if v == nil {
		if asStr(schema["nullable"]) != "true" {
			*errs = append(*errs, path+": null where the schema is not nullable")
		}
		return
	}
	if enum := asList(schema["enum"]); enum != nil {
		got := fmt.Sprint(v)
		if n, ok := v.(json.Number); ok {
			got = n.String()
		}
		found := false
		for _, e := range enum {
			if fmt.Sprint(e) == got {
				found = true
			}
		}
		if !found {
			*errs = append(*errs, fmt.Sprintf("%s: %q is not in the enum %v", path, got, enum))
		}
	}
	typ := asStr(schema["type"])
	if typ == "" && schema["properties"] != nil {
		typ = "object"
	}
	switch typ {
	case "object":
		m, ok := v.(map[string]any)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("%s: %T where an object is expected", path, v))
			return
		}
		props := asMap(schema["properties"])
		for _, r := range asList(schema["required"]) {
			if _, ok := m[asStr(r)]; !ok {
				*errs = append(*errs, fmt.Sprintf("%s: required property %q is missing", path, r))
			}
		}
		for k, val := range m {
			if ps, ok := props[k]; ok {
				s.validate(asMap(ps), val, path+"."+k, errs)
				continue
			}
			if ap, ok := schema["additionalProperties"]; ok {
				if am, ok := ap.(map[string]any); ok {
					s.validate(am, val, path+"."+k, errs)
				}
				continue
			}
			*errs = append(*errs, fmt.Sprintf("%s: property %q is not in the schema", path, k))
		}
	case "array":
		l, ok := v.([]any)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("%s: %T where an array is expected", path, v))
			return
		}
		for i, it := range l {
			s.validate(asMap(schema["items"]), it, fmt.Sprintf("%s[%d]", path, i), errs)
		}
	case "string":
		str, ok := v.(string)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("%s: %T where a string is expected", path, v))
			return
		}
		if n, err := strconv.Atoi(asStr(schema["maxLength"])); err == nil && len(str) > n {
			*errs = append(*errs, fmt.Sprintf("%s: %d bytes over maxLength %d", path, len(str), n))
		}
		if n, err := strconv.Atoi(asStr(schema["minLength"])); err == nil && len(str) < n {
			*errs = append(*errs, fmt.Sprintf("%s: shorter than minLength %d", path, n))
		}
		switch asStr(schema["format"]) {
		case "uuid":
			if !uuidV4.MatchString(str) {
				*errs = append(*errs, fmt.Sprintf("%s: %q is not a UUIDv4", path, str))
			}
		case "date":
			if _, err := time.Parse("2006-01-02", str); err != nil {
				*errs = append(*errs, fmt.Sprintf("%s: %q is not YYYY-MM-DD", path, str))
			}
		}
	case "integer":
		n, ok := v.(json.Number)
		if !ok {
			*errs = append(*errs, fmt.Sprintf("%s: %T where an integer is expected", path, v))
			return
		}
		i, err := n.Int64()
		if err != nil {
			*errs = append(*errs, fmt.Sprintf("%s: %s is not an integer", path, n))
			return
		}
		if asStr(schema["format"]) == "int32" && (i < -1<<31 || i >= 1<<31) {
			*errs = append(*errs, fmt.Sprintf("%s: %d overflows int32", path, i))
		}
		last := path[strings.LastIndexByte(path, '.')+1:]
		if strings.HasSuffix(last, "_at") || last == "server_time" {
			if i < msMin || i > msMax {
				*errs = append(*errs, fmt.Sprintf("%s: %d is not a plausible unix-ms time", path, i))
			}
		}
		if (strings.HasSuffix(last, "_ms") || last == "size" || last == "child_count" || strings.HasPrefix(last, "files_") || strings.HasPrefix(last, "items_")) && i < 0 {
			*errs = append(*errs, fmt.Sprintf("%s: negative %d", path, i))
		}
	case "number":
		if _, ok := v.(json.Number); !ok {
			*errs = append(*errs, fmt.Sprintf("%s: %T where a number is expected", path, v))
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			*errs = append(*errs, fmt.Sprintf("%s: %T where a boolean is expected", path, v))
		}
	}
}

func decodeNumbers(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("trailing data after the JSON value")
	}
	return v, nil
}
