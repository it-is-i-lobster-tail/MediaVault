package edgecore

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
)

func edgeID(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", i+100) }

// TestOneLiveEdgeUnderConcurrentInserts: many writers create an edge at
// once through the writer gate; exactly one wins, every other gets an error
// and no row is left half made.
func TestOneLiveEdgeUnderConcurrentInserts(t *testing.T) {
	ctx := context.Background()
	d := openEdges(t)
	const n = 12
	var wg sync.WaitGroup
	errs := make([]error, n)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			errs[i] = write(t, d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeID(i), byte(i+1))) })
		}()
	}
	close(start)
	wg.Wait()
	won := 0
	for _, err := range errs {
		if err == nil {
			won++
		}
	}
	var live int
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM edges WHERE state <> 'revoked'`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if won != 1 || live != 1 {
		t.Fatalf("%d writers won, %d live edges", won, live)
	}
}

// TestOneLiveEdgeAcrossTransactions: two transactions that bypass the
// in-process writer gate (as a second server process would) still cannot
// both commit a live edge. Postgres only: SQLite's one writer cannot
// interleave two transactions in one process.
func TestOneLiveEdgeAcrossTransactions(t *testing.T) {
	if os.Getenv("MEDIAVAULT_TEST_POSTGRES_URL") == "" {
		t.Skip("needs MEDIAVAULT_TEST_POSTGRES_URL")
	}
	ctx := context.Background()
	d := openEdges(t)
	d.SetMaxOpenConns(8)
	tx1, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx1.Rollback()
	if err := edgedb.New(tx1).CreateEdge(ctx, newEdge(edgeID(1), 1)); err != nil {
		t.Fatal(err)
	}
	second := make(chan error, 1)
	go func() {
		tx2, err := d.BeginTx(ctx, nil)
		if err != nil {
			second <- err
			return
		}
		defer tx2.Rollback()
		if err := edgedb.New(tx2).CreateEdge(ctx, newEdge(edgeID(2), 2)); err != nil {
			second <- err
			return
		}
		second <- tx2.Commit()
	}()
	if err := tx1.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-second; err == nil {
		t.Fatal("two live edges were committed")
	}
	var live int
	if err := d.QueryRowContext(ctx, `SELECT COUNT(*) FROM edges WHERE state <> 'revoked'`).Scan(&live); err != nil || live != 1 {
		t.Fatalf("live edges: %d %v", live, err)
	}
}

// TestEnrolmentCodeIsSingleUseUnderRace: concurrent enrolments with one code,
// exactly one consumes it.
func TestEnrolmentCodeIsSingleUseUnderRace(t *testing.T) {
	ctx := context.Background()
	d := openEdges(t)
	if err := write(t, d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeA, 1)) }); err != nil {
		t.Fatal(err)
	}
	code := bytes.Repeat([]byte{1}, 32)
	const n = 10
	var wg sync.WaitGroup
	got := make([]int64, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cred := bytes.Repeat([]byte{byte(50 + i)}, 32)
			_ = write(t, d, func(q *edgedb.Queries) (err error) {
				got[i], err = q.EnrolEdge(ctx, edgedb.EnrolEdgeParams{CredentialHash: cred, Now: sql.NullInt64{Int64: 1500, Valid: true}, ID: edgeA, CodeHash: code})
				return err
			})
		}()
	}
	wg.Wait()
	var total int64
	for _, g := range got {
		total += g
	}
	if total != 1 {
		t.Fatalf("%d enrolments consumed one code", total)
	}
}

// TestRevokedEdgeStaysDead: nothing re-opens a revoked edge, and its
// credentials and code no longer match anything.
func TestRevokedEdgeStaysDead(t *testing.T) {
	ctx := context.Background()
	d := openEdges(t)
	if err := write(t, d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeA, 1)) }); err != nil {
		t.Fatal(err)
	}
	cred := bytes.Repeat([]byte{7}, 32)
	code := bytes.Repeat([]byte{1}, 32)
	at := sql.NullInt64{Int64: 1500, Valid: true}
	if n := rows(t, d, func(q *edgedb.Queries) (int64, error) {
		return q.EnrolEdge(ctx, edgedb.EnrolEdgeParams{CredentialHash: cred, Now: at, ID: edgeA, CodeHash: code})
	}); n != 1 {
		t.Fatal("enrol")
	}
	if n := rows(t, d, func(q *edgedb.Queries) (int64, error) { return q.RevokeEdge(ctx, edgeA) }); n != 1 {
		t.Fatal("revoke")
	}
	if _, err := edgedb.New(d).GetEdgeByCredential(ctx, cred); err != sql.ErrNoRows {
		t.Errorf("revoked credential still matches: %v", err)
	}
	if _, err := edgedb.New(d).GetEdgeByCode(ctx, code); err != sql.ErrNoRows {
		t.Errorf("revoked code still matches: %v", err)
	}
	for name, fn := range map[string]func(q *edgedb.Queries) (int64, error){
		"new code": func(q *edgedb.Queries) (int64, error) {
			return q.SetEdgeEnrolmentCode(ctx, edgedb.SetEdgeEnrolmentCodeParams{NewID: edgeB, CodeHash: bytes.Repeat([]byte{9}, 32), CodeExpiresAt: at, ID: edgeA})
		},
		"policy": func(q *edgedb.Queries) (int64, error) {
			return q.UpdateEdgePolicy(ctx, edgedb.UpdateEdgePolicyParams{Policy: `{}`, NextRevision: 1, ID: edgeA, Revision: 0})
		},
		"enrol": func(q *edgedb.Queries) (int64, error) {
			return q.EnrolEdge(ctx, edgedb.EnrolEdgeParams{CredentialHash: cred, Now: at, ID: edgeA, CodeHash: code})
		},
		"rotate": func(q *edgedb.Queries) (int64, error) {
			return q.RotateEdgeCredential(ctx, edgedb.RotateEdgeCredentialParams{NewHash: bytes.Repeat([]byte{8}, 32), Now: at, ID: edgeA, OldHash: cred})
		},
		"report": func(q *edgedb.Queries) (int64, error) {
			return q.StoreEdgeReport(ctx, edgedb.StoreEdgeReportParams{ID: edgeA, Now: at})
		},
	} {
		if n := rows(t, d, fn); n != 0 {
			t.Errorf("%s changed a revoked edge", name)
		}
	}
	// a state outside the three is refused by the schema
	if _, err := d.ExecContext(ctx, `UPDATE edges SET state = 'zombie' WHERE id = ?`, edgeA); err == nil {
		t.Error("an unknown state was stored")
	}
}
