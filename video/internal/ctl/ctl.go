// Package ctl implements mediavaultctl, the MediaVault command-line client: admin
// commands and the scripted end-to-end checks that stand in for the app. It
// talks to MediaVault only through the public HTTP API, using the generated client.
package ctl

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// Exit codes.
const (
	ExitOK      = 0
	ExitFailure = 1
	ExitUsage   = 2
	ExitAuth    = 3
)

// Env is everything a mediavaultctl invocation takes from its surroundings, so that
// tests can run commands in-process.
type Env struct {
	Stdout, Stderr io.Writer
	// Stdin is where `login --email` reads the code it asks for (default
	// os.Stdin).
	Stdin io.Reader
	// ConfigDir replaces os.UserConfigDir; profiles live in ConfigDir/mediavaultctl.
	ConfigDir string
	// HTTPClient is used for every request (default: a client with a timeout).
	HTTPClient *http.Client
	// OpenBrowser opens the sign-in URL (default: xdg-open/open, best effort).
	OpenBrowser func(url string) error
	// Getenv replaces os.Getenv (MEDIAVAULT_CTL_SERVER, MEDIAVAULT_CTL_PROFILE).
	Getenv func(string) string
}

// globals are the flags every command accepts.
type globals struct {
	server, profile string
	json, verbose   bool
}

type cmdCtx struct {
	ctx  context.Context
	env  Env
	g    globals
	sess *session
}

// usageError is a usage mistake: exit code 2. quiet means the message and
// usage line were already printed (by the flag package).
type usageError struct {
	msg   string
	quiet bool
}

func (e usageError) Error() string { return e.msg }

func usagef(format string, a ...any) error { return usageError{msg: fmt.Sprintf(format, a...)} }

// authError means the caller is not signed in or the session is gone.
type authError struct{ msg string }

func (e authError) Error() string { return e.msg }

// ProblemError is a non-success API response, decoded from problem+json when
// the server sent one.
type ProblemError struct {
	Status  int
	Problem apigen.Problem
}

func (e *ProblemError) Error() string {
	p := e.Problem
	if p.Title == "" {
		return fmt.Sprintf("HTTP %d", e.Status)
	}
	s := p.Title
	if p.Detail != nil && *p.Detail != "" {
		s += ": " + *p.Detail
	}
	if p.Code != "" {
		s += " (" + p.Code + ")"
	}
	return s
}

type command struct {
	help string
	run  func(c *cmdCtx, args []string) error
}

var commands map[string]command

func init() {
	commands = map[string]command{
		"login":       {"sign in through the browser; login --email ADDR [--request-id ID --code N]; login --passkey", cmdLogin},
		"logout":      {"sign out and forget the tokens", cmdLogout},
		"whoami":      {"show the signed-in user", cmdWhoami},
		"devices":     {"list your devices; devices revoke ID", cmdDevices},
		"server":      {"server [info]: public server information and its sign-in methods", cmdServer},
		"setup":       {"setup claim CODE: become the first admin", cmdSetup},
		"passkey":     {"passkey register|list|rename|remove: this account's passkeys (a software test authenticator)", cmdPasskey},
		"pair":        {"pair start: sign in as a TV with a code; pair lookup|deny CODE; pair approve CODE [--yes]", cmdPair},
		"home":        {"the home screen", cmdHome},
		"libraries":   {"libraries you can browse", cmdLibraries},
		"items":       {"browse and filter items", cmdItems},
		"item":        {"item ID: everything about one item", cmdItem},
		"children":    {"children ID: direct children of a container", cmdChildren},
		"episodes":    {"episodes SERIES_ID [--season N]", cmdEpisodes},
		"people":      {"people [--q PREFIX]", cmdPeople},
		"person":      {"person ID", cmdPerson},
		"genres":      {"list genres", cmdGenres},
		"studios":     {"list studios", cmdStudios},
		"search":      {"search QUERY", cmdSearch},
		"artwork":     {"artwork ID SIZE -o FILE", cmdArtwork},
		"played":      {"played ID [--at MS]", userData("played")},
		"unplayed":    {"unplayed ID [--at MS]", userData("unplayed")},
		"favourite":   {"favourite ID", userData("favourite")},
		"unfavourite": {"unfavourite ID", userData("unfavourite")},
		"play":        {"play ITEM_ID [--device-profile P]: start a play session; play fetch SESSION_ID", cmdPlay},
		"progress":    {"progress SESSION_ID POSITION [--paused]; progress --item ITEM_ID POSITION [--at MS]", cmdProgress},
		"stop":        {"stop SESSION_ID [--position P]: end a play session", cmdStop},
		"download":    {"download options|create ITEM_ID; download list; download get|delete|renew|fetch ID: offline download grants", cmdDownload},
		"events":      {"events [--count N] [--timeout D]: print the event stream", cmdEvents},
		"admin":       {"administration (admin help)", cmdAdmin},
		"check":       {"check FLOW: scripted end-to-end checks", cmdCheck},
	}
}

