package edgecore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// BaseURL is where the link is mounted on the core's host.
const BaseURL = "/edge/v1"

// CodeTTL is how long an enrolment code is valid.
const CodeTTL = 24 * time.Hour

// TicketKeys derives the ticket keys (vault.Keyring): an edge's, the
// core-only key of every ticket's core MAC and the core's second key for
// its own tickets. There is no generation: an edge's key follows from its
// id alone (ruling 18.11), and a new enrolment code gives the edge a new
// id, so the key changes with it.
type TicketKeys interface {
	EdgeTicketKey(edgeID string) (vault.Key, error)
	CoreTicketKey() (vault.Key, error)
	CoreAudienceTicketKey() (vault.Key, error)
}

// Revisions reads the current global access revision (core/access).
type Revisions interface {
	Revision(ctx context.Context) (int64, error)
}

// Sessions tells whether a sign-in session is still active
// (core/auth's SessionActive): signed out, expired, of a disabled user or
// never made all read inactive.
type Sessions interface {
	SessionActive(ctx context.Context, sessionID string) (bool, error)
}

// Placements checks that what a placement names exists and belongs to its
// service. The products know their libraries; the core imports none of
// them, so the composition root fills this in. Only whole-library
// placements reach it (the others are 422 until products can check them).
// problem is empty when the placement is fine, else one line naming
// what is wrong, without quoting the id.
type Placements interface {
	CheckPlacement(ctx context.Context, p edge.Placement) (problem string, err error)
}

// Catalog lists the blob catalog's committed, sound blobs and the vault
// libraries they may come from (core/blobs): the inventory reads it and
// nothing else, never a store listing. Tickets read one blob's row.
type Catalog interface {
	Get(ctx context.Context, id string) (blobs.Blob, error)
	ListVaultLibraries(ctx context.Context, ids, kinds []string) ([]blobs.Library, error)
	ListSound(ctx context.Context, q blobs.SoundQuery) ([]blobs.Sound, error)
}

// Audit records one admin change of an edge: an action name
// ("edge.create", "edge.policy", ...) and the edge id, nothing else.
// previousID is the edge's id before the change when the change gave it
// a new one (a new enrolment code), else empty. It is called after the
// change committed. The core audit log (MV-221) plugs in here; nil
// records nothing.
type Audit func(ctx context.Context, action, edgeID, previousID string)

// Deps is what the core half of the link needs.
type Deps struct {
	DB     *sql.DB
	Keys   TicketKeys
	Access Revisions
	// Sessions nil reads every session as ended: none can be checked.
	Sessions Sessions
	// Placements nil refuses every placement: none can be checked.
	Placements Placements
	// Catalog nil answers the inventory 503: an empty list would tell the
	// edge to delete what it holds.
	Catalog Catalog
	// Objects is the origin store the inventory's objects are read from,
	// as stored: the link never decrypts or publishes. nil answers the
	// object route 503.
	Objects objectstore.Store
	// Rights nil mints no ticket: no right can be checked.
	Rights Rights
	// PublicURL is the server's own origin (and path prefix), the base of
	// core-audience ticket URLs.
	PublicURL string
	Audit     Audit
	// EnrolLimit limits enrolment per client IP (nil: DefaultEnrolLimit).
	EnrolLimit *auth.Limiter
	Now        func() time.Time
	Logger     *slog.Logger
}

// DefaultEnrolLimit is a handful of tries, then one a minute: an edge
// enrols once in its life.
func DefaultEnrolLimit(now func() time.Time) *auth.Limiter {
	return auth.NewLimiter(time.Minute, 10, 0, now)
}

// Service is the core's half of the edge link.
type Service struct {
	db      *sql.DB
	q       *edgedb.Queries
	keys    TicketKeys
	access  Revisions
	sess    Sessions
	places  Placements
	blobs   Catalog
	objects objectstore.Store
	rights  Rights
	audit   Audit
	limit   *auth.Limiter
	now     func() time.Time
	log     *slog.Logger

	publicURL string

	searchMu sync.RWMutex
	search   map[edge.Service]SearchIndex // SetSearchIndex

	waiters wakeup      // the waiting policy polls
	entries entryCache  // the active edge, for requests through it
	ending  atomic.Bool // EndWaits was called

	pollMu  sync.Mutex
	polling map[string]int // waiting policy polls per edge
}

// New builds the service.
func New(d Deps) (*Service, error) {
	if d.DB == nil || d.Keys == nil || d.Access == nil {
		return nil, errors.New("edgecore: a database, ticket keys and the access revision are required")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = logging.Discard()
	}
	if d.EnrolLimit == nil {
		d.EnrolLimit = DefaultEnrolLimit(d.Now)
	}
	return &Service{db: d.DB, q: edgedb.New(d.DB), keys: d.Keys, access: d.Access, sess: d.Sessions, polling: map[string]int{}, places: d.Placements, blobs: d.Catalog, objects: d.Objects, rights: d.Rights, publicURL: d.PublicURL, audit: d.Audit, limit: d.EnrolLimit, now: d.Now, log: d.Logger}, nil
}

// Scope is the route class the generated link wrapper marked on ctx.
func Scope(ctx context.Context) httpapi.Class {
	if ctx.Value(edgegen.EdgeAuthScopes) != nil {
		return httpapi.ClassEdge
	}
	return httpapi.ClassPublic
}

