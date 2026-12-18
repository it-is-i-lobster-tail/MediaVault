package edgecore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// maxPolicyWait is the longest long poll the spec allows (wait_ms).
const maxPolicyWait = 30 * time.Second

// policyRecheck is how often a waiting poll reads the revisions again
// without being woken: a revision moved by another process, or by a write
// that wakes nobody here (a user disabled in core/auth), still ends the
// wait within it.
const policyRecheck = time.Second

// policyWrite bounds the write of a policy answer: the route is streaming,
// so the host sets no deadline of its own.
const policyWrite = 10 * time.Second

// maxWaitingPolls caps the policy polls one edge may have waiting at
// once. Its sync has one; a few more cover a connection the edge gave up
// on that the core has not noticed yet. Beyond it a poll that would wait
// is refused (429) rather than ending another: the edge's live poll is
// never the one cut short.
const maxWaitingPolls = 4

var errTooManyPolls = &httpapi.Error{Status: http.StatusTooManyRequests, Code: httpapi.CodeRateLimited, RetryAfter: 5 * time.Second, Detail: "too many waiting policy polls for this edge"}

// holdPoll takes a waiting slot of the edge; the returned func gives it
// back.
func (s *Service) holdPoll(edgeID string) (release func(), ok bool) {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	if s.polling[edgeID] >= maxWaitingPolls {
		return nil, false
	}
	s.polling[edgeID]++
	return func() {
		s.pollMu.Lock()
		defer s.pollMu.Unlock()
		if s.polling[edgeID]--; s.polling[edgeID] == 0 {
			delete(s.polling, edgeID)
		}
	}, true
}

// wakeup wakes every waiting policy poll at once: each waiter takes the
// current channel before it reads, and a change closes it.
type wakeup struct {
	mu sync.Mutex
	ch chan struct{}
}

func (w *wakeup) wait() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch == nil {
		w.ch = make(chan struct{})
	}
	return w.ch
}

func (w *wakeup) wake() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ch != nil {
		close(w.ch)
		w.ch = nil
	}
}

// EndWaits answers every waiting policy poll now, and every later one
// without waiting: the server is shutting down, and a graceful shutdown
// must not wait out a long poll.
func (s *Service) EndWaits() {
	s.ending.Store(true)
	s.waiters.wake()
}

// AccessChanged wakes the waiting policy polls after an access change
// committed (wired to core/access's OnChange), so a revoked share reaches
// the edge at once instead of at the next recheck.
func (s *Service) AccessChanged() { s.waiters.wake() }

// policyTag is the policy answer's ETag: the policy and access revisions.
func policyTag(policyRev, accessRev int64) string {
	return `"` + strconv.FormatInt(policyRev, 10) + "." + strconv.FormatInt(accessRev, 10) + `"`
}

// GetEdgePolicy answers the edge's policy at once, or, with If-None-Match
// naming the current pair, when either revision moves, else 304 after
// wait_ms. Nothing is held while it waits: each look is two plain reads
// (the edge's row, then the access revision, never a copy kept here), and
// a revoked or re-enrolled edge ends its wait with 401.
func (l link) GetEdgePolicy(ctx context.Context, r edgegen.GetEdgePolicyRequestObject) (edgegen.GetEdgePolicyResponseObject, error) {
	s := l.s
	c, ok := callerOf(ctx)
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	wait := time.Duration(0)
	if r.Params.WaitMs != nil {
		if *r.Params.WaitMs < 0 || time.Duration(*r.Params.WaitMs)*time.Millisecond > maxPolicyWait {
			return nil, httpapi.BadRequest("wait_ms: 0 to 30000")
		}
		wait = time.Duration(*r.Params.WaitMs) * time.Millisecond
	}
	deadline := time.Now().Add(wait)
	held := false
	for {
		woken := s.waiters.wait() // before the reads: a change after them still wakes this wait
		e, err := s.q.GetEdge(ctx, c.id)
		if errors.Is(err, sql.ErrNoRows) || err == nil && e.State != "active" {
			return nil, errEdgeRevoked
		}
		if err != nil {
			return nil, fmt.Errorf("edgecore: read edge: %w", err)
		}
		rev, err := s.access.Revision(ctx)
		if err != nil {
			return nil, fmt.Errorf("edgecore: access revision: %w", err)
		}
		tag := policyTag(e.PolicyRevision, rev)
		left := time.Until(deadline)
		if s.ending.Load() {
			left = 0
		}
		if r.Params.IfNoneMatch == nil || *r.Params.IfNoneMatch != tag {
			var p edgegen.EdgePolicy
			if err := json.Unmarshal([]byte(e.Policy), &p); err != nil {
				return nil, fmt.Errorf("edgecore: stored policy: %w", err)
			}
			now := s.now().UnixMilli()
			return policyAnswer{edgegen.GetEdgePolicy200JSONResponse{
				Body:    edgegen.EdgePolicyState{Policy: p, AccessRevision: rev, CoreTime: now},
				Headers: edgegen.GetEdgePolicy200ResponseHeaders{ETag: &tag, MediaVaultCoreTime: &now},
			}}, nil
		}
		if left <= 0 {
			now := s.now().UnixMilli()
			return policyAnswer{edgegen.GetEdgePolicy304Response{
				Headers: edgegen.GetEdgePolicy304ResponseHeaders{ETag: &tag, MediaVaultCoreTime: &now},
			}}, nil
		}
		if !held {
			release, ok := s.holdPoll(c.id)
			if !ok {
				return nil, errTooManyPolls
			}
			defer release()
			held = true
		}
		t := time.NewTimer(min(left, policyRecheck))
		select {
		case <-woken:
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return nil, ctx.Err()
		}
		t.Stop()
	}
}

// policyAnswer sets the write deadline the streaming route lacks.
type policyAnswer struct {
	edgegen.GetEdgePolicyResponseObject
}

func (a policyAnswer) VisitGetEdgePolicyResponse(w http.ResponseWriter) error {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(policyWrite))
	return a.GetEdgePolicyResponseObject.VisitGetEdgePolicyResponse(w)
}
