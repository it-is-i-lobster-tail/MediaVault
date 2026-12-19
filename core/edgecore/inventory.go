package edgecore

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"net/http"
	"slices"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// Inventory paging (the spec's Limit parameter).
const (
	inventoryDefaultLimit = 200
	inventoryMaxLimit     = 1000
	// inventoryChunk is how many rows one catalog read takes while the
	// first page hashes the whole list.
	inventoryChunk = 1000
)

var errCatalogMissing = &httpapi.Error{Status: http.StatusServiceUnavailable, Code: httpapi.CodeUnavailable, Detail: "the blob catalog is not available"}

// Placed is a policy's placements that hold objects: those of services in
// serve mode (a service in pass or off mode holds nothing, its placements
// included), by the library they name. Only whole-library placements
// exist so far; the admin route refuses the others. It reads the policy
// alone: whether a placement's library is of its service is checked
// against the catalog (Placements).
type Placed struct {
	policy edge.Policy
	// ByLibrary are the serve-mode placements of each library.
	ByLibrary map[string][]edge.Placement
	// ArtworkAll are the services in serve mode with `artwork: all`.
	ArtworkAll []edge.Service
}

// Resolve reads a policy's placements for the inventory, and for what
// else follows the placements (artwork `placed`, index `placed`).
func Resolve(p edge.Policy) Placed {
	out := Placed{policy: p, ByLibrary: map[string][]edge.Placement{}}
	for _, pl := range p.Placements {
		if p.Service(pl.Service).Mode == edge.ModeServe && pl.Scope == edge.ScopeLibrary {
			out.ByLibrary[pl.RefID] = append(out.ByLibrary[pl.RefID], pl)
		}
	}
	for _, sv := range edge.Services {
		if sp := p.Service(sv); sp.Mode == edge.ModeServe && sp.Artwork == edge.ArtworkAll {
			out.ArtworkAll = append(out.ArtworkAll, sv)
		}
	}
	return out
}

// LibraryPlan is what the edge holds of one library: the kinds of blob
// (blobs.SoundQuery's flags), under which service and in which tier.
type LibraryPlan struct {
	LibraryID                   string
	Service                     edge.Service
	Tier                        string
	Originals, Derived, Artwork bool
	// PlacementID is the placement the edge counts the library's entries
	// under: the first whose tier is Tier; empty for artwork held only
	// under `artwork: all`.
	PlacementID string
}

// Holds reports whether the plan lists blobs of kind k: the inventory's
// selection (blobs.SoundQuery's flags) for one blob.
func (lp LibraryPlan) Holds(k blobs.Kind) bool {
	switch k {
	case blobs.Original, blobs.Podcast:
		return lp.Originals
	case blobs.Rendition, blobs.Subtitle:
		return lp.Derived
	case blobs.Artwork:
		return lp.Artwork
	}
	return false
}

// Plan resolves the placements against the library kind: a placement of
// a library that is not of its service counts for nothing, and among the
// others hot wins. A library of a service under `artwork: all` that is
// not placed holds its artwork, cold. libs are the catalog's vault
// libraries (blobs.ListVaultLibraries): one it does not list (native,
// deleted) holds nothing.
func (p Placed) Plan(libs []blobs.Library) []LibraryPlan {
	var out []LibraryPlan
	for _, lib := range libs {
		sv := edge.ServiceOfLibraryKind(lib.Kind)
		if sv == "" {
			continue
		}
		lp := LibraryPlan{LibraryID: lib.ID, Service: sv, Tier: edge.TierCold}
		for _, pl := range p.ByLibrary[lib.ID] {
			if pl.Service != sv {
				continue
			}
			lp.Originals = true
			if lp.PlacementID == "" || pl.Tier == edge.TierHot && lp.Tier != edge.TierHot {
				lp.PlacementID = pl.ID
			}
			if pl.Tier == edge.TierHot {
				lp.Tier = edge.TierHot
			}
			lp.Derived = lp.Derived || pl.Objects == edge.ObjectsAll
		}
		art := p.policy.Service(sv).Artwork
		switch {
		case lp.Originals:
			lp.Artwork = art == edge.ArtworkPlaced || art == edge.ArtworkAll
		case slices.Contains(p.ArtworkAll, sv):
			lp.Artwork = true
		default:
			continue
		}
		out = append(out, lp)
	}
	return out
}

