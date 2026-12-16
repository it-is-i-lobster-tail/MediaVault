// Command cuemarkd is the cuemarkd server: `cuemarkd serve` runs the API, and a
// few local admin subcommands work directly on the database (for the first
// admin, or when the API is not reachable).
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/introspect"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/backup"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// version is set with -ldflags "-X main.version=v0.1.0"; otherwise the
// module version or VCS revision from the build info is used.
var version = ""

func buildVersion() string {
	if version != "" {
		return version
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return "dev"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	rev, dirty := "", false
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if rev == "" {
		return "dev"
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	if dirty {
		rev += "-dirty"
	}
	return "dev-" + rev
}

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

const usage = `usage: cuemarkd [COMMAND]

commands:
  serve                     run the server (the default)
  user create (--display-name NAME | --email E) [--admin] [--oidc-subject SUB] [--all-libraries]
  user list
  user set-admin ID true|false
  backup --out DIR [--keep N]
                            copy the database (SQLite or Postgres, safe beside a
                            running server) into DIR as the SQLite file
                            cuemarkd-<UTC time>.db, verify it, copy the generated
                            URL-signing key, keep the newest N (7)
  restore --from FILE       load a backup file into the configured database, which
                            must be empty (a new SQLite file or a Postgres database
                            without cuemarkd's tables), then migrate it; with the
                            server stopped
  version                   print the version
  healthcheck               exit 0 if the server on CUEMARKD_LISTEN answers /api/v1/healthz

Configuration comes from CUEMARKD_* environment variables.
`

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve(args, getenv, stderr)
	case "user":
		err = userCmd(args, getenv, stdout, stderr)
	case "backup":
		err = backupCmd(args, getenv, stdout, stderr)
	case "restore":
		err = restoreCmd(args, getenv, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, buildVersion())
	case "healthcheck":
		err = healthcheck(getenv)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, "cuemarkd: unknown command %q\n%s", cmd, usage)
		return 2
	}
	var (
		ue usageError
		ce configError
	)
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		// -h or --help on a subcommand printed its usage as asked.
		return 0
	case errors.As(err, &ce):
		// One line per problem, each naming its variable.
		for _, l := range config.Lines(ce.err) {
			fmt.Fprintf(stderr, "cuemarkd: %s\n", l)
		}
		return 2
	case errors.As(err, &ue):
		if !ue.quiet {
			fmt.Fprintf(stderr, "cuemarkd: %v\n", err)
		}
		return 2
	}
	fmt.Fprintf(stderr, "cuemarkd: %v\n", err)
	return 1
}

// usageError is a usage mistake: exit code 2. quiet means the flag
// package has already printed the problem and the usage.
type usageError struct {
	msg   string
	quiet bool
}

// parseFlags parses a subcommand's flags; a flag error prints the
// subcommand's usage line and is a usageError.
func parseFlags(fs *flag.FlagSet, args []string, line string) error {
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "usage: cuemarkd %s\n", line)
		fs.PrintDefaults()
	}
	err := fs.Parse(args)
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return err
	}
	return usageError{msg: err.Error(), quiet: true}
}

func (e usageError) Error() string { return e.msg }

// configError is a configuration problem found at start-up: printed one
// line per problem, exit code 2.
type configError struct{ err error }

func (e configError) Error() string { return "configuration: " + e.err.Error() }

func (e configError) Unwrap() error { return e.err }

func newLogger(cfg config.Server, w io.Writer) *slog.Logger {
	opts := &slog.HandlerOptions{Level: cfg.LogLevel}
	if cfg.LogFormat == "text" {
		return slog.New(slog.NewTextHandler(w, opts))
	}
	return slog.New(slog.NewJSONHandler(w, opts))
}