// Run executes one mediavaultctl invocation and returns its exit code.
func Run(ctx context.Context, args []string, env Env) int {
	if env.Stdout == nil {
		env.Stdout = os.Stdout
	}
	if env.Stderr == nil {
		env.Stderr = os.Stderr
	}
	if env.Getenv == nil {
		env.Getenv = os.Getenv
	}
	if env.Stdin == nil {
		env.Stdin = os.Stdin
	}
	// Whatever the server sends is printed as text: terminal control
	// sequences in names or problem details must not reach the terminal.
	env.Stdout, env.Stderr = &controlFilter{w: env.Stdout}, &controlFilter{w: env.Stderr}
	if env.HTTPClient == nil {
		env.HTTPClient = &http.Client{Timeout: 2 * time.Minute}
	}
	c := &cmdCtx{ctx: ctx, env: env}
	c.g.server = env.Getenv("MEDIAVAULT_CTL_SERVER")
	c.g.profile = env.Getenv("MEDIAVAULT_CTL_PROFILE")
	if c.g.profile == "" {
		c.g.profile = "default"
	}
	fs := c.flags("mediavaultctl")
	fs.Usage = func() { c.usage() }
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	rest := fs.Args()
	if len(rest) == 0 || rest[0] == "help" {
		c.usage()
		if len(rest) == 0 {
			return ExitUsage
		}
		return ExitOK
	}
	cmd, ok := commands[rest[0]]
	if !ok {
		fmt.Fprintf(env.Stderr, "mediavaultctl: unknown command %q\n", rest[0])
		return ExitUsage
	}
	return c.exit(cmd.run(c, rest[1:]))
}

func (c *cmdCtx) exit(err error) int {
	if err == nil {
		return ExitOK
	}
	var ue usageError
	var ae authError
	var pe *ProblemError
	switch {
	case errors.Is(err, flag.ErrHelp):
		return ExitUsage
	case errors.As(err, &ue):
		if !ue.quiet {
			fmt.Fprintf(c.env.Stderr, "mediavaultctl: %s\n", err)
		}
		return ExitUsage
	case errors.As(err, &ae):
		fmt.Fprintf(c.env.Stderr, "mediavaultctl: %s\n", err)
		return ExitAuth
	case errors.As(err, &pe) && pe.Status == http.StatusUnauthorized:
		fmt.Fprintf(c.env.Stderr, "mediavaultctl: %s\nmediavaultctl: not signed in; run `mediavaultctl login`\n", err)
		return ExitAuth
	case errors.Is(err, errSilent):
		return ExitFailure
	}
	fmt.Fprintf(c.env.Stderr, "mediavaultctl: %s\n", err)
	return ExitFailure
}

// errSilent fails a command whose output already explained why.
var errSilent = errors.New("failed")