// plan reads the vault libraries the placements or `artwork: all`
// can cover, and plans them.
func (s *Service) plan(ctx context.Context, p Placed) ([]LibraryPlan, error) {
	ids := make([]string, 0, len(p.ByLibrary))
	for id := range p.ByLibrary {
		ids = append(ids, id)
	}
	var kinds []string
	for _, sv := range p.ArtworkAll {
		kinds = append(kinds, edge.LibraryKinds(sv)...)
	}
	if len(ids) == 0 && len(kinds) == 0 {
		return nil, nil
	}
	libs, err := s.blobs.ListVaultLibraries(ctx, ids, kinds)
	if err != nil {
		return nil, fmt.Errorf("edgecore: inventory libraries: %w", err)
	}
	return p.Plan(libs), nil
}

// stream reads one library's blobs in chunks, in id order.
type stream struct {
	plan  LibraryPlan
	buf   []blobs.Sound
	after string
	done  bool
}

// merged walks every library's stream after `after` in global id order,
// calling yield until it returns false. chunk is each read's size, so a
// walk costs one read per chunk of a library's rows on both databases.
func (s *Service) merged(ctx context.Context, plans []LibraryPlan, after string, chunk int, yield func(edgegen.InventoryItem) bool) error {
	streams := make([]*stream, len(plans))
	for i, lp := range plans {
		streams[i] = &stream{plan: lp, after: after}
	}
	for {
		var next *stream
		for _, st := range streams {
			if len(st.buf) == 0 && !st.done {
				rows, err := s.blobs.ListSound(ctx, blobs.SoundQuery{
					LibraryID: st.plan.LibraryID, Originals: st.plan.Originals, Derived: st.plan.Derived, Artwork: st.plan.Artwork,
					After: st.after, Limit: chunk,
				})
				if err != nil {
					return fmt.Errorf("edgecore: inventory: %w", err)
				}
				st.buf, st.done = rows, len(rows) < chunk
				if len(rows) > 0 {
					st.after = rows[len(rows)-1].ID
				}
			}
			if len(st.buf) > 0 && (next == nil || st.buf[0].ID < next.buf[0].ID) {
				next = st
			}
		}
		if next == nil {
			return nil
		}
		b := next.buf[0]
		next.buf = next.buf[1:]
		it := edgegen.InventoryItem{
			ObjectID: b.ID, Service: edgegen.EdgeService(next.plan.Service), Tier: edgegen.EdgeTier(next.plan.Tier),
			Size: b.CipherSize, Digest: hex.EncodeToString(b.CipherSHA384),
		}
		if id := next.plan.PlacementID; id != "" {
			it.PlacementID = &id
		}
		if !yield(it) {
			return nil
		}
	}
}

