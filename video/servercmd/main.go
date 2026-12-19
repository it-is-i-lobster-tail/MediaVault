// Package servercmd is the mediavault command line: `serve` runs the
// server (given by core/cmd/mediavault, the composition root), and a few
// local admin subcommands work directly on the database (for the first
// admin, or when the API is not reachable).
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
	"runtime/debug"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/server"
)

// Version is set with -ldflags "-X <this package>.Version=v0.1.0";
// otherwise the module version or VCS revision from the build info is used.
var Version = ""

// prog names the command in messages.
const prog = "mediavault"

// ServeFunc runs the server until it is told to stop. Its arguments have
// been checked: serve takes none.
type ServeFunc func(getenv func(string) string, stderr io.Writer) error

// Main is the mediavault command line with serve as its serve: the admin
// subcommands work on the database directly and need no running server.
func Main(serve ServeFunc, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	return run(serve, args, getenv, stdout, stderr)
}

// ConfigError marks err as a configuration problem found at start-up:
// printed one line per problem, each naming its variable, exit code 2.
func ConfigError(err error) error { return configError{err} }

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

const usage = `usage: mediavault [COMMAND]

commands:
  serve                     run the server (the default)
  user create (--display-name NAME | --email E) [--admin] [--oidc-subject SUB] [--all-libraries]
  user list
  user set-admin ID true|false
  keys init --out PATH       write a new key file (for MEDIAVAULT_KEY_FILE) at PATH,
                            mode 0600, never over an existing file; prints the
                            path and the root key id
  version                   print the version
  healthcheck               exit 0 if the server on MEDIAVAULT_LISTEN answers /api/v1/healthz

Configuration comes from MEDIAVAULT_* environment variables.
`

func run(serve ServeFunc, args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd, args = args[0], args[1:]
	}
	var err error
	switch cmd {
	case "serve":
		err = serveCmd(serve, args, getenv, stderr)
	case "user":
		err = userCmd(args, getenv, stdout, stderr)
	case "keys":
		err = keysCmd(args, getenv, stdout, stderr)
	case "version":
		fmt.Fprintln(stdout, buildVersion())
	case "healthcheck":
		err = healthcheck(getenv)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
	default:
		fmt.Fprintf(stderr, prog+": unknown command %q\n%s", cmd, usage)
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

func serveCmd(serve ServeFunc, args []string, getenv func(string) string, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := parseFlags(fs, args, "serve"); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return usageError{msg: "serve takes no arguments"}
	}
	return serve(getenv, stderr)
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
