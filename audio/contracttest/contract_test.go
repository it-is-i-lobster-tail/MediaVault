package contracttest

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
)

const specPath = "../api/neptone.yaml"

func init() {
	for _, ct := range []string{"audio/mpeg", "audio/mp4", "audio/ogg", "audio/flac", "image/jpeg", "image/png", "image/webp"} {
		openapi3filter.RegisterBodyDecoder(ct, openapi3filter.FileBodyDecoder)
	}
}

// operation is one (method, path template) of the contract.
type operation struct {
	method, path string
	segs         []string
	item         *openapi3.PathItem
	op           *openapi3.Operation
}

func (o *operation) id() string { return o.op.OperationID }

// enrollment reports an operation served by the enrollment listener (it
// overrides the document's servers) rather than the main handler.
func (o *operation) enrollment() bool { return len(o.item.Servers) > 0 }
func (o *operation) status() string   { s, _ := o.op.Extensions["x-neptone-status"].(string); return s }

type contract struct {
	doc      *openapi3.T
	ops      []*operation
	codes    map[string]bool // ProblemCode enum
	observed map[string]map[int]bool
	errCodes map[string]map[string]bool
}

func loadContract(t *testing.T) *contract {
	t.Helper()
	loader := openapi3.NewLoader()
	doc, e := loader.LoadFromFile(specPath)
	if e != nil {
		t.Fatalf("load %s: %v", specPath, e)
	}
	if e = doc.Validate(context.Background()); e != nil {
		t.Fatalf("invalid OpenAPI document: %v", e)
	}
	if !strings.HasPrefix(doc.OpenAPI, "3.0.") {
		t.Fatalf("openapi %q: generators target 3.0.x", doc.OpenAPI)
	}
	c := &contract{doc: doc, codes: map[string]bool{}, observed: map[string]map[int]bool{}, errCodes: map[string]map[string]bool{}}
	for _, v := range doc.Components.Schemas["ProblemCode"].Value.Enum {
		c.codes[v.(string)] = true
	}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			c.ops = append(c.ops, &operation{method: method, path: path, segs: strings.Split(strings.Trim(path, "/"), "/"), item: item, op: op})
		}
	}
	sort.Slice(c.ops, func(i, j int) bool { return c.ops[i].path+c.ops[i].method < c.ops[j].path+c.ops[j].method })
	strictify(doc)
	return c
}

// strictify makes every plain object schema reject undeclared properties, so
// the contract test catches fields the server emits but the contract omits.
// (Clients must still ignore unknown fields; this is a test-only tightening.)
func strictify(doc *openapi3.T) {
	seen := map[*openapi3.Schema]bool{}
	var walk func(*openapi3.SchemaRef)
	walk = func(r *openapi3.SchemaRef) {
		if r == nil || r.Value == nil || seen[r.Value] {
			return
		}
		s := r.Value
		seen[s] = true
		composed := len(s.OneOf)+len(s.AnyOf)+len(s.AllOf) > 0
		if !composed && len(s.Properties) > 0 && s.AdditionalProperties.Has == nil && s.AdditionalProperties.Schema == nil {
			f := false
			s.AdditionalProperties.Has = &f
		}
		for _, p := range s.Properties {
			walk(p)
		}
		walk(s.Items)
		for _, x := range slices.Concat(s.OneOf, s.AnyOf, s.AllOf) {
			walk(x)
		}
	}
	for _, s := range doc.Components.Schemas {
		walk(s)
	}
}

// match finds the operation for a concrete request path; literal segments
// win over parameters.
func (c *contract) match(method, path string) (*operation, map[string]string) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	var best *operation
	var bestParams map[string]string
	bestLiterals := -1
	for _, o := range c.ops {
		if o.method != method || len(o.segs) != len(segs) {
			continue
		}
		params, literals, ok := map[string]string{}, 0, true
		for i, s := range o.segs {
			if strings.HasPrefix(s, "{") {
				params[strings.Trim(s, "{}")] = segs[i]
			} else if s == segs[i] {
				literals++
			} else {
				ok = false
				break
			}
		}
		if ok && literals > bestLiterals {
			best, bestParams, bestLiterals = o, params, literals
		}
	}
	return best, bestParams
}

// call is one request in a scenario. invalid marks a request that
// deliberately violates the contract (to reach an error path), so it is not
// validated against the request schema.
type call struct {
	cert    *x509.Certificate
	method  string
	target  string
	body    string
	headers map[string]string
	invalid bool
	remote  string // source address, for the enrollment listener's limits
}

type suite struct {
	t *testing.T
	c *contract
	f *fixture
}

// do sends the call, validates request and response against the contract and
// records coverage. want is the expected status (0 = any).
func (s *suite) do(cl call, want int) *httptest.ResponseRecorder {
	t := s.t
	t.Helper()
	newReq := func() *http.Request {
		r := httptest.NewRequest(cl.method, "https://neptone.internal:8443"+cl.target, strings.NewReader(cl.body))
		for k, v := range cl.headers {
			r.Header.Set(k, v)
		}
		if cl.body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		return r
	}
	req := newReq()
	label := cl.method + " " + cl.target
	o, params := s.c.match(cl.method, strings.TrimPrefix(req.URL.Path, "/v1"))
	if o == nil {
		t.Fatalf("%s: no operation in the contract", label)
	}
	if o.status() != "implemented" {
		t.Errorf("%s: operation %s is %q but the server answered it", label, o.id(), o.status())
	}
	route := &routers.Route{Spec: s.c.doc, Path: o.path, PathItem: o.item, Method: o.method, Operation: o.op}
	in := &openapi3filter.RequestValidationInput{Request: newReq(), PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc, MultiError: true}}
	if !cl.invalid {
		if e := openapi3filter.ValidateRequest(context.Background(), in); e != nil {
			t.Errorf("%s: test request violates the contract: %v", label, e)
		}
	}
	var w *httptest.ResponseRecorder
	if o.enrollment() {
		if cl.cert != nil {
			t.Fatalf("%s: the enrollment listener takes no client certificate", label)
		}
		w = s.f.serveEnroll(cl.remote, req)
	} else {
		w = s.f.serve(cl.cert, req)
	}
	label = fmt.Sprintf("%s %s -> %d", o.id(), label, w.Code)
	if want != 0 && w.Code != want {
		t.Errorf("%s: want status %d; body %s", label, want, truncate(w.Body.String()))
	}
	s.checkResponse(label, o, in, w)
	return w
}

