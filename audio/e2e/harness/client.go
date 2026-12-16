//go:build neptone_system

package harness

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// Client is an HTTP client for one principal against one listener. Every
// exchange is validated against the contract (unless the call opts out) and
// appended to the scenario transcript.
type Client struct {
	Name     string
	h        *H
	addr     string // host:port dialed
	host     string // Host / SNI name with port
	tr       *http.Transport
	contract bool
	enroll   bool
	relayed  bool
	header   http.Header // added to every request (console)
	jar      http.CookieJar
	mu       sync.Mutex
}

func newClient(h *H, name, addr, host string, cfg *tls.Config) *Client {
	d := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		TLSClientConfig: cfg, DisableCompression: true, ForceAttemptHTTP2: false,
		MaxIdleConnsPerHost: 8, IdleConnTimeout: 20 * time.Second, Proxy: nil,
		TLSHandshakeTimeout: 10 * time.Second,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, addr)
		},
	}
	return &Client{Name: name, h: h, addr: addr, host: host, tr: tr, contract: true}
}

// Close drops idle connections.
func (c *Client) Close() { c.tr.CloseIdleConnections() }

// Transport exposes the underlying transport (for raw tests).
func (c *Client) Transport() *http.Transport { return c.tr }

// Opt changes one request.
type Opt func(*reqOpts)

type reqOpts struct {
	header     http.Header
	body       []byte
	hasBody    bool
	invalid    bool
	noContract bool
	stream     bool
	maxBody    int64
	timeout    time.Duration
	ctx        context.Context
	quiet      bool
}

// Header sets a request header.
func Header(k, v string) Opt { return func(o *reqOpts) { o.header.Set(k, v) } }

// IfMatch sets If-Match to the quoted revision (quotes added when missing).
func IfMatch(rev string) Opt { return Header("If-Match", quote(rev)) }

// IfNoneMatch sets If-None-Match (quotes added unless *).
func IfNoneMatch(v string) Opt {
	if v != "*" {
		v = quote(v)
	}
	return Header("If-None-Match", v)
}

// Idem sets an Idempotency-Key.
func Idem(key string) Opt { return Header("Idempotency-Key", key) }

// Range sets a Range header.
func Range(spec string) Opt { return Header("Range", spec) }

// JSON sends v as the JSON request body.
func JSON(v any) Opt {
	return func(o *reqOpts) {
		b, e := json.Marshal(v)
		if e != nil {
			panic(e)
		}
		o.body, o.hasBody = b, true
		o.header.Set("Content-Type", "application/json")
	}
}

// Raw sends b as the request body with the given content type ("" = none).
func Raw(b []byte, contentType string) Opt {
	return func(o *reqOpts) {
		o.body, o.hasBody = b, true
		if contentType != "" {
			o.header.Set("Content-Type", contentType)
		}
	}
}

// Invalid marks a deliberately non-conforming request: only the response
// is validated.
func Invalid() Opt { return func(o *reqOpts) { o.invalid = true } }

// NoContract skips validation entirely (raw protocol probes).
func NoContract() Opt { return func(o *reqOpts) { o.noContract = true } }

// MaxBody caps how much of the body is read (default 64 MiB).
func MaxBody(n int64) Opt { return func(o *reqOpts) { o.maxBody = n } }

// Timeout bounds the request.
func Timeout(d time.Duration) Opt { return func(o *reqOpts) { o.timeout = d } }

// Ctx sets the request context.
func Ctx(ctx context.Context) Opt { return func(o *reqOpts) { o.ctx = ctx } }

// Stream returns before reading the body: Resp.Stream is the open body and
// the caller must close it. Validation covers status and headers only.
func Stream() Opt { return func(o *reqOpts) { o.stream = true } }

// Quiet keeps the exchange out of the transcript (soak traffic).
func Quiet() Opt { return func(o *reqOpts) { o.quiet = true } }

func quote(s string) string {
	if strings.HasPrefix(s, "\"") || strings.HasPrefix(s, "W/") {
		return s
	}
	return "\"" + s + "\""
}

// Resp is one response. Fatal helpers report on the test that made the call.
type Resp struct {
	t        testing.TB
	c        *Client
	Method   string
	Path     string
	Status   int
	Header   http.Header
	Body     []byte
	Trailer  http.Header
	Stream   io.ReadCloser
	Duration time.Duration
	Err      error // transport error (Status is 0)
}

