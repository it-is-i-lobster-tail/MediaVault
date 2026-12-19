package edgetest

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// coreDB opens the running core's database beside it, for rows nothing
// can make through an API yet.
func (h *Harness) coreDB() *sql.DB {
	h.t.Helper()
	var d *sql.DB
	var err error
	if h.coreDSN != "" {
		d, err = db.OpenPostgres(context.Background(), h.coreDSN)
	} else {
		d, err = db.Open(context.Background(), filepath.Join(h.CoreDir, "mediavault.db"))
	}
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { d.Close() })
	return d
}

// TestEdgeReadsItsInventory: with the credential the real edge enrolled
// with, over the core's front door, the edge reads the committed blobs of
// the library an admin placed through the admin API, and nothing else; a
// new enrolment code ends that credential.
func TestEdgeReadsItsInventory(t *testing.T) {
	h := New(t)
	h.Enrol()
	d := h.coreDB()
	exec := func(q string, args ...any) {
		t.Helper()
		err := db.Tx(context.Background(), d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(), q, args...)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	// Nothing publishes into the origin store yet (PublishFixtures), so
	// the catalog rows are written as a publish would leave them.
	lib, other := db.NewID(), db.NewID()
	for _, id := range []string{lib, other} {
		exec(`INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, ?, 'movies', 1, 1)`, id, "Films "+id)
	}
	blob := func(lib, state string) string {
		id := db.NewID()
		sum := sha512.Sum384([]byte(id))
		var exp any
		if state != "committed" {
			exp = int64(9_000_000_000_000)
		}
		exec(`INSERT INTO blobs (id, library_id, kind, state, plain_size, plain_sha384, cipher_size, cipher_sha384,
			kek_generation, wrapped_dek, created_at, expires_at) VALUES (?, ?, 'original', ?, 10, ?, 100, ?, 1, ?, 1, ?)`,
			id, lib, state, sum[:], sum[:], make([]byte, 60), exp)
		return id
	}
	want := []string{blob(lib, "committed"), blob(lib, "committed")}
	slices.Sort(want)
	blob(lib, "staging")
	blob(other, "committed")

	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"video": map[string]any{"mode": "serve"}}
		p["placements"] = []any{map[string]any{
			"id": db.NewID(), "service": "video", "scope": "library", "ref_id": lib, "tier": "hot", "objects": "originals",
		}}
	})

	// The edge's own credential, read from its state file once it has
	// stopped, so no rotation of its own races the test.
	h.StopEdge()
	b, err := os.ReadFile(filepath.Join(h.EdgeDir, "edge.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		Credential string `json:"credential"`
	}
	if err := json.Unmarshal(b, &st); err != nil || st.Credential == "" {
		t.Fatalf("edge.json: %v", err)
	}

	var page struct {
		Items []struct {
			ObjectID string `json:"object_id"`
			Service  string `json:"service"`
			Tier     string `json:"tier"`
			Size     int64  `json:"size"`
			Digest   string `json:"digest"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	r := h.Direct().Call("GET", "/edge/v1/inventory", st.Credential, nil)
	r.Want(t, 200, &page)
	var got []string
	for _, it := range page.Items {
		got = append(got, it.ObjectID)
		sum := sha512.Sum384([]byte(it.ObjectID))
		if it.Service != "video" || it.Tier != "hot" || it.Size != 100 || it.Digest != hex.EncodeToString(sum[:]) {
			t.Errorf("entry %+v", it)
		}
	}
	if !slices.Equal(got, want) || page.NextCursor != nil {
		t.Fatalf("inventory %v (next %v), want %v", got, page.NextCursor, want)
	}
	tag := r.Header.Get("ETag")
	h.Direct().Call("GET", "/edge/v1/inventory", st.Credential, nil, "If-None-Match", tag).Want(t, 304, nil)

	// The link is never served through the edge's own front door.
	if r := h.ThroughEdge().Call("GET", "/edge/v1/inventory", st.Credential, nil); r.Status == 200 {
		t.Fatalf("the inventory answered through the edge: %s", r.Body)
	}

	h.Direct().Call("POST", "/core/v1/admin/edges/"+h.EdgeID+"/enrolment-code", h.Admin.Token, nil).Want(t, 200, nil)
	h.Direct().Call("GET", "/edge/v1/inventory", st.Credential, nil).Want(t, 401, nil)
}