func (s *suite) checkResponse(label string, o *operation, in *openapi3filter.RequestValidationInput, w *httptest.ResponseRecorder) {
	t := s.t
	t.Helper()
	h := w.Header()
	if s.c.observed[o.id()] == nil {
		s.c.observed[o.id()] = map[int]bool{}
	}
	s.c.observed[o.id()][w.Code] = true
	rid := h.Get("X-Request-ID")
	cache := "private, no-cache"
	if o.id() == "getArtwork" && w.Code < 400 {
		cache = "private, max-age=31536000, immutable"
	}
	if o.enrollment() {
		cache = "no-store" // responses carry credentials
	}
	if h.Get("X-Neptone-Representation-State") == "streaming" {
		cache = "no-store" // a live transcode is never a complete representation
	}
	if rid == "" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != cache {
		t.Errorf("%s: missing common headers: %v", label, h)
	}
	ref := o.op.Responses.Status(w.Code)
	if ref == nil || ref.Value == nil {
		t.Errorf("%s: status not declared by the contract; body %s", label, truncate(w.Body.String()))
		return
	}
	resp := ref.Value
	// Headers (kin-openapi skips HEAD and 304 entirely, so check them here).
	for name, hr := range resp.Headers {
		v, present := h.Get(name), len(h.Values(name)) > 0
		if hr.Value.Required && !present {
			t.Errorf("%s: required header %s missing", label, name)
			continue
		}
		if !present || hr.Value.Schema == nil {
			continue
		}
		var val any = v
		if hr.Value.Schema.Value.Type.Is("integer") {
			n, e := strconv.ParseInt(v, 10, 64)
			if e != nil {
				t.Errorf("%s: header %s=%q is not an integer", label, name, v)
				continue
			}
			val = float64(n)
		}
		if e := hr.Value.Schema.Value.VisitJSON(val); e != nil {
			t.Errorf("%s: header %s=%q: %v", label, name, v, e)
		}
	}
	ct := h.Get("Content-Type")
	if w.Body.Len() > 0 && o.method != "HEAD" && len(resp.Content) == 0 {
		t.Errorf("%s: undeclared body %q", label, truncate(w.Body.String()))
	}
	if o.method != "HEAD" {
		rv := &openapi3filter.ResponseValidationInput{RequestValidationInput: in, Status: w.Code, Header: h,
			Options: &openapi3filter.Options{IncludeResponseStatus: true, MultiError: true}}
		rv.SetBodyBytes(w.Body.Bytes())
		if e := openapi3filter.ValidateResponse(context.Background(), rv); e != nil {
			t.Errorf("%s: response violates the contract: %v\nbody: %s", label, e, truncate(w.Body.String()))
		}
	}
	if w.Code >= 400 && strings.HasPrefix(ct, "application/json") {
		var p struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		}
		if e := json.Unmarshal(w.Body.Bytes(), &p); e != nil {
			t.Errorf("%s: problem body: %v", label, e)
			return
		}
		allowed, _ := resp.Extensions["x-neptone-error-codes"].([]any)
		if !slices.Contains(allowed, any(p.Code)) {
			t.Errorf("%s: error code %q not in x-neptone-error-codes %v", label, p.Code, allowed)
		}
		if p.RequestID != rid {
			t.Errorf("%s: request_id %q != X-Request-ID %q", label, p.RequestID, rid)
		}
		if s.c.errCodes[o.id()] == nil {
			s.c.errCodes[o.id()] = map[string]bool{}
		}
		s.c.errCodes[o.id()][p.Code] = true
	}
}

func truncate(s string) string {
	if len(s) > 400 {
		return s[:400] + "..."
	}
	return s
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil {
		t.Fatalf("decode %s: %v", truncate(w.Body.String()), e)
	}
	return v
}

// TestContractDocument checks the contract's own invariants.
func TestContractDocument(t *testing.T) {
	c := loadContract(t)
	if c.doc.Info.Version != core.Version {
		t.Errorf("info.version %q differs from core.Version %q (GET /v1/admin/system)", c.doc.Info.Version, core.Version)
	}
	ids := map[string]bool{}
	implemented, planned := 0, 0
	for _, o := range c.ops {
		label := o.method + " " + o.path
		if o.id() == "" || ids[o.id()] {
			t.Errorf("%s: missing or duplicate operationId %q", label, o.id())
		}
		ids[o.id()] = true
		if len(o.op.Tags) != 1 {
			t.Errorf("%s: want exactly one tag, got %v", label, o.op.Tags)
		}
		switch o.status() {
		case "implemented":
			implemented++
		case "planned":
			planned++
		default:
			t.Errorf("%s: x-neptone-status %q", label, o.status())
		}
		for code, ref := range o.op.Responses.Map() {
			if !strings.HasPrefix(code, "4") && !strings.HasPrefix(code, "5") {
				continue
			}
			if _, json := ref.Value.Content["application/json"]; !json {
				continue
			}
			list, _ := ref.Value.Extensions["x-neptone-error-codes"].([]any)
			if len(list) == 0 {
				t.Errorf("%s %s: JSON error response without x-neptone-error-codes", label, code)
			}
			for _, v := range list {
				if !c.codes[v.(string)] {
					t.Errorf("%s %s: code %v missing from ProblemCode", label, code, v)
				}
			}
		}
	}
	t.Logf("operations: %d implemented, %d planned", implemented, planned)
}

