package core

import (
	"context"
	"database/sql"
	"net/http"
)

// Module is one media backend (audiobook, podcast, music, ...). A module owns
// its tables, routes and import pipeline. It may import core, never another
// media module; shared endpoints are composed by core from the optional
// provider interfaces below.
type Module interface {
	// Name is the stable identifier recorded in schema_migrations.
	Name() string
	// Migrations are ordered and contiguous from version 1. They create and
	// alter module-owned tables only; they may reference core tables.
	Migrations() []Migration
	// Open runs once after all migrations and before Register. Keep app for
	// database access, configuration, streaming and metrics.
	Open(app *App) error
	// Register adds the module's routes.
	Register(r *Router)
}

// Conditional modules always migrate, but are left out of routing and the
// shared providers while Enabled reports false (for example podcasts without
// a podcasts configuration section).
type Conditional interface{ Enabled() bool }

// Access is the role a route requires.
type Access int

const (
	Listener  Access = iota // any enrolled, active device
	AdminOnly               // device of an operator account
)

// Handler serves an authenticated request. A returned error is written as a
// problem response; a Problem selects status and code, sql.ErrNoRows maps to 404.
type Handler func(w http.ResponseWriter, r *http.Request, p Principal) error

// Router registers authenticated routes below /v1.
type Router struct {
	mux    *http.ServeMux
	wrap   func(method, path string, access Access, h Handler) http.HandlerFunc
	routes []string
}

// Request limits. Every route takes bodies up to DefaultBodyLimit and query
// strings up to DefaultQueryLimit unless registered with BodyLimit or
// QueryLimit, which may raise them to MaxBodyLimit and MaxQueryLimit for
// routes whose documented maxima need it.
const (
	DefaultBodyLimit  = 16 << 10
	MaxBodyLimit      = 1 << 20
	DefaultQueryLimit = 2048
	MaxQueryLimit     = 8192
)

// RouteOption adjusts one route's request limits.
type RouteOption func(*routeLimits)

type routeLimits struct{ body, query int }

// BodyLimit sets the route's request body limit in bytes.
func BodyLimit(n int) RouteOption {
	return func(l *routeLimits) { l.body = min(max(n, DefaultBodyLimit), MaxBodyLimit) }
}

// QueryLimit sets the route's raw query string limit in bytes.
func QueryLimit(n int) RouteOption {
	return func(l *routeLimits) { l.query = min(max(n, DefaultQueryLimit), MaxQueryLimit) }
}

type bodyLimitKey struct{}

// BodyLimitOf is the body limit of the route serving r.
func BodyLimitOf(r *http.Request) int {
	if n, ok := r.Context().Value(bodyLimitKey{}).(int); ok {
		return n
	}
	return DefaultBodyLimit
}

// Handle registers method + "/v1" + path. Conflicting patterns panic at startup.
func (r *Router) Handle(method, path string, access Access, h Handler, opts ...RouteOption) {
	l := routeLimits{body: DefaultBodyLimit, query: DefaultQueryLimit}
	for _, o := range opts {
		o(&l)
	}
	next := r.wrap(method, path, access, h)
	r.routes = append(r.routes, method+" /v1"+path)
	r.mux.HandleFunc(method+" /v1"+path, func(w http.ResponseWriter, req *http.Request) {
		if len(req.URL.RawQuery) > l.query {
			WriteError(w, ErrInvalid)
			return
		}
		if l.body != DefaultBodyLimit {
			req = req.WithContext(context.WithValue(req.Context(), bodyLimitKey{}, l.body))
		}
		next(w, req)
	})
}

// ScanImporter imports a published scan manifest for libraries whose scanned
// root has MediaKind. Implementations run inside App.TrackScan.
type ScanImporter interface {
	MediaKind() string
	ImportLibrary(ctx context.Context, library string) error
}

// Ingester runs a module's periodic ingestion (for example podcast reports).
type Ingester interface {
	Ingest(ctx context.Context) error
}

// HealthChecker adds module mounts to readiness.
type HealthChecker interface {
	Healthy(ctx context.Context) bool
}

// BackupContributor adds module files and manifest members to snapshots.
// BackupLock is held for the whole snapshot (after core's own lock) so module
// writers cannot change referenced files between the database copy and the file
// copy. BackupFiles reads the standalone snapshot db, writes below stage and
// returns members merged into manifest.json.
type BackupContributor interface {
	BackupLock() (unlock func())
	BackupFiles(ctx context.Context, app *App, snapshot *sql.DB, stage string) (map[string]any, error)
}

