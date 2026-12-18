package edgecore

import (
	"bytes"
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// caller is the edge a link request was authenticated as, and the hash of
// the credential it presented, which a rotation must still find current.
type caller struct {
	id   string
	hash []byte
}

type callerKey struct{}

func callerOf(ctx context.Context) (caller, bool) {
	c, ok := ctx.Value(callerKey{}).(caller)
	return c, ok
}

// AuthenticateEdge checks an edge credential for the host's gate. A
// revoked edge has no credential left, so its old ones are unknown. The
// previous credential, presented again after a rotation, revokes the edge
// at once: one of the two holders is not the edge.
func (s *Service) AuthenticateEdge(ctx context.Context, credential string) (context.Context, error) {
	h, ok := tokenHash(credential)
	if !ok {
		return ctx, auth.ErrUnauthenticated
	}
	e, err := s.q.GetEdgeByCredential(ctx, h)
	if errors.Is(err, sql.ErrNoRows) {
		return ctx, auth.ErrUnauthenticated
	}
	if err != nil {
		return ctx, fmt.Errorf("edgecore: find credential: %w", err)
	}
	if subtle.ConstantTimeCompare(e.CredentialHash, h) != 1 {
		return ctx, s.revokeReused(ctx, e.ID)
	}
	httpapi.SetUserID(ctx, "edge:"+e.ID)
	return context.WithValue(ctx, callerKey{}, caller{id: e.ID, hash: h}), nil
}

// revokeReused revokes an edge whose previous credential came back.
func (s *Service) revokeReused(ctx context.Context, edgeID string) error {
	err := db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		_, err := s.q.WithTx(tx).RevokeEdge(ctx, edgeID)
		return err
	})
	if err != nil {
		return fmt.Errorf("edgecore: revoke edge: %w", err)
	}
	s.log.WarnContext(ctx, "an edge's previous credential was presented again: the edge is revoked", "edge_id", edgeID)
	return errEdgeRevoked
}

// link implements edgegen.StrictServerInterface.
type link struct{ s *Service }

var _ edgegen.StrictServerInterface = link{}

// enrolAnswer is the 200 of enrolEdge: the JSON body, credential and
// ticket key included, as one secret.
type enrolAnswer struct{ body secret }

func (a enrolAnswer) VisitEnrolEdgeResponse(w http.ResponseWriter) error {
	return writeSecretJSON(w, http.StatusOK, a.body)
}

// EnrolEdge consumes a one-time code and answers the edge's credential and
// ticket key. The code's check and its consumption are one conditional
// update, in the transaction that sets the credential.
func (l link) EnrolEdge(ctx context.Context, r edgegen.EnrolEdgeRequestObject) (edgegen.EnrolEdgeResponseObject, error) {
	s := l.s
	if r.Body == nil {
		return nil, httpapi.BadRequest("a body is required")
	}
	if !validVersion(r.Body.Version) {
		return nil, httpapi.BadRequest("version: at most 64 printable ASCII characters")
	}
	codeHash, ok := tokenHash(r.Body.Code)
	if !ok {
		return nil, errBadCode
	}
	e, err := s.q.GetEdgeByCode(ctx, codeHash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errBadCode
	}
	if err != nil {
		return nil, fmt.Errorf("edgecore: find code: %w", err)
	}
	now := s.now().UnixMilli()
	if !e.CodeExpiresAt.Valid || e.CodeExpiresAt.Int64 <= now {
		return nil, errBadCode
	}
	var policy edgegen.EdgePolicy
	if err := json.Unmarshal([]byte(e.Policy), &policy); err != nil {
		return nil, fmt.Errorf("edgecore: stored policy: %w", err)
	}
	rev, err := s.access.Revision(ctx)
	if err != nil {
		return nil, fmt.Errorf("edgecore: access revision: %w", err)
	}
	key, err := s.keys.EdgeTicketKey(e.ID)
	if err != nil {
		return nil, fmt.Errorf("edgecore: ticket key: %w", err)
	}
	defer key.Zero()
	cred, credHash := newToken()
	defer cred.zero()
	n, err := s.consumeCode(ctx, edgedb.EnrolEdgeParams{
		CredentialHash: credHash, Now: sql.NullInt64{Int64: now, Valid: true},
		Version: sql.NullString{String: r.Body.Version, Valid: true}, ID: e.ID, CodeHash: codeHash,
	})
	if err != nil {
		return nil, fmt.Errorf("edgecore: enrol: %w", err)
	}
	if n != 1 {
		return nil, errBadCode // another enrolment took the code first
	}
	// Everything but the two secrets goes through encoding/json; the
	// secrets are base64url, which JSON needs no escaping for.
	head, err := json.Marshal(struct {
		AccessRevision int64              `json:"access_revision"`
		EdgeID         string             `json:"edge_id"`
		ObjectURL      string             `json:"object_url"`
		Policy         edgegen.EdgePolicy `json:"policy"`
	}{rev, e.ID, e.ObjectUrl, policy})
	if err != nil {
		return nil, fmt.Errorf("edgecore: enrol answer: %w", err)
	}
	var b bytes.Buffer
	b.Grow(len(head) + 128) // one allocation: no stale copy of a secret is left behind
	b.Write(head[:len(head)-1])
	b.WriteString(`,"credential":"`)
	b.Write(cred.bytes())
	b.WriteString(`","ticket_key":"`)
	if err := key.WriteBase64URL(&b); err != nil {
		clear(b.Bytes())
		return nil, fmt.Errorf("edgecore: ticket key: %w", err)
	}
	b.WriteString(`"}`)
	s.log.InfoContext(ctx, "edge enrolled", "edge_id", e.ID)
	return enrolAnswer{newSecret(b.Bytes())}, nil
}

