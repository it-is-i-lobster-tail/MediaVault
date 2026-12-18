package scan

import (
	"fmt"
	"testing"
)

// TestReportCap: the cap is reserved per severity (decision 17), with a
// share of each kept for the probe and artwork phases.
func TestReportCap(t *testing.T) {
	r := &Report{}
	for i := range maxReportEntries + 10 {
		r.Info("x", fmt.Sprint(i), "m")
	}
	early := reportCap(sevInfo, false)
	e := r.Entries()
	if len(e) != early+1 || e[len(e)-1].Code != CodeTruncated {
		t.Fatalf("entries = %d, last %+v", len(e), e[len(e)-1])
	}
	r.Error("e", "x", "an error still lands")
	r.lateEntries()
	r.Info("late", "x", "a late info still lands")
	e = r.Entries()
	if e[len(e)-2].Code != "e" || e[len(e)-1].Code != "late" {
		t.Fatalf("last entries %+v", e[len(e)-2:])
	}
}
