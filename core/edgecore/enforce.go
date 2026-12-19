package edgecore

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// entryRecheck bounds how stale the cached entry may be. Changes made by
// this process take effect at once (Service.changed); this catches those
// made elsewhere (another process on the same database), as the policy
// poll's one-second recheck does.
const entryRecheck = time.Second

// entryLoadTimeout bounds the one read behind a cache miss, so a slow
// database cannot hold every via-edge request.
const entryLoadTimeout = 2 * time.Second

// CodeServiceUnavailableHere is the problem code of an API request the
// edge's entry point does not offer.
const CodeServiceUnavailableHere = "service_unavailable_here"

// cachedEntry is one read of the active edge. ok false means no edge is
// active, or its policy could not be read: nothing passes.
type cachedEntry struct {
	entry edge.Entry
	ok    bool
	gen   uint64
	at    time.Time
}

// entryCache holds the active edge's entry in memory, so checking a
// via-edge request costs an atomic load, not a query.
type entryCache struct {
	cur  atomic.Pointer[cachedEntry]
	gen  atomic.Uint64 // moved by every change; a load begun before one is not trusted
	load sync.Mutex    // one read at a time behind a miss
}

func (c *entryCache) invalidate() { c.gen.Add(1) }

// changed is called after every change of an edge's row this process
// makes: the cached entry is dropped and the waiting policy polls woken.
func (s *Service) changed() {
	s.entries.invalidate()
	s.waiters.wake()
}

// activeEntry returns the active edge's entry, false when there is none
// or it cannot be read now (fail closed).
func (s *Service) activeEntry(ctx context.Context) (edge.Entry, bool) {
	fresh := func(c *cachedEntry) bool {
		return c != nil && c.gen == s.entries.gen.Load() && s.now().Sub(c.at) < entryRecheck
	}
	if c := s.entries.cur.Load(); fresh(c) {
		return c.entry, c.ok
	}
	s.entries.load.Lock()
	defer s.entries.load.Unlock()
	if c := s.entries.cur.Load(); fresh(c) {
		return c.entry, c.ok
	}
	gen := s.entries.gen.Load()
	c := &cachedEntry{gen: gen, at: s.now()}
	c.entry, c.ok = s.readEntry(ctx)
	s.entries.cur.Store(c)
	return c.entry, c.ok
}

func (s *Service) readEntry(ctx context.Context) (edge.Entry, bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), entryLoadTimeout)
	defer cancel()
	row, err := s.q.GetActiveEdge(ctx)
	if errors.Is(err, sql.ErrNoRows) {
		return edge.Entry{}, false
	}
	if err != nil {
		s.log.WarnContext(ctx, "edge: the active edge could not be read: requests through the edge are refused", "error", err)
		return edge.Entry{}, false
	}
	p, err := edge.DecodePolicy([]byte(row.Policy))
	if err != nil {
		s.log.ErrorContext(ctx, "edge: the stored policy could not be read: requests through the edge are refused", "edge_id", row.ID, "error", err)
		return edge.Entry{}, false
	}
	return edge.Entry{ID: row.ID, Policy: p, ObjectURL: row.ObjectUrl}, true
}

// Enforce checks every request that came through the edge (from a
// trusted proxy, auth.ViaEdge) against the active edge's policy before
// anything else runs, and puts the entry on the context of those it lets
// through (edge.EntryOf, edge.ServiceAvailable). Direct requests pass
// untouched. s nil (no edge link) refuses every request through the
// edge, as does a policy that cannot be read. It wraps the whole server
// once, so the APIs, the signed routes and the web pages are all behind
// it.
func Enforce(s *Service, trusted []netip.Prefix, log *slog.Logger, next http.Handler) http.Handler {
	if log == nil {
		log = logging.Discard()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !auth.ViaEdge(r, trusted) {
			next.ServeHTTP(w, r)
			return
		}
		var e edge.Entry
		ok := false
		if s != nil {
			e, ok = s.activeEntry(r.Context())
		}
		var p *edge.Policy
		if ok {
			p = &e.Policy
		}
		if !edge.Allows(p, r.Method, r.URL.Path, r.URL.Query()) {
			// Never the path: it is the caller's text.
			log.InfoContext(r.Context(), "edge: refused a request through the edge",
				"method", r.Method, "class", string(edge.ServiceOf(r.Method, r.URL.Path, r.URL.Query())), "edge_active", ok)
			refuse(w, r)
			return
		}
		ctx := edge.WithEntry(edge.WithVia(r.Context()), e)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// refuse answers a refused request the way its route answers a miss, so
// that nothing tells a service that is off from content that does not
// exist: the edge's own paths and the signed video routes with their
// uniform 404, the APIs with 404 service_unavailable_here in their own
// error shape, and the web pages with a plain 404.
func refuse(w http.ResponseWriter, r *http.Request) {
	hd := w.Header()
	hd.Set("X-Content-Type-Options", "nosniff")
	hd.Set("Cache-Control", "no-store")
	// The family is the handler the server would have sent the request
	// to (edge.HandlerOf), on the raw path, as the class was decided.
	p := r.URL.Path
	under := func(prefix string) bool { return strings.HasPrefix(p, prefix+"/") }
	switch {
	case !edge.Clean(p), edge.HandlerOf(p) == edge.HandlerWeb:
		// A page, or another spelling of a path: a page that does not
		// exist, whatever it would clean to.
		http.NotFound(w, r)
	case under("/o/v1"), under("/s/v1"):
		w.WriteHeader(http.StatusNotFound)
	case under("/api/v1/play"), under("/api/v1/dl"):
		httpapi.WriteProblem(w, "", httpapi.ErrNotFound)
	case edge.HandlerOf(p) == edge.HandlerAudio:
		// The audio API's Problem: code and request id, as JSON. Its
		// artwork route answers as for artwork that does not exist.
		code := CodeServiceUnavailableHere
		if under("/v1/artwork") {
			code = httpapi.CodeNotFound
		}
		id := requestID()
		hd.Set("X-Request-ID", id)
		hd.Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": code, "request_id": id})
	default:
		ae := &httpapi.Error{Status: http.StatusNotFound, Code: CodeServiceUnavailableHere}
		if under("/api/v1/artwork") {
			ae = httpapi.ErrNotFound
		}
		id := requestID()
		hd.Set("X-Request-Id", id)
		httpapi.WriteProblem(w, id, ae)
	}
}

func requestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