// TestRouteCoverage fails when a registered route has no implemented
// operation, or an implemented operation has no registered route. It also
// proves each implemented operation is live in the handler: without a client
// certificate a registered route answers 401, an unknown one 404.
func TestRouteCoverage(t *testing.T) {
	c := loadContract(t)
	f := startServer(t)
	norm := func(method, path string) string {
		segs := strings.Split(path, "/")
		for i, s := range segs {
			if strings.HasPrefix(s, "{") {
				segs[i] = "{}"
			}
		}
		return method + " " + strings.Join(segs, "/")
	}
	routes := map[string]bool{}
	for _, r := range f.registeredRoutes(t) {
		method, path, _ := strings.Cut(r, " ")
		routes[norm(method, path)] = true
		// net/http serves HEAD through GET patterns.
		if method == "GET" {
			routes[norm("HEAD", path)] = true
		}
	}
	ops := map[string]*operation{}
	for _, o := range c.ops {
		if o.enrollment() {
			// The enrollment listener serves exactly its implemented
			// operations; every other method or path there is 404.
			if o.status() != "implemented" {
				continue
			}
			path := "/v1" + o.path
			if w := f.serveEnroll("", httptest.NewRequest(o.method, path, strings.NewReader("{"))); w.Code != 400 {
				t.Errorf("enrollment operation %s: malformed body answered %d, want 400 (route not live?)", o.id(), w.Code)
			}
			for _, m := range []string{"GET", "PUT", "DELETE", "PATCH"} {
				if w := f.serveEnroll("", httptest.NewRequest(m, path, nil)); w.Code != 404 {
					t.Errorf("enrollment listener: %s %s answered %d, want 404", m, path, w.Code)
				}
			}
			if w := f.serveEnroll("", httptest.NewRequest("GET", "/v1/libraries", nil)); w.Code != 404 {
				t.Errorf("enrollment listener serves a main-listener route: %d", w.Code)
			}
			continue
		}
		ops[norm(o.method, "/v1"+o.path)] = o
	}
	for r := range routes {
		o := ops[r]
		if o == nil {
			if !strings.HasPrefix(r, "HEAD ") {
				t.Errorf("registered route %s has no operation in the contract", r)
			}
			continue
		}
		if o.status() != "implemented" {
			t.Errorf("registered route %s: operation %s is %q", r, o.id(), o.status())
		}
	}
	for k, o := range ops {
		if o.status() != "implemented" {
			continue
		}
		if !routes[k] {
			t.Errorf("implemented operation %s (%s) has no registered route", o.id(), k)
		}
		path := "/v1" + o.path
		for _, seg := range o.segs {
			if strings.HasPrefix(seg, "{") {
				path = strings.Replace(path, seg, strings.Repeat("0", 32), 1)
			}
		}
		w := f.serve(nil, httptest.NewRequest(o.method, path, nil))
		if w.Code != 401 {
			t.Errorf("implemented operation %s: %s %s without a certificate answered %d, want 401 (route not live?)", o.id(), o.method, path, w.Code)
		}
	}
}

