//go:build neptone_system

package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/getkin/kin-openapi/openapi3filter"
	"github.com/getkin/kin-openapi/routers"
)

func init() {
	for _, ct := range []string{"audio/mpeg", "audio/mp4", "audio/ogg", "audio/flac", "audio/wav", "audio/x-wav", "audio/x-caf", "image/jpeg", "image/png", "image/webp"} {
		openapi3filter.RegisterBodyDecoder(ct, openapi3filter.FileBodyDecoder)
	}
}

// Contract validates live traffic against api/neptone.yaml. Plain object
// schemas are tightened to reject undeclared properties (as the contract
// tests do), so a field the server sends but the contract lacks is reported.
// E2E_CONTRACT_LAX=1 keeps the document as written.
type Contract struct {
	doc *openapi3.T
	ops []*contractOp

	mu       sync.Mutex
	observed map[string]map[string]int // operationId -> "status code" -> count
}

type contractOp struct {
	method, path string
	segs         []string
	item         *openapi3.PathItem
	op           *openapi3.Operation
}

func (o *contractOp) id() string       { return o.op.OperationID }
func (o *contractOp) enrollment() bool { return len(o.item.Servers) > 0 }
func (o *contractOp) status() string   { s, _ := o.op.Extensions["x-neptone-status"].(string); return s }
func (o *contractOp) String() string   { return o.method + " " + o.path }

// LoadContract parses and validates the document.
func LoadContract(path string) (*Contract, error) {
	loader := openapi3.NewLoader()
	doc, e := loader.LoadFromFile(path)
	if e != nil {
		return nil, e
	}
	if e = doc.Validate(context.Background()); e != nil {
		return nil, fmt.Errorf("invalid OpenAPI document: %w", e)
	}
	c := &Contract{doc: doc, observed: map[string]map[string]int{}}
	for p, item := range doc.Paths.Map() {
		for m, op := range item.Operations() {
			c.ops = append(c.ops, &contractOp{method: m, path: p, segs: strings.Split(strings.Trim(p, "/"), "/"), item: item, op: op})
		}
	}
	sort.Slice(c.ops, func(i, j int) bool { return c.ops[i].path+c.ops[i].method < c.ops[j].path+c.ops[j].method })
	if os.Getenv("E2E_CONTRACT_LAX") != "1" {
		strictify(doc)
	}
	return c, nil
}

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

func (c *Contract) match(method, path string) (*contractOp, map[string]string) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	var best *contractOp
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

// Exchange is one observed request/response pair.
type Exchange struct {
	Method     string
	URL        *url.URL // path starts with /v1
	ReqHeader  http.Header
	ReqBody    []byte
	Status     int
	RespHeader http.Header
	RespBody   []byte // possibly truncated for media
	Truncated  bool
	Enrollment bool // sent to the enrollment listener
	// InvalidRequest marks a request that deliberately violates the
	// contract; only the response is validated.
	InvalidRequest bool
	// Relayed marks a console /api/* response: body and status are checked,
	// the API's own header rules are not (the console sets its own).
	Relayed bool
}

