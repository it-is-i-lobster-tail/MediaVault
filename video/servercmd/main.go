// Package servercmd is the server's command line: `serve` runs the API, and
// a few local admin subcommands work directly on the database (for the
// first admin, backups, or when the API is not reachable). MediaVault, the
// video server alone, and mediavault, the one server, are both this
// command line with their own serve.
package servercmd

import (
	"context"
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
	"github.com/it-is-i-lobster-tail/mediavault/shared/storagelayout"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/backup"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
	"github.com/it-is-i-lobster-tail/mediavault/video/server"
)

// Version is set with -ldflags "-X <this package>.Version=v0.1.0";
// otherwise the module version or VCS revision from the build info is used.
var Version = ""

// prog names the running command in messages; serveCmd is its serve.
var (
	prog     = "mediavault-video"
	serveCmd = serve
)

// ServeFunc runs a server until it is told to stop.
type ServeFunc func(args []string, getenv func(string) string, stderr io.Writer) error

// Run is the mediavault-video command.
func Run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	return run(args, getenv, stdout, stderr)
}

// RunAs is the same command line under another name and with another
// serve; the admin subcommands are unchanged, since both servers keep
// the same database and read the same settings. Call it once, from main.
func RunAs(name string, s ServeFunc, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	prog, serveCmd = name, s
	return run(args, getenv, stdout, stderr)
}

// BuildVersion is the version the binary reports.
func BuildVersion() string { return buildVersion() }

func buildVersion() string {
	if Version != "" {
		return Version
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

const usage = `usage: mediavault-video [COMMAND]

commands:
  serve                     run the server (the default)
  user create (--display-name NAME | --email E) [--admin] [--oidc-subject SUB] [--all-libraries]
  user list
  user set-admin ID true|false
  keys init --out PATH       write a new key file (for MEDIAVAULT_KEY_FILE) at PATH,
                            mode 0600, never over an existing file; prints the
                            path and the root key id
  backup --out DIR [--keep N]
                            copy the database (SQLite or Postgres, safe beside a
                            running server) into DIR as the SQLite file
                            mediavault-<UTC time>.db, verify it, copy the generated
                            URL-signing key, keep the newest N (7)
  restore --from FILE       load a backup file into the configured database, which
                            must be empty (a new SQLite file or a Postgres database
                            without MediaVault's tables), then migrate it; with the
                            server stopped
  version                   print the version
  healthcheck               exit 0 if the server on MEDIAVAULT_LISTEN answers /api/v1/healthz

Configuration comes from MEDIAVAULT_* environment variables.
`

// usageText is the usage under the running command's name.
func usageText() string {
	return strings.Replace(usage, "usage: mediavault-video ", "usage: "+prog+" ", 1)
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serveCmd(args, getenv, stderr)
	case "user":
		err = userCmd(args, getenv, stdout, stderr)
	case "keys":
		err = keysCmd(args, getenv, stdout, stderr)
	case "backup":
		err = backupCmd(args, getenv, stdout, stderr)
	case "restore":
		err = restoreCmd(args, getenv, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, buildVersion())
	case "healthcheck":
		err = healthcheck(getenv)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usageText())
	default:
		fmt.Fprintf(stderr, prog+": unknown command %q\n%s", cmd, usageText())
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
			fmt.Fprintf(stderr, prog+": %s\n", l)
		}
		return 2
	case errors.As(err, &ue):
		if !ue.quiet {
			fmt.Fprintf(stderr, prog+": %v\n", err)
		}
		return 2
	}
	fmt.Fprintf(stderr, prog+": %v\n", err)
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
		fmt.Fprintf(fs.Output(), "usage: %s %s\n", prog, line)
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

