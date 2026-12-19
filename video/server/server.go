// Package server runs the video service: its database, sign-in, scans,
// playback and API, ready to be mounted on a listener by the MediaVault
// server (core/cmd/mediavault).
package server

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
)

// Config is the video service's configuration (MEDIAVAULT_* variables).
type Config = config.Server

// LoadConfig reads the configuration from getenv and checks that the
// key file is set and the media roots exist, reporting every problem at
// once. The admin subcommands read config.LoadServer, which leaves the
// key file and the store optional: they make no codes, URLs or cursors
// and write no objects.
func LoadConfig(getenv func(string) string) (Config, error) {
	cfg, err := config.LoadServer(getenv)
	if cfg.KeyFile == "" {
		err = errors.Join(err, &config.Error{Var: "MEDIAVAULT_KEY_FILE", Msg: "required: every server secret comes from it (make one with `mediavault keys init --out PATH`)"})
	}
	if cfg.Store.Kind == "" {
		err = errors.Join(err, &config.Error{Var: "MEDIAVAULT_STORE", Msg: "required: fs (with MEDIAVAULT_STORE_DIR) or s3 (with MEDIAVAULT_S3_*)"})
	}
	if rerr := config.CheckRoots("MEDIAVAULT_MEDIA_ROOTS", cfg.Roots); rerr != nil {
		err = errors.Join(err, rerr)
	}
	return cfg, err
}

// ConnContext belongs on the http.Server that serves Handler: direct play
// reads the connection's send queue to see a slow client still taking data.
var ConnContext = api.ConnContext

// Server is a running video service.
type Server struct {
	access  *access.Service
	db      *sql.DB
	auth    *auth.Service
	handler http.Handler
	hub     *events.Hub
	edges   *edgecore.Service // nil: no edge link
	trusted []netip.Prefix
	routes  httpapi.RouteTable
	scans   *scanfw.Service
	pb      *playback.Service
	search  *library.SearchIndex
	waitBg  func()
	log     *slog.Logger

	objects objectstore.Backend
	keys    *librarykeys.Keys
	blobs   *blobs.Service
	// retireGrace is MEDIAVAULT_BLOB_RETIRE_GRACE.
	retireGrace time.Duration
}

// Edges builds the core link with the server's database, sessions and access
// service so share changes also reach connected edges. A nil builder or
// result disables the link.
type Edges func(d *sql.DB, sessions edgecore.Sessions, a *access.Service) (*edgecore.Service, error)

