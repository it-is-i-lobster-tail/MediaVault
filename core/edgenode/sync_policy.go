package edgenode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// policyFile is the last policy the edge applied, written before it is
// applied: what a restart applies while the core cannot be reached. It
// holds ids and settings, never a title. Without it every service is off.
const policyFile = "policy.json"

const (
	// pollWait is the long poll's wait: below the link transport's 30 s
	// response header timeout.
	pollWait = 25 * time.Second
	// pollGap is the least time from one poll's start to the next's
	// (plus up to a quarter of it as jitter).
	pollGap = time.Second
	// firstBackoff doubles after each failure up to maxBackoff.
	firstBackoff = time.Second
	maxBackoff   = 5 * time.Minute
	// maxErrors is how many recent errors a report carries.
	maxErrors = 20
)

// synced is what the policy sync knows; node.pmu guards it.
type synced struct {
	policy edge.Policy // in effect
	// applied is the last revision the edge finished acting on, its
	// purge included: what reports say. pending is set while policy is
	// in effect but not yet fully acted on; the next answer retries it.
	applied int64
	pending bool
	// tag is the ETag of the last policy answer taken (applied, or
	// refused as invalid), sent as If-None-Match so the poll waits for
	// the next change.
	tag       string
	offset    int64 // own clock minus the core's, at the last answer
	hasOffset bool
	errs      []edgegen.EdgeErrorReport // newest first
}

// errorCode is a code a report may carry: a closed set, listed in the
// specs (EdgeErrorReport, EdgeErrorStatus), so no text other than these
// ever reaches the console.
type errorCode struct{ s string }

var (
	codePolicyUnavailable = errorCode{"policy_unavailable"}
	codePolicyInvalid     = errorCode{"policy_invalid"}
	codePolicyNotSaved    = errorCode{"policy_not_saved"}
	codeHotEvictFailed    = errorCode{"hot_evict_failed"}
	codeStateNotSaved     = errorCode{"state_not_saved"}
	codeReportFailed      = errorCode{"report_failed"}
	// codeIndexBuildFailed is for the search index, which this edge does
	// not build yet: listed so the contract is whole.
	codeIndexBuildFailed = errorCode{"index_build_failed"}
	// The inventory sync's (sync_inventory.go).
	codeInventoryUnavailable = errorCode{"inventory_unavailable"}
	codeRemoveFailed         = errorCode{"remove_failed"}
	codeObjectNoRoom         = errorCode{"object_no_room"}
	codeObjectNotVerified    = errorCode{"object_not_verified"}
	codeObjectWithdrawn      = errorCode{"object_withdrawn"}
	codeObjectFetchFailed    = errorCode{"object_fetch_failed"}
)

// errorCodes is every errorCode, for the test against the specs.
var errorCodes = []errorCode{codePolicyUnavailable, codePolicyInvalid, codePolicyNotSaved, codeHotEvictFailed, codeStateNotSaved, codeReportFailed, codeIndexBuildFailed,
	codeInventoryUnavailable, codeRemoveFailed, codeObjectNoRoom, codeObjectNotVerified, codeObjectWithdrawn, codeObjectFetchFailed}

// fail records an error by its code for the next report.
func (n *node) fail(code errorCode) {
	n.pmu.Lock()
	defer n.pmu.Unlock()
	n.sy.errs = append([]edgegen.EdgeErrorReport{{At: n.now().UnixMilli(), Code: code.s}}, n.sy.errs...)
	if len(n.sy.errs) > maxErrors {
		n.sy.errs = n.sy.errs[:maxErrors]
	}
}

// loadPolicy applies policy.json, or with none (or one that does not
// read) every service off.
func (n *node) loadPolicy(ctx context.Context) error {
	p := edge.Default()
	b, err := n.root.ReadFile(policyFile)
	switch {
	case err == nil:
		if q, err := edge.DecodePolicy(b); err == nil {
			p = q
		} else {
			n.log.Warn("policy.json does not read: every service is off until the core's policy arrives")
		}
	case !errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("edgenode: reading %s: %w", policyFile, unwrapPath(err))
	}
	// A failure is retried by the first policy answer.
	_ = n.apply(ctx, p)
	return nil
}

// apply puts p into effect on both tiers at once, and counts it applied
// only once both have finished acting on it: evictions and a purge done
// and the hot cache's purge counter saved in edge.json (so a restart does
// not purge again). Until then reports keep the previous revision and
// the next answer of the same revision applies it again.
func (n *node) apply(ctx context.Context, p edge.Policy) error {
	n.tiers.cold.SetPolicy(p)
	err := n.tiers.hot.SetPolicy(ctx, p)
	if err != nil {
		n.log.Warn("the hot cache could not evict all it should", "error", logging.Pathless(err))
		n.fail(codeHotEvictFailed)
	}
	n.pmu.Lock()
	n.sy.policy, n.sy.pending = p, true
	n.pmu.Unlock()
	if err != nil {
		return err
	}

	seq := n.tiers.hot.PurgeSeq()
	n.mu.Lock()
	if seq != n.st.purgeSeq {
		next := n.st
		next.purgeSeq = seq
		if err = n.save(next); err != nil {
			n.log.Warn("the purge counter could not be saved", "error", logging.Pathless(err))
			n.fail(codeStateNotSaved)
		}
	}
	n.mu.Unlock()
	if err != nil {
		return err
	}
	n.pmu.Lock()
	n.sy.applied, n.sy.pending = p.Revision, false
	n.pmu.Unlock()
	return nil
}

