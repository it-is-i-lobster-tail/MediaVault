package api_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// A deliberately small YAML reader, enough for api/video.yaml: block
// mappings and sequences, flow sequences of scalars, quoted scalars and block
// scalars. Scalars stay strings. It exists because the repository may not
// depend on a YAML library.

type yline struct {
	indent int
	text   string
	raw    string
}

func parseYAML(src string) (any, error) {
	var ls []yline
	for _, raw := range strings.Split(src, "\n") {
		t := strings.TrimRight(raw, " \t\r")
		trim := strings.TrimLeft(t, " ")
		ls = append(ls, yline{indent: len(t) - len(trim), text: trim, raw: t})
	}
	p := &yparser{lines: ls}
	v := p.block(0, -1)
	if p.err != nil {
		return nil, p.err
	}
	return v, nil
}

type yparser struct {
	lines []yline
	i     int
	err   error
}

func (p *yparser) skipBlank() {
	for p.i < len(p.lines) && (p.lines[p.i].text == "" || strings.HasPrefix(p.lines[p.i].text, "#")) {
		p.i++
	}
}

// block parses the node starting at the current line, whose indent must be
// greater than parent.
func (p *yparser) block(_ int, parent int) any {
	p.skipBlank()
	if p.i >= len(p.lines) || p.lines[p.i].indent <= parent {
		return nil
	}
	ind := p.lines[p.i].indent
	if strings.HasPrefix(p.lines[p.i].text, "- ") || p.lines[p.i].text == "-" {
		var seq []any
		for {
			p.skipBlank()
			if p.i >= len(p.lines) || p.lines[p.i].indent != ind || !(strings.HasPrefix(p.lines[p.i].text, "- ") || p.lines[p.i].text == "-") {
				return seq
			}
			l := p.lines[p.i]
			rest := strings.TrimPrefix(strings.TrimPrefix(l.text, "-"), " ")
			if rest == "" {
				p.i++
				seq = append(seq, p.block(0, ind))
				continue
			}
			if _, _, ok := splitKey(rest); ok && !strings.HasPrefix(rest, "'") && !strings.HasPrefix(rest, `"`) {
				// "- key: value": a mapping whose first line sits after the dash.
				p.lines[p.i] = yline{indent: ind + 2, text: rest, raw: strings.Repeat(" ", ind+2) + rest}
				seq = append(seq, p.block(0, ind))
				continue
			}
			p.i++
			seq = append(seq, scalar(rest))
		}
	}
	m := map[string]any{}
	for {
		p.skipBlank()
		if p.i >= len(p.lines) || p.lines[p.i].indent != ind {
			return m
		}
		l := p.lines[p.i]
		k, v, ok := splitKey(l.text)
		if !ok {
			p.err = fmt.Errorf("yaml: line %d: not a mapping entry: %q", p.i+1, l.text)
			return m
		}
		p.i++
		switch {
		case v == "|" || v == ">" || v == "|-" || v == ">-" || v == "|+":
			var parts []string
			for p.i < len(p.lines) && (p.lines[p.i].text == "" || p.lines[p.i].indent > ind) {
				parts = append(parts, strings.TrimPrefix(p.lines[p.i].raw, strings.Repeat(" ", min(ind+2, len(p.lines[p.i].raw)))))
				p.i++
			}
			m[k] = strings.TrimRight(strings.Join(parts, "\n"), "\n")
		case v == "":
			m[k] = p.block(0, ind)
		default:
			m[k] = scalar(v)
		}
	}
}

func splitKey(s string) (k, v string, ok bool) {
	if strings.HasPrefix(s, "'") || strings.HasPrefix(s, `"`) {
		q := s[0]
		end := strings.IndexByte(s[1:], q)
		if end < 0 || len(s) < end+3 || s[end+2] != ':' {
			return "", "", false
		}
		return s[1 : end+1], strings.TrimSpace(s[end+3:]), true
	}
	i := strings.Index(s, ": ")
	if i < 0 {
		if strings.HasSuffix(s, ":") {
			return strings.TrimSuffix(s, ":"), "", true
		}
		return "", "", false
	}
	return s[:i], strings.TrimSpace(s[i+2:]), true
}