// activePolicy is the stored policy of an edge that is still active;
// a revoked one is errEdgeRevoked.
func (s *Service) activePolicy(ctx context.Context, edgeID string) (edge.Policy, error) {
	e, err := s.q.GetEdge(ctx, edgeID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && e.State != "active" {
		return edge.Policy{}, errEdgeRevoked
	}
	if err != nil {
		return edge.Policy{}, fmt.Errorf("edgecore: read edge: %w", err)
	}
	p, err := edge.DecodePolicy([]byte(e.Policy))
	if err != nil {
		return edge.Policy{}, fmt.Errorf("edgecore: stored policy: %w", err)
	}
	return p, nil
}

// inventoryCursor is the keyset of the next page, the edge it was issued
// to and the pull's ETag, which every page of the pull repeats. It is not
// signed: whatever an edge writes into it, the page is still cut from that
// edge's own desired set.
type inventoryCursor struct {
	List  string `json:"l"`
	Edge  string `json:"e"`
	After string `json:"a"`
	Tag   string `json:"t"`
}

const inventoryList = "edge-inventory"

// tagLen is the length of an inventory ETag: a quoted base64url SHA-384.
var tagLen = 2 + base64.RawURLEncoding.EncodedLen(sha512.Size384)

func validTag(t string) bool {
	if len(t) != tagLen || t[0] != '"' || t[len(t)-1] != '"' {
		return false
	}
	_, err := base64.RawURLEncoding.DecodeString(t[1 : len(t)-1])
	return err == nil
}

// hashEntry adds one item to the list's hash, with every field, so the
// ETag changes when any entry does, its tier included.
func hashEntry(h hash.Hash, it edgegen.InventoryItem) {
	pl := ""
	if it.PlacementID != nil {
		pl = *it.PlacementID
	}
	fmt.Fprintf(h, "%s %s %s %d %s %s\n", it.ObjectID, it.Service, it.Tier, it.Size, it.Digest, pl)
}

// ListEdgeInventory answers a page of the objects the edge should hold.
// The first page reads the whole list once to make its ETag (a pull is
// as heavy as the list, which an edge pulls a few times an hour); later
// pages read one page from their keyset and repeat the first page's tag.
func (l link) ListEdgeInventory(ctx context.Context, r edgegen.ListEdgeInventoryRequestObject) (edgegen.ListEdgeInventoryResponseObject, error) {
	s := l.s
	c, ok := callerOf(ctx)
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	limit := inventoryDefaultLimit
	if r.Params.Limit != nil {
		if *r.Params.Limit < 1 || *r.Params.Limit > inventoryMaxLimit {
			return nil, httpapi.BadRequest("limit: 1 to 1000")
		}
		limit = int(*r.Params.Limit)
	}
	var cur inventoryCursor
	if r.Params.Cursor != nil {
		if auth.DecodeCursor(*r.Params.Cursor, &cur) != nil || cur.List != inventoryList || cur.Edge != c.id ||
			!db.ValidID(cur.After) || !validTag(cur.Tag) {
			return nil, httpapi.ErrBadCursor
		}
	}
	if s.blobs == nil {
		return nil, errCatalogMissing
	}
	p, err := s.activePolicy(ctx, c.id)
	if err != nil {
		return nil, err
	}
	plans, err := s.plan(ctx, Resolve(p))
	if err != nil {
		return nil, err
	}

	page := edgegen.InventoryPage{Items: []edgegen.InventoryItem{}}
	more := false
	var tag string
	if r.Params.Cursor != nil {
		// One more than the page, so a cursor is given only when an entry
		// follows it.
		tag = cur.Tag
		err = s.merged(ctx, plans, cur.After, limit+1, func(it edgegen.InventoryItem) bool {
			if len(page.Items) == limit {
				more = true
				return false
			}
			page.Items = append(page.Items, it)
			return true
		})
	} else {
		h := sha512.New384()
		h.Write([]byte("mediavault edge inventory v1\n"))
		err = s.merged(ctx, plans, "", inventoryChunk, func(it edgegen.InventoryItem) bool {
			hashEntry(h, it)
			if len(page.Items) < limit {
				page.Items = append(page.Items, it)
			} else {
				more = true
			}
			return true
		})
		tag = `"` + base64.RawURLEncoding.EncodeToString(h.Sum(nil)) + `"`
	}
	if err != nil {
		return nil, err
	}
	if r.Params.Cursor == nil && r.Params.IfNoneMatch != nil && *r.Params.IfNoneMatch == tag {
		return edgegen.ListEdgeInventory304Response{Headers: edgegen.ListEdgeInventory304ResponseHeaders{ETag: &tag}}, nil
	}
	if more {
		next := auth.EncodeCursor(inventoryCursor{inventoryList, c.id, page.Items[len(page.Items)-1].ObjectID, tag})
		page.NextCursor = &next
	}
	return edgegen.ListEdgeInventory200JSONResponse{Body: page, Headers: edgegen.ListEdgeInventory200ResponseHeaders{ETag: &tag}}, nil
}
