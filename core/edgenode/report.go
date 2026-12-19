package edgenode

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// reportEvery is how often the edge reports its state.
const reportEvery = time.Minute

// tierCounter is what the object server counts per service and tier
// since the last report; it comes with the object route (nil: zeros).
type tierCounter interface {
	TakeCounts(svc edge.Service, tier edgegen.EdgeTier) (hits, misses, evictions int64)
}

// indexReporter is the state of the in-memory search indexes; it comes
// with them (nil: none).
type indexReporter interface {
	IndexReports() []edgegen.EdgeIndexReport
}

// sendReports posts a report every reportEvery, and soon after a new
// policy is applied, until ctx ends or the core refuses the credential.
// Failures back off, doubling to 5 minutes.
func (n *node) sendReports(ctx context.Context) {
	every := n.reportEvery
	if every <= 0 {
		every = reportEvery
	}
	delay := every
	t := time.NewTimer(delay)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-n.reportNow:
		}
		err := n.report(ctx)
		switch {
		case errors.Is(err, errRevoked):
			n.refused()
			return
		case err != nil && ctx.Err() == nil:
			n.fail(codeReportFailed)
			delay = min(max(2*delay, firstBackoff), maxBackoff)
			n.log.Warn("edge report failed; retrying", "error", logging.Pathless(err), "retry_in", delay)
		default:
			delay = every
		}
		t.Reset(delay)
	}
}

// reportSoon asks for a report now; one asked already covers it.
func (n *node) reportSoon() {
	select {
	case n.reportNow <- struct{}{}:
	default:
	}
}

// report posts one report. It holds counts, ids and codes only: no
// title, file name, query, pass or ticket.
func (n *node) report(ctx context.Context) error {
	b, err := json.Marshal(n.reportBody())
	if err != nil {
		return fmt.Errorf("edgenode: report: %w", queryless(err))
	}
	status, _, _, err := n.call(func(bearer edgegen.RequestEditorFn) (*http.Response, error) {
		return n.link.PostEdgeReportWithBody(ctx, "application/json", bytes.NewReader(b), bearer)
	})
	switch {
	case err != nil:
		return err
	case status == http.StatusUnauthorized:
		return errRevoked
	case status != http.StatusOK:
		return fmt.Errorf("edgenode: report: the core answered %d", status)
	}
	return nil
}

func (n *node) reportBody() edgegen.EdgeReport {
	n.pmu.Lock()
	r := edgegen.EdgeReport{
		AppliedRevision: n.sy.applied, Version: n.version,
		Tiers: []edgegen.EdgeTierReport{}, Placements: []edgegen.EdgePlacementReport{},
		Indexes: []edgegen.EdgeIndexReport{}, Errors: slices.Clone(n.sy.errs),
	}
	if n.sy.hasOffset {
		off := n.sy.offset
		r.ClockOffsetMs = &off
	}
	policy := n.sy.policy
	n.pmu.Unlock()
	r.Placements = n.placementReports(policy)
	if r.Errors == nil {
		r.Errors = []edgegen.EdgeErrorReport{}
	}
	for _, tier := range []struct {
		name  edgegen.EdgeTier
		bytes map[edge.Service]int64
	}{{edgegen.EdgeTierHot, n.tiers.hot.Bytes()}, {edgegen.EdgeTierCold, n.tiers.cold.Bytes()}} {
		for _, svc := range held {
			t := edgegen.EdgeTierReport{Service: edgegen.EdgeService(svc), Tier: tier.name, Bytes: tier.bytes[svc]}
			if n.served != nil {
				t.Hits, t.Misses, t.Evictions = n.served.TakeCounts(svc, tier.name)
			}
			if t.Bytes != 0 || t.Hits != 0 || t.Misses != 0 || t.Evictions != 0 {
				r.Tiers = append(r.Tiers, t)
			}
		}
	}
	if n.indexes != nil {
		r.Indexes = append(r.Indexes, n.indexes.IndexReports()...)
	}
	return r
}
