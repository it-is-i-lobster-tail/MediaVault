package edgecore

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
)

var testProxies = []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}

// gateEnv serves Enforce over a handler that records what reached it.
type gateEnv struct {
	*linkEnv
	gate    http.Handler
	reached *http.Request
}

func newGateEnv(t *testing.T, svc func(*linkEnv) *Service) *gateEnv {
	g := &gateEnv{linkEnv: newLinkEnv(t)}
	g.gate = Enforce(svc(g.linkEnv), testProxies, slog.New(slog.NewTextHandler(g.logs, nil)), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.reached = r
		w.WriteHeader(http.StatusOK)
	}))
	return g
}

// call sends method path through the edge (from a trusted proxy, with
// the mark), or directly.
func (g *gateEnv) call(method, path string, via bool) *httptest.ResponseRecorder {
	g.t.Helper()
	g.reached = nil
	r := httptest.NewRequest(method, path, nil)
	r.RemoteAddr = "127.0.0.1:4000"
	if via {
		r.Header.Set(auth.ViaHeader, "edge")
	}
	w := httptest.NewRecorder()
	g.gate.ServeHTTP(w, r)
	if (w.Code == http.StatusOK) != (g.reached != nil) {
		g.t.Fatalf("%s %s: %d, reached %v", method, path, w.Code, g.reached != nil)
	}
	return w
}

// refused checks that path through the edge is refused with the code its
// route family answers ("" for no body, "page" for the web pages).
func (g *gateEnv) refused(path, code string) {
	g.t.Helper()
	w := g.call("GET", path, true)
	if w.Code != http.StatusNotFound {
		g.t.Fatalf("%s through the edge: %d", path, w.Code)
	}
	switch code {
	case "":
		if w.Body.Len() != 0 {
			g.t.Errorf("%s: a body: %s", path, w.Body)
		}
	case "page":
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
			g.t.Errorf("%s: %s", path, ct)
		}
	default:
		var p map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || p["code"] != code {
			g.t.Errorf("%s: %s, want %s", path, w.Body, code)
		}
	}
}

func (g *gateEnv) passes(path string) {
	g.t.Helper()
	if w := g.call("GET", path, true); w.Code != http.StatusOK {
		g.t.Fatalf("%s through the edge: %d %s", path, w.Code, w.Body)
	}
}

// TestEnforceFollowsTheActiveEdge: no edge, a pending one and a new
// active one (every service off) let nothing through the edge; a policy
// PUT takes effect at the next request; each refusal answers in its
// route's own shape; deleting the edge refuses everything again at once.
// Direct requests always pass.
func TestEnforceFollowsTheActiveEdge(t *testing.T) {
	g := newGateEnv(t, func(e *linkEnv) *Service { return e.svc })
	g.refused("/core/v1/me", CodeServiceUnavailableHere)
	ed, code := g.createEdge()
	g.refused("/core/v1/me", CodeServiceUnavailableHere)
	g.enrol(code)
	g.refused("/core/v1/me", CodeServiceUnavailableHere)
	g.refused("/api/v1/items", CodeServiceUnavailableHere)
	if w := g.call("GET", "/core/v1/me", false); w.Code != 200 || edge.Via(g.reached.Context()) {
		t.Fatalf("direct: %d", w.Code)
	}

	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchEdge}
	if _, err := putPolicy(g.linkEnv, ed.ID, quoted(`"0"`), p); err != nil {
		t.Fatal(err)
	}
	g.passes("/api/v1/items")
	ctx := g.reached.Context()
	en, ok := edge.EntryOf(ctx)
	if !ok || !edge.Via(ctx) || en.ObjectURL != "https://objects.example" || !edge.ServiceAvailable(ctx, edge.Video) ||
		edge.ServiceAvailable(ctx, edge.Music) || edge.MayCoreStream(ctx) {
		t.Fatalf("entry on the context: %+v %v", en, ok)
	}
	g.passes("/core/v1/me")
	g.passes("/api/v1/play/a/b/file")
	g.refused("/api/v1/search", CodeServiceUnavailableHere)
	g.refused("/api/v1/admin/users", CodeServiceUnavailableHere)
	g.refused("/core/v1/admin/edges", CodeServiceUnavailableHere)
	g.refused("/edge/v1/policy", CodeServiceUnavailableHere)
	g.refused("/v1/albums", CodeServiceUnavailableHere)
	g.refused("/v1/libraries", CodeServiceUnavailableHere)
	g.refused("/v1/artwork/"+strings.Repeat("a", 64), "not_found")
	g.refused("/o/v1/AAAA", "")
	g.refused("/", "page")
	g.refused("//api/v1/items", "page")
	g.refused("/x/../api/v1/items", "page")
	g.refused("/api/v1", "page")
	g.refused("/admin", "page")
	if w := g.call("GET", "/v1/albums", true); w.Header().Get("Content-Type") != "application/json" || w.Header().Get("X-Request-ID") == "" {
		t.Errorf("audio refusal headers: %v", w.Header())
	}

	// A peer that is not a trusted proxy cannot mark a request: it is a
	// direct one.
	r := httptest.NewRequest("GET", "/v1/albums", nil)
	r.RemoteAddr = "192.0.2.1:4000"
	r.Header.Set(auth.ViaHeader, "edge")
	w := httptest.NewRecorder()
	g.gate.ServeHTTP(w, r)
	if w.Code != 200 || edge.Via(g.reached.Context()) {
		t.Fatalf("untrusted peer: %d", w.Code)
	}

	if _, err := g.svc.DeleteEdge(t.Context(), coregen.DeleteEdgeRequestObject{EdgeID: ed.ID}); err != nil {
		t.Fatal(err)
	}
	g.refused("/api/v1/items", CodeServiceUnavailableHere)
	if w := g.call("GET", "/api/v1/items", false); w.Code != 200 {
		t.Fatalf("direct after delete: %d", w.Code)
	}
}