func authConfig(cfg config.Server) auth.Config {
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

// openDB prepares the data directory and opens the database: the SQLite
// file in it, or the configured Postgres. The data directory holds the
// SQLite database (token hashes, sign-in links), artwork and generated
// keys, so it is kept 0700: created so, and tightened when an operator or a
// volume mount pre-created it wider and this process owns it.
func openDB(ctx context.Context, cfg config.Server, log *slog.Logger) (*sql.DB, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, fmt.Errorf("CUEMARKD_DATA_DIR: create %s: %w", cfg.DataDir, err)
	}
	st, err := os.Stat(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("CUEMARKD_DATA_DIR: %w", err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("CUEMARKD_DATA_DIR: %s is not a directory", cfg.DataDir)
	}
	if perm := st.Mode().Perm(); perm&0o077 != 0 {
		if ownedBySelf(st) {
			if err := os.Chmod(cfg.DataDir, perm&0o700); err != nil {
				log.Warn("could not restrict the data directory to its owner", "data_dir", cfg.DataDir, "mode", fmt.Sprintf("%04o", perm), "err", err)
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
// not (with CUEMARKD_POSTGRES_PQC=require such a connection never opens).
func logPostgresTLS(ctx context.Context, d *sql.DB, log *slog.Logger) {
	info, err := db.PostgresTLS(ctx, d)
	switch {
	case err != nil:
		log.Warn("could not read the postgres connection's TLS state", "err", err)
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

// signingKey returns the URL signing key: the configured one, else the key
// generated once and kept in the data directory (0600), so signed URLs
// survive a restart.
func signingKey(cfg config.Server) ([]byte, error) {
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return nil, fmt.Errorf("CUEMARKD_DATA_DIR: %w", err)
	}
	defer root.Close()
	key, err := playback.LoadOrCreateKey(root, []byte(cfg.URLSigningKey.Reveal()))
	if err != nil {
		return nil, fmt.Errorf("url signing key: %w", err)
	}
	return key, nil
}

func serve(args []string, getenv func(string) string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := parseFlags(fs, args, "serve"); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageError{msg: "serve takes no arguments"}
	}
	restrictUmask()
	cfg, err := config.LoadServer(getenv)
	// Media roots must exist at start-up; report missing ones together with
	// any other configuration problem.
	if rerr := config.CheckRoots("CUEMARKD_MEDIA_ROOTS", cfg.Roots); rerr != nil {
		err = errors.Join(err, rerr)
	}
	if err != nil {
		return configError{err}
	}
	log := newLogger(cfg, stderr)
	slog.SetDefault(log)
	ver := buildVersion()
	log.Info("cuemarkd starting", "version", ver, "config", cfg)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	d, err := openDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer d.Close()
	sv, err := schemaVersion(ctx, d)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}
	store := library.New(d, nil)
	if n, err := store.FailInterruptedScans(ctx); err != nil {
		return fmt.Errorf("fail interrupted scans: %w", err)
	} else if n > 0 {
		log.Warn("marked scans interrupted by the last shutdown as failed", "count", n)
	}
	ac := authConfig(cfg)
	if err := setupSignIn(ctx, cfg, &ac, log); err != nil {
		return err
	}
	authSvc, err := auth.New(d, ac, nil, log)
	if err != nil {
		return err
	}
	wc := worker.NewClient(cfg.WorkerURL, nil)
	scans, err := scan.New(scan.Deps{Store: store, Worker: wc, Roots: cfg.RootMap(), DataDir: cfg.DataDir, Logger: log, MissingGrace: cfg.Watch.MissingGrace})
	if err != nil {
		return fmt.Errorf("scan service: %w", err)
	}

	// The setup code is the one secret logged on purpose: it is how the
	// first admin is made, it is single use, and it expires. ClaimAdmin
	// replaces it after too many wrong guesses and reports the new one here.
	logSetupCode := func(code string, expiresAt time.Time) {
		log.Warn("NO ADMIN EXISTS. Sign in, then claim admin with this one-time setup code (restart for a new one): cuemarkdctl setup claim CODE",
			"setup_code", code, "expires_at", expiresAt.UTC().Format(time.RFC3339))
	}
	authSvc.OnSetupCode(logSetupCode)
	code, issued, err := authSvc.EnsureSetupCode(ctx)
	if err != nil {
		return err
	}
	if issued {
		logSetupCode(code, time.Now().Add(auth.SetupCodeTTL))
	}
	if cfg.OIDC.Issuer != "" {
		go func() {
			if err := authSvc.CheckIssuer(ctx); err != nil {
				log.Warn("OIDC issuer not reachable yet; sign-in will retry", "issuer", cfg.OIDC.Issuer, "err", err)
			}
		}()
	} else if !cfg.SignIn.EmailEnabled() {
		log.Warn("neither CUEMARKD_OIDC_ISSUER nor CUEMARKD_SMTP_ADDR is set: nobody can sign in except by passkeys already registered and devices they pair")
	}

	key, err := signingKey(cfg)
	if err != nil {
		return err
	}
	signer, err := playback.NewSigner(key)
	if err != nil {
		return err
	}
	pb, err := playback.New(playback.Deps{
		DB: d, Library: store, Worker: wc, Signer: signer, Roots: cfg.RootMap(), DataDir: cfg.DataDir, Logger: log,
		Downloads: playback.DownloadSettings{
			Enabled: cfg.Downloads.Enabled, Levels: cfg.Downloads.Levels, LossyHDR: cfg.Downloads.LossyHDR,
			MaxPerDevice: cfg.Downloads.MaxPerDevice, Lifetime: cfg.Downloads.Lifetime,
		},
	})
	if err != nil {
		return fmt.Errorf("playback service: %w", err)
	}
	hub := events.New(events.Options{})

	srv, err := api.New(api.Deps{
		Auth: authSvc, Library: store, Scans: scans, Worker: wc, Playback: pb, Events: hub,
		Roots: cfg.Roots, DataDir: cfg.DataDir, ServerName: cfg.ServerName, Version: ver,
		OIDCEnabled: cfg.OIDC.Issuer != "", TrustedProxies: cfg.TrustedProxies,
		AppleAppIDs:   cfg.SignIn.AppleAppIDs,
		SchemaVersion: sv, Logger: log,
	})
	if err != nil {
		return err
	}
	// The file watcher and the scan schedule start scans through the scan
	// service, once the api server has hooked the store's scan events.
	waitWatch, err := startWatching(ctx, cfg, store, scans, log)
	if err != nil {
		return err
	}

	go func() {
		t := time.NewTicker(purgeInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if err := authSvc.Purge(ctx); err != nil && ctx.Err() == nil {
					log.Warn("purge expired sessions", "err", err)
				}
			}
		}
	}()
	go func() {
		// Once at start: grants left preparing by the last run carry on,
		// and with downloads turned off the live ones are revoked now.
		if _, err := pb.SweepDownloads(ctx); err != nil && ctx.Err() == nil {
			log.Warn("sweep download grants", "err", err)
		}
		t := time.NewTicker(sweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if _, err := pb.Sweep(ctx); err != nil && ctx.Err() == nil {
					log.Warn("end idle play sessions", "err", err)
				}
				if _, err := pb.SweepDownloads(ctx); err != nil && ctx.Err() == nil {
					log.Warn("sweep download grants", "err", err)
				}
			}
		}
	}()

	hs := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		// No WriteTimeout: direct play and HLS will stream for hours. JSON
		// routes get a per-request write deadline in the api middleware.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 64 << 10,
		ErrorLog:       slog.NewLogLogger(log.Handler(), slog.LevelWarn),
		BaseContext:    func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		// Direct play reads the connection's send queue to see a slow
		// client still taking data.
		ConnContext: api.ConnContext,
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return fmt.Errorf("CUEMARKD_LISTEN: cannot listen on %s: %w", cfg.Listen, unwrapOpErr(err))
	}
	log.Info("cuemarkd listening", "addr", ln.Addr().String())
	errc := make(chan error, 2)
	go func() { errc <- hs.Serve(ln) }()

	// The other MediaVault services check access tokens here; clients
	// never reach this listener (the front door routes nothing to it).
	var internal *http.Server
	if cfg.InternalListen != "" {
		h, err := introspect.Handler(tokenLookup(authSvc), []byte(cfg.InternalSecret.Reveal()))
		if err != nil {
			return fmt.Errorf("CUEMARKD_INTERNAL_SECRET_FILE: %w", err)
		}
		internal = &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      10 * time.Second,
			IdleTimeout:       120 * time.Second,
			MaxHeaderBytes:    8 << 10,
			ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
			BaseContext:       func(net.Listener) context.Context { return context.WithoutCancel(ctx) },
		}
		iln, err := net.Listen("tcp", cfg.InternalListen)
		if err != nil {
			return fmt.Errorf("CUEMARKD_INTERNAL_LISTEN: cannot listen on %s: %w", cfg.InternalListen, unwrapOpErr(err))
		}
		log.Info("cuemarkd token check listening", "addr", iln.Addr().String())
		go func() { errc <- internal.Serve(iln) }()
	}

	select {
	case err := <-errc:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	log.Info("cuemarkd shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Event streams never finish on their own; end them so that Shutdown
	// does not wait out its timeout. Clients reconnect to the next server.
	hub.Shutdown()
	if err := hs.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("http shutdown", "err", err)
	}
	if internal != nil {
		if err := internal.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Warn("token check shutdown", "err", err)
		}
	}
	// No watcher or schedule starts a scan once the scans are closing.
	waitWatch()
	if err := scans.Close(shutCtx); err != nil {
		log.Warn("stop scans", "err", err)
	}
	// Background playback work (keyframe indexes, subtitle conversions,
	// worker job cleanup) is cancelled; what it had not stored is redone
	// on demand.
	if err := pb.Close(shutCtx); err != nil {
		log.Warn("stop playback background work", "err", err)
	}
	return nil
}

