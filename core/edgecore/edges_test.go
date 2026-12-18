package edgecore

import (
	"bytes"
	"context"
	"database/sql"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
)

func openEdges(t *testing.T) *sql.DB {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}

// write runs one statement in its own transaction (on Postgres a failed
// statement ends its transaction).
func write(t *testing.T, d *sql.DB, fn func(q *edgedb.Queries) error) error {
	t.Helper()
	return db.Tx(context.Background(), d, func(tx *sql.Tx) error { return fn(edgedb.New(tx)) })
}

func rows(t *testing.T, d *sql.DB, fn func(q *edgedb.Queries) (int64, error)) int64 {
	t.Helper()
	var n int64
	if err := write(t, d, func(q *edgedb.Queries) (err error) { n, err = fn(q); return err }); err != nil {
		t.Fatal(err)
	}
	return n
}

func newEdge(id string, code byte) edgedb.CreateEdgeParams {
	return edgedb.CreateEdgeParams{
		ID: id, Name: "edge", ObjectUrl: "https://objects.example", CodeHash: bytes.Repeat([]byte{code}, 32),
		CodeExpiresAt: sql.NullInt64{Int64: 2000, Valid: true}, Policy: `{"revision":0}`, PolicyRevision: 0, CreatedAt: 1000,
	}
}

const (
	edgeA = "00000000-0000-4000-8000-00000000000a"
	edgeB = "00000000-0000-4000-8000-00000000000b"
)

// TestOneLiveEdge: the schema itself allows at most one edge that is not
// revoked.
func TestOneLiveEdge(t *testing.T) {
	ctx := context.Background()
	d := openEdges(t)
	if err := write(t, d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeA, 1)) }); err != nil {
		t.Fatal(err)
	}
	if err := write(t, d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeB, 2)) }); err == nil {
		t.Fatal("a second live edge was created")
	}
	if n := rows(t, d, func(q *edgedb.Queries) (int64, error) { return q.RevokeEdge(ctx, edgeA) }); n != 1 {
		t.Fatalf("revoke: %d rows", n)
	}
	if err := write(t, d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeB, 2)) }); err != nil {
		t.Fatalf("an edge after the revoked one: %v", err)
	}
}

// TestEdgeLifecycle: enrolment consumes the code, the policy update checks
// the revision in the statement, rotation keeps the previous credential.
func TestEdgeLifecycle(t *testing.T) {
	ctx := context.Background()
	d := openEdges(t)
	if err := write(t, d, func(q *edgedb.Queries) error { return q.CreateEdge(ctx, newEdge(edgeA, 1)) }); err != nil {
		t.Fatal(err)
	}
	code := bytes.Repeat([]byte{1}, 32)
	cred1, cred2 := bytes.Repeat([]byte{7}, 32), bytes.Repeat([]byte{8}, 32)
	at := func(ms int64) sql.NullInt64 { return sql.NullInt64{Int64: ms, Valid: true} }
	enrol := func(now int64) int64 {
		return rows(t, d, func(q *edgedb.Queries) (int64, error) {
			return q.EnrolEdge(ctx, edgedb.EnrolEdgeParams{CredentialHash: cred1, Now: at(now), Version: sql.NullString{String: "1", Valid: true}, ID: edgeA, CodeHash: code})
		})
	}
	if n := enrol(2000); n != 0 {
		t.Fatal("enrolled with an expired code")
	}
	if n := enrol(1500); n != 1 {
		t.Fatal("enrolment refused")
	}
	if n := enrol(1500); n != 0 {
		t.Fatal("the code was used twice")
	}

	policy := func(rev, next int64) int64 {
		return rows(t, d, func(q *edgedb.Queries) (int64, error) {
			return q.UpdateEdgePolicy(ctx, edgedb.UpdateEdgePolicyParams{Policy: `{}`, NextRevision: next, ID: edgeA, Revision: rev})
		})
	}
	if policy(0, 1) != 1 || policy(0, 1) != 0 || policy(1, 2) != 1 {
		t.Fatal("the policy update does not check the revision")
	}

	if n := rows(t, d, func(q *edgedb.Queries) (int64, error) {
		return q.RotateEdgeCredential(ctx, edgedb.RotateEdgeCredentialParams{NewHash: cred2, Now: at(1600), ID: edgeA, OldHash: cred1})
	}); n != 1 {
		t.Fatal("rotation refused")
	}
	e, err := edgedb.New(d).GetEdgeByCredential(ctx, cred2)
	if err != nil || !bytes.Equal(e.CredentialHash, cred1) || !bytes.Equal(e.PendingCredentialHash, cred2) || e.PrevCredentialHash != nil {
		t.Fatalf("a rotation is pending until used: %+v %v", e, err)
	}
	promote := func() int64 {
		return rows(t, d, func(q *edgedb.Queries) (int64, error) {
			return q.PromoteEdgeCredential(ctx, edgedb.PromoteEdgeCredentialParams{Now: at(1700), ID: edgeA, Hash: cred2})
		})
	}
	if promote() != 1 || promote() != 0 {
		t.Fatal("promotion does not consume the pending credential")
	}
	for _, h := range [][]byte{cred1, cred2} {
		e, err := edgedb.New(d).GetEdgeByCredential(ctx, h)
		if err != nil || e.ID != edgeA || !bytes.Equal(e.CredentialHash, cred2) || !bytes.Equal(e.PrevCredentialHash, cred1) ||
			e.PendingCredentialHash != nil || e.PromotedAt.Int64 != 1700 {
			t.Fatalf("lookup by credential: %+v %v", e, err)
		}
	}

	// A new code moves the edge to a new id and ends the credential.
	if n := rows(t, d, func(q *edgedb.Queries) (int64, error) {
		return q.SetEdgeEnrolmentCode(ctx, edgedb.SetEdgeEnrolmentCodeParams{NewID: edgeB, CodeHash: bytes.Repeat([]byte{3}, 32), CodeExpiresAt: at(9000), ID: edgeA})
	}); n != 1 {
		t.Fatal("new code refused")
	}
	if _, err := edgedb.New(d).GetEdge(ctx, edgeA); err != sql.ErrNoRows {
		t.Fatalf("the old id still names the edge: %v", err)
	}
	e, err = edgedb.New(d).GetEdge(ctx, edgeB)
	if err != nil || e.State != "pending" || e.CredentialHash != nil || e.PrevCredentialHash != nil || e.PromotedAt.Valid || e.Policy != `{}` {
		t.Fatalf("after a new code: %+v %v", e, err)
	}
	if _, err := edgedb.New(d).GetEdgeByCredential(ctx, cred2); err != sql.ErrNoRows {
		t.Fatalf("an old credential still matches: %v", err)
	}
}