func (r *Resp) String() string {
	if r.Err != nil {
		return fmt.Sprintf("%s %s %s -> transport error: %v", r.c.Name, r.Method, r.Path, r.Err)
	}
	return fmt.Sprintf("%s %s %s -> %d (request %s) %s", r.c.Name, r.Method, r.Path, r.Status, r.Header.Get("X-Request-ID"), clip(r.Body))
}

// Want fails the test unless the status is one of codes.
func (r *Resp) Want(codes ...int) *Resp {
	r.t.Helper()
	for _, c := range codes {
		if r.Status == c {
			return r
		}
	}
	r.t.Fatalf("unexpected response, want %v:\n  %s", codes, r)
	return r
}

// WantProblem fails unless the response is status with problem code.
func (r *Resp) WantProblem(status int, code string) *Resp {
	r.t.Helper()
	if r.Status != status || r.Code() != code {
		r.t.Fatalf("want %d %s:\n  %s", status, code, r)
	}
	return r
}

// IsProblem reports status and code without failing.
func (r *Resp) IsProblem(status int, code string) bool { return r.Status == status && r.Code() == code }

// Code is the Problem code of an error response ("" otherwise).
func (r *Resp) Code() string {
	var p struct {
		Code string `json:"code"`
	}
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		_ = json.Unmarshal(r.Body, &p)
	}
	return p.Code
}

// Decode unmarshals the JSON body into v and returns the response.
func (r *Resp) Decode(v any) *Resp {
	r.t.Helper()
	if e := json.Unmarshal(r.Body, v); e != nil {
		r.t.Fatalf("decode %s: %v", r, e)
	}
	return r
}

// M is the body as a generic JSON object.
func (r *Resp) M() M {
	r.t.Helper()
	var m map[string]any
	r.Decode(&m)
	return M(m)
}

// ETag is the unquoted ETag.
func (r *Resp) ETag() string { return strings.Trim(r.Header.Get("ETag"), "\"") }

// Do sends one request.
func (c *Client) Do(t testing.TB, method, path string, opts ...Opt) *Resp {
	t.Helper()
	o := reqOpts{header: http.Header{}, maxBody: 64 << 20, timeout: 60 * time.Second}
	for _, f := range opts {
		f(&o)
	}
	for k, v := range c.header {
		if o.header.Get(k) == "" {
			o.header[k] = v
		}
	}
	ctx := o.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	var cancel context.CancelFunc
	if o.timeout > 0 {
		ctx, cancel = context.WithTimeout(ctx, o.timeout)
	}
	var body io.Reader
	if o.hasBody {
		body = bytes.NewReader(o.body)
	}
	u := "https://" + c.host + path
	req, e := http.NewRequestWithContext(ctx, method, u, body)
	if e != nil {
		if cancel != nil {
			cancel()
		}
		t.Fatalf("%s: build request %s %s: %v", c.Name, method, path, e)
	}
	req.Header = o.header
	if c.jar != nil {
		for _, ck := range c.jar.Cookies(req.URL) {
			req.AddCookie(ck)
		}
	}
	start := time.Now()
	res, e := c.tr.RoundTrip(req)
	r := &Resp{t: t, c: c, Method: method, Path: path}
	if e != nil {
		if cancel != nil {
			cancel()
		}
		r.Err, r.Duration = e, time.Since(start)
		c.h.transcript(c.Name, method, path, 0, "", r.Duration, e.Error())
		return r
	}
	if c.jar != nil {
		c.jar.SetCookies(req.URL, res.Cookies())
	}
	r.Status, r.Header = res.StatusCode, res.Header
	truncated := false
	if o.stream {
		r.Stream = &cancelOnClose{ReadCloser: res.Body, cancel: cancel}
	} else {
		b, e := io.ReadAll(io.LimitReader(res.Body, o.maxBody+1))
		if int64(len(b)) > o.maxBody {
			b, truncated = b[:o.maxBody], true
		}
		res.Body.Close()
		if cancel != nil {
			cancel()
		}
		r.Body, r.Trailer = b, res.Trailer
		if e != nil {
			r.Err = e
		}
	}
	r.Duration = time.Since(start)
	if method == http.MethodPost && r.Status == 201 && strings.HasSuffix(req.URL.Path, "/admin/enrollments") {
		var en struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(r.Body, &en) == nil {
			c.h.Suite.RecordSecret(en.Code, "enrollment code")
		}
	}
	if !o.quiet {
		note := ""
		if r.Status >= 400 {
			note = r.Code()
		}
		c.h.transcript(c.Name, method, path, r.Status, r.Header.Get("X-Request-ID"), r.Duration, note)
	}
	if c.contract && !o.noContract {
		x := &Exchange{Method: method, URL: req.URL, ReqHeader: o.header, ReqBody: o.body, Status: r.Status, RespHeader: r.Header,
			RespBody: r.Body, Truncated: truncated || o.stream, Enrollment: c.enroll, InvalidRequest: o.invalid, Relayed: c.relayed}
		if c.relayed {
			x.URL = &url.URL{Path: "/v1" + strings.TrimPrefix(req.URL.Path, "/api"), RawQuery: req.URL.RawQuery}
		}
		if v := c.h.Contract.Check(x); len(v) > 0 {
			t.Errorf("contract violation on %s %s -> %d (request %s):\n    %s", method, path, r.Status, r.Header.Get("X-Request-ID"), strings.Join(v, "\n    "))
		}
	}
	return r
}