func userCmd(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return usageError{msg: "user: want create, list, set-admin or set-downloads"}
	}
	sub, args := args[0], args[1:]
	lines := map[string]string{
		"create":        "user create (--display-name NAME | --email E) [--admin] [--oidc-subject SUB] [--all-libraries] [--no-downloads]",
		"list":          "user list",
		"set-admin":     "user set-admin ID true|false",
		"set-downloads": "user set-downloads ID true|false",
	}
	if lines[sub] == "" {
		return usageError{msg: "user: want create, list, set-admin or set-downloads"}
	}
	fs := flag.NewFlagSet("user "+sub, flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		name, email, subject   string
		admin, all, noDownload bool
	)
	if sub == "create" {
		fs.StringVar(&name, "display-name", "", "display name (default: the email address)")
		fs.StringVar(&email, "email", "", "email address")
		fs.BoolVar(&admin, "admin", false, "make the user an admin")
		fs.StringVar(&subject, "oidc-subject", "", "pre-link to this subject at CUEMARKD_OIDC_ISSUER")
		fs.BoolVar(&all, "all-libraries", false, "grant access to every library")
		fs.BoolVar(&noDownload, "no-downloads", false, "do not let the user create download grants")
	}
	if err := parseFlags(fs, args, lines[sub]); err != nil {
		return err
	}
	restrictUmask()
	cfg, err := config.LoadServer(getenv)
	if err != nil {
		return configError{err}
	}
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	d, err := openDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer d.Close()
	svc, err := auth.New(d, authConfig(cfg), nil, log)
	if err != nil {
		return err
	}
	switch sub {
	case "create":
		if fs.NArg() != 0 || (name == "" && email == "") {
			return usageError{msg: "usage: cuemarkd " + lines[sub]}
		}
		if name == "" {
			name = email
		}
		u, err := svc.CreateUser(ctx, auth.CreateUserParams{
			DisplayName: name, Email: email, IsAdmin: admin, AllLibraries: all, OIDCSubject: subject, NoDownloads: noDownload,
		})
		if err != nil {
			return err
		}
		if u.IsAdmin {
			// Drop the now useless setup code.
			if _, _, err := svc.EnsureSetupCode(ctx); err != nil {
				return err
			}
		}
		fmt.Fprintln(stdout, u.ID)
		return nil
	case "list":
		if fs.NArg() != 0 {
			return usageError{msg: "usage: cuemarkd " + lines[sub]}
		}
		tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tNAME\tEMAIL\tADMIN\tALL LIBRARIES\tMAY DOWNLOAD\tDISABLED")
		cursor := ""
		for {
			users, next, err := svc.ListUsers(ctx, cursor, 200)
			if err != nil {
				return err
			}
			for _, u := range users {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%t\t%t\t%t\n", u.ID, u.DisplayName, u.Email, u.IsAdmin, u.AllLibraries, u.MayDownload, u.Disabled)
			}
			if cursor = next; cursor == "" {
				break
			}
		}
		return tw.Flush()
	case "set-admin":
		if fs.NArg() != 2 {
			return usageError{msg: "usage: cuemarkd " + lines[sub]}
		}
		v, err := strconv.ParseBool(fs.Arg(1))
		if err != nil {
			return usageError{msg: "set-admin: want true or false"}
		}
		u, err := svc.UpdateUser(ctx, fs.Arg(0), auth.UserPatch{IsAdmin: &v})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s admin=%t\n", u.ID, u.IsAdmin)
		return nil
	case "set-downloads":
		if fs.NArg() != 2 {
			return usageError{msg: "usage: cuemarkd " + lines[sub]}
		}
		v, err := strconv.ParseBool(fs.Arg(1))
		if err != nil {
			return usageError{msg: "set-downloads: want true or false"}
		}
		// A running server ends the user's grants at its next sweep, or
		// when one of their URLs is next fetched.
		u, err := svc.UpdateUser(ctx, fs.Arg(0), auth.UserPatch{MayDownload: &v})
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s may_download=%t\n", u.ID, u.MayDownload)
		return nil
	}
	return usageError{msg: "user: want create, list, set-admin or set-downloads"}
}

