package edgecore

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"encoding/hex"
	"io"
	"net/http"
	"strconv"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// objEnv is an inventory environment whose blobs have bytes in an
// origin store.
type objEnv struct {
	*invEnv
	store *objectstore.FS
}

func newObjEnv(t *testing.T) *objEnv {
	t.Helper()
	store, err := objectstore.NewFS(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	e := newLinkEnv(t, func(d *Deps) { d.Catalog = blobs.New(d.DB, nil, nil, nil); d.Objects = store })
	r := e.enrol(e.addEdge(edgeA))
	return &objEnv{invEnv: &invEnv{linkEnv: e, cred: r.Credential, policy: edge.Default()}, store: store}
}

// stored adds a blob row of kind and state whose ciphertext (n random
// bytes) is in the origin store, and returns its id and bytes.
func (e *objEnv) stored(lib string, kind blobs.Kind, state string, n int) (string, []byte) {
	e.t.Helper()
	id := db.NewID()
	b := make([]byte, n)
	_, _ = rand.Read(b)
	sum := sha512.Sum384(b)
	var exp any
	if state != blobs.Committed {
		exp = int64(9_000_000_000_000)
	}
	e.exec(`INSERT INTO blobs (id, library_id, kind, state, plain_size, plain_sha384, cipher_size, cipher_sha384,
		kek_generation, wrapped_dek, created_at, expires_at) VALUES (?, ?, ?, ?, 1, ?, ?, ?, 1, ?, 1, ?)`,
		id, lib, string(kind), state, sum[:], int64(n), sum[:], make([]byte, 60), exp)
	if err := e.store.Put(context.Background(), blobs.Key(id), bytes.NewReader(b), int64(n), sum[:]); err != nil {
		e.t.Fatal(err)
	}
	return id, b
}

func (e *objEnv) get(id string, hdr ...string) answer {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.ts.URL+"/edge/v1/inventory/objects/"+id, nil)
	if e.cred != "" {
		req.Header.Set("Authorization", "Bearer "+e.cred)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, resp.Header, b}
}