// Start opens the database and starts every service and background job;
// they run until ctx ends. The caller serves Handler and, on shutdown,
// calls EndStreams before stopping its listener and Close after.
// services are what the caller's process serves (video and whatever it
// mounts beside it), as the core API's server info lists them.
func Start(ctx context.Context, cfg Config, version string, log *slog.Logger, edges Edges, services []coregen.ServiceName) (s *Server, err error) {
	if cfg.Keyring == nil {
		return nil, errors.New("MEDIAVAULT_KEY_FILE: required: every server secret comes from it")
	}
	d, err := OpenDB(ctx, cfg, log)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			d.Close()
		}
	}()
	sv, err := schemaVersion(ctx, d)
	if err != nil {
		return nil, fmt.Errorf("read schema version: %w", err)
	}
	objects, err := OpenStore(cfg.Store)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			closeStore(objects)
		}
	}()
	// Every failure from here returns through the named err, which the
	// deferred close reads: no err below is shadowed.
	if err = CheckStore(ctx, cfg.Store, objects, log); err != nil {
		return nil, err
	}
	// Before anything can make a library: a key file missing a root that
	// wraps a library's key stops here, and k/ objects a crash left
	// unwritten are written.
	keys := librarykeys.New(d, cfg.Keyring, objects)
	if err = keys.Sync(ctx); err != nil {
		return nil, err
	}
	blobSvc := blobs.New(d, keys, objects, log)
	acc := newAccess(d, keys, blobSvc, cfg.Store.RetireGrace)
	store := library.New(d, nil)
	interrupted, err := store.FailInterruptedScans(ctx)
	if err != nil {
		return nil, fmt.Errorf("fail interrupted scans: %w", err)
	}
	if n := interrupted; n > 0 {
		log.Warn("marked scans interrupted by the last shutdown as failed", "count", n)
	}
	// Search answers 503 preparing until the index's first build, which
	// runs in the background, has finished.
	searchIx, err := store.StartSearch(feed.Options{Logger: log})
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = searchIx.Close()
		}
	}()
	ac := AuthConfig(cfg)
	if err = setupSignIn(ctx, cfg, &ac, log); err != nil {
		return nil, err
	}
	authSvc, err := auth.New(d, ac, nil, log)
	if err != nil {
		return nil, err
	}
	wc := worker.NewClient(cfg.WorkerURL, nil)
	scans, err := scan.New(scan.Deps{Store: store, Worker: wc, Roots: cfg.RootMap(), DataDir: cfg.DataDir, Logger: log, MissingGrace: cfg.Watch.MissingGrace})
	if err != nil {
		return nil, fmt.Errorf("scan service: %w", err)
	}

	// The setup code is the one secret logged on purpose: it is how the
	// first admin is made, it is single use, and it expires. ClaimAdmin
	// replaces it after too many wrong guesses and reports the new one here.
	logSetupCode := func(code string, expiresAt time.Time) {
		log.Warn("NO ADMIN EXISTS. Sign in, then claim admin with this one-time setup code (restart for a new one): mediavaultctl setup claim CODE",
			"setup_code", code, "expires_at", expiresAt.UTC().Format(time.RFC3339))
	}
	authSvc.OnSetupCode(logSetupCode)
	code, issued, err := authSvc.EnsureSetupCode(ctx)
	if err != nil {
		return nil, err
	}
	if issued {
		logSetupCode(code, time.Now().Add(auth.SetupCodeTTL))
	}
	if cfg.OIDC.Issuer != "" {
		go func() {
			if err := authSvc.CheckIssuer(ctx); err != nil {
				log.Warn("OIDC issuer not reachable yet; sign-in will retry", "issuer", cfg.OIDC.Issuer, "error", err)
			}
		}()
	} else if !cfg.SignIn.EmailEnabled() {
		log.Warn("neither MEDIAVAULT_OIDC_ISSUER nor MEDIAVAULT_SMTP_ADDR is set: nobody can sign in except by passkeys already registered and devices they pair")
	}

	key, err := cfg.Keyring.URLSigningKey()
	if err != nil {
		return nil, fmt.Errorf("MEDIAVAULT_KEY_FILE: URL-signing key: %w", err)
	}
	signer, err := playback.NewSigner(key)
	if err != nil {
		return nil, err
	}
	pb, err := playback.New(playback.Deps{
		DB: d, Access: acc, Library: store, Worker: wc, Signer: signer, Roots: cfg.RootMap(), DataDir: cfg.DataDir, Logger: log,
		Downloads: playback.DownloadSettings{
			Enabled: cfg.Downloads.Enabled, Levels: cfg.Downloads.Levels, LossyHDR: cfg.Downloads.LossyHDR,
			MaxPerDevice: cfg.Downloads.MaxPerDevice, Lifetime: cfg.Downloads.Lifetime,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("playback service: %w", err)
	}
	hub := events.New(events.Options{})
	var edgeSvc *edgecore.Service
	if edges != nil {
		if edgeSvc, err = edges(d, authSvc, acc); err != nil {
			return nil, err
		}
	}

	srv, err := api.New(api.Deps{
		Auth: authSvc, Access: acc, Library: store, Scans: scans, Worker: wc, Playback: pb, Events: hub,
		Roots: cfg.Roots, DataDir: cfg.DataDir, ServerName: cfg.ServerName, Version: version,
		OIDCEnabled: cfg.OIDC.Issuer != "", TrustedProxies: cfg.TrustedProxies,
		AppleAppIDs: cfg.SignIn.AppleAppIDs, Services: services,
		SchemaVersion: sv, Edges: edgeSvc, Logger: log,
	})
	if err != nil {
		return nil, err
	}
	// The file watcher and the scan schedule start scans through the scan
	// service, once the api server has hooked the store's scan events.
	waitWatch, err := startWatching(ctx, cfg, store, scans, log)
	if err != nil {
		return nil, err
	}

	// Started last, after everything a request needs: it waits out its
	// delay before reading anything.
	waitWarm := startArtworkWarm(ctx, cfg, log)

	bg := make(chan struct{}, 3)
	go func() {
		defer func() { bg <- struct{}{} }()
		blobSvc.RunSweep(ctx, blobs.SweepOptions{Logger: log})
	}()
	go func() {
		defer func() { bg <- struct{}{} }()
		t := time.NewTicker(purgeInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := authSvc.Purge(ctx); err != nil && ctx.Err() == nil {
					log.Warn("purge expired sessions", "error", err)
				}
			}
		}
	}()
	go func() {
		defer func() { bg <- struct{}{} }()
		// Once at start: grants left preparing by the last run carry on,
		// and with downloads turned off the live ones are revoked now.
		if _, err := pb.SweepDownloads(ctx); err != nil && ctx.Err() == nil {
			log.Warn("sweep download grants", "error", err)
		}
		t := time.NewTicker(sweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := pb.Sweep(ctx); err != nil && ctx.Err() == nil {
					log.Warn("end idle play sessions", "error", err)
				}
				if _, err := pb.SweepDownloads(ctx); err != nil && ctx.Err() == nil {
					log.Warn("sweep download grants", "error", err)
				}
			}
		}
	}()

	return &Server{db: d, access: acc, auth: authSvc, handler: srv.Handler(), hub: hub, edges: edgeSvc,
		trusted: cfg.TrustedProxies, routes: srv.Routes(), scans: scans, pb: pb, search: searchIx, log: log,
		waitBg:  func() { waitWatch(); waitWarm(); <-bg; <-bg; <-bg },
		objects: objects, keys: keys, blobs: blobSvc, retireGrace: cfg.Store.RetireGrace}, nil
}

