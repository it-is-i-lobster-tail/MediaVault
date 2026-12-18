package ctl

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// Version is reported as the device's app version.
var Version = "dev"

type callbackResult struct {
	code, state, errCode, errDesc string
}

func randomString(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func pkce() (verifier, challenge string) {
	verifier = randomString(32) // 43 characters
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func cmdLogin(c *cmdCtx, args []string) error {
	fs := c.flags("login")
	host, _ := os.Hostname()
	deviceName := fs.String("device-name", host+" (mediavaultctl)", "device name shown in your device list")
	noBrowser := fs.Bool("no-browser", false, "only print the sign-in URL")
	timeout := fs.Duration("timeout", 5*time.Minute, "how long to wait for the browser")
	email := fs.String("email", "", "sign in with a code mailed to this address instead of the browser")
	code := fs.String("code", "", "with --email and --request-id: the code from an earlier start (no new code is sent); without it a code is sent and asked for")
	requestID := fs.String("request-id", "", "with --email and --code: the request id that start printed (a code works only with its start's id)")
	passkey := fs.Bool("passkey", false, "sign in with this profile's passkey (see `passkey register`)")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	switch {
	case *email != "" && *passkey:
		return usagef("login: --email and --passkey do not go together")
	case *code != "" && *email == "":
		return usagef("login: --code needs --email")
	case *code != "" && *requestID == "":
		return usagef("login: --code needs --request-id: a code works only with the request id its start printed")
	case *requestID != "" && *code == "":
		return usagef("login: --request-id needs --code")
	}
	st, base, cl, err := c.loginStart()
	if err != nil {
		return err
	}
	dev := deviceFor(st, base, *deviceName)
	switch {
	case *email != "":
		return loginEmail(c, st, base, cl, dev, *email, *requestID, *code)
	case *passkey:
		return loginPasskey(c, st, base, cl, dev)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen for the sign-in callback: %w", err)
	}
	defer ln.Close()
	redirect := fmt.Sprintf("http://127.0.0.1:%d/callback", ln.Addr().(*net.TCPAddr).Port)
	state := randomString(16)
	verifier, challenge := pkce()
	results := make(chan callbackResult, 1)
	srv := &http.Server{Handler: callbackHandler(results), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	defer srv.Close()

	req := coregen.OIDCStartRequest{
		RedirectURI: redirect, State: state, CodeChallenge: challenge,
		DeviceName: dev.name, DevicePlatform: coregen.DevicePlatformCli, AppVersion: dev.version, DeviceID: dev.id,
	}
	start, err := cl.StartOIDCSignInWithResponse(c.ctx, req)
	if err := check(start, err); err != nil {
		return fmt.Errorf("start sign-in: %w", err)
	}
	authURL, authHost, err := webURL(start.JSON200.AuthorizationURL)
	if err != nil {
		return fmt.Errorf("start sign-in: the server's authorization URL: %w", err)
	}
	fmt.Fprintf(c.env.Stderr, "Open this URL to sign in:\n\n  %s\n\n", authURL)
	// The identity provider is normally on another host; say which, so the
	// person knows where they are about to type their credentials.
	if bu, err := url.Parse(base); err == nil && !strings.EqualFold(bu.Host, authHost) {
		fmt.Fprintf(c.env.Stderr, "Sign-in happens at %s (not %s).\n\n", authHost, bu.Host)
	}
	// The opener reports back here rather than printing itself, so nothing
	// is written to Stderr once the command has returned (an opener can
	// still be running, or fail, after the callback has arrived).
	opened := make(chan error, 1)
	if !*noBrowser {
		open := c.env.OpenBrowser
		if open == nil {
			open = openBrowser
		}
		go func() { opened <- open(authURL) }()
	}

	var res callbackResult
	deadline := time.After(*timeout)
wait:
	for {
		select {
		case res = <-results:
			break wait
		case err := <-opened:
			if err != nil {
				fmt.Fprintf(c.env.Stderr, "could not open a browser: %v\n", err)
			}
		case <-deadline:
			return authError{"timed out waiting for the browser sign-in"}
		case <-c.ctx.Done():
			return c.ctx.Err()
		}
	}
	if res.state != state {
		return authError{"sign-in callback had the wrong state; aborted"}
	}
	if res.errCode != "" {
		return authError{fmt.Sprintf("sign-in failed: %s %s", res.errCode, res.errDesc)}
	}
	if res.code == "" {
		return authError{"sign-in callback had no code"}
	}
	ex, err := cl.ExchangeOIDCCodeWithResponse(c.ctx, coregen.OIDCExchangeRequest{Code: res.code, CodeVerifier: verifier})
	if err := check(ex, err); err != nil {
		return authError{fmt.Sprintf("redeem login code: %v", err)}
	}
	return c.signedIn(st, base, ex.JSON200)
}

// loginStart finds the server a sign-in goes to (--server, else the
// profile's) and returns the profile store and an anonymous client for it.
func (c *cmdCtx) loginStart() (*store, string, *coregen.ClientWithResponses, error) {
	st, err := c.store()
	if err != nil {
		return nil, "", nil, err
	}
	base, err := c.serverURL(nil)
	if err != nil {
		if p, _ := st.load(); p != nil && p.Server != "" {
			base, err = c.serverURL(p)
		}
		if err != nil {
			return nil, "", nil, err
		}
	}
	c.g.server = base
	cl, err := c.anonCoreClient()
	if err != nil {
		return nil, "", nil, err
	}
	return st, base, cl, nil
}

// device is what a sign-in tells the server about this install.
type device struct {
	name    string
	version *string
	id      *string
}

// deviceFor describes the device of a sign-in on this profile. Signing in
// again on the same profile keeps the same device; the server ignores the
// id if it belongs to someone else.
func deviceFor(st *store, base, name string) device {
	ver := Version
	d := device{name: name, version: &ver}
	if p, _ := st.load(); p != nil && p.DeviceID != "" && strings.TrimRight(p.Server, "/") == base {
		id := p.DeviceID
		d.id = &id
	}
	return d
}

// signedIn stores the tokens of a completed sign-in in the profile and
// says who is signed in. Every sign-in method ends here.
func (c *cmdCtx) signedIn(st *store, base string, ts *coregen.TokenSet) error {
	unlock, err := st.lock(context.WithoutCancel(c.ctx))
	if err != nil {
		return err
	}
	defer unlock()
	p := &profile{Server: base}
	applyTokens(p, ts)
	if err := st.save(p); err != nil {
		return err
	}
	if c.g.json {
		return c.printValue(map[string]any{"user": ts.User, "device": ts.Device, "server": base})
	}
	admin := ""
	if ts.User.IsAdmin {
		admin = " (admin)"
	}
	fmt.Fprintf(c.env.Stdout, "Signed in to %s as %s%s on device %q.\n", base, ts.User.DisplayName, admin, ts.Device.Name)
	return nil
}

func callbackHandler(results chan<- callbackResult) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		res := callbackResult{code: q.Get("code"), state: q.Get("state"), errCode: q.Get("error"), errDesc: q.Get("error_description")}
		msg := "Signed in. You can close this tab and return to the terminal."
		if res.errCode != "" {
			msg = "Sign-in failed: " + res.errCode + " " + res.errDesc
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprintf(w, "<!doctype html><title>mediavaultctl</title><p>%s</p>\n", html.EscapeString(msg))
		select {
		case results <- res:
		default:
		}
	})
	return mux
}

// webURL accepts only an absolute http or https URL with a host, and returns
// it re-serialised (so what is opened is what was checked; it starts with
// the scheme, so no opener reads it as an option) and its host.
func webURL(s string) (string, string, error) {
	u, err := url.Parse(s)
	if err != nil {
		return "", "", fmt.Errorf("%q is not a URL", truncateText(s, 80))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", "", fmt.Errorf("%q is not an http or https URL; nothing was opened", truncateText(s, 80))
	}
	if u.Host == "" || u.Opaque != "" || u.User != nil {
		return "", "", fmt.Errorf("%q has no plain host; nothing was opened", truncateText(s, 80))
	}
	return u.String(), u.Host, nil
}

func openBrowser(u string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", u)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", u)
	default:
		cmd = exec.Command("xdg-open", u)
	}
	return cmd.Start()
}