// consumeCode sets the credential if the code is still the edge's and
// unexpired, and reports the rows changed.
func (s *Service) consumeCode(ctx context.Context, p edgedb.EnrolEdgeParams) (n int64, err error) {
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) (err error) {
		n, err = s.q.WithTx(tx).EnrolEdge(ctx, p)
		return err
	})
	return n, err
}

// replaceCredential rotates if p.OldHash is still current.
func (s *Service) replaceCredential(ctx context.Context, p edgedb.RotateEdgeCredentialParams) (n int64, err error) {
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) (err error) {
		n, err = s.q.WithTx(tx).RotateEdgeCredential(ctx, p)
		return err
	})
	return n, err
}

func validVersion(v string) bool {
	if len(v) > 64 {
		return false
	}
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return false
		}
	}
	return true
}

// credentialAnswer is the 200 of rotateEdgeCredential.
type credentialAnswer struct{ body secret }

func (a credentialAnswer) VisitRotateEdgeCredentialResponse(w http.ResponseWriter) error {
	return writeSecretJSON(w, http.StatusOK, a.body)
}

// RotateEdgeCredential replaces the credential the edge presented; that
// one becomes the previous credential, which revokes the edge if it comes
// back. A credential that stopped being current between the gate and the
// update (a rotation raced this one) is treated as reused.
func (l link) RotateEdgeCredential(ctx context.Context, _ edgegen.RotateEdgeCredentialRequestObject) (edgegen.RotateEdgeCredentialResponseObject, error) {
	s := l.s
	c, ok := callerOf(ctx)
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	cred, credHash := newToken()
	defer cred.zero()
	n, err := s.replaceCredential(ctx, edgedb.RotateEdgeCredentialParams{
		NewHash: credHash, Now: sql.NullInt64{Int64: s.now().UnixMilli(), Valid: true}, ID: c.id, OldHash: c.hash,
	})
	if err != nil {
		return nil, fmt.Errorf("edgecore: rotate credential: %w", err)
	}
	if n != 1 {
		return nil, s.revokeReused(ctx, c.id)
	}
	var b bytes.Buffer
	b.Grow(64)
	b.WriteString(`{"credential":"`)
	b.Write(cred.bytes())
	b.WriteString(`"}`)
	return credentialAnswer{newSecret(b.Bytes())}, nil
}

// The rest of the link is built by later items; the gate has checked the
// edge credential before any of these runs.

// ListEdgeInventory is not built yet.
func (link) ListEdgeInventory(context.Context, edgegen.ListEdgeInventoryRequestObject) (edgegen.ListEdgeInventoryResponseObject, error) {
	return nil, errNotBuilt
}

// GetInventoryObject is not built yet.
func (link) GetInventoryObject(context.Context, edgegen.GetInventoryObjectRequestObject) (edgegen.GetInventoryObjectResponseObject, error) {
	return nil, errNotBuilt
}

// FetchEdgeMiss is not built yet.
func (link) FetchEdgeMiss(context.Context, edgegen.FetchEdgeMissRequestObject) (edgegen.FetchEdgeMissResponseObject, error) {
	return nil, errNotBuilt
}

// GetEdgePolicy is not built yet.
func (link) GetEdgePolicy(context.Context, edgegen.GetEdgePolicyRequestObject) (edgegen.GetEdgePolicyResponseObject, error) {
	return nil, errNotBuilt
}

// PostEdgeReport is not built yet.
func (link) PostEdgeReport(context.Context, edgegen.PostEdgeReportRequestObject) (edgegen.PostEdgeReportResponseObject, error) {
	return nil, errNotBuilt
}

// GetSearchChanges is not built yet.
func (link) GetSearchChanges(context.Context, edgegen.GetSearchChangesRequestObject) (edgegen.GetSearchChangesResponseObject, error) {
	return nil, errNotBuilt
}

// GetSearchSnapshot is not built yet.
func (link) GetSearchSnapshot(context.Context, edgegen.GetSearchSnapshotRequestObject) (edgegen.GetSearchSnapshotResponseObject, error) {
	return nil, errNotBuilt
}

// CheckEdgeSessions is not built yet.
func (link) CheckEdgeSessions(context.Context, edgegen.CheckEdgeSessionsRequestObject) (edgegen.CheckEdgeSessionsResponseObject, error) {
	return nil, errNotBuilt
}