// TestContract drives every implemented operation through success and error
// paths against the real handler and validates each response.
func TestContract(t *testing.T) {
	c := loadContract(t)
	f := startServer(t)
	s := &suite{t: t, c: c, f: f}
	op := f.operator
	hex0 := strings.Repeat("0", 32)
	hexA := strings.Repeat("a", 32)
	hdr := func(kv ...string) map[string]string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}

	f.seedAudiobook(t)
	f.seedPodcastBatch(t, "first", 1,
		podEpisode{key: "ep-a", title: "Episode A", published: "2026-12-01T10:00:00Z", audio: "episode a audio"},
		podEpisode{key: "ep-b", title: "Episode B"})

	// --- authentication and authorization paths of the wrapper
	stranger, _ := newDeviceCert(t, "stranger")
	s.do(call{method: "GET", target: "/v1/libraries"}, 401)
	s.do(call{cert: stranger, method: "GET", target: "/v1/libraries"}, 403)
	s.do(call{cert: op, method: "GET", target: "/v1/libraries?pad=" + strings.Repeat("x", 3000), invalid: true}, 400)
	unknown := f.serve(op, httptest.NewRequest("GET", "/v1/no-such-route", nil))
	if p := decode[map[string]string](t, unknown); unknown.Code != 404 || p["code"] != "not_found" {
		t.Errorf("unknown route: %d %v", unknown.Code, p)
	}

	// --- admin: devices and grants
	listener, lfp := newDeviceCert(t, "listener")
	reg := fmt.Sprintf(`{"uri":%q,"fingerprint":%q,"account_id":"listener","role":"listener"}`, listener.URIs[0], lfp)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/devices", body: reg}, 201)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/devices", body: reg}, 409)
	other, ofp := newDeviceCert(t, "mismatch")
	s.do(call{cert: op, method: "POST", target: "/v1/admin/devices", body: fmt.Sprintf(`{"uri":%q,"fingerprint":%q,"account_id":"listener","role":"operator"}`, other.URIs[0], ofp)}, 409)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/devices", body: `{"uri":"urn:neptone:device:x"}`, invalid: true}, 400)
	s.do(call{cert: listener, method: "POST", target: "/v1/admin/devices", body: reg}, 403)
	for _, acct := range []string{"listener", "operator"} {
		s.do(call{cert: op, method: "PUT", target: "/v1/admin/accounts/" + acct + "/grants", body: `{"libraries":["demo"]}`}, 200)
	}
	s.do(call{cert: op, method: "PUT", target: "/v1/admin/accounts/listener/grants", body: `{"libraries":["nope"]}`}, 400)
	s.do(call{cert: op, method: "PUT", target: "/v1/admin/accounts/ghost/grants", body: `{"libraries":[]}`}, 404)
	s.do(call{cert: op, method: "GET", target: "/v1/libraries"}, 200)

	spare, sfp := newDeviceCert(t, "spare")
	w := s.do(call{cert: op, method: "POST", target: "/v1/admin/devices", body: fmt.Sprintf(`{"uri":%q,"fingerprint":%q,"account_id":"listener","role":"listener"}`, spare.URIs[0], sfp)}, 201)
	spareID := decode[map[string]string](t, w)["device_id"]
	s.do(call{cert: op, method: "DELETE", target: "/v1/admin/devices/" + spareID}, 200)
	s.do(call{cert: op, method: "DELETE", target: "/v1/admin/devices/" + spareID}, 404)
	s.do(call{cert: spare, method: "GET", target: "/v1/libraries"}, 403)

	// --- admin diagnostics
	for _, p := range []string{"/v1/admin/scans", "/v1/admin/status", "/v1/admin/podcast-sources", "/v1/admin/podcast-runs", "/v1/admin/metrics", "/v1/admin/security", "/v1/admin/system"} {
		s.do(call{cert: op, method: "GET", target: p}, 200)
		s.do(call{cert: listener, method: "GET", target: p}, 403)
	}
	for _, p := range []string{"/v1/admin/security?x=1", "/v1/admin/system?limit=1"} {
		s.do(call{cert: op, method: "GET", target: p, invalid: true}, 400)
	}

	// --- audiobooks
	books := decode[struct {
		Books []struct{ ID string } `json:"books"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/books?q=ete&limit=1"}, 200))
	if len(books.Books) != 1 {
		t.Fatalf("seeded book not listed: %+v", books)
	}
	book := books.Books[0].ID
	s.do(call{cert: listener, method: "GET", target: "/v1/books?library=demo&cursor=" + hex0}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/books?limit=0", invalid: true}, 400)
	detail := decode[struct {
		Tracks []struct{ ID string } `json:"tracks"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/books/" + book}, 200))
	track := detail.Tracks[0].ID
	s.do(call{cert: listener, method: "GET", target: "/v1/books/" + hex0}, 404)

	audio := "/v1/tracks/" + track + "/audio"
	full := s.do(call{cert: listener, method: "GET", target: audio}, 200)
	if !bytes.Equal(full.Body.Bytes(), f.trackPayload) || full.Header().Get("ETag") != strconv.Quote(f.trackDigest) {
		t.Errorf("track audio body or ETag differs")
	}
	tag := full.Header().Get("ETag")
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("Range", "bytes=2-4")}, 206)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("Range", "bytes=2-4", "If-Range", tag)}, 206)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("Range", "bytes=2-4", "If-Range", `"stale"`)}, 200)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("If-None-Match", tag)}, 304)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("If-Match", `"stale"`)}, 412)
	if w := s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("Range", "bytes=30-40")}, 416); w.Header().Get("Content-Range") != fmt.Sprintf("bytes */%d", len(f.trackPayload)) {
		t.Errorf("416 Content-Range %q", w.Header().Get("Content-Range"))
	}
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("Range", "bytes=4-2")}, 416)
	s.do(call{cert: listener, method: "GET", target: audio, headers: hdr("Range", "bytes=0-1,3-4")}, 416)
	s.do(call{cert: listener, method: "GET", target: "/v1/tracks/" + hex0 + "/audio"}, 404)
	s.do(call{cert: listener, method: "HEAD", target: audio}, 200)
	s.do(call{cert: listener, method: "HEAD", target: audio, headers: hdr("Range", "bytes=0-3")}, 206)
	s.do(call{cert: listener, method: "HEAD", target: "/v1/tracks/" + hex0 + "/audio"}, 404)

	progress := "/v1/me/progress/" + book
	pos := fmt.Sprintf(`{"track_id":%q,"position_ms":700,"media_revision":%q,"completed":false}`, track, f.trackDigest)
	s.do(call{cert: listener, method: "GET", target: progress}, 404)
	s.do(call{cert: listener, method: "PUT", target: progress, body: pos}, 428)
	s.do(call{cert: listener, method: "PUT", target: progress, body: `{"nope":1}`, invalid: true}, 428) // preconditions before the body
	s.do(call{cert: listener, method: "PUT", target: progress, body: pos, headers: hdr("If-Match", `"`+hex0+`"`, "If-None-Match", "*")}, 400)
	w = s.do(call{cert: listener, method: "PUT", target: progress, body: pos, headers: hdr("If-None-Match", "*")}, 200)
	rev := w.Header().Get("ETag")
	s.do(call{cert: listener, method: "PUT", target: progress, body: pos, headers: hdr("If-None-Match", "*")}, 412)
	s.do(call{cert: listener, method: "PUT", target: progress, body: pos, headers: hdr("If-Match", `"`+hex0+`"`)}, 412)
	s.do(call{cert: listener, method: "PUT", target: progress, body: strings.Replace(pos, f.trackDigest, strings.Repeat("b", 64), 1), headers: hdr("If-Match", rev)}, 409)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/progress/" + hex0, body: pos, headers: hdr("If-None-Match", "*")}, 404)
	s.do(call{cert: listener, method: "PUT", target: progress, body: `{"track_id":1}`, headers: hdr("If-Match", rev), invalid: true}, 400)
	s.do(call{cert: listener, method: "PUT", target: progress, body: pos, headers: hdr("If-Match", rev)}, 200)
	s.do(call{cert: listener, method: "GET", target: progress}, 200)

	// --- podcasts
	shows := decode[struct {
		Shows []struct{ ID string } `json:"shows"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/shows?q=fixture&limit=10"}, 200))
	if len(shows.Shows) != 1 {
		t.Fatalf("seeded show not listed: %+v", shows)
	}
	show := shows.Shows[0].ID
	s.do(call{cert: listener, method: "GET", target: "/v1/shows?q=%01", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + hex0}, 404)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/follows/" + show}, 204)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/follows/" + hex0}, 404)
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + show}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + show + "?q=zzz&cursor=" + show + "&limit=0", invalid: true}, 200)
	type ep struct {
		ID      string `json:"id"`
		Title   string `json:"title"`
		Edition string `json:"edition_id"`
	}
	eps := decode[struct {
		Episodes []ep `json:"episodes"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + show + "/episodes"}, 200)).Episodes
	byTitle := map[string]ep{}
	for _, e := range eps {
		byTitle[e.Title] = e
	}
	epA, epB := byTitle["Episode A"], byTitle["Episode B"]
	if epA.ID == "" || epB.ID == "" || epA.Edition == "" {
		t.Fatalf("seeded episodes missing: %+v", eps)
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + show + "/episodes?limit=1&cursor=" + epA.ID}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + show + "/episodes?cursor=" + hexA}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + hex0 + "/episodes?cursor=" + hexA}, 404)
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + hex0 + "/episodes"}, 404)
	s.do(call{cert: listener, method: "GET", target: "/v1/shows/" + show + "/episodes?limit=101", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + epB.ID}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + hex0}, 404)

	f.seedPodcastBatch(t, "second", 2,
		podEpisode{key: "ep-a", title: "Episode A", published: "2026-12-01T10:00:00Z", audio: "episode a audio, second edition"},
		podEpisode{key: "ep-c", title: "Episode C", published: "2026-12-05T10:00:00.5+01:00", audio: "episode c audio"})
	for _, state := range []string{"", "?state=new", "?state=unfinished", "?state=played"} {
		s.do(call{cert: listener, method: "GET", target: "/v1/me/inbox" + state}, 200)
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/me/inbox?state=bogus", invalid: true}, 400)
	s.do(call{cert: listener, method: "GET", target: "/v1/me/inbox?cursor=" + hexA}, 400)

	epAudio := "/v1/episodes/" + epA.ID + "/audio"
	w = s.do(call{cert: listener, method: "GET", target: epAudio + "?edition=" + epA.Edition}, 200)
	etag := w.Header().Get("ETag")
	s.do(call{cert: listener, method: "GET", target: epAudio, headers: hdr("Range", "bytes=0-3")}, 206)
	s.do(call{cert: listener, method: "GET", target: epAudio, headers: hdr("If-None-Match", etag)}, 304)
	s.do(call{cert: listener, method: "GET", target: epAudio, headers: hdr("Range", "bytes=0-1,2-3")}, 416)
	s.do(call{cert: listener, method: "GET", target: epAudio + "?edition=" + hexA}, 409)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + epB.ID + "/audio"}, 409)
	s.do(call{cert: listener, method: "GET", target: "/v1/episodes/" + hex0 + "/audio"}, 404)
	s.do(call{cert: listener, method: "HEAD", target: epAudio}, 200)
	s.do(call{cert: listener, method: "HEAD", target: epAudio, headers: hdr("Range", "bytes=0-3")}, 206)
	s.do(call{cert: listener, method: "HEAD", target: "/v1/episodes/" + epB.ID + "/audio"}, 409)

	epProgress := "/v1/me/episodes/" + epA.ID + "/progress"
	epPos := func(edition string, accept bool) string {
		return fmt.Sprintf(`{"edition_id":%q,"position_ms":100,"completed":false,"accept_edition_change":%t}`, edition, accept)
	}
	s.do(call{cert: listener, method: "GET", target: epProgress}, 404)
	s.do(call{cert: listener, method: "PUT", target: epProgress, body: epPos(epA.Edition, false)}, 428)
	s.do(call{cert: listener, method: "PUT", target: epProgress, body: `{"nope":1}`, invalid: true}, 428) // preconditions before the body
	w = s.do(call{cert: listener, method: "PUT", target: epProgress, body: epPos(epA.Edition, false), headers: hdr("If-None-Match", "*")}, 200)
	epRev := w.Header().Get("ETag")
	s.do(call{cert: listener, method: "PUT", target: epProgress, body: epPos(epA.Edition, false), headers: hdr("If-Match", `"`+hex0+`"`)}, 412)
	s.do(call{cert: listener, method: "PUT", target: epProgress, body: epPos(hexA, false), headers: hdr("If-Match", epRev)}, 409)
	s.do(call{cert: listener, method: "PUT", target: epProgress, body: epPos("short", false), headers: hdr("If-Match", epRev), invalid: true}, 400)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/episodes/" + hex0 + "/progress", body: epPos(epA.Edition, false), headers: hdr("If-None-Match", "*")}, 404)
	s.do(call{cert: listener, method: "GET", target: epProgress}, 200)

	editions := decode[struct {
		Editions []struct {
			ID      string `json:"edition_id"`
			Current bool   `json:"current"`
		} `json:"editions"`
	}](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/episodes/" + epA.ID + "/editions"}, 200)).Editions
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/episodes/" + epA.ID + "/editions"}, 403)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/episodes/" + hex0 + "/editions"}, 404)
	candidate := ""
	for _, e := range editions {
		if !e.Current {
			candidate = e.ID
		}
	}
	if candidate == "" {
		t.Fatalf("second edition missing: %+v", editions)
	}
	approve := "/v1/admin/episodes/" + epA.ID + "/edition"
	s.do(call{cert: op, method: "POST", target: approve, body: `{"edition_id":"x"}`, invalid: true}, 400)
	s.do(call{cert: op, method: "POST", target: approve, body: `{"edition_id":"` + hexA + `"}`}, 404)
	s.do(call{cert: listener, method: "POST", target: approve, body: `{"edition_id":"` + candidate + `"}`}, 403)
	s.do(call{cert: op, method: "POST", target: approve, body: `{"edition_id":"` + candidate + `"}`}, 200)
	s.do(call{cert: listener, method: "GET", target: epAudio + "?edition=" + epA.Edition}, 409)
	s.do(call{cert: listener, method: "PUT", target: epProgress, body: epPos(candidate, false), headers: hdr("If-Match", epRev)}, 409)
	s.do(call{cert: listener, method: "PUT", target: epProgress, body: epPos(candidate, true), headers: hdr("If-Match", epRev)}, 200)

	stateURL := "/v1/me/episodes/" + epA.ID
	s.do(call{cert: listener, method: "PATCH", target: stateURL, body: `{"read":true,"pin":true}`}, 204)
	s.do(call{cert: listener, method: "PATCH", target: stateURL, body: `{}`, invalid: true}, 400)
	s.do(call{cert: listener, method: "PATCH", target: "/v1/me/episodes/" + hex0, body: `{"read":true}`}, 404)
	s.do(call{cert: listener, method: "PATCH", target: "/v1/me/episodes/" + epB.ID, body: `{"completed":true}`}, 204)

	s.do(call{cert: listener, method: "GET", target: "/v1/me/queue"}, 200)
	queue := fmt.Sprintf(`{"episode_ids":[%q,%q]}`, epB.ID, epA.ID)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: queue}, 428)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: `{"nope":1}`, invalid: true}, 428) // preconditions before the body
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: `{}`, headers: hdr("If-None-Match", "*"), invalid: true}, 400)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: `{"episode_ids":null}`, headers: hdr("If-None-Match", "*"), invalid: true}, 400)
	w = s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: queue, headers: hdr("If-None-Match", "*")}, 200)
	qrev := w.Header().Get("ETag")
	if put := w.Body.String(); !strings.Contains(put, `"next_playable_id":"`+epA.ID) {
		t.Errorf("queue PUT does not return the GET shape: %s", put)
	} else if g := s.do(call{cert: listener, method: "GET", target: "/v1/me/queue"}, 200); g.Body.String() != put {
		t.Errorf("queue PUT %s != GET %s", put, g.Body)
	}
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: queue, headers: hdr("If-None-Match", "*")}, 412)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: `{"episode_ids":["` + hex0 + `"]}`, headers: hdr("If-Match", qrev)}, 404)
	s.do(call{cert: listener, method: "PUT", target: "/v1/me/queue", body: `{"episode_ids":"x"}`, headers: hdr("If-Match", qrev), invalid: true}, 400)
	w = s.do(call{cert: listener, method: "GET", target: "/v1/me/queue"}, 200)
	if w.Header().Get("ETag") != qrev || !strings.Contains(w.Body.String(), `"next_playable_id":"`+epA.ID) {
		t.Errorf("queue read-back: %s %s", w.Header().Get("ETag"), w.Body)
	}

	// --- bookmarks and continue listening (both media kinds)
	bm := fmt.Sprintf(`{"book_id":%q,"track_id":%q,"position_ms":10,"media_revision":%q,"label":"Book mark"}`, book, track, f.trackDigest)
	for i, payload := range []string{bm, fmt.Sprintf(`{"episode_id":%q,"edition_id":%q,"position_ms":10,"label":"Durable"}`, epA.ID, candidate)} {
		d := call{cert: listener, method: "POST", target: "/v1/me/durable/bookmarks", body: payload, headers: hdr("Idempotency-Key", fmt.Sprintf("4278c2b3-7ce8-4ee8-95cc-1ae20297cb3%d", i))}
		first := s.do(d, 201)
		if again := s.do(d, 201); again.Header().Get("Idempotent-Replayed") != "true" || again.Body.String() != first.Body.String() {
			t.Error("bookmark identity changed")
		}
		id := decode[map[string]any](t, first)["id"].(string)
		s.do(call{cert: listener, method: "DELETE", target: "/v1/me/bookmarks/" + id}, 204)
		s.do(d, 410)
	}
	w = s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: bm}, 201)
	bookMark := decode[map[string]any](t, w)["id"].(string)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: fmt.Sprintf(`{"episode_id":%q,"edition_id":%q,"position_ms":10,"label":"Pod mark"}`, epA.ID, candidate)}, 201)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: fmt.Sprintf(`{"episode_id":%q,"edition_id":%q,"position_ms":10,"label":"Old"}`, epA.ID, epA.Edition)}, 409)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: strings.Replace(bm, f.trackDigest, strings.Repeat("c", 64), 1)}, 409)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: strings.Replace(bm, book, hex0, 1)}, 404)
	s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: strings.Replace(bm, "Book mark", " ", 1), invalid: true}, 400)
	var marks []string
	for _, l := range []string{"m3", "m1", "m4", "m2", "m5"} {
		marks = append(marks, decode[map[string]any](t, s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: strings.Replace(bm, "Book mark", l, 1)}, 201))["id"].(string))
	}
	listed := decode[struct {
		Bookmarks []struct {
			ID    string `json:"id"`
			Label string `json:"label"`
		} `json:"bookmarks"`
	}](t, s.do(call{cert: listener, method: "GET", target: "/v1/me/bookmarks"}, 200)).Bookmarks
	var order []string
	for _, b := range listed {
		order = append(order, b.Label)
	}
	if strings.Join(order, ",") != "Book mark,m3,m1,m4,m2,m5" {
		t.Errorf("bookmarks not in creation order: %v", order)
	}
	for _, id := range marks {
		s.do(call{cert: listener, method: "DELETE", target: "/v1/me/bookmarks/" + id}, 204)
	}
	// The 500 limit applies per kind: a full audiobook set refuses another
	// audiobook bookmark but not an episode bookmark.
	bulk := func(stmt string) {
		if e := f.app.Write(t.Context(), func(tx *sql.Tx) error {
			for range 499 {
				if _, e := tx.Exec(stmt, core.NewID(), bookMark); e != nil {
					return e
				}
			}
			return nil
		}); e != nil {
			t.Fatal(e)
		}
	}
	bulk("INSERT INTO bookmarks SELECT ?,account_id,book_id,track_id,position_ms,media_revision,'bulk',created_seq FROM bookmarks WHERE id=?")
	s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: bm}, 409)
	podMark := decode[map[string]any](t, s.do(call{cert: listener, method: "POST", target: "/v1/me/bookmarks", body: fmt.Sprintf(`{"episode_id":%q,"edition_id":%q,"position_ms":10,"label":"Second pod mark"}`, epA.ID, candidate)}, 201))["id"].(string)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/bookmarks/" + podMark}, 204)
	if e := f.app.Write(t.Context(), func(tx *sql.Tx) error {
		_, e := tx.Exec("DELETE FROM bookmarks WHERE label='bulk'")
		return e
	}); e != nil {
		t.Fatal(e)
	}
	s.do(call{method: "GET", target: "/v1/me/bookmarks"}, 401)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/bookmarks/" + bookMark}, 204)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/bookmarks/" + bookMark}, 404)
	w = s.do(call{cert: listener, method: "GET", target: "/v1/me/continue"}, 200)
	if !strings.Contains(w.Body.String(), `"episodes":[{`) || !strings.Contains(w.Body.String(), `"chapter":"Second"`) {
		t.Errorf("continue listening lacks a book or episode: %s", w.Body)
	}
	s.do(call{method: "GET", target: "/v1/me/continue"}, 401)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/follows/" + show}, 204)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/me/follows/" + hex0}, 404)
	s.do(call{method: "GET", target: "/v1/me/queue"}, 401)
	s.do(call{method: "GET", target: "/v1/admin/podcast-runs"}, 401)

	// --- music and the shared account routes
	musicScenarios(s, listener)
	// Removing the last library still allows account-specific deltas.
	type pageResult struct {
		Next string `json:"next_cursor"`
		More bool   `json:"has_more"`
	}
	var page pageResult
	for i := 0; i < 20; i++ {
		url := "/v1/sync?limit=500"
		if page.Next != "" {
			url += "&cursor=" + page.Next
		}
		page = decode[pageResult](t, s.do(call{cert: listener, method: "GET", target: url}, 200))
		if !page.More {
			break
		}
	}
	if page.More || page.Next == "" {
		t.Fatal("missing completed sync cursor")
	}
	s.do(call{cert: op, method: "PUT", target: "/v1/admin/accounts/listener/grants", body: `{"libraries":[]}`}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/sync?limit=500&cursor=" + page.Next}, 200)
	s.do(call{cert: op, method: "PUT", target: "/v1/admin/accounts/listener/grants", body: `{"libraries":["demo"]}`}, 200)

	// --- accounts, enrollment and renewal
	enrollmentScenarios(s, listener)

	// --- audit log
	auditScenarios(s, listener)

	// --- representations, transcoded audio, downloads (second server)
	transcodeScenarios(t, c)

	// --- coverage: every implemented operation saw a success and an error
	for _, o := range c.ops {
		if o.status() != "implemented" {
			continue
		}
		seen := c.observed[o.id()]
		ok, bad := false, false
		var got []int
		for code := range seen {
			got = append(got, code)
			ok = ok || code < 400
			bad = bad || code >= 400
		}
		sort.Ints(got)
		if !ok || !bad {
			t.Errorf("operation %s not covered on both success and error paths (saw %v)", o.id(), got)
		}
		t.Logf("%-28s statuses %v codes %v", o.id(), got, keys(c.errCodes[o.id()]))
	}
}