func (c *cmdCtx) printValue(v any) error {
	b, err := jsonMarshal(v)
	if err != nil {
		return err
	}
	c.printJSON(b)
	return nil
}

func cmdLogout(c *cmdCtx, args []string) error {
	if _, err := parse(c.flags("logout"), args, 0, 0); err != nil {
		return err
	}
	s, err := c.session()
	if err != nil {
		return err
	}
	if s.token() != "" {
		cl, err := c.coreClient()
		if err != nil {
			return err
		}
		r, err := cl.SignOutWithResponse(c.ctx)
		if err := check(r, err); err != nil {
			fmt.Fprintf(c.env.Stderr, "server sign-out: %v (forgetting tokens anyway)\n", err)
		}
	}
	unlock, err := s.st.lock(context.WithoutCancel(c.ctx))
	if err != nil {
		return err
	}
	defer unlock()
	if err := os.Remove(s.st.path); err != nil && !os.IsNotExist(err) {
		return err
	}
	if !c.g.json {
		fmt.Fprintln(c.env.Stdout, "Signed out.")
	}
	return nil
}

func printUser(c *cmdCtx, u *coregen.User) {
	c.kv("id", u.ID, "name", u.DisplayName, "email", str(u.Email),
		"admin", fmt.Sprint(u.IsAdmin), "all libraries", fmt.Sprint(u.AllLibraries), "created", ms(u.CreatedAt))
}

