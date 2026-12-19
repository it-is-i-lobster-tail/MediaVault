package edge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
)

// fullPolicy uses every member of the document.
const fullPolicy = `{
  "revision": 7,
  "services": {
    "video": {"mode": "serve", "on_miss": "fetch", "search": "edge", "index": "placed", "index_seq": 2, "upload": "pass", "artwork": "placed", "hot_max_bytes": 200000000000},
    "music": {"mode": "off"},
    "audiobooks": {"mode": "pass", "search": "core", "upload": "off"},
    "podcasts": {"mode": "serve", "on_miss": "deny", "search": "off", "artwork": "on_demand", "hot_max_bytes": 20000000000},
    "web": {"mode": "pass"}
  },
  "hot": {"max_bytes": 250000000000},
  "cold": {"max_bytes": 2000000000000},
  "placements": [
    {"id": "0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b", "service": "video", "scope": "library", "ref_id": "4b1f0c8e-2d3a-4e5f-8a6b-7c8d9e0f1a2b", "tier": "cold", "objects": "originals"},
    {"id": "1c9b7a1f-7d58-4b9f-8b4d-2a3e4f5a6b7c", "service": "podcasts", "scope": "collection", "ref_id": "5c2a1d9f-3e4b-4f6a-9b7c-8d9e0f1a2b3c", "tier": "hot", "objects": "all"}
  ],
  "purge_seq": 3
}`