func (c *cmdCtx) usage() {
	w := c.env.Stderr
	fmt.Fprintln(w, "usage: mediavaultctl [--server URL] [--profile NAME] [--json] [--verbose] COMMAND [ARGS]")
	names := make([]string, 0, len(commands))
	for n := range commands {
		names = append(names, n)
	}
	sort.Strings(names)
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	for _, n := range names {
		fmt.Fprintf(tw, "  %s\t%s\n", n, commands[n].help)
	}
	tw.Flush()
}

// flags returns a FlagSet that also accepts the global flags, so they may be
// given before or after the command name.
func (c *cmdCtx) flags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(c.env.Stderr)
	fs.Usage = func() { printUsage(fs) }
	fs.StringVar(&c.g.server, "server", c.g.server, "server base URL (env MEDIAVAULT_CTL_SERVER)")
	fs.StringVar(&c.g.profile, "profile", c.g.profile, "profile name (env MEDIAVAULT_CTL_PROFILE)")
	fs.BoolVar(&c.g.json, "json", c.g.json, "print the API's JSON")
	fs.BoolVar(&c.g.verbose, "verbose", c.g.verbose, "log requests to stderr")
	return fs
}

// parse parses flags interspersed with positional arguments and checks the
// positional count.
func parse(fs *flag.FlagSet, args []string, min, max int) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, err
			}
			// The flag package has printed the error and the usage.
			return nil, usageError{msg: err.Error(), quiet: true}
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
	if len(pos) < min || (max >= 0 && len(pos) > max) {
		fmt.Fprintf(fs.Output(), "mediavaultctl: %s: wrong number of arguments\n", fs.Name())
		printUsage(fs)
		return nil, usageError{msg: fs.Name() + ": wrong number of arguments", quiet: true}
	}
	return pos, nil
}

// printUsage prints a subcommand's usage line and its own flags (the global
// flags are listed by `mediavaultctl help`).
func printUsage(fs *flag.FlagSet) {
	w := fs.Output()
	fmt.Fprintf(w, "usage: mediavaultctl %s [flags] [ARGS]\n", fs.Name())
	fs.VisitAll(func(f *flag.Flag) {
		if globalFlags[f.Name] {
			return
		}
		name, usage := flag.UnquoteUsage(f)
		if name != "" {
			name = " " + name
		}
		fmt.Fprintf(w, "  --%s%s\t%s\n", f.Name, name, usage)
	})
}

var globalFlags = map[string]bool{"server": true, "profile": true, "json": true, "verbose": true}

// controlFilter drops C0 control characters other than tab and newline,
// DEL, C1 controls (U+0080-U+009F as UTF-8), the line and paragraph
// separators (U+2028, U+2029) and the bidi marks, embeddings, overrides
// and isolates (U+200E, U+200F, U+202A-U+202E, U+2066-U+2069) from
// everything printed: server-sent text must not drive the terminal or
// reorder what it shows. JSON output is unaffected but for those
// separators and bidi characters, which valid JSON may carry raw.
//
// Writes are serialised: a command may print from a helper goroutine (the
// browser opener of login) while the command itself reports its result.
type controlFilter struct {
	mu sync.Mutex
	w  io.Writer
}

func (f *controlFilter) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]byte, 0, len(p))
	for i := 0; i < len(p); i++ {
		b := p[i]
		switch {
		case b == '\n' || b == '\t':
		case b < 0x20 || b == 0x7f:
			continue
		case b == 0xc2 && i+1 < len(p) && p[i+1] >= 0x80 && p[i+1] <= 0x9f:
			i++
			continue
		case b == 0xe2 && i+2 < len(p) && hiddenE2(p[i+1], p[i+2]):
			i += 2
			continue
		}
		out = append(out, b)
	}
	if _, err := f.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

