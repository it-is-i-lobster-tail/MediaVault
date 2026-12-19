package edgecore

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// Rights reads a user's access set (one statement: the revision with the
// rows) and a library's kind (core/access).
type Rights interface {
	For(ctx context.Context, userID string, revision int64) (access.Set, error)
	LibraryKind(ctx context.Context, libraryID string) (string, error)
}

// Ticket refusals. ErrNoTicket is every reason the caller may not learn
// (unknown, uncommitted, retired, hidden, a service not available at this
// entry point), so a refusal tells nothing about other people's objects.
var (
	ErrNoTicket         = &httpapi.Error{Status: http.StatusNotFound, Code: httpapi.CodeNotFound, Detail: "no such object"}
	ErrMediaUnavailable = &httpapi.Error{Status: http.StatusServiceUnavailable, Code: "media_unavailable", Detail: "the object is damaged"}
)

// TicketRequest names the object a ticket is for.
type TicketRequest struct {
	BlobID string
	// Service is the product asking; empty takes the blob's library's.
	// A blob of another service's library gets no ticket.
	Service edge.Service
	// TitleID is the title the product found the blob under, so a title
	// share counts; empty counts only rights on the whole library. The
	// product vouches that the blob belongs to it.
	TitleID string
}

// ObjectTicket is a minted ticket's URL and expiry (unix ms).
type ObjectTicket struct {
	URL     string
	Expires int64
	// Edge is whether the URL is on the edge's objects name.
	Edge bool
}

// Ticket mints the one ticket of every object reference (architecture 8,
// 18.3, 18.5; C5). It rechecks, at mint, that the caller's session is
// live, that the blob is committed and sound and that the caller may
// view it; the ticket carries the revision of the access set that said
// so and expires at the earliest of MaxTicketLife and that set's
// ValidUntil. Its audience is the active edge only for a request that
// came through it, for a service in serve mode there whose placements
// (artwork: its artwork setting) cover the blob's vault library; every
// other ticket is the core's, on the server's own origin.
func (s *Service) Ticket(ctx context.Context, p auth.Principal, r TicketRequest) (ObjectTicket, error) {
	if s.rights == nil || s.blobs == nil || s.sess == nil {
		return ObjectTicket{}, errors.New("edgecore: tickets need the access rights, the catalog and the sessions")
	}
	entry, via := edge.EntryOf(ctx)
	if edge.Via(ctx) && !via {
		return ObjectTicket{}, ErrNoTicket
	}
	if !edge.ValidUUID(r.BlobID) || p.UserID == "" || p.SessionID == "" {
		return ObjectTicket{}, ErrNoTicket
	}
	live, err := s.sess.SessionActive(ctx, p.SessionID)
	if err != nil {
		return ObjectTicket{}, fmt.Errorf("edgecore: ticket: session: %w", err)
	}
	if !live {
		return ObjectTicket{}, auth.ErrUnauthenticated
	}
	b, err := s.blobs.Get(ctx, r.BlobID)
	if errors.Is(err, blobs.ErrNotFound) {
		return ObjectTicket{}, ErrNoTicket
	}
	if err != nil {
		return ObjectTicket{}, fmt.Errorf("edgecore: ticket: %w", err)
	}
	if b.State != blobs.Committed {
		return ObjectTicket{}, ErrNoTicket
	}
	kind, err := s.rights.LibraryKind(ctx, b.LibraryID)
	if errors.Is(err, access.ErrNotFound) {
		return ObjectTicket{}, ErrNoTicket
	}
	if err != nil {
		return ObjectTicket{}, fmt.Errorf("edgecore: ticket: %w", err)
	}
	sv := edge.ServiceOfLibraryKind(kind)
	if sv == "" || (r.Service != "" && r.Service != sv) || (via && !entry.Policy.Available(sv)) {
		return ObjectTicket{}, ErrNoTicket
	}
	// Revision 0: the set is read as of now, never one cached before a
	// change this request has not seen.
	set, err := s.rights.For(ctx, p.UserID, 0)
	if err != nil {
		return ObjectTicket{}, fmt.Errorf("edgecore: ticket: %w", err)
	}
	if set.UserID != p.UserID || !set.Can(access.View, access.Ref{LibraryID: b.LibraryID, TitleID: r.TitleID}) {
		return ObjectTicket{}, ErrNoTicket
	}
	// Only once the caller may see it: damage is nobody else's business.
	if b.DamagedAt != 0 {
		return ObjectTicket{}, ErrMediaUnavailable
	}
	now := s.now()
	t := edge.Ticket{
		Service: sv, Blob: b.ID, Session: p.SessionID,
		Expires:        now.Add(edge.MaxTicketLife).UnixMilli(),
		AccessRevision: uint64(set.Revision),
	}
	if set.ValidUntil != 0 && set.ValidUntil < t.Expires {
		t.Expires = set.ValidUntil
	}
	if t.Expires <= now.UnixMilli() {
		return ObjectTicket{}, ErrNoTicket
	}
	if via {
		if t.Edge, err = s.edgeCovers(ctx, entry, sv, b); err != nil {
			return ObjectTicket{}, err
		}
		if t.Edge != "" && entry.ObjectURL == "" {
			return ObjectTicket{}, errors.New("edgecore: ticket: the active edge has no objects URL")
		}
	}
	return s.encodeTicket(t, entry.ObjectURL, now)
}

