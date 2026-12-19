package edgetest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// TestEdgeHoldsItsInventory: the real edge fetches the committed blobs
// of the libraries an admin placed from the core's origin store into the
// tier each placement names, byte for byte, and reports them held; once
// the placements are withdrawn both tiers are empty.
func TestEdgeHoldsItsInventory(t *testing.T) {
	h := New(t)
	h.Enrol()
	ctx := context.Background()
	d := h.coreDB()
	origin, err := objectstore.NewFS(h.OriginDir)
	if err != nil {
		t.Fatal(err)
	}
	defer origin.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		err := db.Tx(ctx, d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, q, args...)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	hotLib, coldLib := db.NewID(), db.NewID()
	for _, id := range []string{hotLib, coldLib} {
		exec(`INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, ?, 'movies', 1, 1)`, id, "Films "+id)
	}
	// No publish path runs here yet, so the rows and ciphertext are written
	// as a publish would leave them.
	content := map[string][]byte{}
	blob := func(lib string, n int) string {
		id := db.NewID()
		b := make([]byte, n)
		_, _ = rand.Read(b)
		sum := sha512.Sum384(b)
		exec(`INSERT INTO blobs (id, library_id, kind, state, plain_size, plain_sha384, cipher_size, cipher_sha384,
			kek_generation, wrapped_dek, created_at) VALUES (?, ?, 'original', 'committed', 1, ?, ?, ?, 1, ?, 1)`,
			id, lib, sum[:], int64(n), sum[:], make([]byte, 60))
		if err := origin.Put(ctx, blobs.Key(id), bytes.NewReader(b), int64(n), sum[:]); err != nil {
			t.Fatal(err)
		}
		content[id] = b
		return id
	}
	hot := []string{blob(hotLib, 300_000), blob(hotLib, 2)}
	cold := []string{blob(coldLib, 2_000_000)}

	hotPl, coldPl := db.NewID(), db.NewID()
	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"video": map[string]any{"mode": "serve"}}
		p["hot"] = map[string]any{"max_bytes": 1 << 20}
		p["cold"] = map[string]any{"max_bytes": 1 << 30}
		p["placements"] = []any{
			map[string]any{"id": hotPl, "service": "video", "scope": "library", "ref_id": hotLib, "tier": "hot", "objects": "originals"},
			map[string]any{"id": coldPl, "service": "video", "scope": "library", "ref_id": coldLib, "tier": "cold", "objects": "originals"},
		}
	})

	at := func(tier, id string) string {
		if tier == "hot" {
			return filepath.Join(h.HotDir, "video", id[:2], id)
		}
		return filepath.Join(h.ColdDir, "video", id)
	}
	holds := func() bool {
		for tier, ids := range map[string][]string{"hot": hot, "cold": cold} {
			for _, id := range ids {
				if b, err := os.ReadFile(at(tier, id)); err != nil || !bytes.Equal(b, content[id]) {
					return false
				}
			}
		}
		return true
	}
	waitUntil(t, 20*time.Second, "the edge holds its inventory", holds)
	// Nowhere else: a hot blob is not also in cold, nor the reverse.
	for _, id := range hot {
		if _, err := os.Stat(at("cold", id)); err == nil {
			t.Fatalf("a hot blob is in the cold store")
		}
	}
	if _, err := os.Stat(at("hot", cold[0])); err == nil {
		t.Fatalf("a cold blob is in the hot cache")
	}

	var e struct {
		Status *struct {
			Placements []struct {
				ID            string `json:"id"`
				Desired, Held int64
				DesiredBytes  int64 `json:"desired_bytes"`
				HeldBytes     int64 `json:"held_bytes"`
			} `json:"placements"`
		} `json:"status"`
	}
	waitUntil(t, 10*time.Second, "the report counts the placements held", func() bool {
		h.Direct().Call("GET", "/core/v1/admin/edges/"+h.EdgeID, h.Admin.Token, nil).Want(t, 200, &e)
		if e.Status == nil || len(e.Status.Placements) != 2 {
			return false
		}
		want := map[string]int64{hotPl: 2, coldPl: 1}
		wantBytes := map[string]int64{hotPl: 300_002, coldPl: 2_000_000}
		for _, p := range e.Status.Placements {
			if p.Desired != want[p.ID] || p.Held != want[p.ID] || p.DesiredBytes != wantBytes[p.ID] || p.HeldBytes != wantBytes[p.ID] {
				return false
			}
		}
		return true
	})

	withdrawn := time.Now()
	h.SetPolicy(func(p map[string]any) { p["placements"] = []any{} })
	waitUntil(t, 30*time.Second, "both tiers empty", func() bool {
		for _, dir := range []string{h.HotDir, h.ColdDir} {
			if n := countFiles(t, dir); n != 0 {
				return false
			}
		}
		return true
	})
	t.Logf("withdrawn after %v", time.Since(withdrawn))
	if l := h.EdgeLog(); strings.Contains(l, "Films") || strings.Contains(l, h.OriginDir) {
		t.Fatal("the edge's log names a library or an origin path")
	}
	// The origin is untouched.
	for id, b := range content {
		r, err := origin.Get(ctx, blobs.Key(id), 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		_, _ = got.ReadFrom(r)
		r.Close()
		if !bytes.Equal(got.Bytes(), b) {
			t.Fatal("an origin object changed")
		}
	}
}

func waitUntil(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !ok(); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, d)
		}
	}
}

// countFiles counts the regular files under dir, the FS store's own
// work directory aside.
func countFiles(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && d.Name() == ".tmp" {
			return filepath.SkipDir
		}
		if d.Type().IsRegular() {
			n++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}