// Mount puts the link on h under BaseURL. The host must have been built
// with this service as its EdgeAuth.
func (s *Service) Mount(h *httpapi.Host) error {
	strict := edgegen.NewStrictHandlerWithOptions(link{s}, []edgegen.StrictMiddlewareFunc{httpapi.StrictBody(bodyOps), jsonBodies}, edgegen.StrictHTTPServerOptions{
		RequestErrorHandlerFunc:  h.BodyError,
		ResponseErrorHandlerFunc: h.WriteError,
	})
	err := h.Mount(httpapi.API{
		Register: func(router httpapi.Router, mw func(http.Handler) http.Handler, onError httpapi.ErrorHandler, probing bool) {
			var si edgegen.ServerInterface = strict
			if probing {
				si = nil
			}
			o := edgegen.StdHTTPServerOptions{BaseURL: BaseURL, BaseRouter: router, ErrorHandlerFunc: onError}
			if mw != nil {
				o.Middlewares = []edgegen.MiddlewareFunc{edgegen.MiddlewareFunc(mw)}
			}
			edgegen.HandlerWithOptions(si, o)
		},
		Scope: Scope,
	})
	if err != nil {
		return fmt.Errorf("edgecore: %w", err)
	}
	if err := h.Limit("POST "+BaseURL+"/enrol", s.limit, true); err != nil {
		return fmt.Errorf("edgecore: %w", err)
	}
	// The long poll waits up to 30 s, the host's handler deadline; an
	// object takes as long as its size needs.
	for _, p := range []string{"GET " + BaseURL + "/policy", "GET " + BaseURL + "/inventory/objects/{object_id}"} {
		if err := h.Streaming(p); err != nil {
			return fmt.Errorf("edgecore: %w", err)
		}
	}
	return nil
}

// bodyOps are the link's operations that take a body: it must be JSON,
// with every member the spec requires, since a missing array or count
// would otherwise read as an empty one and replace a stored report.
var bodyOps = map[string]bool{"EnrolEdge": true, "PostEdgeReport": true, "CheckEdgeSessions": true}

// jsonBodies refuses a body of those operations sent as anything but
// application/json.
func jsonBodies(f httpapi.StrictHandlerFunc, operationID string) httpapi.StrictHandlerFunc {
	if !bodyOps[operationID] {
		return f
	}
	return func(ctx context.Context, w http.ResponseWriter, r *http.Request, request any) (any, error) {
		if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
			return nil, httpapi.BadRequest("Content-Type must be application/json")
		}
		return f(ctx, w, r, request)
	}
}

// Problems of the link. Every refusal of a code is the one 401, so a
// caller cannot tell a used code from an expired or unknown one.
var (
	errBadCode     = &httpapi.Error{Status: http.StatusUnauthorized, Code: "invalid_enrolment_code"}
	errEdgeRevoked = &httpapi.Error{Status: http.StatusUnauthorized, Code: "edge_revoked", Detail: "the edge was revoked: enrol again"}
	errNotBuilt    = &httpapi.Error{Status: http.StatusNotImplemented, Code: "not_implemented", Detail: "specified, not built yet"}
)

// secret holds a credential, code or key text, or a body carrying one,
// two pointers from anything printable (ruling 18.11: secret -> slot ->
// bytes): fmt follows one pointer at most, so even its bad-verb path on
// an unexported field shows only an address.
type secret struct {
	s *secretSlot
}

type secretSlot struct {
	b *[]byte
}

func newSecret(b []byte) secret { return secret{&secretSlot{b: &b}} }

func (x secret) bytes() []byte {
	if x.s == nil || x.s.b == nil {
		return nil
	}
	return *x.s.b
}

// zero clears the bytes; every copy of x sees it.
func (x secret) zero() {
	if x.s != nil && x.s.b != nil {
		clear(*x.s.b)
		x.s.b = nil
	}
}

// String returns "[redacted]".
func (secret) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (secret) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb.
func (secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

// newToken makes a one-time code or a credential: 32 random bytes as
// base64url (the text handed out once) and the SHA-256 of the bytes (all
// the database keeps).
func newToken() (text secret, hash []byte) {
	var raw [32]byte
	_, _ = rand.Read(raw[:]) // never fails: it crashes the program instead
	defer clear(raw[:])
	h := sha256.Sum256(raw[:])
	return newSecret([]byte(base64.RawURLEncoding.EncodeToString(raw[:]))), h[:]
}

// tokenHash is the stored form of a code or credential text, or false
// when the text cannot be one this service made.
func tokenHash(text string) ([]byte, bool) {
	if len(text) != 43 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(text)
	if err != nil || len(raw) != 32 {
		return nil, false
	}
	defer clear(raw)
	h := sha256.Sum256(raw)
	return h[:], true
}

// writeSecretJSON writes a 200 or 201 JSON body that carries a secret,
// then clears it. no-store is set here as well as by the host, since the
// answer must never sit in a cache whatever the host does.
func writeSecretJSON(w http.ResponseWriter, status int, body secret) error {
	defer body.zero()
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, err := w.Write(body.bytes())
	return err
}
