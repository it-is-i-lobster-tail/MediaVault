package edgetest

import (
	"context"
	"crypto/sha512"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// mintHandler answers GET /core/v1/edgetest/mint/{blob} (an account
// path, which the gate lets through) with edgecore's mint for the
// bearer token's session, behind the edge gate. No server route mints a
// bare ticket (the products' object references will); this one lives in
// the test, over the running core's database, key file and edge row.
func (h *Harness) mintHandler() http.Handler {
	h.t.Helper()
	d := h.coreDB()
	kr, err := vault.LoadKeyFile(filepath.Join(h.dir, "keys", "mediavault.key"))
	if err != nil {
		h.t.Fatal(err)
	}
	au, err := auth.New(d, auth.Config{}, nil, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	acc := access.New(d, nil, nil)
	svc, err := edgecore.New(edgecore.Deps{
		DB: d, Keys: kr, Access: acc, Rights: acc, Sessions: au,
		Catalog: blobs.New(d, nil, nil, nil), PublicURL: "https://" + coreName,
	})
	if err != nil {
		h.t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /core/v1/edgetest/mint/{blob}", func(w http.ResponseWriter, r *http.Request) {
		p, err := au.Authenticate(r.Context(), strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		ot, err := svc.Ticket(r.Context(), p, r.PathValue("blob"), edge.Video, "")
		if err != nil {
			var he *httpapi.Error
			if !errors.As(err, &he) {
				h.t.Errorf("mint: %v", err)
				he = &httpapi.Error{Status: http.StatusInternalServerError}
			}
			w.WriteHeader(he.Status)
			return
		}
		_ = json.NewEncoder(w).Encode(ot)
	})
	return edgecore.Enforce(svc, []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, nil, mux)
}

// TestObjectTicketThroughTheEdge: through the edge's front-door mark, a
// placed, committed object's ticket is on the edge's objects name and the
// real edge's key verifies it; directly, or with the service in pass
// mode, it is on the core's name; a staging object gets none.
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

	mint := httptest.NewServer(h.mintHandler())
	t.Cleanup(mint.Close)
	addr := &backend{addr: strings.TrimPrefix(mint.URL, "http://")}
	throughEdge, direct := httptest.NewServer(forwarder(addr, true)), httptest.NewServer(forwarder(addr, false))
	t.Cleanup(throughEdge.Close)
	t.Cleanup(direct.Close)
	get := func(front *httptest.Server, id string, want int) edgecore.ObjectTicket {
		t.Helper()
		req, _ := http.NewRequest("GET", front.URL+"/core/v1/edgetest/mint/"+id, nil)
		req.Header.Set("Authorization", "Bearer "+h.Admin.Token)
		resp, err := front.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var ot edgecore.ObjectTicket
		if resp.StatusCode != want {
			t.Fatalf("mint %s: %d, want %d", id, resp.StatusCode, want)
		}
		if want == 200 {
			if err := json.NewDecoder(resp.Body).Decode(&ot); err != nil {
				t.Fatal(err)
			}
		}
		return ot
	}
	tk := get(throughEdge, committed, 200)
	tok, ok := strings.CutPrefix(tk.URL, "https://"+objectsName+"/o/v1/")
	if !ok || !tk.Edge {
		t.Fatalf("through the edge: %+v", tk)
	}
	got, err := edge.VerifyEdge(tok, edgeKey, h.EdgeID, rev, time.Now())
	if err != nil || got.Blob != committed || got.Expires != tk.Expires {
		t.Fatalf("the edge's key: %+v %v", got, err)
	}

	tk = get(direct, committed, 200)
	tok, ok = strings.CutPrefix(tk.URL, "https://"+coreName+"/o/v1/")
	if !ok {
		t.Fatalf("direct: %+v", tk)
	}
	if _, err := edge.VerifyEdge(tok, edgeKey, h.EdgeID, rev, time.Now()); err == nil {
		t.Fatal("a direct request's ticket verifies at the edge")
	}
	get(throughEdge, staging, 404)
	get(direct, staging, 404)

	video("pass")
	// The gate rereads the policy within a second.
	deadline := time.Now().Add(5 * time.Second)
	for {
		tk = get(throughEdge, committed, 200)
		if strings.HasPrefix(tk.URL, "https://"+coreName+"/o/v1/") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pass mode through the edge: %+v", tk)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