// enrollmentScenarios drives the account, enrollment, redemption (on the
// enrollment listener) and renewal operations.
func enrollmentScenarios(s *suite, listener *x509.Certificate) {
	t, f, op := s.t, s.f, s.f.operator
	hex0 := strings.Repeat("0", 32)
	js := func(v any) string { b, _ := json.Marshal(v); return string(b) }
	csr := func(k *mldsa.PrivateKey, challenge string) string {
		der, e := enroll.BuildCSR(k, challenge)
		if e != nil {
			t.Fatal(e)
		}
		return enroll.EncodeCSR(der)
	}
	key := func() *mldsa.PrivateKey {
		k, e := mldsa.GenerateKey(mldsa.MLDSA65())
		if e != nil {
			t.Fatal(e)
		}
		return k
	}
	redeem := func(code string, k *mldsa.PrivateKey, challenge string) string {
		return js(map[string]string{"code": code, "csr_pem": csr(k, challenge)})
	}

	s.do(call{cert: listener, method: "GET", target: "/v1/me"}, 200)
	s.do(call{cert: op, method: "GET", target: "/v1/me"}, 200)
	stranger, _ := newDeviceCert(t, "me-stranger")
	s.do(call{cert: stranger, method: "GET", target: "/v1/me"}, 403)
	s.do(call{method: "GET", target: "/v1/me"}, 401)

	// Accounts.
	s.do(call{cert: op, method: "GET", target: "/v1/admin/accounts"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/accounts"}, 403)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/accounts", body: `{"id":"contract","display_name":"Contract"}`}, 201)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/accounts", body: `{"id":"contract","display_name":"Contract"}`}, 409)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/accounts", body: `{"display_name":"Generated id"}`}, 201)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/accounts", body: `{"display_name":""}`, invalid: true}, 400)
	s.do(call{cert: listener, method: "POST", target: "/v1/admin/accounts", body: `{"display_name":"No"}`}, 403)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/accounts/contract"}, 200)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/accounts/ghost"}, 404)
	s.do(call{cert: op, method: "PATCH", target: "/v1/admin/accounts/contract", body: `{"display_name":"Contract account"}`}, 200)
	s.do(call{cert: op, method: "PATCH", target: "/v1/admin/accounts/ghost", body: `{"disabled":true}`}, 404)
	s.do(call{cert: op, method: "PATCH", target: "/v1/admin/accounts/operator", body: `{"disabled":true}`}, 409) // self_lockout
	opDevs := decode[struct {
		Devices []struct {
			ID     string `json:"id"`
			URI    string `json:"uri"`
			Active bool   `json:"active"`
		} `json:"devices"`
	}](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/devices?account_id=operator"}, 200))
	for _, d := range opDevs.Devices {
		if d.Active && d.URI == op.URIs[0].String() {
			s.do(call{cert: op, method: "DELETE", target: "/v1/admin/devices/" + d.ID}, 409) // self_lockout
		}
	}
	s.do(call{cert: op, method: "PATCH", target: "/v1/admin/accounts/contract", body: `{}`, invalid: true}, 400)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/devices?account_id=listener"}, 200)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/devices"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/devices"}, 403)
	for _, bad := range []string{"?account_id=%zz", "?account_id=a&account_id=b", "?other=1"} {
		s.do(call{cert: op, method: "GET", target: "/v1/admin/devices" + bad, invalid: true}, 400)
		s.do(call{cert: op, method: "GET", target: "/v1/admin/enrollments" + bad, invalid: true}, 400)
	}

	// Enrollments.
	s.do(call{cert: op, method: "GET", target: "/v1/admin/enrollments"}, 200)
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/enrollments"}, 403)
	create := func(account, label string, want int) map[string]any {
		t.Helper()
		w := s.do(call{cert: op, method: "POST", target: "/v1/admin/enrollments", body: js(map[string]string{"account_id": account, "device_label": label})}, want)
		return decode[map[string]any](t, w)
	}
	created := create("contract", "contract-phone", 201)
	code := created["code"].(string)
	if q, e := enroll.ParseQR(created["qr_payload"].(string)); e != nil || q.Code != code || q.EnrollAddress != "neptone.internal:8444" || q.APIAddress != "neptone.internal:8443" || q.ServerCASHA256 != f.lab.ServerRootSHA256() {
		t.Errorf("qr_payload %v %+v", e, q)
	}
	create("contract", "contract-phone", 409)
	create("operator", "contract-op", 409)
	create("ghost", "contract-ghost", 404)
	s.do(call{cert: op, method: "POST", target: "/v1/admin/enrollments", body: `{"account_id":"contract","device_label":"Bad Label"}`, invalid: true}, 400)
	spare := create("contract", "contract-spare", 201)["enrollment_id"].(string)
	s.do(call{cert: op, method: "DELETE", target: "/v1/admin/enrollments/" + spare}, 200)
	s.do(call{cert: op, method: "DELETE", target: "/v1/admin/enrollments/" + spare}, 409)
	s.do(call{cert: op, method: "DELETE", target: "/v1/admin/enrollments/" + hex0}, 404)
	s.do(call{cert: listener, method: "DELETE", target: "/v1/admin/enrollments/" + hex0}, 403)
	s.do(call{cert: op, method: "GET", target: "/v1/admin/enrollments?account_id=contract"}, 200)

	// Redemption on the enrollment listener.
	k := key()
	first := s.do(call{method: "POST", target: "/v1/enrollments/redeem", body: redeem(code, k, code)}, 201)
	again := s.do(call{method: "POST", target: "/v1/enrollments/redeem", body: redeem(code, k, code)}, 200)
	if first.Body.String() != again.Body.String() {
		t.Errorf("redeem replay differs")
	}
	s.do(call{method: "POST", target: "/v1/enrollments/redeem", body: redeem(code, key(), code)}, 403)
	s.do(call{method: "POST", target: "/v1/enrollments/redeem", body: redeem(code, k, "")}, 400)
	s.do(call{method: "POST", target: "/v1/enrollments/redeem", body: `{"code":1}`, invalid: true}, 400)
	s.do(call{method: "POST", target: "/v1/enrollments/redeem?x=1", body: redeem(code, k, code), invalid: true}, 404)
	var last int
	for range 12 {
		last = s.do(call{method: "POST", target: "/v1/enrollments/redeem", body: "{", invalid: true, remote: "198.51.100.7:4000"}, 0).Code
	}
	if last != 429 {
		t.Errorf("redeem rate limit: last status %d", last)
	}
	redeemed := decode[struct {
		Chain string `json:"certificate_chain_pem"`
	}](t, first)
	block, _ := pem.Decode([]byte(redeemed.Chain))
	leaf, e := x509.ParseCertificate(block.Bytes)
	if e != nil {
		t.Fatal(e)
	}
	s.do(call{cert: leaf, method: "GET", target: "/v1/me"}, 200)

	// Renewal.
	renew := func(cert *x509.Certificate, body string, want int) {
		t.Helper()
		s.do(call{cert: cert, method: "POST", target: "/v1/me/certificate", body: body}, want)
	}
	renew(leaf, js(map[string]string{"csr_pem": csr(k, "")}), 409)
	renew(leaf, js(map[string]string{"csr_pem": csr(key(), "challenge")}), 400)
	renew(op, js(map[string]string{"csr_pem": csr(key(), "")}), 403)
	renew(nil, js(map[string]string{"csr_pem": csr(key(), "")}), 401)
	renewed := key()
	renew(leaf, js(map[string]string{"csr_pem": csr(renewed, "")}), 201)
	renew(leaf, js(map[string]string{"csr_pem": csr(renewed, "")}), 200)
	renew(leaf, js(map[string]string{"csr_pem": csr(key(), "")}), 409)

	// Without an issuing intermediate nothing is issued.
	pending := create("contract", "contract-later", 201)["code"].(string)
	f.app.Enroll.SetBundle(tlstest.NewLab(t, tlstest.Options{NoIssuer: true}).Bundle(t))
	create("contract", "contract-none", 503)
	s.do(call{method: "POST", target: "/v1/enrollments/redeem", body: redeem(pending, key(), pending)}, 503)
	renew(leaf, js(map[string]string{"csr_pem": csr(key(), "")}), 503)
	f.app.Enroll.SetBundle(f.lab.Bundle(t))

	// A disabled account's devices are refused with account_disabled.
	s.do(call{cert: op, method: "PATCH", target: "/v1/admin/accounts/contract", body: `{"disabled":true}`}, 200)
	if w := s.do(call{cert: leaf, method: "GET", target: "/v1/me"}, 403); !strings.Contains(w.Body.String(), `"account_disabled"`) {
		t.Errorf("disabled account: %s", w.Body)
	}
	s.do(call{cert: op, method: "PATCH", target: "/v1/admin/accounts/contract", body: `{"disabled":false}`}, 200)
	s.do(call{cert: leaf, method: "GET", target: "/v1/me"}, 200)
}