// healthcheckTimeout bounds the whole probe, connect to body.
const healthcheckTimeout = 2 * time.Second

// healthcheck is for container probes in an image without a shell or curl.
// It passes only when the listener answers with cuemarkd's health JSON, so
// another service on the port does not look healthy.
func healthcheck(getenv func(string) string) error {
	listen := getenv("CUEMARKD_LISTEN")
	if listen == "" {
		listen = ":8080"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("CUEMARKD_LISTEN: %w", err)
	}
	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	}
	ctx, cancel := context.WithTimeout(context.Background(), healthcheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(host, port)+api.BaseURL+"/healthz", nil)
	if err != nil {
		return err
	}
	// A local probe: never through HTTP(S)_PROXY.
	c := &http.Client{Timeout: healthcheckTimeout, Transport: &http.Transport{Proxy: nil}}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: %s", resp.Status)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		return fmt.Errorf("healthz: not a cuemarkd health response (Content-Type %q)", ct)
	}
	var h struct {
		Status string `json:"status"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil || h.Status != "ok" {
		return errors.New("healthz: not a cuemarkd health response")
	}
	return nil
}

// unwrapOpErr drops the *net.OpError wrapping so a bind failure reads
// "address already in use" without repeating the address.
func unwrapOpErr(err error) error {
	var oe *net.OpError
	if errors.As(err, &oe) && oe.Err != nil {
		return oe.Err
	}
	return err
}

// backupConfig is what `cuemarkd backup` reads of the server's
// configuration: only the data directory, where the URL-signing key lives
// and which database to copy (with Postgres, its connection string). It
// runs in its own pod beside the server, so it must not need (or read)
// anything else the server is given, such as the OIDC client secret file.
type backupConfig struct {
	DataDir string
	// Database is the server's database setting: with Postgres, its
	// connection string is the one secret the backup reads.
	Database config.Database
	// KeyFile is the URL-signing key's name inside DataDir, or "" when the
	// key is configured outside it (an operator's secret, backed up with
	// the operator's secrets, not here).
	KeyFile string
}

func loadBackupConfig(getenv func(string) string) (backupConfig, error) {
	var c backupConfig
	switch d := strings.TrimSpace(getenv("CUEMARKD_DATA_DIR")); {
	case d == "":
		return c, &config.Error{Var: "CUEMARKD_DATA_DIR", Msg: "required"}
	case !filepath.IsAbs(d):
		return c, &config.Error{Var: "CUEMARKD_DATA_DIR", Msg: fmt.Sprintf("%q is not an absolute path", d)}
	default:
		c.DataDir = filepath.Clean(d)
	}
	d, err := config.LoadDatabase(getenv)
	if err != nil {
		return c, err
	}
	c.Database = d
	c.KeyFile = playback.KeyFile
	if f := strings.TrimSpace(getenv("CUEMARKD_URL_SIGNING_KEY_FILE")); f != "" {
		c.KeyFile = ""
		// A key file the operator placed inside the data directory is
		// copied like the generated one.
		if rel, err := filepath.Rel(c.DataDir, filepath.Clean(f)); err == nil && filepath.IsAbs(f) && filepath.IsLocal(rel) {
			c.KeyFile = rel
		}
	}
	return c, nil
}

const backupLine = "backup --out DIR [--keep N]"

func backupCmd(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "existing directory to write the backup into (required)")
	keep := fs.Int("keep", backup.DefaultKeep, "number of backups to keep in the directory, this one included")
	if err := parseFlags(fs, args, backupLine); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return usageError{msg: "backup takes no arguments; usage: cuemarkd " + backupLine}
	case *out == "":
		return usageError{msg: "backup: --out is required; usage: cuemarkd " + backupLine}
	case *keep < 1:
		return usageError{msg: fmt.Sprintf("backup: --keep %d: want 1 or more", *keep)}
	}
	dir, err := filepath.Abs(*out)
	if err != nil {
		return usageError{msg: fmt.Sprintf("backup: --out %q: %v", *out, err)}
	}
	restrictUmask()
	cfg, err := loadBackupConfig(getenv)
	if err != nil {
		return configError{err}
	}
	// A CronJob that is stopped mid-backup leaves no partial file behind.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	res, err := backup.Run(ctx, backup.Options{
		DataDir:         cfg.DataDir,
		Database:        filepath.Base(config.Server{DataDir: cfg.DataDir}.DBPath()),
		Postgres:        cfg.Database.PostgresURL.Reveal(),
		PostgresOptions: pgOptions(cfg.Database),
		KeyFile:         cfg.KeyFile,
		OutDir:          dir,
		Keep:            *keep,
	})
	if err != nil {
		return fmt.Errorf("backup: %w", err)
	}
	key := "no url-signing key in the data directory"
	switch {
	case res.KeyPath != "":
		key = "url-signing key copied to " + res.KeyPath
	case cfg.KeyFile == "":
		key = "url-signing key is configured outside the data directory, not copied"
	}
	for _, w := range res.Warnings {
		fmt.Fprintf(stderr, "cuemarkd: backup: warning: %s\n", w)
	}
	fmt.Fprintf(stdout, "backup: %s (%d bytes, schema version %d, integrity ok); %s; pruned %d\n",
		res.Path, res.Size, res.SchemaVersion, key, len(res.Pruned))
	return nil
}

// tokenLookup answers the other services' token checks from the account
// directory.
func tokenLookup(svc *auth.Service) introspect.Lookup {
	return func(ctx context.Context, token string) (introspect.Answer, error) {
		p, err := svc.Authenticate(ctx, token)
		switch {
		case errors.Is(err, auth.ErrTokenExpired):
			return introspect.Answer{}, introspect.ErrExpired
		case errors.Is(err, auth.ErrUnauthenticated):
			return introspect.Answer{}, introspect.ErrUnauthenticated
		case err != nil:
			return introspect.Answer{}, err
		}
		return introspect.Answer{Active: true, UserID: p.UserID, DeviceID: p.DeviceID, SessionID: p.SessionID, IsAdmin: p.IsAdmin, SignInMethod: p.SignInMethod}, nil
	}
}
