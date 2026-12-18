package edge

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func problemFields(t *testing.T, doc string) []string {
	t.Helper()
	_, err := DecodePolicy([]byte(doc))
	if err == nil {
		t.Fatalf("accepted %.120s", doc)
	}
	var ve *ValidationError
	if !errors.As(err, &ve) {
		return nil
	}
	var out []string
	for _, p := range ve.Problems {
		out = append(out, p.Field)
	}
	return out
}

func TestPolicyShapeNestedAndEscaped(t *testing.T) {
	const tail = `"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`
	pl := `{"id":"00000000-0000-4000-8000-000000000001","service":"video","scope":"item","ref_id":"11111111-0000-4000-8000-000000000001","tier":"cold","objects":"all"`
	for name, tc := range map[string]struct{ doc, field string }{
		"dup inside a service":     {`{"revision":1,"services":{"video":{"mode":"serve","mode":"off"}},` + tail, "services.video.mode"},
		"dup inside hot":           {`{"revision":1,"services":{},"hot":{"max_bytes":1,"max_bytes":2},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`, "hot.max_bytes"},
		"dup inside placement":     {`{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[` + pl + `,"tier":"hot"}],"purge_seq":0}`, "placements[0].tier"},
		"dup in second placement":  {`{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[` + pl + `},` + strings.Replace(pl, "000000000001", "000000000002", 2) + `,"scope":"item"}],"purge_seq":0}`, "placements[1].scope"},
		"escaped dup":              {`{"revision":1,"\u0073ervices":{},"services":{},` + tail, "services"},
		"escaped name twice":       {`{"revision":1,"\u0073ervices":{},"\u0073ervices":{},` + tail, "services"},
		"escaped in nested":        {`{"revision":1,"services":{"video":{"mod\u0065":"off","mode":"off"}},` + tail, "services.video.mode"},
		"case differs":             {`{"revision":1,"services":{"video":{"Mode":"off"}},` + tail, "services.video.Mode"},
		"case differs nested name": {`{"revision":1,"services":{"VIDEO":{"mode":"off"}},` + tail, "services.VIDEO"},
		"unicode lookalike":        {`{"revision":1,"s\u0435rvices":{},` + tail, ""},
		"fullwidth":                {`{"revision":1,"ｓervices":{},` + tail, ""},
		"null block":               {`{"revision":1,"services":null,` + tail, "services"},
		"null hot":                 {`{"revision":1,"services":{},"hot":null,"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`, "hot"},
		"null in service":          {`{"revision":1,"services":{"video":null},` + tail, "services.video"},
		"number as string":         {`{"revision":"1","services":{},` + tail, "revision"},
		"string as number":         {`{"revision":1,"services":{"video":{"mode":1}},` + tail, "services.video.mode"},
		"array for object":         {`{"revision":1,"services":[],` + tail, "services"},
		"object for array":         {`{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":{},"purge_seq":0}`, "placements"},
		"fraction":                 {`{"revision":1.5,"services":{},` + tail, "revision"},
		"exponent":                 {`{"revision":1e2,"services":{},` + tail, "revision"},
		"overflow":                 {`{"revision":9223372036854775808,"services":{},` + tail, "revision"},
		"null placement element":   {`{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[null],"purge_seq":0}`, "placements[0]"},
		"unknown member nested":    {`{"revision":1,"services":{"video":{"mode":"off","x":1}},` + tail, "services.video.x"},
	} {
		got := problemFields(t, tc.doc)
		if tc.field == "" {
			continue // only needs refusing
		}
		found := false
		for _, f := range got {
			if f == tc.field {
				found = true
			}
		}
		if !found {
			t.Errorf("%s: want a problem at %q, got %v", name, tc.field, got)
		}
	}
	// refused as a whole, whatever follows or precedes
	for name, doc := range map[string]string{
		"bom":              "\ufeff" + minimalPolicy,
		"line comment":     minimalPolicy + "\n// x",
		"block comment":    "/* x */" + minimalPolicy,
		"comment inside":   strings.Replace(minimalPolicy, `"revision":1,`, `"revision":1, /* x */`, 1),
		"trailing data":    minimalPolicy + " {}",
		"trailing garbage": minimalPolicy + " x",
		"trailing comma":   strings.Replace(minimalPolicy, `"purge_seq":0}`, `"purge_seq":0,}`, 1),
		"single quotes":    strings.ReplaceAll(minimalPolicy, `"`, `'`),
	} {
		if _, err := DecodePolicy([]byte(doc)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	// a valid document written with an escaped member name is that member
	if p, err := DecodePolicy([]byte(strings.Replace(minimalPolicy, `"revision"`, `"\u0072evision"`, 1))); err != nil || p.Revision != 1 {
		t.Errorf("escaped name of a real member: %+v %v", p, err)
	}
}

// TestPolicyDeepAndLong: a hostile document is refused in bounded time and
// memory (encoding/json's own depth limit is 10000 for the decoder).
func TestPolicyDeepAndLong(t *testing.T) {
	for name, doc := range map[string]string{
		"deep arrays":  strings.Repeat("[", 1_000_000) + strings.Repeat("]", 1_000_000),
		"deep objects": `{"revision":1,"x":` + strings.Repeat(`{"a":`, 200_000) + "1" + strings.Repeat("}", 200_000) + "}",
		"deep unknown": `{"services":{"video":{"mode":"off","x":` + strings.Repeat("[", 500_000) + strings.Repeat("]", 500_000) + `}}}`,
		"long string":  `{"revision":1,"services":{"video":{"mode":"` + strings.Repeat("a", 50<<20) + `"}}}`,
		"many members": `{` + strings.Repeat(`"a":1,`, 2_000_000) + `"b":1}`,
	} {
		start := time.Now()
		_, err := DecodePolicy([]byte(doc))
		d := time.Since(start)
		if err == nil {
			t.Errorf("%s accepted", name)
		}
		if d > 5*time.Second {
			t.Errorf("%s took %v", name, d)
		}
		t.Logf("%s: %d bytes refused in %v", name, len(doc), d)
	}
}