type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnClose) Close() error {
	e := c.ReadCloser.Close()
	if c.cancel != nil {
		c.cancel()
	}
	return e
}

func (c *Client) Get(t testing.TB, path string, opts ...Opt) *Resp {
	t.Helper()
	return c.Do(t, "GET", path, opts...)
}
func (c *Client) Head(t testing.TB, path string, opts ...Opt) *Resp {
	t.Helper()
	return c.Do(t, "HEAD", path, opts...)
}
func (c *Client) Post(t testing.TB, path string, body any, opts ...Opt) *Resp {
	t.Helper()
	if body != nil {
		opts = append([]Opt{JSON(body)}, opts...)
	}
	return c.Do(t, "POST", path, opts...)
}
func (c *Client) Put(t testing.TB, path string, body any, opts ...Opt) *Resp {
	t.Helper()
	if body != nil {
		opts = append([]Opt{JSON(body)}, opts...)
	}
	return c.Do(t, "PUT", path, opts...)
}
func (c *Client) Patch(t testing.TB, path string, body any, opts ...Opt) *Resp {
	t.Helper()
	if body != nil {
		opts = append([]Opt{JSON(body)}, opts...)
	}
	return c.Do(t, "PATCH", path, opts...)
}
func (c *Client) Delete(t testing.TB, path string, opts ...Opt) *Resp {
	t.Helper()
	return c.Do(t, "DELETE", path, opts...)
}

// Eventually polls f until it returns true or the timeout passes.
func Eventually(t testing.TB, timeout time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	wait := 500 * time.Millisecond
	for {
		if f() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, what)
		}
		time.Sleep(wait)
		if wait < 3*time.Second {
			wait += 250 * time.Millisecond
		}
	}
}

// M is a JSON object with dotted-path accessors for terse assertions.
type M map[string]any

func (m M) lookup(path string) (any, bool) {
	var cur any = map[string]any(m)
	for _, part := range strings.Split(path, ".") {
		switch v := cur.(type) {
		case map[string]any:
			x, ok := v[part]
			if !ok {
				return nil, false
			}
			cur = x
		case M:
			x, ok := v[part]
			if !ok {
				return nil, false
			}
			cur = x
		case []any:
			var i int
			if _, e := fmt.Sscanf(part, "%d", &i); e != nil || i < 0 || i >= len(v) {
				return nil, false
			}
			cur = v[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// S returns a string field ("" if absent).
func (m M) S(path string) string {
	v, _ := m.lookup(path)
	s, _ := v.(string)
	return s
}

// N returns a numeric field (0 if absent).
func (m M) N(path string) float64 {
	v, _ := m.lookup(path)
	n, _ := v.(float64)
	return n
}

// B returns a boolean field.
func (m M) B(path string) bool {
	v, _ := m.lookup(path)
	b, _ := v.(bool)
	return b
}

// L returns a list field.
func (m M) L(path string) []any {
	v, _ := m.lookup(path)
	l, _ := v.([]any)
	return l
}

// Ms returns a list of objects.
func (m M) Ms(path string) []M {
	var out []M
	for _, x := range m.L(path) {
		if o, ok := x.(map[string]any); ok {
			out = append(out, M(o))
		}
	}
	return out
}

// O returns an object field.
func (m M) O(path string) M {
	v, _ := m.lookup(path)
	o, _ := v.(map[string]any)
	return M(o)
}

// Has reports whether the path exists.
func (m M) Has(path string) bool { _, ok := m.lookup(path); return ok }

// IsNull reports whether the path exists and is JSON null.
func (m M) IsNull(path string) bool { v, ok := m.lookup(path); return ok && v == nil }

var errNoBody = errors.New("no body")