// Handler serves the video API (/api/v1/...), its signed media routes and
// /.well-known/apple-app-site-association.
func (s *Server) Handler() http.Handler { return s.handler }

// EdgeGate wraps the whole server's handler (this service's, and in the
// one server the audio APIs and the web pages too): a request that came
// through the edge reaches h only if the active edge's policy lets it
// (edgecore.Enforce). Without an edge link nothing passes through the
// edge.
func (s *Server) EdgeGate(h http.Handler) http.Handler {
	return edgecore.Enforce(s.edges, s.trusted, s.log, h)
}

// Routes is the route table of Handler, for route walks in tests.
func (s *Server) Routes() httpapi.RouteTable { return s.routes }

// Auth is the account directory the video service signs users in with.
func (s *Server) Auth() *auth.Service { return s.auth }

// DB is the server's database: the products that run beside video in the
// one server use the same handle. It closes with the server.
func (s *Server) DB() *sql.DB { return s.db }

// Edges is the core's half of the edge link, nil without one.
func (s *Server) Edges() *edgecore.Service { return s.edges }

// SearchFeeder is video's search index feeder, for the edge link's copy.
func (s *Server) SearchFeeder() *feed.Feeder { return s.search.Feeder() }

// Store is the object store, checked at start-up; its Ready is the
// readiness probe's answer for it.
func (s *Server) Store() objectstore.Backend { return s.objects }

// LibraryKeys holds the libraries' key encryption keys.
func (s *Server) LibraryKeys() *librarykeys.Keys { return s.keys }

// Blobs is the catalog of encrypted objects in the store.
func (s *Server) Blobs() *blobs.Service { return s.blobs }

// RetireGrace is the grace a retired blob keeps before the sweep: what a
// writer that replaces a blob, and the library delete hook, pass to
// blobs' Retire and RetireLibrary.
func (s *Server) RetireGrace() time.Duration { return s.retireGrace }

// EndStreams ends the event streams, which never finish on their own,
// and the edge's waiting policy poll, so that a listener's graceful
// shutdown does not wait out its timeout. Clients reconnect to the next
// server.
func (s *Server) EndStreams() {
	s.hub.Shutdown()
	if s.edges != nil {
		s.edges.EndWaits()
	}
}

// Close stops the services once the context given to Start has ended and
// the listener has stopped.
func (s *Server) Close(ctx context.Context) {
	// No watcher or schedule starts a scan once the scans are closing.
	s.waitBg()
	if err := s.scans.Close(ctx); err != nil {
		s.log.Warn("stop scans", "error", err)
	}
	// Background playback work (keyframe indexes, subtitle conversions,
	// worker job cleanup) is cancelled; what it had not stored is redone
	// on demand.
	if err := s.pb.Close(ctx); err != nil {
		s.log.Warn("stop playback background work", "error", err)
	}
	if err := s.search.Close(); err != nil {
		s.log.Warn("stop the search index", "error", err)
	}
	s.db.Close()
	closeStore(s.objects)
}

// closeStore releases an FS store's directory; S3 holds nothing to close.
func closeStore(s objectstore.Backend) {
	if c, ok := s.(io.Closer); ok {
		_ = c.Close()
	}
}