// Check validates one exchange and returns human-readable violations.
func (c *Contract) Check(x *Exchange) []string {
	var out []string
	bad := func(f string, a ...any) { out = append(out, fmt.Sprintf(f, a...)) }
	path := strings.TrimPrefix(x.URL.Path, "/v1")
	o, params := c.match(x.Method, path)
	if o == nil {
		// An unknown route must still be a uniform 404 problem.
		if x.Status != 404 {
			bad("no operation in the contract for %s %s, and the server answered %d (want 404)", x.Method, x.URL.Path, x.Status)
		}
		return out
	}
	if o.enrollment() != x.Enrollment {
		bad("%s is served by the %s listener", o, map[bool]string{true: "enrollment", false: "main"}[o.enrollment()])
	}
	c.record(o.id(), x.Status)
	if o.status() != "implemented" {
		if x.Status == 404 {
			return out // planned routes answer 404 not_found until they ship
		}
		bad("%s (%s) is %q but the server answered %d", o, o.id(), o.status(), x.Status)
	}
	reqURL, respBody := x.URL, x.RespBody
	newReq := func() *http.Request {
		r, _ := http.NewRequest(x.Method, "https://neptone.internal:8443"+reqURL.RequestURI(), bytes.NewReader(x.ReqBody))
		for k, v := range x.ReqHeader {
			r.Header[k] = v
		}
		return r
	}
	route := &routers.Route{Spec: c.doc, Path: o.path, PathItem: o.item, Method: o.method, Operation: o.op}
	in := &openapi3filter.RequestValidationInput{Request: newReq(), PathParams: params, Route: route,
		Options: &openapi3filter.Options{AuthenticationFunc: openapi3filter.NoopAuthenticationFunc, MultiError: true}}
	if !x.InvalidRequest {
		if e := openapi3filter.ValidateRequest(context.Background(), in); e != nil {
			bad("test request violates the contract (mark it Invalid if deliberate): %v", flatten(e))
		}
	}
	h := x.RespHeader
	rid := h.Get("X-Request-ID")
	if !x.Relayed {
		cache := "private, no-cache"
		if o.id() == "getArtwork" && x.Status < 400 {
			cache = "private, max-age=31536000, immutable"
		}
		if o.enrollment() {
			cache = "no-store"
		}
		if h.Get("X-Neptone-Representation-State") == "streaming" {
			cache = "no-store"
		}
		plainServerError := o.enrollment() && (x.Status == 400 || x.Status == 431 || x.Status == 501) && !strings.HasPrefix(h.Get("Content-Type"), "application/json")
		if !plainServerError && (rid == "" || h.Get("X-Content-Type-Options") != "nosniff" || h.Get("Cache-Control") != cache) {
			bad("common headers: X-Request-ID=%q X-Content-Type-Options=%q Cache-Control=%q (want %q)", rid, h.Get("X-Content-Type-Options"), h.Get("Cache-Control"), cache)
		}
	}
	ref := o.op.Responses.Status(x.Status)
	if ref == nil || ref.Value == nil {
		bad("status %d is not declared for %s (%s); body %s", x.Status, o, o.id(), clip(x.RespBody))
		return out
	}
	resp := ref.Value
	if !x.Relayed {
		for name, hr := range resp.Headers {
			v, present := h.Get(name), len(h.Values(name)) > 0
			if hr.Value.Required && !present {
				bad("required header %s missing", name)
				continue
			}
			if !present || hr.Value.Schema == nil {
				continue
			}
			var val any = v
			if hr.Value.Schema.Value.Type.Is("integer") {
				n, e := strconv.ParseInt(v, 10, 64)
				if e != nil {
					bad("header %s=%q is not an integer", name, v)
					continue
				}
				val = float64(n)
			}
			if e := hr.Value.Schema.Value.VisitJSON(val); e != nil {
				bad("header %s=%q: %v", name, v, e)
			}
		}
	}
	ct := h.Get("Content-Type")
	if len(x.RespBody) > 0 && x.Method != "HEAD" && len(resp.Content) == 0 {
		bad("undeclared body %s", clip(x.RespBody))
	}
	isJSON := strings.HasPrefix(ct, "application/json")
	if x.Method != "HEAD" && x.Status != 304 && (isJSON || !x.Truncated) {
		rh := h.Clone()
		if x.Relayed {
			rh.Del("Content-Length")
		}
		rv := &openapi3filter.ResponseValidationInput{RequestValidationInput: in, Status: x.Status, Header: rh,
			Options: &openapi3filter.Options{IncludeResponseStatus: true, MultiError: true}}
		rv.SetBodyBytes(respBody)
		if e := openapi3filter.ValidateResponse(context.Background(), rv); e != nil {
			bad("response violates the contract: %v; body %s", flatten(e), clip(x.RespBody))
		}
	}
	if x.Status >= 400 && isJSON {
		var p struct {
			Code      string `json:"code"`
			RequestID string `json:"request_id"`
		}
		if e := json.Unmarshal(x.RespBody, &p); e != nil {
			bad("problem body: %v", e)
			return out
		}
		allowed, _ := resp.Extensions["x-neptone-error-codes"].([]any)
		if !slices.Contains(allowed, any(p.Code)) {
			bad("error code %q is not in x-neptone-error-codes %v for %d", p.Code, allowed, x.Status)
		}
		if !x.Relayed && p.RequestID != rid {
			bad("problem request_id %q != X-Request-ID %q", p.RequestID, rid)
		}
	}
	return out
}

func (c *Contract) record(id string, status int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.observed[id] == nil {
		c.observed[id] = map[string]int{}
	}
	c.observed[id][strconv.Itoa(status)]++
}

// Coverage writes which implemented operations and statuses the run saw.
func (c *Contract) Coverage(w io.Writer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen, total := 0, 0
	var missing []string
	for _, o := range c.ops {
		if o.status() != "implemented" {
			continue
		}
		total++
		if len(c.observed[o.id()]) > 0 {
			seen++
		} else {
			missing = append(missing, o.String())
		}
	}
	fmt.Fprintf(w, "implemented operations exercised: %d/%d\n", seen, total)
	for _, m := range missing {
		fmt.Fprintf(w, "  not exercised: %s\n", m)
	}
	ids := make([]string, 0, len(c.observed))
	for id := range c.observed {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		var parts []string
		for s, n := range c.observed[id] {
			parts = append(parts, fmt.Sprintf("%s×%d", s, n))
		}
		sort.Strings(parts)
		fmt.Fprintf(w, "%-40s %s\n", id, strings.Join(parts, " "))
	}
}

func flatten(e error) string {
	s := e.Error()
	s = strings.ReplaceAll(s, "\n", " | ")
	if len(s) > 1200 {
		s = s[:1200] + "…"
	}
	return s
}

func clip(b []byte) string {
	if len(b) > 400 {
		return fmt.Sprintf("%q…", b[:400])
	}
	return fmt.Sprintf("%q", b)
}
