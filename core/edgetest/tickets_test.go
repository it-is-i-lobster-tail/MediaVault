package edgetest

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestObjectTicketThroughTheEdge: asked for through the edge, a placed,
// committed object's URL is on the edge's objects name with a ticket the
// real edge's key verifies; asked for directly, or with the service in
// pass mode, it is on the core's name; a staging object gets none.
func TestObjectTicketThroughTheEdge(t *testing.T) {
	h := New(t)
	h.Enrol()
	d := h.coreDB()
	exec := func(q string, args ...any) {
		t.Helper()
		if err := db.Tx(context.Background(), d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(context.Background(), q, args...)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	// As a publish would leave the catalog (PublishFixtures cannot yet).
	lib := db.NewID()
	exec(`INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, ?, 'movies', 1, 1, ?)`, lib, "Films "+lib, h.Admin.UserID)
	blob := func(state string) string {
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
	committed, staging := blob("committed"), blob("staging")
	video := func(mode string) {
		h.SetPolicy(func(p map[string]any) {
			p["services"] = map[string]any{"video": map[string]any{"mode": mode}}
			p["placements"] = []any{map[string]any{
				"id": db.NewID(), "service": "video", "scope": "library", "ref_id": lib, "tier": "hot", "objects": "originals",
			}}
		})
	}
	video("serve")

	b, err := os.ReadFile(filepath.Join(h.EdgeDir, "edge.json"))
	if err != nil {
		t.Fatal(err)
	}
	var st struct {
		TicketKey string `json:"ticket_key"`
	}
	if err := json.Unmarshal(b, &st); err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(st.TicketKey)
	if err != nil {
		t.Fatal(err)
	}
	edgeKey, err := vault.KeyFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	var rev uint64
	if err := d.QueryRowContext(context.Background(), `SELECT revision FROM access_state WHERE id = 1`).Scan(&rev); err != nil {
		t.Fatal(err)
	}

	type ticket struct {
		BlobID    string `json:"blob_id"`
		URL       string `json:"url"`
		ExpiresAt int64  `json:"expires_at"`
	}
	get := func(c *Client, id string, want int) ticket {
		t.Helper()
		var tk ticket
		r := c.Call("GET", "/core/v1/objects/"+id+"/ticket", h.Admin.Token, nil)
		r.Want(t, want, &tk)
		if want == 200 && r.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("Cache-Control %q", r.Header.Get("Cache-Control"))
		}
		return tk
	}
	tk := get(h.ThroughEdge(), committed, 200)
	tok, ok := strings.CutPrefix(tk.URL, "https://"+objectsName+"/o/v1/")
	if !ok || tk.BlobID != committed {
		t.Fatalf("through the edge: %+v", tk)
	}
	got, err := edge.VerifyEdge(tok, edgeKey, h.EdgeID, rev, time.Now())
	if err != nil || got.Blob != committed || got.Expires != tk.ExpiresAt {
		t.Fatalf("the edge's key: %+v %v", got, err)
	}

	tk = get(h.Direct(), committed, 200)
	tok, ok = strings.CutPrefix(tk.URL, "https://"+coreName+"/o/v1/")
	if !ok {
		t.Fatalf("direct: %+v", tk)
	}
	if _, err := edge.VerifyEdge(tok, edgeKey, h.EdgeID, rev, time.Now()); err == nil {
		t.Fatal("a direct request's ticket verifies at the edge")
	}
	get(h.ThroughEdge(), staging, 404)
	get(h.Direct(), staging, 404)

	video("pass")
	// The core rereads the policy within a second.
	deadline := time.Now().Add(5 * time.Second)
	for {
		tk = get(h.ThroughEdge(), committed, 200)
		if strings.HasPrefix(tk.URL, "https://"+coreName+"/o/v1/") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pass mode through the edge: %+v", tk)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