// edgeCovers is the entry's edge id when its policy has the blob held
// there (or, for on-demand artwork, fetched there), else "".
func (s *Service) edgeCovers(ctx context.Context, e edge.Entry, sv edge.Service, b blobs.Blob) (string, error) {
	sp := e.Policy.Service(sv)
	if sp.Mode != edge.ModeServe || e.ID == "" {
		return "", nil
	}
	// Native libraries are not listed: their blobs reach the edge only by
	// publications (hybrid H10.1), so they stay the core's.
	libs, err := s.blobs.ListVaultLibraries(ctx, []string{b.LibraryID}, nil)
	if err != nil {
		return "", fmt.Errorf("edgecore: ticket: %w", err)
	}
	for _, lp := range Resolve(e.Policy).Plan(libs) {
		if lp.LibraryID != b.LibraryID || lp.Service != sv {
			continue
		}
		switch b.Kind {
		case blobs.Original, blobs.Podcast:
			if lp.Originals {
				return e.ID, nil
			}
		case blobs.Rendition, blobs.Subtitle:
			if lp.Derived {
				return e.ID, nil
			}
		case blobs.Artwork:
			if lp.Artwork {
				return e.ID, nil
			}
		}
	}
	if b.Kind == blobs.Artwork && sp.Artwork == edge.ArtworkOnDemand && len(libs) == 1 && libs[0].ID == b.LibraryID {
		return e.ID, nil
	}
	return "", nil
}

// encodeTicket MACs t: an edge ticket under that edge's derived key, a
// core one under the core's second key; both under the core ticket key.
func (s *Service) encodeTicket(t edge.Ticket, objectURL string, now time.Time) (ObjectTicket, error) {
	core, err := s.keys.CoreTicketKey()
	if err != nil {
		return ObjectTicket{}, fmt.Errorf("edgecore: ticket key: %w", err)
	}
	base := s.publicURL
	audience, err := s.keys.CoreAudienceTicketKey()
	if t.Edge != "" {
		base = objectURL
		audience, err = s.keys.EdgeTicketKey(t.Edge)
	}
	if err != nil {
		return ObjectTicket{}, fmt.Errorf("edgecore: ticket key: %w", err)
	}
	tok, err := edge.EncodeTicket(t, audience, core, now)
	if err != nil {
		return ObjectTicket{}, fmt.Errorf("edgecore: ticket: %w", err)
	}
	return ObjectTicket{URL: base + "/o/v1/" + tok, Expires: t.Expires, Edge: t.Edge != ""}, nil
}

// GetObjectTicket serves core.yaml's getObjectTicket: a fresh URL for a
// blob, by library rights alone (no title is known from a blob id).
func (s *Service) GetObjectTicket(ctx context.Context, r coregen.GetObjectTicketRequestObject) (coregen.GetObjectTicketResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	t, err := s.Ticket(ctx, p, TicketRequest{BlobID: r.BlobID})
	if err != nil {
		return nil, err
	}
	noStore := "no-store"
	return coregen.GetObjectTicket200JSONResponse{
		Body:    coregen.ObjectTicket{BlobID: r.BlobID, URL: t.URL, ExpiresAt: t.Expires},
		Headers: coregen.GetObjectTicket200ResponseHeaders{CacheControl: &noStore},
	}, nil
}