// TestEnforceReadsTheStoreOnlyAfterRecheck: a change made outside this
// process (straight in the database) is not read per request but within
// entryRecheck; a policy that cannot be read, and a database that cannot
// be asked, refuse everything through the edge.
func TestEnforceReadsTheStoreOnlyAfterRecheck(t *testing.T) {
	g := newGateEnv(t, func(e *linkEnv) *Service { return e.svc })
	ed, code := g.createEdge()
	g.enrol(code)
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	if _, err := putPolicy(g.linkEnv, ed.ID, quoted(`"0"`), p); err != nil {
		t.Fatal(err)
	}
	g.passes("/api/v1/items")

	store := func(text string, rev int64) {
		t.Helper()
		n := rows(t, g.d, func(q *edgedb.Queries) (int64, error) {
			return q.UpdateEdgePolicy(t.Context(), edgedb.UpdateEdgePolicyParams{Policy: text, NextRevision: rev + 1, ID: ed.ID, Revision: rev})
		})
		if n != 1 {
			t.Fatal("policy not stored")
		}
	}
	off, _ := json.Marshal(edge.Default())
	store(string(off), 1)
	g.passes("/api/v1/items") // cached: no read per request
	g.now = g.now.Add(entryRecheck)
	g.refused("/api/v1/items", CodeServiceUnavailableHere)

	store(`{"revision":`, 2)
	g.now = g.now.Add(entryRecheck)
	g.refused("/core/v1/me", CodeServiceUnavailableHere)
	if !strings.Contains(g.logs.String(), "the stored policy could not be read") {
		t.Errorf("no log of the unreadable policy:\n%s", g.logs)
	}

	on, _ := json.Marshal(p)
	store(string(on), 3)
	g.now = g.now.Add(entryRecheck)
	g.passes("/api/v1/items")
	if err := g.d.Close(); err != nil {
		t.Fatal(err)
	}
	g.now = g.now.Add(entryRecheck)
	g.refused("/api/v1/items", CodeServiceUnavailableHere)
}

// TestEnforceWithoutALink: a server with no edge link refuses every
// request through the edge and passes every direct one.
func TestEnforceWithoutALink(t *testing.T) {
	g := newGateEnv(t, func(*linkEnv) *Service { return nil })
	for _, p := range []string{"/", "/core/v1/server", "/api/v1/items", "/v1/books"} {
		if w := g.call("GET", p, true); w.Code != http.StatusNotFound {
			t.Errorf("%s through the edge: %d", p, w.Code)
		}
		if w := g.call("GET", p, false); w.Code != http.StatusOK {
			t.Errorf("%s direct: %d", p, w.Code)
		}
	}
}