func serve(args []string, getenv func(string) string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := parseFlags(fs, args, "serve"); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageError{msg: "serve takes no arguments"}
	}
	server.RestrictUmask()
	cfg, err := server.LoadConfig(getenv)
	if err != nil {
		return configError{err}
	}
	log := newLogger(cfg, stderr)
	slog.SetDefault(log)
	ver := buildVersion()
	log.Info("mediavault-video starting", "version", ver, "config", cfg)
	storagelayout.Log(log, server.LayoutDirs(cfg))

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	s, err := server.Start(ctx, cfg, ver, log)
	if err != nil {
		return err
	}
	hs := &http.Server{
		Addr:              cfg.Listen,
		Handler:           s.Handler(),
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
		ConnContext: server.ConnContext,
	}
	ln, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		// Close waits for the background jobs, which end with ctx.
		stop()
		s.Close(context.Background())
		return fmt.Errorf("MEDIAVAULT_LISTEN: cannot listen on %s: %w", cfg.Listen, unwrapOpErr(err))
	}
	log.Info("mediavault-video listening", "addr", ln.Addr().String())
	errc := make(chan error, 1)
	go func() { errc <- hs.Serve(ln) }()

	var serveErr error
	select {
	case err := <-errc:
		serveErr = fmt.Errorf("serve: %w", err)
		stop()
	case <-ctx.Done():
	}
	log.Info("mediavault-video shutting down")
	shutCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// Event streams never finish on their own; end them so that Shutdown
	// does not wait out its timeout. Clients reconnect to the next server.
	s.EndStreams()
	if err := hs.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Warn("http shutdown", "err", err)
	}
	s.Close(shutCtx)
	return serveErr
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
		fs.StringVar(&subject, "oidc-subject", "", "pre-link to this subject at MEDIAVAULT_OIDC_ISSUER")
		fs.BoolVar(&all, "all-libraries", false, "grant access to every library")
		fs.BoolVar(&noDownload, "no-downloads", false, "do not let the user create download grants")
	}
	if err := parseFlags(fs, args, lines[sub]); err != nil {
		return err
	}
	server.RestrictUmask()
	cfg, err := config.LoadServer(getenv)
	if err != nil {
		return configError{err}
	}
	ctx := context.Background()
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	d, err := server.OpenDB(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer d.Close()
	svc, err := auth.New(d, server.AuthConfig(cfg), nil, log)
	if err != nil {
		return err
	}
	switch sub {
	case "create":
		if fs.NArg() != 0 || (name == "" && email == "") {
			return usageError{msg: "usage: " + prog + " " + lines[sub]}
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
			return usageError{msg: "usage: " + prog + " " + lines[sub]}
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
			return usageError{msg: "usage: " + prog + " " + lines[sub]}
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
			return usageError{msg: "usage: " + prog + " " + lines[sub]}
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
// It passes only when the listener answers with MediaVault's health JSON, so
// another service on the port does not look healthy.
func healthcheck(getenv func(string) string) error {
	listen := getenv("MEDIAVAULT_LISTEN")
	if listen == "" {
		listen = ":8080"
	}
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("MEDIAVAULT_LISTEN: %w", err)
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
		return fmt.Errorf("healthz: not a MediaVault health response (Content-Type %q)", ct)
	}
	var h struct {
		Status string `json:"status"`
	}
	dec := json.NewDecoder(io.LimitReader(resp.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&h); err != nil || h.Status != "ok" {
		return errors.New("healthz: not a MediaVault health response")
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

// backupConfig is what `mediavault-video backup` reads of the server's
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
	switch d := strings.TrimSpace(getenv("MEDIAVAULT_DATA_DIR")); {
	case d == "":
		return c, &config.Error{Var: "MEDIAVAULT_DATA_DIR", Msg: "required"}
	case !filepath.IsAbs(d):
		return c, &config.Error{Var: "MEDIAVAULT_DATA_DIR", Msg: fmt.Sprintf("%q is not an absolute path", d)}
	default:
		c.DataDir = filepath.Clean(d)
	}
	d, err := config.LoadDatabase(getenv)
	if err != nil {
		return c, err
	}
	c.Database = d
	c.KeyFile = playback.KeyFile
	if f := strings.TrimSpace(getenv("MEDIAVAULT_URL_SIGNING_KEY_FILE")); f != "" {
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
		return usageError{msg: "backup takes no arguments; usage: " + prog + " " + backupLine}
	case *out == "":
		return usageError{msg: "backup: --out is required; usage: " + prog + " " + backupLine}
	case *keep < 1:
		return usageError{msg: fmt.Sprintf("backup: --keep %d: want 1 or more", *keep)}
	}
	dir, err := filepath.Abs(*out)
	if err != nil {
		return usageError{msg: fmt.Sprintf("backup: --out %q: %v", *out, err)}
	}
	server.RestrictUmask()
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
		PostgresOptions: server.PGOptions(cfg.Database),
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
		fmt.Fprintf(stderr, prog+": backup: warning: %s\n", w)
	}
	fmt.Fprintf(stdout, "backup: %s (%d bytes, schema version %d, integrity ok); %s; pruned %d\n",
		res.Path, res.Size, res.SchemaVersion, key, len(res.Pruned))
	return nil
}
