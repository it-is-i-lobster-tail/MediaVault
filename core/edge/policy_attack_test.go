package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

const minimalPolicy = `{"revision":1,"services":{},"hot":{"max_bytes":100},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`

// TestPolicyMalformedDocuments: documents that must be refused whole.
func TestPolicyMalformedDocuments(t *testing.T) {
	if _, err := DecodePolicy([]byte(minimalPolicy)); err != nil {
		t.Fatalf("baseline refused: %v", err)
	}
	r := func(old, new string) string { return strings.Replace(minimalPolicy, old, new, 1) }
	cases := map[string]string{
		"empty":                  ``,
		"whitespace only":        ` `,
		"null document":          `null`,
		"array":                  `[]`,
		"string":                 `"x"`,
		"truncated":              minimalPolicy[:len(minimalPolicy)-1],
		"second document":        minimalPolicy + minimalPolicy,
		"trailing garbage":       minimalPolicy + " x",
		"trailing comma value":   minimalPolicy + ",",
		"trailing null":          minimalPolicy + "null",
		"trailing close brace":   minimalPolicy + "}",
		"NUL after":              minimalPolicy + "\x00",
		"BOM before":             "\ufeff" + minimalPolicy,
		"revision string":        r(`"revision":1`, `"revision":"1"`),
		"revision float":         r(`"revision":1`, `"revision":1.5`),
		"revision 1.0":           r(`"revision":1`, `"revision":1.0`),
		"revision exp":           r(`"revision":1`, `"revision":1e2`),
		"revision bool":          r(`"revision":1`, `"revision":true`),
		"revision negative":      r(`"revision":1`, `"revision":-1`),
		"revision overflow":      r(`"revision":1`, `"revision":9223372036854775808`),
		"revision huge":          r(`"revision":1`, `"revision":99999999999999999999999999`),
		"purge negative":         r(`"purge_seq":0`, `"purge_seq":-1`),
		"purge overflow":         r(`"purge_seq":0`, `"purge_seq":9223372036854775808`),
		"hot negative":           r(`"max_bytes":100`, `"max_bytes":-1`),
		"cold negative":          r(`"cold":{"max_bytes":0}`, `"cold":{"max_bytes":-5}`),
		"cold overflow":          r(`"cold":{"max_bytes":0}`, `"cold":{"max_bytes":9223372036854775808}`),
		"cold string":            r(`"cold":{"max_bytes":0}`, `"cold":{"max_bytes":"0"}`),
		"placements null":        r(`"placements":[]`, `"placements":null`),
		"placements missing":     r(`"placements":[],`, ``),
		"placements object":      r(`"placements":[]`, `"placements":{}`),
		"placement element null": r(`"placements":[]`, `"placements":[null]`),
		"services array":         r(`"services":{}`, `"services":[]`),
		"services string":        r(`"services":{}`, `"services":"off"`),
		"unknown service":        r(`"services":{}`, `"services":{"photos":{"mode":"off"}}`),
		"mode upper":             r(`"services":{}`, `"services":{"video":{"mode":"OFF"}}`),
		"mode Serve":             r(`"services":{}`, `"services":{"video":{"mode":"Serve"}}`),
		"mode trailing space":    r(`"services":{}`, `"services":{"video":{"mode":"serve "}}`),
		"mode empty":             r(`"services":{}`, `"services":{"video":{"mode":""}}`),
		"mode missing":           r(`"services":{}`, `"services":{"video":{}}`),
		"mode null":              r(`"services":{}`, `"services":{"video":{"mode":null,"search":"edge"}}`),
		"mode number":            r(`"services":{}`, `"services":{"video":{"mode":1}}`),
		"web serve":              r(`"services":{}`, `"services":{"web":{"mode":"serve"}}`),
		"web with search":        r(`"services":{}`, `"services":{"web":{"mode":"pass","search":"core"}}`),
		"web with hot":           r(`"services":{}`, `"services":{"web":{"mode":"pass","hot_max_bytes":1}}`),
		"off with search":        r(`"services":{}`, `"services":{"video":{"mode":"off","search":"core"}}`),
		"off with index_seq":     r(`"services":{}`, `"services":{"video":{"mode":"off","index_seq":3}}`),
		"pass with on_miss":      r(`"services":{}`, `"services":{"video":{"mode":"pass","on_miss":"fetch"}}`),
		"pass with artwork":      r(`"services":{}`, `"services":{"video":{"mode":"pass","artwork":"all"}}`),
		"pass with hot":          r(`"services":{}`, `"services":{"video":{"mode":"pass","hot_max_bytes":1}}`),
		"index without edge":     r(`"services":{}`, `"services":{"video":{"mode":"pass","search":"core","index":"all"}}`),
		"index without search":   r(`"services":{}`, `"services":{"video":{"mode":"pass","index":"all"}}`),
		"index bad":              r(`"services":{}`, `"services":{"video":{"mode":"serve","search":"edge","index":"some"}}`),
		"search bad":             r(`"services":{}`, `"services":{"video":{"mode":"pass","search":"both"}}`),
		"upload bad":             r(`"services":{}`, `"services":{"video":{"mode":"pass","upload":"on"}}`),
		"podcast upload pass":    r(`"services":{}`, `"services":{"podcasts":{"mode":"pass","upload":"pass"}}`),
		"podcast upload off":     r(`"services":{}`, `"services":{"podcasts":{"mode":"pass","upload":"off"}}`),
		"artwork bad":            r(`"services":{}`, `"services":{"video":{"mode":"serve","artwork":"none"}}`),
		"on_miss bad":            r(`"services":{}`, `"services":{"video":{"mode":"serve","on_miss":"wait"}}`),
		"hot_max over hot":       r(`"services":{}`, `"services":{"video":{"mode":"serve","hot_max_bytes":101}}`),
		"hot_max negative":       r(`"services":{}`, `"services":{"video":{"mode":"serve","hot_max_bytes":-1}}`),
		"hot_max overflow":       r(`"services":{}`, `"services":{"video":{"mode":"serve","hot_max_bytes":9223372036854775808}}`),
		"index_seq negative":     r(`"services":{}`, `"services":{"video":{"mode":"serve","index_seq":-1}}`),
		"index_seq overflow":     r(`"services":{}`, `"services":{"video":{"mode":"serve","index_seq":9223372036854775808}}`),
		"hot_max with hot 0": strings.Replace(r(`"services":{}`, `"services":{"video":{"mode":"serve","hot_max_bytes":1}}`),
			`"max_bytes":100`, `"max_bytes":0`, 1),
	}
	for name, doc := range cases {
		if p, err := DecodePolicy([]byte(doc)); err == nil {
			t.Errorf("%s: accepted: %+v", name, p)
		} else if p.Revision != 0 || len(p.Placements) != 0 {
			t.Errorf("%s: refused but returned a partial policy %+v", name, p)
		}
	}
}

