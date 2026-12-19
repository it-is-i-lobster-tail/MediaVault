package edgecore

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// objectWriteIdle is how long one write of an object's bytes may take:
// the streaming route has no deadline of its own.
const objectWriteIdle = time.Minute

var (
	// errNoObject is every id outside the edge's inventory, unknown ones
	// included, so the answer tells nothing about other objects.
	errNoObject      = &httpapi.Error{Status: http.StatusNotFound, Code: httpapi.CodeNotFound, Detail: "no such object"}
	errObjectMissing = &httpapi.Error{Status: http.StatusServiceUnavailable, Code: httpapi.CodeUnavailable, Detail: "the object cannot be read"}
)

// GetInventoryObject streams the stored ciphertext of an object in the
// edge's current inventory: the blob is committed and sound, and its
// library and kind are one the edge's placements list (the selection of
// ListEdgeInventory, for one blob). Anything else is errNoObject.
func (l link) GetInventoryObject(ctx context.Context, r edgegen.GetInventoryObjectRequestObject) (edgegen.GetInventoryObjectResponseObject, error) {
	s := l.s
	c, ok := callerOf(ctx)
	if !ok {
		return nil, auth.ErrUnauthenticated
	}
	if s.blobs == nil || s.objects == nil {
		return nil, errCatalogMissing
	}
	p, err := s.activePolicy(ctx, c.id)
	if err != nil {
		return nil, err
	}
	if !edge.ValidUUID(r.ObjectID) {
		return nil, errNoObject
	}
	b, err := s.blobs.Get(ctx, r.ObjectID)
	if errors.Is(err, blobs.ErrNotFound) {
		return nil, errNoObject
	}
	if err != nil {
		return nil, fmt.Errorf("edgecore: inventory object: %w", err)
	}
	if b.State != blobs.Committed || b.DamagedAt != 0 {
		return nil, errNoObject
	}
	libs, err := s.blobs.ListVaultLibraries(ctx, []string{b.LibraryID}, nil)
	if err != nil {
		return nil, fmt.Errorf("edgecore: inventory object: %w", err)
	}
	listed := false
	for _, lp := range Resolve(p).Plan(libs) {
		listed = listed || lp.LibraryID == b.LibraryID && lp.Holds(b.Kind)
	}
	if !listed {
		return nil, errNoObject
	}

	size, digest := b.CipherSize, hex.EncodeToString(b.CipherSHA384)
	tag := `"` + digest + `"`
	off, n, ranged := int64(0), int64(-1), false
	if r.Params.Range != nil {
		var satisfiable bool
		off, n, ranged, satisfiable = parseRange(*r.Params.Range, size)
		if !satisfiable {
			cr := "bytes */" + strconv.FormatInt(size, 10)
			return edgegen.GetInventoryObject416Response{Headers: edgegen.RangeNotSatisfiableResponseHeaders{ContentRange: &cr}}, nil
		}
	}
	body, err := s.objects.Get(ctx, blobs.Key(b.ID), off, n)
	if err != nil {
		if errors.Is(err, objectstore.ErrNotFound) {
			s.log.WarnContext(ctx, "a listed blob is missing from the origin store", "blob_id", b.ID)
			return nil, errObjectMissing
		}
		return nil, fmt.Errorf("edgecore: inventory object: %w", err)
	}
	if !ranged {
		return objectAnswer{edgegen.GetInventoryObject200ApplicationOctetStreamResponse{ObjectApplicationOctetStreamResponse: edgegen.ObjectApplicationOctetStreamResponse{
			Body: body, ContentLength: size,
			Headers: edgegen.ObjectResponseHeaders{ETag: &tag, XMediaVaultObjectDigest: &digest, XMediaVaultObjectSize: &size},
		}}}, nil
	}
	cr := fmt.Sprintf("bytes %d-%d/%d", off, off+n-1, size)
	return objectAnswer{edgegen.GetInventoryObject206ApplicationOctetStreamResponse{ObjectRangeApplicationOctetStreamResponse: edgegen.ObjectRangeApplicationOctetStreamResponse{
		Body: body, ContentLength: n,
		Headers: edgegen.ObjectRangeResponseHeaders{ContentRange: &cr, ETag: &tag, XMediaVaultObjectDigest: &digest, XMediaVaultObjectSize: &size},
	}}}, nil
}

// parseRange reads one byte range of an object of size bytes: `a-b`,
// `a-` or `-n`. Anything it cannot read, several ranges included, is no
// range (the whole object); a range starting at or past the end is not
// satisfiable.
func parseRange(h string, size int64) (off, n int64, ranged, satisfiable bool) {
	spec, ok := strings.CutPrefix(h, "bytes=")
	a, b, dash := strings.Cut(spec, "-")
	if !ok || !dash || strings.Contains(spec, ",") {
		return 0, -1, false, true
	}
	num := func(v string) (int64, bool) {
		x, err := strconv.ParseInt(v, 10, 64)
		return x, err == nil && x >= 0 && strings.Trim(v, "0123456789") == ""
	}
	if a == "" {
		last, ok := num(b)
		if !ok {
			return 0, -1, false, true
		}
		if last == 0 || size == 0 {
			return 0, 0, true, false
		}
		off = max(size-last, 0)
		return off, size - off, true, true
	}
	first, ok := num(a)
	if !ok {
		return 0, -1, false, true
	}
	end := size - 1
	if b != "" {
		e, ok := num(b)
		if !ok || e < first {
			return 0, -1, false, true
		}
		end = min(e, size-1)
	}
	if first >= size {
		return 0, 0, true, false
	}
	return first, end - first + 1, true, true
}

// objectAnswer re-arms the write deadline before every write, so a stalled
// edge is dropped while a slow but moving one is not.
type objectAnswer struct {
	edgegen.GetInventoryObjectResponseObject
}

func (a objectAnswer) VisitGetInventoryObjectResponse(w http.ResponseWriter) error {
	return a.GetInventoryObjectResponseObject.VisitGetInventoryObjectResponse(&idleWriter{w, http.NewResponseController(w)})
}

type idleWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (w *idleWriter) Write(b []byte) (int, error) {
	_ = w.rc.SetWriteDeadline(time.Now().Add(objectWriteIdle))
	return w.ResponseWriter.Write(b)
}