// TestInventoryObject: an object of the edge's inventory is its stored
// ciphertext with its size and digest; a single range is honoured. Every
// id outside the inventory (unknown, not placed, staging, damaged, a
// kind the placement leaves out, a service not in serve) is the same 404;
// a revoked edge is 401; no origin store is 503.
func TestInventoryObject(t *testing.T) {
	e := newObjEnv(t)
	lib, other := e.library("movies", "vault"), e.library("movies", "vault")
	original, want := e.stored(lib, blobs.Original, blobs.Committed, 5000)
	rendition, _ := e.stored(lib, blobs.Rendition, blobs.Committed, 10)
	unplaced, _ := e.stored(other, blobs.Original, blobs.Committed, 10)
	staging, _ := e.stored(lib, blobs.Original, blobs.Staging, 10)
	damaged, _ := e.stored(lib, blobs.Original, blobs.Committed, 10)
	e.exec(`UPDATE blobs SET damaged_at = 5 WHERE id = ?`, damaged)

	notFound := func(id string) string {
		t.Helper()
		return e.problem(e.get(id), 404, "not_found")
	}
	// Before any placement nothing is served.
	uniform := notFound(original)

	e.setPolicy(func(p *edge.Policy) {
		p.Services.Video = serve("")
		p.Placements = []edge.Placement{place(edge.Video, lib, edge.TierHot, edge.ObjectsOriginals)}
	})
	a := e.get(original)
	sum := sha512.Sum384(want)
	digest := hex.EncodeToString(sum[:])
	if a.status != 200 || !bytes.Equal(a.body, want) || a.header.Get("X-MediaVault-Object-Size") != "5000" ||
		a.header.Get("X-MediaVault-Object-Digest") != digest || a.header.Get("ETag") != `"`+digest+`"` ||
		a.header.Get("Content-Length") != "5000" {
		t.Fatalf("object: %d %v (%d bytes)", a.status, a.header, len(a.body))
	}
	// Every listed id is served, and nothing else.
	items, _ := e.pull(50)
	if len(items) != 1 || items[0].ObjectID != original {
		t.Fatalf("inventory %v", ids(items))
	}
	for _, id := range []string{db.NewID(), rendition, unplaced, staging, damaged, "not-a-uuid"} {
		if got := notFound(id); got != uniform {
			t.Fatalf("404 for %s differs: %s, want %s", id, got, uniform)
		}
	}

	for _, c := range []struct {
		rng, cr string
		body    []byte
	}{
		{"bytes=0-99", "bytes 0-99/5000", want[:100]},
		{"bytes=4990-", "bytes 4990-4999/5000", want[4990:]},
		{"bytes=-10", "bytes 4990-4999/5000", want[4990:]},
		{"bytes=4000-9999", "bytes 4000-4999/5000", want[4000:]},
	} {
		a := e.get(original, "Range", c.rng)
		if a.status != 206 || a.header.Get("Content-Range") != c.cr || !bytes.Equal(a.body, c.body) ||
			a.header.Get("X-MediaVault-Object-Digest") != digest {
			t.Fatalf("%s: %d %v", c.rng, a.status, a.header)
		}
	}
	if a := e.get(original, "Range", "bytes=5000-"); a.status != 416 || a.header.Get("Content-Range") != "bytes */5000" {
		t.Fatalf("past the end: %d %v", a.status, a.header)
	}
	if a := e.get(original, "Range", "bytes=0-1,5-6"); a.status != 200 || len(a.body) != 5000 {
		t.Fatalf("two ranges: %d", a.status)
	}

	// The placement's objects all brings the rendition; music in pass
	// does not serve, nor does video once it is off.
	e.setPolicy(func(p *edge.Policy) { p.Placements[0].Objects = edge.ObjectsAll })
	if a := e.get(rendition); a.status != 200 || a.header.Get("X-MediaVault-Object-Size") != strconv.Itoa(10) {
		t.Fatalf("rendition under all: %d", a.status)
	}
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeOff} })
	if got := notFound(original); got != uniform {
		t.Fatalf("service off: %s", got)
	}
	e.setPolicy(func(p *edge.Policy) { p.Services.Video = serve("") })

	// A listed blob whose bytes are gone from the origin is 503.
	if err := e.store.Delete(context.Background(), blobs.Key(original)); err != nil {
		t.Fatal(err)
	}
	e.problem(e.get(original), 503, "unavailable")

	cred := e.cred
	e.cred = ""
	e.problem(e.get(rendition), 401, "unauthenticated")
	e.cred = cred
	if err := write(t, e.d, func(q *edgedb.Queries) error { _, err := q.RevokeEdge(context.Background(), edgeA); return err }); err != nil {
		t.Fatal(err)
	}
	if a := e.get(rendition); a.status != 401 {
		t.Fatalf("a revoked edge: %d %s", a.status, a.body)
	}

	// Without an origin store the route is 503, never a 404 that reads as
	// a withdrawal.
	n := newLinkEnv(t, func(d *Deps) { d.Catalog = blobs.New(d.DB, nil, nil, nil) })
	r := n.enrol(n.addEdge(edgeA))
	e2 := &objEnv{invEnv: &invEnv{linkEnv: n, cred: r.Credential}}
	e2.problem(e2.get(db.NewID()), 503, "unavailable")
}

func TestParseRange(t *testing.T) {
	for _, c := range []struct {
		h                   string
		size, off, n        int64
		ranged, satisfiable bool
	}{
		{"bytes=0-0", 10, 0, 1, true, true},
		{"bytes=9-", 10, 9, 1, true, true},
		{"bytes=-20", 10, 0, 10, true, true},
		{"bytes=-0", 10, 0, 0, true, false},
		{"bytes=10-", 10, 0, 0, true, false},
		{"bytes=0-", 0, 0, 0, true, false},
		{"bytes=5-2", 10, 0, -1, false, true},
		{"bytes=+1-2", 10, 0, -1, false, true},
		{"items=0-1", 10, 0, -1, false, true},
		{"bytes=1", 10, 0, -1, false, true},
		{"bytes=1-2,3-4", 10, 0, -1, false, true},
		{"bytes=99999999999999999999-", 10, 0, -1, false, true},
	} {
		off, n, ranged, ok := parseRange(c.h, c.size)
		if off != c.off || n != c.n || ranged != c.ranged || ok != c.satisfiable {
			t.Errorf("%q of %d: %d %d %v %v", c.h, c.size, off, n, ranged, ok)
		}
	}
}