// TestPolicyBoundaryValuesAccepted: the largest legal numbers.
func TestPolicyBoundaryValuesAccepted(t *testing.T) {
	doc := `{"revision":9223372036854775807,"services":{"video":{"mode":"serve","index_seq":9223372036854775807,"hot_max_bytes":9223372036854775807}},` +
		`"hot":{"max_bytes":9223372036854775807},"cold":{"max_bytes":9223372036854775807},"placements":[],"purge_seq":9223372036854775807}`
	p, err := DecodePolicy([]byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := json.Marshal(p); string(b) != doc {
		t.Errorf("round trip:\n%s\n%s", b, doc)
	}
	// hot_max_bytes equal to hot.max_bytes is allowed, zero limits are allowed
	if _, err := DecodePolicy([]byte(strings.Replace(minimalPolicy, `"services":{}`, `"services":{"video":{"mode":"serve","hot_max_bytes":100}}`, 1))); err != nil {
		t.Errorf("hot_max_bytes == hot.max_bytes refused: %v", err)
	}
}

// TestPolicyReportsEveryProblemWithItsPath: nothing is accepted partially and
// every problem is named with its JSON path in one error.
func TestPolicyReportsEveryProblemWithItsPath(t *testing.T) {
	id := "0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b"
	doc := fmt.Sprintf(`{"revision":-1,"services":{"video":{"mode":"bogus"},"music":{"mode":"pass","on_miss":"x","search":"y","index":"z","upload":"q","artwork":"w","hot_max_bytes":-3,"index_seq":-4},
	"audiobooks":{"mode":"off","search":"core"},"podcasts":{"mode":"serve","upload":"pass"},"web":{"mode":"serve"}},
	"hot":{"max_bytes":-1},"cold":{"max_bytes":-2},
	"placements":[{"id":"X","service":"web","scope":"s","ref_id":"r","tier":"t","objects":"o"},
	{"id":%q,"service":"video","scope":"item","ref_id":%q,"tier":"hot","objects":"all"},
	{"id":%q,"service":"video","scope":"item","ref_id":%q,"tier":"hot","objects":"originals"}],"purge_seq":-5}`, id, id, id, id)
	_, err := DecodePolicy([]byte(doc))
	var ve *ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("want a *ValidationError, got %T %v", err, err)
	}
	have := map[string]bool{}
	for _, p := range ve.Problems {
		have[p.Field] = true
		if p.Field == "" || p.Message == "" {
			t.Errorf("empty problem %+v", p)
		}
	}
	for _, f := range []string{"revision", "purge_seq", "hot.max_bytes", "cold.max_bytes", "services.video.mode",
		"services.music.on_miss", "services.music.search", "services.music.index", "services.music.upload", "services.music.artwork",
		"services.music.hot_max_bytes", "services.music.index_seq", "services.audiobooks", "services.podcasts.upload", "services.web.mode",
		"placements[0].id", "placements[0].service", "placements[0].scope", "placements[0].ref_id", "placements[0].tier", "placements[0].objects",
		"placements[2]"} {
		if !have[f] {
			t.Errorf("no problem named %q; got %v", f, ve.Problems)
		}
	}
	// the same id reused is reported at the repeat
	if !have["placements[2].id"] {
		t.Errorf("repeated id not reported at placements[2].id: %v", ve.Problems)
	}
}

