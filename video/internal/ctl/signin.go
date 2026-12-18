package ctl

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
)

// Sign-in without a browser: emailed codes, passkeys and pairing.
//
// The passkey commands use passkeytest, a software authenticator for tests:
// its private key sits in a file next to the profile and it verifies nobody.
// mediavaultctl is a scripted test client and says so; a real passkey lives
// in the app, on the device's own authenticator.

// signInFailed turns a 401 from a sign-in route into an authError that says
// what failed, without the "run mediavaultctl login" hint of an expired
// session (the person is in the middle of signing in).
func signInFailed(what string, err error) error {
	var pe *ProblemError
	if errors.As(err, &pe) && pe.Status == http.StatusUnauthorized {
		return authError{fmt.Sprintf("%s: %v", what, err)}
	}
	return fmt.Errorf("%s: %w", what, err)
}

// maxCodeLine bounds what is read for a typed code.
const maxCodeLine = 256

// readCode reads one line from r: the code a person types.
func readCode(r io.Reader) (string, error) {
	line, err := bufio.NewReaderSize(io.LimitReader(r, maxCodeLine), 64).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// loginEmail signs in with an emailed code. Without code it starts (a new
// code is mailed), keeps the start's request id in memory and asks for the
// code; the id is also printed, so a code that arrives later can be
// entered with `--request-id ID --code N` (on this machine or another).
// With code it only verifies, under requestID.
func loginEmail(c *cmdCtx, st *store, base string, cl *coregen.ClientWithResponses, dev device, addr, requestID, code string) error {
	if code == "" {
		r, err := cl.StartEmailSignInWithResponse(c.ctx, coregen.EmailStartRequest{Email: addr})
		if err := check(r, err); err != nil {
			return fmt.Errorf("send a sign-in code: %w", err)
		}
		requestID = r.JSON202.RequestID
		ttl := time.Duration(r.JSON202.ExpiresInMs) * time.Millisecond
		fmt.Fprintf(c.env.Stderr, "If %s has an account on %s, a code of %d digits, valid for %s, is on its way.\n",
			addr, base, r.JSON202.CodeLength, ttl)
		fmt.Fprintf(c.env.Stderr, "Request id: %s (to enter the code later: login --email %s --request-id %s --code N)\nCode: ",
			requestID, addr, requestID)
		code, err = readCode(c.env.Stdin)
		if err != nil {
			return fmt.Errorf("read the code: %w", err)
		}
		if code == "" {
			return authError{"no code entered; once the message arrives, sign in with --request-id and --code as printed above"}
		}
	}
	// People copy codes with spaces in them.
	code = strings.ReplaceAll(code, " ", "")
	v, err := cl.VerifyEmailSignInWithResponse(c.ctx, coregen.EmailVerifyRequest{
		RequestID: requestID, Email: addr, Code: code, DeviceName: dev.name, DevicePlatform: coregen.DevicePlatformCli,
		AppVersion: dev.version, DeviceID: dev.id,
	})
	if err := check(v, err); err != nil {
		return signInFailed("email sign-in failed", err)
	}
	return c.signedIn(st, base, v.JSON200)
}

// keyFile is a profile's software passkey: the authenticator (private key
// included) and what it was registered as. It sits next to the profile,
// 0600 in the 0700 profile directory, and survives `logout`: signing in
// with it later is its point.
type keyFile struct {
	Server    string                     `json:"server"`
	PasskeyID string                     `json:"passkey_id"`
	Auth      *passkeytest.Authenticator `json:"authenticator"`
}

func (s *store) keyPath() string { return strings.TrimSuffix(s.path, ".json") + ".passkey.json" }

// loadKey returns the profile's passkey, nil if it has none.
func (s *store) loadKey() (*keyFile, error) {
	b, err := os.ReadFile(s.keyPath())
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read passkey: %w", err)
	}
	var k keyFile
	if err := json.Unmarshal(b, &k); err != nil || k.Auth == nil {
		return nil, fmt.Errorf("read passkey %s: not a mediavaultctl passkey file", s.keyPath())
	}
	return &k, nil
}