// ContinueProvider contributes one member to GET /v1/me/continue.
type ContinueProvider interface {
	Continue(ctx context.Context, p Principal) (member string, items any, err error)
}

// BookmarkProvider contributes to the shared /v1/me/bookmarks collection.
// POST bodies are dispatched by core: a provider with selectors is chosen when
// one of its selector members is present with a value other than null or "",
// otherwise the provider without selectors. The chosen provider receives the
// original body bytes (at most 16 KiB, no duplicate member names) and must
// decode them strictly; its struct should name the other providers' members
// and require them empty, as a single union decode would.
type BookmarkProvider interface {
	BookmarkSelectors() []string
	ListBookmarks(ctx context.Context, p Principal) (member string, items any, err error)
	AddBookmark(w http.ResponseWriter, r *http.Request, p Principal, body []byte) error
	// DeleteBookmark runs inside the shared delete transaction after the
	// liveness check; providers are tried in registration order.
	DeleteBookmark(ctx context.Context, tx *sql.Tx, p Principal, id string) (bool, error)
	CountBookmarks(ctx context.Context, q RowQuery, account string) (int, error)
}

// MediaRef names a playable item: Kind is "audiobook" (ID = track ID),
// "podcast" (ID = episode ID, current edition) or "music" (ID = track ID).
type MediaRef struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// MediaFile is a resolved, authorized source audio file. Open it only through
// App.OpenMedia, which confines the open to Root and verifies size, mtime and
// digest, or with the same checks.
type MediaFile struct {
	Path       string `json:"-"` // absolute path, for diagnostics only
	Root       string `json:"-"` // confinement root
	RelPath    string `json:"-"` // slash-separated path below Root
	Digest     string `json:"digest"`
	Size       int64  `json:"size"`
	MTimeNS    int64  `json:"-"`
	Codec      string `json:"codec"`
	DurationMS int64  `json:"duration_ms"`
	LibraryID  string `json:"library_id"`
	Kind       string `json:"kind"`
	// EditionID names the podcast edition the file is (empty for other kinds).
	EditionID string `json:"edition_id,omitempty"`
}

// MediaResolver lets kind-neutral services (transcoding, downloads) reach
// module audio without touching module tables. ResolveMedia checks the
// principal's grant and availability; it returns sql.ErrNoRows (404) for an
// unknown or ungranted item and a 409 Problem for unavailable media.
type MediaResolver interface {
	MediaKinds() []string
	ResolveMedia(ctx context.Context, p Principal, ref MediaRef) (MediaFile, error)
}

// SearchHit is one result of a kind-neutral search.
type SearchHit struct {
	Kind      string `json:"kind"` // "book", "show", "artist", "album", "music_track", ...
	ID        string `json:"id"`
	LibraryID string `json:"library_id"`
	Title     string `json:"title"`
	Subtitle  string `json:"subtitle"`
	// Item, when set, is the contract's CatalogItem wrapper
	// ({"kind": ..., "<member>": object}) served by GET /v1/search.
	Item any `json:"-"`
}

// Searcher answers a granted, bounded text search for GET /v1/search.
// query is user text (at most 200 bytes); implementations escape it.
type Searcher interface {
	Search(ctx context.Context, p Principal, query string, limit int) ([]SearchHit, error)
}

// Change is one catalog change for GET /v1/sync: an upsert of the item as
// the principal now sees it, or a removal (deleted, or no longer granted).
type Change struct {
	Kind       string `json:"kind"`
	ID         string `json:"id"`
	LibraryID  string `json:"library_id"`
	Removed    bool   `json:"removed"`
	Generation int64  `json:"generation"`
	// Reason is "changed", "deleted", "access_granted" or "access_revoked".
	Reason string `json:"reason,omitempty"`
	// Item is the CatalogItem wrapper of an upsert.
	Item any `json:"-"`
	// Member names the SyncChange member that carries Item: "item" when
	// empty, "favourite" for favourites.
	Member string `json:"-"`
}

// ScanReporter reports the accepted scan of an additional root of kind
// (see Config.LibraryRoots) for GET /v1/admin/scans; ok is false before the
// first accepted manifest.
type ScanReporter interface {
	ScanStatus(ctx context.Context, library, kind string) (s ScanStatus, ok bool, err error)
}

type ScanStatus struct {
	Generation, AcceptedNS int64
	Files, Errors          int
	// ErrorCodes counts the file reports by code; Overflow counts files a
	// manifest left out at its entry or byte bound.
	ErrorCodes map[string]int
	Overflow   int
}

