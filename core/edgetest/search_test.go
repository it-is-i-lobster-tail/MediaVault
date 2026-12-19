package edgetest

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// TestEdgeReadsSearchSnapshot: with the credential the real edge enrolled
// with, the edge reads video's search documents from the core's running
// index once an admin puts video's search on the edge: the title and the
// other search fields, and nothing of the file it came from (no media
// root, folder, file name or scan key). The changes follow from the
// snapshot's position. A pass minted through the edge names the edge; a
// direct request is told the core.
func TestEdgeReadsSearchSnapshot(t *testing.T) {
	h := New(t)
	h.Enrol()
	d := h.coreDB()
	lib, folder, item, file := db.NewID(), db.NewID(), db.NewID(), db.NewID()
	const (
		folderPath = "Hidden-Folder-Kq3"
		relPath    = "Sub.Dir-Zx8/release.group-file-Wv5.2024.1080p.mkv"
		scanKey    = "scan-key-Pt6"
	)
	err := db.Tx(context.Background(), d, func(tx *sql.Tx) error {
		ctx := context.Background()
		for _, q := range []struct {
			q    string
			args []any
		}{
			{`INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, 'Films', 'movies', 1, 1, ?)`, []any{lib, h.Admin.UserID}},
			{`INSERT INTO library_folders (id, library_id, root, path) VALUES (?, ?, 'fx', ?)`, []any{folder, lib, folderPath}},
			{`INSERT INTO items (id, library_id, kind, title_id, scan_key, title, sort_title, original_title, overview, added_at, updated_at)
				VALUES (?, ?, 'movie', ?, ?, 'Findable Title', 'findable title', 'Titre Original', 'An overview of it', 5, 5)`, []any{item, lib, item, scanKey}},
			{`INSERT INTO media_files (id, library_id, folder_id, item_id, rel_path, file_key, size, mtime, added_at) VALUES (?, ?, ?, ?, ?, 'fk', 10, 1, 1)`,
				[]any{file, lib, folder, item, relPath}},
		} {
			if _, err := tx.ExecContext(ctx, q.q, q.args...); err != nil {
				return err
			}
		}
		return db.RecordSearchChange(ctx, tx, "video", "movie", item)
	})
	if err != nil {
		t.Fatal(err)
	}
	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"video": map[string]any{"mode": "serve", "search": "edge"}}
	})

	// The pass, through the edge and directly, while the edge runs.
	var sp struct {
		At      string  `json:"at"`
		Pass    *string `json:"pass"`
		URL     *string `json:"url"`
		Expires *int64  `json:"expires_at"`
	}
	h.ThroughEdge().Call("POST", "/core/v1/search-passes", h.Admin.Token, map[string]string{"service": "video"}).Want(t, 200, &sp)
	if sp.At != "edge" || sp.Pass == nil || sp.URL == nil || sp.Expires == nil || *sp.Expires > time.Now().Add(5*time.Minute+time.Second).UnixMilli() {
		t.Fatalf("pass through the edge: %+v", sp)
	}
	sp.Pass = nil
	h.Direct().Call("POST", "/core/v1/search-passes", h.Admin.Token, map[string]string{"service": "video"}).Want(t, 200, &sp)
	if sp.At != "core" || sp.Pass != nil {
		t.Fatalf("pass directly: %+v", sp)
	}
	if r := h.ThroughEdge().Call("POST", "/core/v1/search-passes", h.Admin.Token, map[string]string{"service": "music"}); r.Status != 404 {
		t.Fatalf("music through the edge: %d %s", r.Status, r.Body)
	}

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

	type doc struct {
		Kind   string   `json:"kind"`
		ID     string   `json:"id"`
		Scope  string   `json:"scope"`
		Fields []string `json:"fields"`
	}
	var page struct {
		Seq       int64    `json:"seq"`
		Libraries []string `json:"libraries"`
		Items     []doc    `json:"items"`
	}
	var body string
	// The core's feeder polls the database for changes from elsewhere.
	for deadline := time.Now().Add(30 * time.Second); ; {
		r := h.Direct().Call("GET", "/edge/v1/search/video/snapshot", st.Credential, nil)
		r.Want(t, 200, &page)
		body = string(r.Body)
		if len(page.Items) > 0 || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(page.Items) != 1 || len(page.Libraries) != 1 || page.Libraries[0] != lib {
		t.Fatalf("snapshot: %s", body)
	}
	got := page.Items[0]
	if got.Kind != "movie" || got.ID != item || got.Scope != lib || len(got.Fields) == 0 || got.Fields[0] != "Findable Title" {
		t.Fatalf("document %+v", got)
	}
	for _, s := range []string{folderPath, "Sub.Dir-Zx8", "file-Wv5", ".mkv", scanKey, h.MediaDir, file, folder} {
		if strings.Contains(body, s) {
			t.Errorf("the snapshot holds %q: %s", s, body)
		}
	}
	h.Direct().Call("GET", fmt.Sprintf("/edge/v1/search/video/changes?after=%d", page.Seq), st.Credential, nil).Want(t, 200, nil)
	if r := h.ThroughEdge().Call("GET", "/edge/v1/search/video/snapshot", st.Credential, nil); r.Status == 200 {
		t.Fatalf("the snapshot answered through the edge: %s", r.Body)
	}
	h.Direct().Call("POST", "/core/v1/admin/edges/"+h.EdgeID+"/enrolment-code", h.Admin.Token, nil).Want(t, 200, nil)
	h.Direct().Call("GET", "/edge/v1/search/video/snapshot", st.Credential, nil).Want(t, 401, nil)
}