func (s *store) saveKey(k *keyFile) error {
	b, err := json.MarshalIndent(k, "", "  ")
	if err != nil {
		return fmt.Errorf("save passkey: %w", err)
	}
	if err := writeFileAtomic(s.keyPath(), b); err != nil {
		return fmt.Errorf("save passkey: %w", err)
	}
	return nil
}

// originOf is the web origin a client of base claims in WebAuthn client
// data: scheme and host, no path. The server accepts only the origin of its
// public URL, so passkeys work only with --server set to that URL.
func originOf(base string) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", usagef("server URL %q has no host", base)
	}
	return u.Scheme + "://" + u.Host, nil
}

func loginPasskey(c *cmdCtx, st *store, base string, cl *coregen.ClientWithResponses, dev device) error {
	k, err := st.loadKey()
	if err != nil {
		return err
	}
	if k == nil {
		return authError{fmt.Sprintf("profile %q holds no passkey: sign in another way and run `mediavaultctl passkey register`", c.g.profile)}
	}
	if k.Server != base {
		return authError{fmt.Sprintf("profile %q's passkey belongs to %s, not %s", c.g.profile, k.Server, base)}
	}
	r, err := cl.StartPasskeySignInWithResponse(c.ctx)
	if err := check(r, err); err != nil {
		return fmt.Errorf("start passkey sign-in: %w", err)
	}
	o := r.JSON200.Options
	if o.RpID != k.Auth.RPID {
		return authError{fmt.Sprintf("the server asks for a passkey of %q; this profile's is for %q", o.RpID, k.Auth.RPID)}
	}
	ch, err := passkeytest.Unb64(o.Challenge)
	if err != nil {
		return fmt.Errorf("start passkey sign-in: the challenge is not base64url")
	}
	as, err := k.Auth.Get(o.RpID, ch)
	if err != nil {
		return err
	}
	// The counter moved: keep it before the server sees the assertion, so
	// a later failure never makes the next assertion repeat a counter.
	if err := st.saveKey(k); err != nil {
		return err
	}
	f, err := cl.FinishPasskeySignInWithResponse(c.ctx, coregen.PasskeySignInFinishRequest{
		CeremonyID: r.JSON200.CeremonyID,
		Credential: coregen.PasskeyAssertionCredential{
			ID: passkeytest.B64(as.CredentialID), ClientDataJSON: passkeytest.B64(as.ClientDataJSON),
			AuthenticatorData: passkeytest.B64(as.AuthenticatorData), Signature: passkeytest.B64(as.Signature),
			UserHandle: passkeytest.B64(as.UserHandle),
		},
		DeviceName: dev.name, DevicePlatform: coregen.DevicePlatformCli, AppVersion: dev.version, DeviceID: dev.id,
	})
	if err := check(f, err); err != nil {
		return signInFailed("passkey sign-in failed", err)
	}
	return c.signedIn(st, base, f.JSON200)
}

func cmdPasskey(c *cmdCtx, args []string) error {
	return sub(c, "passkey", args, map[string]func(*cmdCtx, []string) error{
		"register": passkeyRegister, "list": passkeyList, "rename": passkeyRename, "remove": passkeyRemove,
	})
}

func (c *cmdCtx) passkey(p *coregen.Passkey) {
	c.kv("id", p.ID, "name", p.Name, "created", ms(p.CreatedAt), "last used", ms(derefInt(p.LastUsedAt)),
		"user verified", fmt.Sprint(p.UserVerified), "synced", fmt.Sprint(p.BackupEligible),
		"transports", strings.Join(p.Transports, ", "))
}