func compact(t *testing.T, s string) string {
	t.Helper()
	var b bytes.Buffer
	if err := json.Compact(&b, []byte(s)); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// sorted is the document with its members in name order.
func sorted(t *testing.T, s string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestPolicyRoundTrip(t *testing.T) {
	p, err := DecodePolicy([]byte(fullPolicy))
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(out), compact(t, fullPolicy); got != want {
		t.Fatalf("round trip changed the document:\n got %s\nwant %s", got, want)
	}
}

// TestPolicyMatchesSpecs: the same document decodes strictly into the
// policy types generated from both specs and comes back unchanged, so the
// Go names and the spec's are the same.
func TestPolicyMatchesSpecs(t *testing.T) {
	for name, v := range map[string]any{"edge.yaml": &edgegen.EdgePolicy{}, "core.yaml": &coregen.EdgePolicy{}} {
		dec := json.NewDecoder(strings.NewReader(fullPolicy))
		dec.DisallowUnknownFields()
		if err := dec.Decode(v); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		out, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := sorted(t, string(out)), sorted(t, fullPolicy); got != want {
			t.Errorf("%s: generated type changed the document:\n got %s\nwant %s", name, got, want)
		}
	}
}

func TestPolicyStrictDecode(t *testing.T) {
	for _, doc := range []string{
		strings.Replace(fullPolicy, `"purge_seq": 3`, `"purge_seq": 3, "extra": 1`, 1),
		strings.Replace(fullPolicy, `"web": {"mode": "pass"}`, `"web": {"mode": "pass"}, "photos": {"mode": "off"}`, 1),
		strings.Replace(fullPolicy, `"music": {"mode": "off"}`, `"music": {"mode": "off", "cache": true}`, 1),
		strings.Replace(fullPolicy, `"objects": "all"}`, `"objects": "all", "pin": true}`, 1),
		fullPolicy + " {}",
		`{"revision": "7"}`,
	} {
		if _, err := DecodePolicy([]byte(doc)); err == nil {
			t.Errorf("accepted %.80q...", doc[len(doc)-80:])
		}
	}
}

func TestDefaultPolicyIsAllOff(t *testing.T) {
	// A newly enrolled edge gets this policy: enabling an edge alone
	// passes nothing through it and places nothing on it.
	p := Default()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	if p.Revision != 0 || len(p.Placements) != 0 || p.PurgeSeq != 0 || p.Services != (ServicePolicies{}) {
		t.Errorf("default policy: %+v", p)
	}
	for _, sv := range Services {
		if p.Available(sv) || p.Mode(sv) != ModeOff || p.SearchAt(sv) != SearchOff {
			t.Errorf("%s: %+v", sv, p.Service(sv))
		}
	}
	b, _ := json.Marshal(p)
	q, err := DecodePolicy(b)
	if err != nil || q.Available(Video) {
		t.Fatalf("default does not survive JSON: %s %v", b, err)
	}
}

func TestPolicyHelpers(t *testing.T) {
	p, err := DecodePolicy([]byte(fullPolicy))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		sv               Service
		mode, search     string
		available        bool
		onMiss, art, upl string
	}{
		{Video, ModeServe, SearchEdge, true, OnMissFetch, ArtworkPlaced, UploadPass},
		{Music, ModeOff, SearchOff, false, "", "", ""},
		{Audiobooks, ModePass, SearchCore, true, "", "", UploadOff},
		{Podcasts, ModeServe, SearchOff, true, OnMissDeny, ArtworkOnDemand, ""},
		{Web, ModePass, SearchOff, true, "", "", ""},
	} {
		sp := p.Service(c.sv)
		if p.Mode(c.sv) != c.mode || p.SearchAt(c.sv) != c.search || p.Available(c.sv) != c.available ||
			sp.OnMiss != c.onMiss || sp.Artwork != c.art || sp.Upload != c.upl {
			t.Errorf("%s: mode %s search %s available %v service %+v", c.sv, p.Mode(c.sv), p.SearchAt(c.sv), p.Available(c.sv), sp)
		}
	}
	// Defaults fill in what is missing.
	p.Services.Video = &ServicePolicy{Mode: ModeServe}
	if sp := p.Service(Video); sp.OnMiss != OnMissFetch || sp.Search != SearchCore || sp.Upload != UploadPass || sp.Artwork != ArtworkPlaced || sp.Index != "" {
		t.Errorf("video defaults: %+v", sp)
	}
	p.Services.Video = &ServicePolicy{Mode: ModeServe, Search: SearchEdge}
	if sp := p.Service(Video); sp.Index != IndexAll || p.SearchAt(Video) != SearchEdge {
		t.Errorf("video with edge search: %+v", sp)
	}
	if p.Available("photos") || p.SearchAt("photos") != SearchOff {
		t.Error("an unknown service is available")
	}
}

// TestPolicyValidation: each bad field is refused, and named by its path;
// several problems are all reported at once.
func TestPolicyValidation(t *testing.T) {
	for _, c := range []struct{ old, new, field string }{
		{`"revision": 7`, `"revision": -1`, "revision"},
		{`"purge_seq": 3`, `"purge_seq": -3`, "purge_seq"},
		{`"hot": {"max_bytes": 250000000000}`, `"hot": {"max_bytes": -1}`, "hot.max_bytes"},
		{`"cold": {"max_bytes": 2000000000000}`, `"cold": {"max_bytes": -1}`, "cold.max_bytes"},
		{`"web": {"mode": "pass"}`, `"web": {"mode": "serve"}`, "services.web.mode"},
		{`"web": {"mode": "pass"}`, `"web": {"mode": "pass", "search": "core"}`, "services.web"},
		{`"web": {"mode": "pass"}`, `"web": {"mode": "pass", "search": "edge"}`, "services.web"},
		{`"web": {"mode": "pass"}`, `"web": {"mode": "pass", "upload": "off"}`, "services.web"},
		{`"music": {"mode": "off"}`, `"music": {"mode": "on"}`, "services.music.mode"},
		{`"music": {"mode": "off"}`, `"music": {}`, "services.music.mode"},
		{`"music": {"mode": "off"}`, `"music": {"mode": "off", "search": "core"}`, "services.music"},
		{`"on_miss": "fetch"`, `"on_miss": "maybe"`, "services.video.on_miss"},
		{`"search": "edge"`, `"search": "local"`, "services.video.search"},
		{`"search": "core", "upload": "off"`, `"search": "edge", "upload": "off"`, "services.audiobooks.search"},
		{`"search": "edge", "index": "placed"`, `"search": "core", "index": "placed"`, "services.video.index"},
		{`"index": "placed"`, `"index": "some"`, "services.video.index"},
		{`"index_seq": 2`, `"index_seq": -2`, "services.video.index_seq"},
		{`"upload": "pass", "artwork"`, `"upload": "maybe", "artwork"`, "services.video.upload"},
		{`"on_miss": "deny"`, `"on_miss": "deny", "upload": "pass"`, "services.podcasts.upload"},
		{`"artwork": "placed"`, `"artwork": "some"`, "services.video.artwork"},
		{`"hot_max_bytes": 200000000000`, `"hot_max_bytes": -1`, "services.video.hot_max_bytes"},
		{`"hot_max_bytes": 200000000000`, `"hot_max_bytes": 300000000000`, "services.video.hot_max_bytes"},
		{`"search": "core", "upload": "off"`, `"search": "core", "upload": "off", "on_miss": "fetch"`, "services.audiobooks.on_miss"},
		{`"search": "core", "upload": "off"`, `"search": "core", "upload": "off", "artwork": "all"`, "services.audiobooks.artwork"},
		{`"search": "core", "upload": "off"`, `"search": "core", "upload": "off", "hot_max_bytes": 1`, "services.audiobooks.hot_max_bytes"},
		{`"id": "0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b"`, `"id": "0B8A6F0E-6C47-4A8E-9A3C-1F2D3E4F5A6B"`, "placements[0].id"},
		{`"id": "1c9b7a1f-7d58-4b9f-8b4d-2a3e4f5a6b7c"`, `"id": "0b8a6f0e-6c47-4a8e-9a3c-1f2d3e4f5a6b"`, "placements[1].id"},
		{`"service": "video", "scope"`, `"service": "web", "scope"`, "placements[0].service"},
		{`"scope": "library"`, `"scope": "shelf"`, "placements[0].scope"},
		{`"ref_id": "4b1f0c8e-2d3a-4e5f-8a6b-7c8d9e0f1a2b"`, `"ref_id": "x"`, "placements[0].ref_id"},
		{`"tier": "cold"`, `"tier": "warm"`, "placements[0].tier"},
		{`"objects": "originals"`, `"objects": "some"`, "placements[0].objects"},
		{`"placements": [`, `"placements": null, "placements_": [`, "placements"},
	} {
		doc := strings.Replace(fullPolicy, c.old, c.new, 1)
		if doc == fullPolicy {
			t.Fatalf("%q is not in the policy", c.old)
		}
		var p Policy
		if err := json.Unmarshal([]byte(doc), &p); err != nil {
			t.Fatal(err)
		}
		err := p.Validate()
		var ve *ValidationError
		if !errors.As(err, &ve) {
			t.Errorf("%s: accepted (%v)", c.new, err)
			continue
		}
		found := false
		for _, pr := range ve.Problems {
			found = found || pr.Field == c.field
		}
		if !found {
			t.Errorf("%s: problems %v do not name %s", c.new, ve.Problems, c.field)
		}
	}

	// Every problem at once.
	var p Policy
	doc := strings.NewReplacer(`"revision": 7`, `"revision": -1`, `"tier": "cold"`, `"tier": "x"`, `"web": {"mode": "pass"}`, `"web": {"mode": "serve"}`).Replace(fullPolicy)
	if err := json.Unmarshal([]byte(doc), &p); err != nil {
		t.Fatal(err)
	}
	var ve *ValidationError
	if err := p.Validate(); !errors.As(err, &ve) || len(ve.Problems) != 3 {
		t.Fatalf("want 3 problems, got %v", err)
	}
	if !strings.Contains(ve.Error(), "placements[0].tier: ") {
		t.Errorf("message: %s", ve.Error())
	}
}

func TestPolicyPlacementLimit(t *testing.T) {
	p := Default()
	for i := 0; i <= MaxPlacements; i++ {
		p.Placements = append(p.Placements, Placement{
			ID: fmt.Sprintf("00000000-0000-4000-8000-%012x", i), Service: Video, Scope: ScopeItem,
			RefID: fmt.Sprintf("10000000-0000-4000-8000-%012x", i), Tier: TierCold, Objects: ObjectsOriginals,
		})
	}
	var ve *ValidationError
	if err := p.Validate(); !errors.As(err, &ve) || len(ve.Problems) != 1 || ve.Problems[0].Field != "placements" {
		t.Fatalf("1001 placements: %v", err)
	}
	p.Placements = p.Placements[:MaxPlacements]
	if err := p.Validate(); err != nil {
		t.Fatalf("1000 placements: %v", err)
	}
}

// TestSearchEdgeNeedsServe: search at the edge under pass is a field
// problem naming that service's search, shaped like every other (an off
// service is refused sooner: it takes only mode).
func TestSearchEdgeNeedsServe(t *testing.T) {
	for _, sv := range []string{"video", "music", "audiobooks"} {
		p := Default()
		sp := &ServicePolicy{Mode: ModePass, Search: SearchEdge, Upload: UploadOff}
		switch sv {
		case "video":
			p.Services.Video = sp
		case "music":
			p.Services.Music = sp
		case "audiobooks":
			p.Services.Audiobooks = sp
		}
		var ve *ValidationError
		if !errors.As(p.Validate(), &ve) {
			t.Errorf("%s: accepted", sv)
			continue
		}
		want := Problem{Field: "services." + sv + ".search", Message: "edge applies only under serve"}
		if !slices.Contains(ve.Problems, want) {
			t.Errorf("%s: problems %v, want %v", sv, ve.Problems, want)
		}
	}
}