func AuthConfig(cfg config.Server) auth.Config {
	ac := auth.DefaultConfig()
	ac.Issuer = cfg.OIDC.Issuer
	ac.ClientID = cfg.OIDC.ClientID
	ac.ClientSecret = cfg.OIDC.ClientSecret.Reveal()
	ac.Scopes = cfg.OIDC.Scopes
	ac.Redirects = cfg.OIDC.Redirects
	ac.AdminGroup = cfg.OIDC.AdminGroup
	ac.GroupsClaim = cfg.OIDC.GroupsClaim
	ac.AutoProvision = cfg.OIDC.AutoProvision
	if cfg.PublicURL != "" {
		ac.CallbackURL = cfg.CallbackURL()
	}
	return ac
}

// OpenDB prepares the data directory and opens the database: the SQLite
// file in it, or the configured Postgres. The data directory holds the
// SQLite database (token hashes, sign-in links), artwork and generated
// keys, so it is kept 0700: created so, and tightened when an operator or a
// volume mount pre-created it wider and this process owns it.
func OpenDB(ctx context.Context, cfg config.Server, log *slog.Logger) (*sql.DB, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("MEDIAVAULT_DATA_DIR: create %s: %w", cfg.DataDir, err)
	}
	st, err := os.Stat(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("MEDIAVAULT_DATA_DIR: %w", err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("MEDIAVAULT_DATA_DIR: %s is not a directory", cfg.DataDir)
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		// The data directory is the operator's own setting, named once at
		// start-up so the warning says which directory to fix.
		if ownedBySelf(st) {
			if err := os.Chmod(cfg.DataDir, perm&0o700); err != nil {
				log.Warn("could not restrict the data directory to its owner", "data_dir", cfg.DataDir, "mode", fmt.Sprintf("%04o", perm), "error", err)
			}
		} else {
			log.Warn("the data directory is open to other users and owned by another user; restrict it to mode 0700", "data_dir", cfg.DataDir, "mode", fmt.Sprintf("%04o", perm))
		}
	}
	var d *sql.DB
	if cfg.Database.Kind == config.DatabasePostgres {
		d, err = db.OpenPostgres(ctx, cfg.Database.PostgresURL.Reveal(), pgOptions(cfg.Database)...)
	} else {
		d, err = db.Open(ctx, cfg.DBPath())
	}
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	if cfg.Database.Kind == config.DatabasePostgres {
		logPostgresTLS(ctx, d, log)
	}
	return d, nil
}

// logPostgresTLS says at start-up whether the link to Postgres is
// encrypted and agreed a post-quantum key exchange, warning when it did
// not (with MEDIAVAULT_POSTGRES_PQC=require such a connection never opens).
func logPostgresTLS(ctx context.Context, d *sql.DB, log *slog.Logger) {
	info, err := db.PostgresTLS(ctx, d)
	switch {
	case err != nil:
		log.Warn("could not read the postgres connection's TLS state", "error", err)
	case info.PostQuantum:
		log.Info("postgres connection is post-quantum", "key_exchange", info.Group)
	case info.TLS:
		log.Warn("postgres connection is encrypted but not post-quantum; list X25519MLKEM768 in the server's ssl_groups (Postgres 18 with OpenSSL 3.5 or later)", "key_exchange", info.Group)
	default:
		log.Warn("postgres connection is not encrypted; use sslmode=verify-full and a post-quantum ssl_groups on the server")
	}
}

// pgOptions turns the database settings into Postgres connection options.
func pgOptions(c config.Database) []db.PostgresOption {
	if c.RequirePQC() {
		return []db.PostgresOption{db.RequirePQC()}
	}
	return nil
}

// schemaVersion reads the newest applied migration; db.Open has just
// applied them, so it does not change while the server runs.
func schemaVersion(ctx context.Context, d *sql.DB) (int, error) {
	var v int
	err := d.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
}

const (
	purgeInterval = 10 * time.Minute
	// sweepInterval is how often idle and over-age play sessions are ended.
	sweepInterval = time.Minute
)

// newAccess is the access service over the library keys, with the blob
// catalog's deleter registered before any product's: a library delete
// first retires every blob of the library, staging and committed, which
// the sweep removes after grace; the key rows cascade with the library
// and the sweep then deletes its k/ objects.
func newAccess(d *sql.DB, keys *librarykeys.Keys, b *blobs.Service, grace time.Duration) *access.Service {
	acc := access.New(d, keys, nil)
	acc.OnLibraryDelete(access.LibraryKinds(), func(ctx context.Context, tx *sql.Tx, libraryID string) (func(context.Context), error) {
		return nil, b.RetireLibrary(ctx, tx, libraryID, grace)
	})
	return acc
}

// Access shares the server's revision cache and library hooks with audio.
func (s *Server) Access() *access.Service { return s.access }