func cmdWhoami(c *cmdCtx, args []string) error {
	_, cl, err := c.startCore(c.flags("whoami"), args, 0, 0)
	if err != nil {
		return err
	}
	r, err := cl.GetMeWithResponse(c.ctx)
	return c.emit(r, err, func() { printUser(c, r.JSON200) })
}

// coreDevice is the video API's admin view of a device in the core API's
// shape, so both lists print the same.
func coreDevice(d apigen.Device) coregen.Device {
	out := coregen.Device{
		ID: d.ID, Name: d.Name, Platform: coregen.DevicePlatform(d.Platform), AppVersion: d.AppVersion,
		CreatedAt: d.CreatedAt, LastSeenAt: d.LastSeenAt, LastIP: d.LastIP, Current: d.Current, SignedIn: d.SignedIn,
	}
	if d.SignInMethod != nil {
		m := coregen.SignInMethod(*d.SignInMethod)
		out.SignInMethod = &m
	}
	return out
}

func deviceRows(ds []coregen.Device) [][]string {
	var rows [][]string
	for _, d := range ds {
		cur := ""
		if d.Current {
			cur = "*"
		}
		in := "no"
		if d.SignedIn {
			in = "yes"
		}
		rows = append(rows, []string{d.ID, d.Name, string(d.Platform), d.AppVersion, ms(d.LastSeenAt), str(d.LastIP), in, cur})
	}
	return rows
}

var deviceHeader = []string{"ID", "NAME", "PLATFORM", "VERSION", "LAST SEEN", "IP", "SIGNED IN", "CURRENT"}

func cmdDevices(c *cmdCtx, args []string) error {
	fs := c.flags("devices")
	pg := pageFlags(fs)
	pos, cl, err := c.startCore(fs, args, 0, 2)
	if err != nil {
		return err
	}
	if len(pos) > 0 {
		if pos[0] != "revoke" || len(pos) != 2 {
			return usagef("usage: devices [revoke ID]")
		}
		r, err := cl.DeleteMyDeviceWithResponse(c.ctx, pos[1])
		return c.emit(r, err, func() { fmt.Fprintln(c.env.Stdout, "Device removed.") })
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.ListMyDevicesWithResponse(c.ctx, &coregen.ListMyDevicesParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(ds []coregen.Device) { c.table(deviceHeader, deviceRows(ds)) })
}

func cmdServer(c *cmdCtx, args []string) error {
	pos, err := parse(c.flags("server"), args, 0, 1)
	if err != nil {
		return err
	}
	if len(pos) == 1 && pos[0] != "info" {
		return usagef("usage: server [info]")
	}
	cl, err := c.anonCoreClient()
	if err != nil {
		return err
	}
	// The download settings are the video API's; the rest is the core
	// API's, which is what the --json output carries.
	vcl, err := c.anonClient()
	if err != nil {
		return err
	}
	v, err := vcl.GetServerInfoWithResponse(c.ctx)
	if err := check(v, err); err != nil {
		return err
	}
	r, err := cl.GetServerInfoWithResponse(c.ctx)
	return c.emit(r, err, func() {
		i := r.JSON200
		c.kv("name", i.Name, "version", i.Version, "api version", i.APIVersion,
			"oidc sign-in", fmt.Sprint(i.SignIn.OIDC), "email sign-in", fmt.Sprint(i.SignIn.Email),
			"passkey sign-in", fmt.Sprint(i.SignIn.Passkey), "setup required", fmt.Sprint(i.SetupRequired),
			"downloads", downloadSettingsText(v.JSON200.Downloads))
	})
}

func cmdSetup(c *cmdCtx, args []string) error {
	pos, err := parse(c.flags("setup"), args, 2, 2)
	if err != nil || pos[0] != "claim" {
		return usagef("usage: setup claim CODE")
	}
	cl, err := c.coreClient()
	if err != nil {
		return err
	}
	r, err := cl.ClaimSetupWithResponse(c.ctx, coregen.SetupClaimRequest{Code: pos[1]})
	return c.emit(r, err, func() {
		fmt.Fprintf(c.env.Stdout, "%s is now an admin.\n", r.JSON200.DisplayName)
	})
}
