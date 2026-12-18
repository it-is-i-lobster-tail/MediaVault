package edge

import (
	"errors"
	"strings"
	"testing"
)

// TestPolicyNamesAreExactAndOnce: encoding/json alone matches names
// without regard to case and keeps the last of repeated members; the
// policy decoder refuses both, whole, naming the member's JSON path. The
// first nine are the tester's cases.
func TestPolicyNamesAreExactAndOnce(t *testing.T) {
	const tail = `"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`
	pl := `{"id":"00000000-0000-4000-8000-000000000001","service":"video","scope":"item","ref_id":"11111111-0000-4000-8000-000000000001","tier":"cold","objects":"all"`
	for _, c := range []struct{ name, doc, field string }{
		{"Revision", `{"Revision":1,"services":{},` + tail, "Revision"},
		{"SERVICES", `{"revision":1,"SERVICES":{},` + tail, "SERVICES"},
		{"Video", `{"revision":1,"services":{"Video":{"mode":"off"}},` + tail, "services.Video"},
		{"Mode", `{"revision":1,"services":{"video":{"Mode":"pass"}},` + tail, "services.video.Mode"},
		{"Max_Bytes", `{"revision":1,"services":{},"hot":{"MAX_BYTES":5},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`, "hot.MAX_BYTES"},
		{"duplicate revision", `{"revision":1,"revision":2,"services":{},` + tail, "revision"},
		{"duplicate service", `{"revision":1,"services":{"video":{"mode":"serve"},"video":{"mode":"off"}},` + tail, "services.video"},
		{"duplicate services", `{"revision":1,"services":{"video":{"mode":"serve"}},"services":{},` + tail, "services"},
		{"duplicate placements", `{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"placements":[],"purge_seq":0}`, "placements"},
		{"duplicate in a placement", `{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[` + pl + `,"tier":"hot"}],"purge_seq":0}`, "placements[0].tier"},
		{"case in a placement", `{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[` + pl + `,"Tier":"hot"}],"purge_seq":0}`, "placements[0].Tier"},
		{"duplicate mode", `{"revision":1,"services":{"video":{"mode":"serve","mode":"off"}},` + tail, "services.video.mode"},
		{"duplicate in hot", `{"revision":1,"services":{},"hot":{"max_bytes":0,"max_bytes":9},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`, "hot.max_bytes"},
		{"duplicate inside an unknown member", `{"revision":1,"x":{"a":1,"a":2},"services":{},` + tail, "x"},
		{"type: revision string", `{"revision":"1","services":{},` + tail, "revision"},
		{"type: revision fraction", `{"revision":1.5,"services":{},` + tail, "revision"},
		{"type: revision exponent", `{"revision":1e2,"services":{},` + tail, "revision"},
		{"type: revision overflow", `{"revision":9223372036854775808,"services":{},` + tail, "revision"},
		{"type: revision null", `{"revision":null,"services":{},` + tail, "revision"},
		{"type: services array", `{"revision":1,"services":[],` + tail, "services"},
		{"type: service null", `{"revision":1,"services":{"video":null},` + tail, "services.video"},
		{"type: mode number", `{"revision":1,"services":{"video":{"mode":1}},` + tail, "services.video.mode"},
		{"type: hot_max_bytes overflow", `{"revision":1,"services":{"video":{"mode":"serve","hot_max_bytes":99999999999999999999}},` + tail, "services.video.hot_max_bytes"},
		{"type: placement null", `{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[null],"purge_seq":0}`, "placements[0]"},
		{"type: placement id number", `{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[{"id":1}],"purge_seq":0}`, "placements[0].id"},
		{"type: placements object", `{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":{},"purge_seq":0}`, "placements"},
		{"type: cold string", `{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":"0"},"placements":[],"purge_seq":0}`, "cold.max_bytes"},
		{"type: document an array", `[]`, "$"},
		{"type: document null", `null`, "$"},
	} {
		p, err := DecodePolicy([]byte(c.doc))
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: want a *ValidationError, got %+v, %v", c.name, p, err)
			continue
		}
		found := false
		for _, pr := range ve.Problems {
			found = found || pr.Field == c.field
			if strings.Contains(pr.Field, "Policy") || strings.Contains(pr.Field, "MaxBytes") || strings.Contains(pr.Message, "Go ") {
				t.Errorf("%s: names a Go type: %+v", c.name, pr)
			}
		}
		if !found {
			t.Errorf("%s: no problem at %q: %v", c.name, c.field, ve.Problems)
		}
	}
}

// TestPolicyBrokenJSONIsAnError: what is not one JSON document is an
// error, not a list of problems.
func TestPolicyBrokenJSONIsAnError(t *testing.T) {
	for _, doc := range []string{``, `{`, `{"revision":}`, minimalPolicy + `{}`, minimalPolicy + ` x`, "\ufeff" + minimalPolicy} {
		_, err := DecodePolicy([]byte(doc))
		var ve *ValidationError
		if err == nil || errors.As(err, &ve) {
			t.Errorf("%.30q: %v", doc, err)
		}
	}
}
