package edgecore

import (
	"bytes"
	"context"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"
)

// TestLostRotationAnswer: an edge that lost a rotation's answer keeps its
// current credential and rotates again; the lost pending one is refused
// without revoking, the second is promoted by its first use, and the old
// one revokes only after the grace period.
func TestLostRotationAnswer(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	lost := e.rotate(r.Credential)
	e.use(r.Credential)
	second := e.rotate(r.Credential)
	e.problem(e.do("GET", "/edge/v1/policy", lost, nil), 401, "unauthenticated")
	if got := e.state(edgeA); got != "active" {
		t.Fatalf("a replaced pending credential left the edge %s", got)
	}
	e.use(second)
	e.use(second)
	e.problem(e.do("GET", "/edge/v1/policy", r.Credential, nil), 401, "unauthenticated")
	e.problem(e.do("GET", "/edge/v1/policy", lost, nil), 401, "unauthenticated")
	if got := e.state(edgeA); got != "active" {
		t.Fatalf("inside the grace period the edge is %s", got)
	}
	e.now = e.now.Add(previousCredentialGrace)
	e.problem(e.do("GET", "/edge/v1/policy", r.Credential, nil), 401, "edge_revoked")
	e.problem(e.do("GET", "/edge/v1/policy", second, nil), 401, "unauthenticated")
	want := []string{AuditRotate + " " + edgeA, AuditRotate + " " + edgeA, AuditPromote + " " + edgeA, AuditRevoke + " " + edgeA}
	if got := e.audit.all(); !slices.Equal(got, want) {
		t.Errorf("audit %q, want %q", got, want)
	}
	e.noSecretLogged(r.Credential, lost, second, r.TicketKey)
}

// TestStolenCredential: whichever holder of a copied credential rotates
// and uses the new one, the other presenting the old one after the grace
// period revokes the edge and both are out.
func TestStolenCredential(t *testing.T) {
	for _, thiefFirst := range []bool{true, false} {
		e := newLinkEnv(t)
		r := e.enrol(e.addEdge(edgeA))
		mine := e.rotate(r.Credential)
		e.use(mine)
		e.now = e.now.Add(previousCredentialGrace + time.Second)
		if thiefFirst {
			// the thief's copy is the one left behind
			e.problem(e.do("POST", "/edge/v1/credential", r.Credential, nil), 401, "edge_revoked")
		} else {
			e.problem(e.do("GET", "/edge/v1/policy", r.Credential, nil), 401, "edge_revoked")
		}
		e.problem(e.do("GET", "/edge/v1/policy", mine, nil), 401, "unauthenticated")
		e.problem(e.do("GET", "/edge/v1/policy", r.Credential, nil), 401, "unauthenticated")
		if got := e.state(edgeA); got != "revoked" {
			t.Fatalf("after theft the edge is %s", got)
		}
	}
}

// TestInFlightInsideTheGrace: requests sent with the previous credential
// just before the edge saved the new one are refused, never accepted and
// never revoking, until the grace period ends.
func TestInFlightInsideTheGrace(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	next := e.rotate(r.Credential)
	e.use(next)
	promoted := e.now
	for _, d := range []time.Duration{0, time.Second, previousCredentialGrace - time.Millisecond} {
		e.now = promoted.Add(d)
		e.problem(e.do("GET", "/edge/v1/policy", r.Credential, nil), 401, "unauthenticated")
		e.problem(e.do("POST", "/edge/v1/credential", r.Credential, nil), 401, "unauthenticated")
	}
	if got := e.state(edgeA); got != "active" {
		t.Fatalf("an in-flight request left the edge %s", got)
	}
	e.use(next)
}

// TestRotateWithPendingPromotesFirst: a rotation presented with the
// pending credential makes it current and answers a new pending one.
func TestRotateWithPendingPromotesFirst(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	p1 := e.rotate(r.Credential)
	p2 := e.rotate(p1)
	h1, _ := tokenHash(p1)
	h2, _ := tokenHash(p2)
	h0, _ := tokenHash(r.Credential)
	row, err := e.svc.q.GetEdge(context.Background(), edgeA)
	if err != nil || !bytes.Equal(row.CredentialHash, h1) || !bytes.Equal(row.PendingCredentialHash, h2) || !bytes.Equal(row.PrevCredentialHash, h0) {
		t.Fatalf("after rotating with the pending credential: %+v %v", row, err)
	}
	e.use(p1)
	e.use(p2)
}

// TestPromotionRacesOldCredential: calls with the old credential racing
// the new one's first use are either let through (the old one was still
// current) or refused, and never revoke the edge.
func TestPromotionRacesOldCredential(t *testing.T) {
	for range 10 {
		e := newLinkEnv(t)
		r := e.enrol(e.addEdge(edgeA))
		next := e.rotate(r.Credential)
		const n = 4
		got := make([]answer, n+1)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range n + 1 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				cred := r.Credential
				if i == n {
					cred = next
				}
				got[i] = e.do("GET", "/edge/v1/policy", cred, nil)
			}()
		}
		close(start)
		wg.Wait()
		if got[n].status != http.StatusNotImplemented {
			t.Fatalf("the new credential's first use: %d %s", got[n].status, got[n].body)
		}
		for _, a := range got[:n] {
			if a.status != http.StatusNotImplemented {
				e.problem(a, 401, "unauthenticated")
			}
		}
		if s := e.state(edgeA); s != "active" {
			t.Fatalf("a racing call left the edge %s", s)
		}
		e.use(next)
	}
}