func derefInt(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func passkeyRegister(c *cmdCtx, args []string) error {
	fs := c.flags("passkey register")
	name := fs.String("name", "", "a label for the passkey (default: Passkey)")
	_, cl, err := c.startCore(fs, args, 0, 0)
	if err != nil {
		return err
	}
	s, err := c.session()
	if err != nil {
		return err
	}
	origin, err := originOf(s.base)
	if err != nil {
		return err
	}
	r, err := cl.StartPasskeyRegistrationWithResponse(c.ctx)
	if err := check(r, err); err != nil {
		return fmt.Errorf("start passkey registration: %w", err)
	}
	o := r.JSON200.Options
	if old, err := s.st.loadKey(); err != nil {
		return err
	} else if old != nil && old.Server == s.base {
		mine := passkeytest.B64(old.Auth.CredentialID)
		for _, d := range o.ExcludeCredentials {
			if d.ID == mine {
				return fmt.Errorf("profile %q's passkey (%s) is already registered on this account; `mediavaultctl passkey remove %s` first to replace it",
					c.g.profile, old.PasskeyID, old.PasskeyID)
			}
		}
	}
	ch, err1 := passkeytest.Unb64(o.Challenge)
	uh, err2 := passkeytest.Unb64(o.UserID)
	if err1 != nil || err2 != nil {
		return errors.New("start passkey registration: the options are not base64url")
	}
	a, err := passkeytest.New(origin)
	if err != nil {
		return err
	}
	reg, err := a.Create(o.RpID, ch, uh)
	if err != nil {
		return err
	}
	attach := "cross-platform"
	req := coregen.PasskeyRegistrationFinishRequest{
		CeremonyID: r.JSON200.CeremonyID,
		Credential: coregen.PasskeyRegistrationCredential{
			ID: passkeytest.B64(reg.CredentialID), ClientDataJSON: passkeytest.B64(reg.ClientDataJSON),
			AttestationObject: passkeytest.B64(reg.AttestationObject), Transports: &reg.Transports,
			AuthenticatorAttachment: &attach,
		},
	}
	if *name != "" {
		req.Name = name
	}
	f, err := cl.FinishPasskeyRegistrationWithResponse(c.ctx, req)
	if err := check(f, err); err != nil {
		var pe *ProblemError
		if errors.As(err, &pe) && pe.Problem.Code == "passkey_failed" {
			// Still signed in: not an authError, and not the "run
			// mediavaultctl login" hint of a 401.
			return fmt.Errorf("register the passkey: %s (a passkey works only when --server is the server's public URL; this profile uses %s)", pe, origin)
		}
		return fmt.Errorf("register the passkey: %w", err)
	}
	if err := s.st.saveKey(&keyFile{Server: s.base, PasskeyID: f.JSON201.ID, Auth: a}); err != nil {
		return fmt.Errorf("%w (the server holds passkey %s now; remove it with `mediavaultctl passkey remove %s`)", err, f.JSON201.ID, f.JSON201.ID)
	}
	if c.g.json {
		c.printJSON(f.Body)
		return nil
	}
	c.passkey(f.JSON201)
	fmt.Fprintf(c.env.Stderr, "The key is in %s: a software test authenticator, not a device's.\n", s.st.keyPath())
	return nil
}

func passkeyList(c *cmdCtx, args []string) error {
	fs := c.flags("passkey list")
	pg := pageFlags(fs)
	_, cl, err := c.startCore(fs, args, 0, 0)
	if err != nil {
		return err
	}
	mine := ""
	if s, err := c.session(); err == nil {
		if k, _ := s.st.loadKey(); k != nil && k.Server == s.base {
			mine = k.PasskeyID
		}
	}
	return listAll(c, pg, func(cur *string) (any, error) {
		return cl.ListMyPasskeysWithResponse(c.ctx, &coregen.ListMyPasskeysParams{Cursor: cur, Limit: pg.limitPtr()})
	}, func(ps []coregen.Passkey) {
		var rows [][]string
		for _, p := range ps {
			rows = append(rows, []string{p.ID, p.Name, ms(p.CreatedAt), ms(derefInt(p.LastUsedAt)), yes(p.BackupEligible, "yes"), yes(p.ID == mine, "*")})
		}
		c.table([]string{"ID", "NAME", "CREATED", "LAST USED", "SYNCED", "THIS PROFILE"}, rows)
	})
}

func passkeyRename(c *cmdCtx, args []string) error {
	pos, cl, err := c.startCore(c.flags("passkey rename"), args, 2, 2)
	if err != nil {
		return err
	}
	r, err := cl.UpdateMyPasskeyWithResponse(c.ctx, pos[0], coregen.UpdatePasskeyRequest{Name: pos[1]})
	return c.emit(r, err, func() { c.passkey(r.JSON200) })
}

func passkeyRemove(c *cmdCtx, args []string) error {
	pos, cl, err := c.startCore(c.flags("passkey remove"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.DeleteMyPasskeyWithResponse(c.ctx, pos[0])
	// The key file stays: it can no longer sign in, and the next
	// `passkey register` replaces it.
	return c.emit(r, err, func() { fmt.Fprintln(c.env.Stdout, "Passkey removed.") })
}

func cmdPair(c *cmdCtx, args []string) error {
	return sub(c, "pair", args, map[string]func(*cmdCtx, []string) error{
		"start": pairStart, "lookup": pairLookup, "approve": pairApprove, "deny": pairDeny,
	})
}

// formatUserCode shows a pairing code as XXXX-XXXX.
func formatUserCode(s string) string {
	if len(s) == 8 && !strings.Contains(s, "-") {
		return s[:4] + "-" + s[4:]
	}
	return s
}

// pairStart plays the TV: it asks for a pairing, shows the code a person
// approves elsewhere, and polls until the server answers. The device code
// is the TV's secret and is never printed.
func pairStart(c *cmdCtx, args []string) error {
	fs := c.flags("pair start")
	host, _ := os.Hostname()
	name := fs.String("device-name", host+" (mediavaultctl TV)", "device name shown in the approver's device list")
	platform := fs.String("platform", string(coregen.DevicePlatformTvos), "device platform: ios|ipados|macos|tvos|cli|other")
	timeout := fs.Duration("timeout", 0, "give up after this long (default: when the code expires)")
	if _, err := parse(fs, args, 0, 0); err != nil {
		return err
	}
	pl := coregen.DevicePlatform(*platform)
	if !pl.Valid() {
		return usagef("pair start: unknown platform %q", *platform)
	}
	st, base, cl, err := c.loginStart()
	if err != nil {
		return err
	}
	ver := Version
	r, err := cl.StartPairingWithResponse(c.ctx, coregen.PairStartRequest{DeviceName: *name, DevicePlatform: pl, AppVersion: &ver})
	if err := check(r, err); err != nil {
		return fmt.Errorf("start pairing: %w", err)
	}
	dc := r.JSON200.DeviceCode
	code := formatUserCode(r.JSON200.UserCode)
	expires := time.Duration(r.JSON200.ExpiresInMs) * time.Millisecond
	interval := max(time.Duration(r.JSON200.IntervalMs)*time.Millisecond, time.Second)
	fmt.Fprintf(c.env.Stderr, "To sign this device in, approve this code on a signed-in device:\n\n  %s\n\n"+
		"(mediavaultctl pair approve %s). It expires in %s. Waiting...\n", code, code, expires)
	wait := expires + interval
	if *timeout > 0 {
		wait = *timeout
	}
	deadline := time.After(wait)
	for {
		select {
		case <-c.ctx.Done():
			return c.ctx.Err()
		case <-deadline:
			return authError{"gave up waiting for the pairing to be approved"}
		case <-time.After(interval):
		}
		p, err := cl.PollPairingWithResponse(c.ctx, coregen.PairPollRequest{DeviceCode: dc})
		if err := check(p, err); err != nil {
			return redactError(fmt.Errorf("poll the pairing: %w", err), dc)
		}
		switch p.JSON200.Status {
		case coregen.PairingStatusPending:
		case coregen.PairingStatusApproved:
			if p.JSON200.Tokens == nil {
				return errors.New("the pairing was approved but the server sent no tokens")
			}
			return c.signedIn(st, base, p.JSON200.Tokens)
		case coregen.PairingStatusDenied:
			return authError{"the pairing was denied"}
		case coregen.PairingStatusExpired:
			return authError{"the pairing code expired; start again"}
		default:
			return fmt.Errorf("poll the pairing: unknown status %q", p.JSON200.Status)
		}
	}
}

func pairLookup(c *cmdCtx, args []string) error {
	pos, cl, err := c.startCore(c.flags("pair lookup"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.LookupPairingWithResponse(c.ctx, coregen.PairCodeRequest{UserCode: pos[0]})
	return c.emit(r, err, func() { c.pairRequest(c.env.Stdout, r.JSON200) })
}

// pairRequest prints what a pairing code would sign in. Every value is
// the server's text and goes through the output's control filter.
func (c *cmdCtx) pairRequest(w io.Writer, p *coregen.PairRequest) {
	c.kvTo(w, "device", p.DeviceName, "platform", string(p.DevicePlatform), "version", str(p.AppVersion),
		"from", p.RequestedIP, "asked", ms(p.RequestedAt), "expires", ms(p.ExpiresAt))
}

// isTerminal reports whether r is a terminal, where a person can answer a
// question: a character device other than the null device (which is what
// a script or a test run without input usually has). Standard library
// only, so a serial line counts as a terminal too.
func isTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	if err != nil || st.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err != nil || !os.SameFile(st, null)
}

// pairApprove shows what the code would sign in, warns an admin that the
// device gets an admin session, asks on a terminal unless --yes, then
// approves. Without --yes and without a terminal to ask on it refuses
// before contacting the server: it never approves silently.
func pairApprove(c *cmdCtx, args []string) error {
	fs := c.flags("pair approve")
	yes := fs.Bool("yes", false, "approve without asking (needed when standard input is not a terminal)")
	pos, cl, err := c.startCore(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if !*yes && !isTerminal(c.env.Stdin) {
		return usagef("pair approve: standard input is not a terminal, so there is no one to ask; pass --yes to approve without asking")
	}
	req := coregen.PairCodeRequest{UserCode: pos[0]}
	l, err := cl.LookupPairingWithResponse(c.ctx, req)
	if err := check(l, err); err != nil {
		return err
	}
	me, err := cl.GetMeWithResponse(c.ctx)
	if err := check(me, err); err != nil {
		return fmt.Errorf("read your account: %w", err)
	}
	fmt.Fprintln(c.env.Stderr, "This code signs in:")
	c.pairRequest(c.env.Stderr, l.JSON200)
	if me.JSON200.IsAdmin {
		fmt.Fprintln(c.env.Stderr, "Warning: you are an admin; this gives the device an admin session.")
	}
	if !*yes {
		fmt.Fprint(c.env.Stderr, "Approve? [y/N] ")
		answer, err := readCode(c.env.Stdin)
		if err != nil {
			return fmt.Errorf("read the answer: %w", err)
		}
		if a := strings.ToLower(answer); a != "y" && a != "yes" {
			return errors.New("not approved")
		}
	}
	r, err := cl.ApprovePairingWithResponse(c.ctx, req)
	return c.emit(r, err, func() { fmt.Fprintln(c.env.Stdout, "Approved: the device signs in as you, as a new device.") })
}

func pairDeny(c *cmdCtx, args []string) error {
	pos, cl, err := c.startCore(c.flags("pair deny"), args, 1, 1)
	if err != nil {
		return err
	}
	r, err := cl.DenyPairingWithResponse(c.ctx, coregen.PairCodeRequest{UserCode: pos[0]})
	return c.emit(r, err, func() { fmt.Fprintln(c.env.Stdout, "Denied.") })
}