// ErrCursorExpired tells a sync client to drop local state and resync.
var ErrCursorExpired = Problem{410, "cursor_expired"}

// ChangeFeed lists granted catalog changes after a module-defined opaque
// cursor ("" starts a full snapshot of everything granted), oldest first. It
// returns the cursor to resume from and whether more changes are ready now.
// Grant changes must surface as upserts (newly granted) and removals
// (revoked). A cursor the module can no longer serve returns ErrCursorExpired.
// Cursors are at most 400 bytes of URL-safe text. limit may be 0: return no
// changes and the cursor re-encoded (see CompactSynced).
type ChangeFeed interface {
	ChangesSince(ctx context.Context, p Principal, cursor string, limit int) (changes []Change, next string, more bool, err error)
}

// HomeItem is one entry of GET /v1/me/home.
type HomeItem struct {
	Kind       string `json:"kind"`    // "book", "episode", "album", ...
	Section    string `json:"section"` // "continue", "played" ("recent") or "added"
	ID         string `json:"id"`
	Title      string `json:"title"`
	PositionMS int64  `json:"position_ms"`
	UpdatedNS  int64  `json:"updated_ns"`
	Available  bool   `json:"available"`
	// Item is the CatalogItem wrapper; TrackID the track (EditionID the
	// episode edition) to resume.
	Item      any    `json:"-"`
	TrackID   string `json:"-"`
	EditionID string `json:"-"`
}

// HomeProvider returns the principal's continue/played/added items, newest first.
type HomeProvider interface {
	Home(ctx context.Context, p Principal, limit int) ([]HomeItem, error)
}

// ProfileServer serves a transcoded representation of an authorized media
// item for an audio route called with ?profile= (and optionally ?t=). Media
// modules call App.ServeProfile from their audio handler when
// ProfileRequested(r) is true; the module that implements this (downloads,
// backed by internal/transcode) owns the semantics.
type ProfileServer interface {
	ServeProfile(w http.ResponseWriter, r *http.Request, p Principal, ref MediaRef) error
}

// ProfileRequested reports whether an audio request asks for something other
// than the stored file: a profile other than "original", or a time offset.
func ProfileRequested(r *http.Request) bool {
	q := r.URL.Query()
	prof := q.Get("profile")
	return (prof != "" && prof != "original") || q.Has("t") || len(q["profile"]) > 1
}

// ServeProfile dispatches a ?profile= audio request to the enabled
// ProfileServer, or answers 409 profile_unavailable when there is none.
func (a *App) ServeProfile(w http.ResponseWriter, r *http.Request, p Principal, ref MediaRef) error {
	for _, m := range a.modules {
		if s, ok := m.(ProfileServer); ok && enabled(m) {
			return s.ServeProfile(w, r, p, ref)
		}
	}
	return Problem{409, "profile_unavailable"}
}

// DownloadExpander expands a downloadable item into the playable files it
// contains, in play order, after checking the principal's grant. Kinds are
// the request kinds of POST /v1/me/downloads: "book" (audiobook), "episode"
// (podcast), "music_track", "album", "playlist" (music). An unknown, ungranted or
// empty item returns sql.ErrNoRows (404). Each MediaRef must resolve through
// the same module's MediaResolver.
type DownloadExpander interface {
	DownloadKinds() []string
	ExpandDownload(ctx context.Context, p Principal, kind, id string) ([]MediaRef, error)
}

// ExpandDownload dispatches to the enabled module handling kind.
func (a *App) ExpandDownload(ctx context.Context, p Principal, kind, id string) ([]MediaRef, error) {
	for _, m := range a.modules {
		if x, ok := m.(DownloadExpander); ok && enabled(m) {
			for _, k := range x.DownloadKinds() {
				if k == kind {
					return x.ExpandDownload(ctx, p, kind, id)
				}
			}
		}
	}
	return nil, ErrNotFound
}

// DeviceObserver is told about a device revocation inside the revoking
// transaction (for example to clear the device's download holdings).
type DeviceObserver interface {
	DeviceRevoked(ctx context.Context, tx *sql.Tx, deviceID string) error
}

// Closer modules are closed by App.Close, in reverse registration order,
// before the database closes (for example to stop background workers).
type Closer interface {
	Close() error
}

// ArtworkProvider reports whether content-addressed artwork belongs to an
// item the principal can see; GET /v1/artwork/{hash} serves it only then.
type ArtworkProvider interface {
	ArtworkVisible(ctx context.Context, p Principal, hash string) (bool, error)
}
