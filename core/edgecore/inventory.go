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

// placedLibrary is what the placements of one library ask for.
type placedLibrary struct {
	service edge.Service
	tier    string
}

// desired is a policy resolved into catalog terms: which libraries'
// originals, derivatives and artwork the edge should hold, at which tier.
type desired struct {
	q      blobs.SoundQuery
	placed map[string]placedLibrary
}

// resolve reads the placements of the services in serve mode; a service
// in pass or off mode contributes nothing. Only whole-library placements
// exist so far (the admin route refuses the others). Native libraries
// are left out by the catalog query: their blobs reach the edge only as
// publications of placed items (hybrid H10.1).
func resolve(p edge.Policy) desired {
	d := desired{placed: map[string]placedLibrary{}}
	derived, artwork := map[string]bool{}, map[string]bool{}
	for _, pl := range p.Placements {
		sp := p.Service(pl.Service)
		if sp.Mode != edge.ModeServe || pl.Scope != edge.ScopeLibrary {
			continue
		}
		cur, seen := d.placed[pl.RefID]
		if !seen {
			cur = placedLibrary{service: pl.Service, tier: pl.Tier}
		} else if pl.Tier == edge.TierHot { // two placements of one library: hot wins
			cur.tier = edge.TierHot
		}
		d.placed[pl.RefID] = cur
		if pl.Objects == edge.ObjectsAll {
			derived[pl.RefID] = true
		}
		if sp.Artwork == edge.ArtworkPlaced || sp.Artwork == edge.ArtworkAll {
			artwork[pl.RefID] = true
		}
	}
	for id := range d.placed {
		d.q.Originals = append(d.q.Originals, id)
	}
	for _, sv := range edge.Services {
		if sp := p.Service(sv); sp.Mode == edge.ModeServe && sp.Artwork == edge.ArtworkAll {
			d.q.ArtworkKinds = append(d.q.ArtworkKinds, edge.LibraryKinds(sv)...)
		}
	}
	d.q.Derived = sortedKeys(derived)
	d.q.Artwork = sortedKeys(artwork)
	slices.Sort(d.q.Originals)
	return d
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// entry turns a catalog row into an inventory item. A row of a placed
// library takes the placement's service and tier; any other row is
// artwork under `artwork: all`, held cold. A library whose kind is not
// the service's is never listed.
func (d desired) entry(b blobs.Sound) (edgegen.InventoryItem, bool) {
	sv, tier := edge.ServiceOfLibraryKind(b.LibraryKind), edge.TierCold
	if pl, ok := d.placed[b.LibraryID]; ok {
		if pl.service != sv {
			return edgegen.InventoryItem{}, false
		}
		tier = pl.tier
	} else if b.Kind != blobs.Artwork || sv == "" {
		return edgegen.InventoryItem{}, false
	}
	return edgegen.InventoryItem{
		ObjectID: b.ID, Service: edgegen.EdgeService(sv), Tier: edgegen.EdgeTier(tier),
		Size: b.CipherSize, Digest: hex.EncodeToString(b.CipherSHA384),
	}, true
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
	fmt.Fprintf(h, "%s %s %s %d %s\n", it.ObjectID, it.Service, it.Tier, it.Size, it.Digest)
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
	e, err := s.q.GetEdge(ctx, c.id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && e.State != "active" {
		return nil, errEdgeRevoked
	}
	if err != nil {
		return nil, fmt.Errorf("edgecore: read edge: %w", err)
	}
	p, err := edge.DecodePolicy([]byte(e.Policy))
	if err != nil {
		return nil, fmt.Errorf("edgecore: stored policy: %w", err)
	}
	d := resolve(p)

	page := edgegen.InventoryPage{Items: []edgegen.InventoryItem{}}
	var tag string
	if r.Params.Cursor != nil {
		tag = cur.Tag
		q := d.q
		q.After, q.Limit = cur.After, limit
		rows, err := s.blobs.ListSound(ctx, q)
		if err != nil {
			return nil, fmt.Errorf("edgecore: inventory: %w", err)
		}
		for _, b := range rows {
			if it, ok := d.entry(b); ok {
				page.Items = append(page.Items, it)
			}
		}
		if len(rows) == limit {
			next := auth.EncodeCursor(inventoryCursor{inventoryList, c.id, rows[len(rows)-1].ID, tag})
			page.NextCursor = &next
		}
	} else {
		h := sha512.New384()
		h.Write([]byte("mediavault edge inventory v1\n"))
		more := false
		q := d.q
		q.Limit = inventoryChunk
		for {
			rows, err := s.blobs.ListSound(ctx, q)
			if err != nil {
				return nil, fmt.Errorf("edgecore: inventory: %w", err)
			}
			for _, b := range rows {
				it, ok := d.entry(b)
				if !ok {
					continue
				}
				hashEntry(h, it)
				if len(page.Items) < limit {
					page.Items = append(page.Items, it)
				} else {
					more = true
				}
			}
			if len(rows) < q.Limit {
				break
			}
			q.After = rows[len(rows)-1].ID
		}
		tag = `"` + base64.RawURLEncoding.EncodeToString(h.Sum(nil)) + `"`
		if r.Params.IfNoneMatch != nil && *r.Params.IfNoneMatch == tag {
			return edgegen.ListEdgeInventory304Response{Headers: edgegen.ListEdgeInventory304ResponseHeaders{ETag: &tag}}, nil
		}
		if more {
			next := auth.EncodeCursor(inventoryCursor{inventoryList, c.id, page.Items[len(page.Items)-1].ObjectID, tag})
			page.NextCursor = &next
		}
	}
	return edgegen.ListEdgeInventory200JSONResponse{Body: page, Headers: edgegen.ListEdgeInventory200ResponseHeaders{ETag: &tag}}, nil
}