// TestPolicyPlacementLimits: 1000 placements fit, 1001 do not.
func TestPolicyPlacementLimits(t *testing.T) {
	mk := func(n int) string {
		var sb strings.Builder
		for i := 0; i < n; i++ {
			if i > 0 {
				sb.WriteByte(',')
			}
			fmt.Fprintf(&sb, `{"id":"00000000-0000-4000-8000-%012x","service":"video","scope":"item","ref_id":"11111111-0000-4000-8000-%012x","tier":"cold","objects":"all"}`, i, i)
		}
		return strings.Replace(minimalPolicy, `"placements":[]`, `"placements":[`+sb.String()+`]`, 1)
	}
	if _, err := DecodePolicy([]byte(mk(MaxPlacements))); err != nil {
		t.Errorf("%d placements refused: %v", MaxPlacements, err)
	}
	if _, err := DecodePolicy([]byte(mk(MaxPlacements + 1))); err == nil {
		t.Errorf("%d placements accepted", MaxPlacements+1)
	}
	// ids: upper case, braces, urn, missing dashes, 35/37 chars
	for _, bad := range []string{"0B8A6F0E-6C47-4A8E-9A3C-1F2D3E4F5A6B", "{0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b}", "0b8a6f0e6c474a8e9a3c1f2d3e4f5a6b",
		"0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6", "0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b0", "urn:uuid:0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b", "0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6g", " 0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b"} {
		doc := strings.Replace(minimalPolicy, `"placements":[]`, fmt.Sprintf(`"placements":[{"id":%q,"service":"video","scope":"item","ref_id":"11111111-0000-4000-8000-000000000001","tier":"cold","objects":"all"}]`, bad), 1)
		if _, err := DecodePolicy([]byte(doc)); err == nil {
			t.Errorf("id %q accepted", bad)
		}
	}
	// the same thing in two tiers is fine; the same thing in the same tier is not
	two := func(tier2 string) string {
		return strings.Replace(minimalPolicy, `"placements":[]`, fmt.Sprintf(`"placements":[
		{"id":"00000000-0000-4000-8000-000000000001","service":"video","scope":"item","ref_id":"11111111-0000-4000-8000-000000000001","tier":"cold","objects":"all"},
		{"id":"00000000-0000-4000-8000-000000000002","service":"video","scope":"item","ref_id":"11111111-0000-4000-8000-000000000001","tier":%q,"objects":"all"}]`, tier2), 1)
	}
	if _, err := DecodePolicy([]byte(two("hot"))); err != nil {
		t.Errorf("same item in two tiers refused: %v", err)
	}
	if _, err := DecodePolicy([]byte(two("cold"))); err == nil {
		t.Error("same item twice in one tier accepted")
	}
}

// TestDefaultPolicyOnTheWire: the default policy marshals with every service
// absent (off), no placements as [] and passes its own validation again.
func TestDefaultPolicyOnTheWire(t *testing.T) {
	b, err := json.Marshal(Default())
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"revision":0,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`
	if string(b) != want {
		t.Errorf("default policy is %s", b)
	}
	if _, err := DecodePolicy(b); err != nil {
		t.Error(err)
	}
	for _, sv := range Services {
		if got := Default().Service(sv); got != (ServicePolicy{Mode: ModeOff}) {
			t.Errorf("%s: %+v", sv, got)
		}
	}
	// unknown service names are off too
	if Default().Available("photos") || Default().Available("") {
		t.Error("unknown service available")
	}
}