// hiddenE2 reports whether the UTF-8 sequence 0xe2 b1 b2 is one of the
// separators and bidi characters controlFilter drops.
func hiddenE2(b1, b2 byte) bool {
	switch b1 {
	case 0x80: // U+2000-U+203F
		return b2 == 0x8e || b2 == 0x8f || (b2 >= 0xa8 && b2 <= 0xae)
	case 0x81: // U+2040-U+207F
		return b2 >= 0xa6 && b2 <= 0xa9
	}
	return false
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// check turns a generated response into an error unless it is a 2xx with the
// body the spec promises. Every generated response has Body and HTTPResponse
// fields and JSONnnn fields per status, hence the reflection.
func check(resp any, err error) error {
	if err != nil {
		return err
	}
	v := reflect.ValueOf(resp).Elem()
	hr := v.FieldByName("HTTPResponse").Interface().(*http.Response)
	body := v.FieldByName("Body").Bytes()
	if hr.StatusCode < 200 || hr.StatusCode > 299 {
		return problemFrom(hr.StatusCode, body)
	}
	if f := v.FieldByName("JSON" + strconv.Itoa(hr.StatusCode)); f.IsValid() && f.IsNil() {
		return fmt.Errorf("%s %s: HTTP %d with unexpected content type %q", hr.Request.Method, hr.Request.URL.Path, hr.StatusCode, hr.Header.Get("Content-Type"))
	}
	return nil
}

func problemFrom(status int, body []byte) error {
	pe := &ProblemError{Status: status}
	if json.Unmarshal(body, &pe.Problem) != nil || pe.Problem.Title == "" {
		pe.Problem = apigen.Problem{Title: http.StatusText(status), Status: int32(status)}
	}
	return pe
}

func rawBody(resp any) []byte {
	return reflect.ValueOf(resp).Elem().FieldByName("Body").Bytes()
}

// emit checks a response and prints it: the raw JSON with --json, else text.
func (c *cmdCtx) emit(resp any, err error, text func()) error {
	if err := check(resp, err); err != nil {
		return err
	}
	if c.g.json {
		c.printJSON(rawBody(resp))
	} else if text != nil {
		text()
	}
	return nil
}

func (c *cmdCtx) printJSON(b []byte) {
	c.env.Stdout.Write(b)
	if len(b) > 0 && b[len(b)-1] != '\n' {
		fmt.Fprintln(c.env.Stdout)
	}
}

// table prints aligned columns.
func (c *cmdCtx) table(header []string, rows [][]string) { c.tableTo(c.env.Stdout, header, rows) }

// tableTo prints aligned columns to w, which must be c.env.Stdout or
// c.env.Stderr (both pass the control filter).
func (c *cmdCtx) tableTo(w io.Writer, header []string, rows [][]string) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	if header != nil {
		fmt.Fprintln(tw, strings.Join(header, "\t"))
	}
	for _, r := range rows {
		fmt.Fprintln(tw, strings.Join(r, "\t"))
	}
	tw.Flush()
}

// kv prints key/value pairs, skipping empty values.
func (c *cmdCtx) kv(pairs ...string) { c.kvTo(c.env.Stdout, pairs...) }

// kvTo is kv to w (c.env.Stdout or c.env.Stderr).
func (c *cmdCtx) kvTo(w io.Writer, pairs ...string) {
	var rows [][]string
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			rows = append(rows, []string{pairs[i] + ":", pairs[i+1]})
		}
	}
	c.tableTo(w, nil, rows)
}

func str[T any](p *T) string {
	if p == nil {
		return ""
	}
	return fmt.Sprint(*p)
}

func ms(t int64) string {
	if t == 0 {
		return ""
	}
	return time.UnixMilli(t).Format("2006-01-02 15:04")
}

// start parses a command's arguments and returns the signed-in client.
func (c *cmdCtx) start(fs *flag.FlagSet, args []string, min, max int) ([]string, *apigen.ClientWithResponses, error) {
	pos, err := parse(fs, args, min, max)
	if err != nil {
		return nil, nil, err
	}
	cl, err := c.client()
	return pos, cl, err
}

// startCore is start with the core API's client (sign-in, the account and
// its devices).
func (c *cmdCtx) startCore(fs *flag.FlagSet, args []string, min, max int) ([]string, *coregen.ClientWithResponses, error) {
	pos, err := parse(fs, args, min, max)
	if err != nil {
		return nil, nil, err
	}
	cl, err := c.coreClient()
	return pos, cl, err
}