// syncPolicy long-polls the core for the policy until ctx ends or the
// core refuses the credential. Failures back off, doubling to 5 minutes;
// the last policy keeps applying meanwhile.
func (n *node) syncPolicy(ctx context.Context) {
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		began := time.Now()
		err := n.pollPolicy(ctx)
		switch {
		case errors.Is(err, errRevoked):
			n.refused()
			return
		case err != nil && ctx.Err() == nil:
			backoff = min(max(2*backoff, firstBackoff), maxBackoff)
			n.log.Warn("policy sync failed; retrying", "error", logging.Pathless(err), "retry_in", backoff)
			if !sleep(ctx, backoff) {
				return
			}
		default:
			backoff = 0
			// A poll the core answered at once (a 304 at its shutdown, a
			// proxy, a 200 whose tag did not stick) waits out the rest
			// of the gap, so the loop is bounded whatever the answers.
			if !sleep(ctx, pollGap-time.Since(began)+rand.N(pollGap/4)) {
				return
			}
		}
	}
}

// pollPolicy asks once, waiting for a change, and applies what arrives.
// A policy that does not validate is not applied: it is reported, and the
// poll waits for the next change.
func (n *node) pollPolicy(ctx context.Context) error {
	n.pmu.Lock()
	tag := n.sy.tag
	n.pmu.Unlock()
	wait := int32(pollWait.Milliseconds())
	params := &edgegen.GetEdgePolicyParams{WaitMs: &wait}
	if tag != "" {
		params.IfNoneMatch = &tag
	}
	status, header, body, err := n.call(func(bearer edgegen.RequestEditorFn) (*http.Response, error) {
		return n.link.GetEdgePolicy(ctx, params, bearer)
	})
	if err != nil {
		if ctx.Err() == nil { // not a shutdown
			n.fail(codePolicyUnavailable)
		}
		return err
	}
	received := n.now().UnixMilli()
	switch status {
	case http.StatusOK, http.StatusNotModified:
	case http.StatusUnauthorized:
		return errRevoked
	default:
		n.fail(codePolicyUnavailable)
		return fmt.Errorf("edgenode: policy: the core answered %d", status)
	}
	if t, err := strconv.ParseInt(header.Get("MediaVault-Core-Time"), 10, 64); err == nil {
		n.pmu.Lock()
		n.sy.offset, n.sy.hasOffset = received-t, true
		n.pmu.Unlock()
	}
	if status == http.StatusNotModified {
		return nil
	}
	newTag := header.Get("ETag")
	var a struct {
		Policy json.RawMessage `json:"policy"`
	}
	p, err := edge.Policy{}, json.Unmarshal(body, &a)
	if err == nil {
		p, err = edge.DecodePolicy(a.Policy)
	}
	if err != nil {
		// The problems can quote values; they are not logged.
		n.log.Warn("the core sent a policy that does not validate: keeping the last one")
		n.fail(codePolicyInvalid)
		n.setTag(newTag)
		return nil
	}
	n.pmu.Lock()
	same := p.Revision == n.sy.policy.Revision && !n.sy.pending
	n.pmu.Unlock()
	if !same {
		if err := writeAtomic(n.root, policyFile, a.Policy); err != nil {
			n.fail(codePolicyNotSaved)
			return err // not applied: the next try fetches it again
		}
		if err := n.apply(ctx, p); err != nil {
			return err // in effect, not yet applied: the next try retries it
		}
		n.log.Info("edge policy applied", "revision", p.Revision)
		n.reportSoon()
		n.pullSoon()
	}
	n.setTag(newTag)
	return nil
}

func (n *node) setTag(tag string) {
	n.pmu.Lock()
	n.sy.tag = tag
	n.pmu.Unlock()
}

// call makes one link call with the current credential, read whole. The
// credential cannot change while it runs: a rotation waits for it.
func (n *node) call(do func(edgegen.RequestEditorFn) (*http.Response, error)) (int, http.Header, []byte, error) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	resp, err := do(n.bearerOf(n.st.credential))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("edgenode: link: %w", queryless(err))
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return 0, nil, nil, fmt.Errorf("edgenode: link: %w", queryless(err))
	}
	return resp.StatusCode, resp.Header, b, nil
}

// refused logs, once for every loop, that the core no longer takes the
// credential; syncing stops.
func (n *node) refused() {
	n.refusedOnce.Do(func() {
		n.mu.RLock()
		id := n.st.edgeID
		n.mu.RUnlock()
		n.log.Error("the core refused the edge's credential: policy sync, inventory sync and reports stopped; the edge must be re-enrolled (give it a new enrolment code and remove edge.json)", "edge_id", id)
	})
}

// sleep waits d or until ctx ends; false when ctx ended.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