// auditScenarios pages and searches the audit log the earlier scenarios wrote.
func auditScenarios(s *suite, listener *x509.Certificate) {
	t, op := s.t, s.f.operator
	type page struct {
		Entries []struct {
			ID, Actor, Operation, Target string
			CreatedAt                    string `json:"created_at"`
		} `json:"entries"`
		Next string `json:"next_cursor"`
	}
	all := decode[page](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/audit?limit=100"}, 200))
	if len(all.Entries) < 4 {
		t.Fatalf("audit log too short: %+v", all)
	}
	// Paging with limit=2 visits the same entries in the same order.
	var seen []string
	cursor := ""
	for range 200 {
		target := "/v1/admin/audit?limit=2"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		pg := decode[page](t, s.do(call{cert: op, method: "GET", target: target}, 200))
		for _, e := range pg.Entries {
			seen = append(seen, e.ID)
		}
		if pg.Next == "" {
			break
		}
		cursor = pg.Next
	}
	want := []string{}
	for _, e := range all.Entries {
		want = append(want, e.ID)
	}
	if strings.Join(seen, ",") != strings.Join(want, ",") || all.Next != "" {
		t.Errorf("paged audit differs from one page:\n%v\n%v", seen, want)
	}
	for i := 1; i < len(all.Entries); i++ {
		if all.Entries[i-1].CreatedAt < all.Entries[i].CreatedAt {
			t.Errorf("audit not newest first at %d", i)
		}
	}
	// Case-insensitive substring search on operation, actor and target.
	hit := decode[page](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/audit?q=REPLACE-gr"}, 200))
	if len(hit.Entries) == 0 {
		t.Errorf("q=REPLACE-gr found nothing")
	}
	for _, e := range hit.Entries {
		if e.Operation != "replace-grants" {
			t.Errorf("q=REPLACE-gr matched %+v", e)
		}
	}
	if pg := decode[page](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/audit?q=contract"}, 200)); len(pg.Entries) == 0 {
		t.Errorf("q=contract (target) found nothing")
	}
	if pg := decode[page](t, s.do(call{cert: op, method: "GET", target: "/v1/admin/audit?q=no-such-thing-at-all"}, 200)); len(pg.Entries) != 0 || pg.Next != "" {
		t.Errorf("unmatched q returned %+v", pg)
	}
	for _, bad := range []string{"?limit=0", "?limit=101", "?limit=x", "?limit=01", "?cursor=***", "?cursor=bm9wZQ", "?q=%01", "?q=" + strings.Repeat("a", 201), "?other=1", "?q=a&q=b", "?q=%zz", "?q=%", "?q=a;limit=2", "?=x", "?limit=2&q=%G0"} {
		s.do(call{cert: op, method: "GET", target: "/v1/admin/audit" + bad, invalid: true}, 400)
	}
	s.do(call{cert: listener, method: "GET", target: "/v1/admin/audit"}, 403)
	s.do(call{method: "GET", target: "/v1/admin/audit"}, 401)
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
