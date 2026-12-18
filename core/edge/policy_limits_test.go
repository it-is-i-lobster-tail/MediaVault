package edge

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"
)

// largestPolicy is the largest legal policy: every member of every
// service with its longest value, the largest numbers and 1000 placements
// with the longest values.
func largestPolicy() Policy {
	sp := func(upload string) *ServicePolicy {
		return &ServicePolicy{Mode: ModeServe, OnMiss: OnMissFetch, Search: SearchEdge, Index: IndexPlaced, IndexSeq: math.MaxInt64,
			Upload: upload, Artwork: ArtworkOnDemand, HotMaxBytes: math.MaxInt64}
	}
	p := Policy{Revision: math.MaxInt64, PurgeSeq: math.MaxInt64,
		Services: ServicePolicies{Video: sp(UploadPass), Music: sp(UploadPass), Audiobooks: sp(UploadPass), Podcasts: sp(""), Web: &ServicePolicy{Mode: ModePass}},
		Hot:      TierLimit{MaxBytes: math.MaxInt64}, Cold: TierLimit{MaxBytes: math.MaxInt64}}
	for i := range MaxPlacements {
		p.Placements = append(p.Placements, Placement{ID: fmt.Sprintf("00000000-0000-4000-8000-%012x", i), Service: Audiobooks,
			Scope: ScopeCollection, RefID: fmt.Sprintf("11111111-0000-4000-8000-%012x", i), Tier: TierCold, Objects: ObjectsOriginals})
	}
	return p
}

func TestLargestPolicyFits(t *testing.T) {
	p := largestPolicy()
	if err := p.Validate(); err != nil {
		t.Fatal(err)
	}
	compact, _ := json.Marshal(p)
	indented, _ := json.MarshalIndent(p, "", "  ")
	for name, b := range map[string][]byte{"compact": compact, "indented": indented} {
		if len(b) > MaxPolicyBytes {
			t.Errorf("%s: %d bytes over %d", name, len(b), MaxPolicyBytes)
		}
		if _, err := DecodePolicy(b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		t.Logf("%s: %d bytes", name, len(b))
	}
}

// refusedCheaply decodes doc a few times and reports the slowest run and
// the allocations of one.
func refusedCheaply(t *testing.T, doc []byte) (time.Duration, float64) {
	t.Helper()
	var slowest time.Duration
	allocs := testing.AllocsPerRun(3, func() {
		start := time.Now()
		if _, err := DecodePolicy(doc); err == nil {
			t.Fatal("accepted")
		}
		slowest = max(slowest, time.Since(start))
	})
	return slowest, allocs
}

func TestOversizedPolicyIsRefusedBeforeParsing(t *testing.T) {
	many := []byte(`{"placements":[` + strings.Repeat(`{},`, 2_000_000) + `{}]}`)
	capPlusOne := []byte(minimalPolicy + strings.Repeat(" ", MaxPolicyBytes+1-len(minimalPolicy)))
	if len(capPlusOne) != MaxPolicyBytes+1 {
		t.Fatal(len(capPlusOne))
	}
	if _, err := DecodePolicy(capPlusOne[:MaxPolicyBytes]); err != nil {
		t.Fatalf("a document of exactly the cap: %v", err)
	}
	for name, doc := range map[string][]byte{"2M placements": many, "cap plus one byte": capPlusOne} {
		d, allocs := refusedCheaply(t, doc)
		if d > 100*time.Millisecond || allocs > 4 {
			t.Errorf("%s: %v, %.0f allocations", name, d, allocs)
		}
	}
}

// TestPolicyWorkStopsAtTheLimits: under the size cap, a document with
// as many placements as fit is refused with one problem for the list,
// its elements past the limit neither checked nor kept; a document with
// a problem in every placement reports MaxPolicyProblems, the last saying
// there are more; Validate on a built policy stops at the limit too.
func TestPolicyWorkStopsAtTheLimits(t *testing.T) {
	n := (MaxPolicyBytes - 64) / 3
	doc := []byte(`{"placements":[` + strings.Repeat(`{},`, n-1) + `{}]}`)
	var m0, m1 runtime.MemStats
	runtime.ReadMemStats(&m0)
	start := time.Now()
	_, err := DecodePolicy(doc)
	d := time.Since(start)
	runtime.ReadMemStats(&m1)
	var ve *ValidationError
	if !errors.As(err, &ve) || len(ve.Problems) != 1 || ve.Problems[0].Field != "placements" {
		t.Fatalf("%d placements: %v", n, err)
	}
	if mb := (m1.TotalAlloc - m0.TotalAlloc) >> 20; mb > 32 || d > 2*time.Second {
		t.Errorf("%d placements: %v, %d MB allocated", n, d, mb)
	}

	var sb strings.Builder
	for i := range MaxPlacements {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(`{"id":"x","service":"x","scope":"x","ref_id":"x","tier":"x","objects":"x"}`)
	}
	bad := strings.Replace(minimalPolicy, `"placements":[]`, `"placements":[`+sb.String()+`]`, 1)
	_, err = DecodePolicy([]byte(bad))
	if !errors.As(err, &ve) || len(ve.Problems) != MaxPolicyProblems || !strings.Contains(ve.Problems[MaxPolicyProblems-1].Message, "more") {
		t.Fatalf("problems: %v", err)
	}

	p := Default()
	p.Placements = make([]Placement, 2_000_000)
	start = time.Now()
	err = p.Validate()
	if !errors.As(err, &ve) || len(ve.Problems) != 1 || time.Since(start) > 100*time.Millisecond {
		t.Errorf("Validate of 2M placements: %v in %v", err, time.Since(start))
	}
}