func scalar(s string) any {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		inner := strings.TrimSpace(s[1 : len(s)-1])
		out := []any{}
		if inner == "" {
			return out
		}
		for _, f := range strings.Split(inner, ",") {
			out = append(out, scalar(f))
		}
		return out
	}
	if len(s) >= 2 && (s[0] == '\'' && s[len(s)-1] == '\'' || s[0] == '"' && s[len(s)-1] == '"') {
		return s[1 : len(s)-1]
	}
	return s
}

// spec is the parsed api/video.yaml, or the core API's core.yaml.
type spec struct {
	root    map[string]any
	schemas map[string]any
	base    string
	// core is the core API's spec, which the video server also serves;
	// set on the video spec only.
	core *spec
}

// loadSpec reads the video API's spec, with the core API's alongside.
func loadSpec(t testing.TB) *spec {
	t.Helper()
	s := readSpec(t, filepath.Join("..", "..", "api", "video.yaml"), "/api/v1")
	s.core = readSpec(t, filepath.Join("..", "..", "..", "core", "api", "core.yaml"), "/core/v1")
	return s
}

func readSpec(t testing.TB, file, base string) *spec {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	v, err := parseYAML(string(b))
	if err != nil {
		t.Fatal(err)
	}
	root := v.(map[string]any)
	comps := root["components"].(map[string]any)
	return &spec{root: root, schemas: comps["schemas"].(map[string]any), base: base}
}

// forOp is the spec an operation belongs to.
func (s *spec) forOp(op specOp) *spec {
	if s.core != nil && strings.HasPrefix(op.path, s.core.base+"/") {
		return s.core
	}
	return s
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func asStr(v any) string {
	s, _ := v.(string)
	return s
}

// resolve follows a "$ref: '#/components/..." chain.
func (s *spec) resolve(n map[string]any) map[string]any {
	for n != nil {
		ref := asStr(n["$ref"])
		if ref == "" {
			return n
		}
		n = s.lookup(s.root, ref)
		if n == nil && s.core != nil {
			// A schema only the core API has (TokenSet, User, ...).
			n = s.lookup(s.core.root, ref)
		}
	}
	return nil
}

func (s *spec) lookup(root map[string]any, ref string) map[string]any {
	cur := any(root)
	for _, part := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
		cur = asMap(cur)[part]
	}
	return asMap(cur)
}

// operation is one spec operation.
type specOp struct {
	id, method, path string
	node             map[string]any
}

// operations lists every operation of the spec, and of the core spec with
// it. An id both have (getServerInfo) is the video API's, and the core
// API's is listed as "core." + id.
func (s *spec) operations() []specOp {
	var out []specOp
	ids := map[string]bool{}
	for path, pn := range asMap(s.root["paths"]) {
		for method, on := range asMap(pn) {
			switch method {
			case "get", "put", "post", "patch", "delete":
				n := asMap(on)
				if tags := asList(n["tags"]); len(tags) == 1 && tags[0] == "edge" {
					// Served on another origin (the edge's objects name),
					// not under this spec's base.
					continue
				}
				id := asStr(n["operationId"])
				ids[id] = true
				out = append(out, specOp{id: id, method: strings.ToUpper(method), path: s.base + path, node: n})
			}
		}
	}
	if s.core != nil {
		for _, op := range s.core.operations() {
			if ids[op.id] {
				op.id = "core." + op.id
			}
			out = append(out, op)
		}
	}
	return out
}

// responseSchema returns the JSON schema of a success response, or nil.
func (s *spec) responseSchema(op specOp, status string) map[string]any {
	s = s.forOp(op)
	r := s.resolve(asMap(asMap(op.node["responses"])[status]))
	c := asMap(asMap(r["content"])["application/json"])
	if c == nil {
		return nil
	}
	return s.resolve(asMap(c["schema"]))
}

// problemCodes are the codes documented on Problem.code.
func (s *spec) problemCodes(t testing.TB) map[string]bool {
	t.Helper()
	desc := asStr(asMap(asMap(asMap(s.schemas["Problem"])["properties"])["code"])["description"])
	if desc == "" {
		t.Fatal("Problem.code has no description to read the codes from")
	}
	out := map[string]bool{}
	for _, m := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(desc, -1) {
		if m[1] != "request_id" {
			out[m[1]] = true
		}
	}
	if len(out) < 15 {
		t.Fatalf("read only %d problem codes from the spec: %v", len(out), out)
	}
	// Core routes answer with the core spec's codes.
	if s.core != nil {
		for c := range s.core.problemCodes(t) {
			out[c] = true
		}
	}
	return out
}
