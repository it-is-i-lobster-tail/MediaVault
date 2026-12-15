//go:build neptone_system

package e2e

import (
	"fmt"
	"regexp"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(27, "admin_guards", serial, s27AdminGuards) }

var consoleSessionTag = regexp.MustCompile(`^[0-9a-f]{16}$`)

// s27AdminGuards: an operator (or the console) can never lock itself out
// (409 self_lockout) or remove the last operator who can recover the server
// (409 last_operator), and every audit row written through the console names
// its browser session (console_session) while API rows carry none. Serial:
// it uses console sessions, which scenario 21 signs out wholesale.
func s27AdminGuards(h *harness.H) {
	t := h.T
	op := h.Op.Get(t, "/v1/me").Want(200).M()
	opAcct, opDev := op.S("account.id"), op.S("device.id")
	if op.S("role") != "operator" || opAcct == "" || opDev == "" {
		t.Fatalf("operator /v1/me: %v", op)
	}

	h.Step("the operator cannot revoke its own device or disable its own account")
	h.Op.Delete(t, "/v1/admin/devices/"+opDev).WantProblem(409, "self_lockout")
	h.Op.Patch(t, "/v1/admin/accounts/"+opAcct, map[string]any{"disabled": true}).WantProblem(409, "self_lockout")
	h.Op.Get(t, "/v1/me").Want(200)

	h.Step("console: sign in; it cannot disable or revoke itself either")
	c := h.NewConsole("s27-console")
	c.SignIn(t, h.ConsoleSecret()).Want(200)
	cme := c.API(t, "GET", "/me").Want(200).M()
	conAcct, conDev := cme.S("account.id"), cme.S("device.id")
	// The relay refuses these itself, with a console problem body ({code},
	// no request_id; "never relayed", docs/console.md), so they are not checked as API responses.
	c.API(t, "PATCH", "/admin/accounts/"+conAcct, harness.JSON(map[string]any{"disabled": true}), harness.NoContract()).WantProblem(409, "self_lockout")
	c.API(t, "DELETE", "/admin/devices/"+conDev, harness.NoContract()).WantProblem(409, "self_lockout")
	c.API(t, "GET", "/me").Want(200)

	h.Step("last operator: the console cannot remove the only operator who can recover the server")
	others := s27OtherOperatorDevices(h, opDev)
	if len(others) > 0 {
		h.Logf("other active non-console operator devices exist (%v): last_operator refusals skipped", others)
	} else {
		c.API(t, "DELETE", "/admin/devices/"+opDev).WantProblem(409, "last_operator")
		c.API(t, "PATCH", "/admin/accounts/"+opAcct, harness.JSON(map[string]any{"disabled": true})).WantProblem(409, "last_operator")
		h.Op.Get(t, "/v1/me").Want(200)
	}

	h.Step("with a second operator bound, removing the extra one is allowed")
	acct2 := harness.Unique("s27-op")
	reg := h.Op.Post(t, "/v1/admin/devices", map[string]any{"uri": "urn:neptone:operator:" + acct2, "fingerprint": sha([]byte(acct2)), "account_id": acct2, "role": "operator"}).Want(201).M()
	dev2 := reg.S("device_id")
	// While both exist, neither is the last; the guard counts devices, not callers.
	c.API(t, "DELETE", "/admin/devices/"+dev2).Want(200)
	// Its account now has no device: disabling it leaves the original operator.
	c.API(t, "PATCH", "/admin/accounts/"+acct2, harness.JSON(map[string]any{"disabled": true})).Want(200)
	if len(others) == 0 {
		// And the original operator is the last again.
		c.API(t, "DELETE", "/admin/devices/"+opDev).WantProblem(409, "last_operator")
	}
	h.Op.Get(t, "/v1/me").Want(200)

	h.Step("audit rows written through the console carry its session tag; API rows carry none")
	listener := harness.Unique("s27")
	c.API(t, "POST", "/admin/accounts", harness.JSON(map[string]any{"id": listener, "display_name": "S27 console"})).Want(201)
	h.Op.Put(t, "/v1/admin/accounts/"+listener+"/grants", map[string]any{"libraries": []string{"books-main"}}).Want(200)
	c.API(t, "PATCH", "/admin/accounts/"+listener, harness.JSON(map[string]any{"display_name": "S27 renamed"})).Want(200)
	rows := map[string]harness.M{}
	for _, e := range auditEntries(h, t, listener, 50) {
		if _, seen := rows[e.S("operation")]; !seen {
			rows[e.S("operation")] = e
		}
	}
	created, granted := rows["account-created"], rows["replace-grants"]
	if created == nil || granted == nil {
		t.Fatalf("audit rows for %s: %v", listener, keys(rows))
	}
	tag := created.S("console_session")
	if !consoleSessionTag.MatchString(tag) || created.S("actor") != conAcct {
		t.Errorf("console-written row: actor %q console_session %q, want %s and a 16-hex tag", created.S("actor"), tag, conAcct)
	}
	if granted.S("console_session") != "" || granted.S("actor") != opAcct {
		t.Errorf("API-written row: actor %q console_session %q, want %s and empty", granted.S("actor"), granted.S("console_session"), opAcct)
	}
	var renamed harness.M
	for op, e := range rows {
		if op != "account-created" && op != "replace-grants" && e.S("console_session") != "" {
			renamed = e
		}
	}
	if renamed == nil || renamed.S("console_session") != tag {
		t.Errorf("the rename through the same console session: %v, want console_session %s", renamed, tag)
	}
	// The refusals above wrote no rows for the operator's own device.
	for _, e := range auditEntries(h, t, opDev, 50) {
		if e.S("operation") == "revoke" {
			t.Errorf("a refused revocation was audited as a revoke: %v", e)
		}
	}

	h.Step("q= finds a console session's rows by exact tag; another session has another tag")
	byTag := h.Op.Get(t, "/v1/admin/audit?q="+tag+"&limit=100").Want(200).M().Ms("entries")
	found := false
	for _, e := range byTag {
		if e.S("console_session") != tag {
			t.Errorf("q=%s returned a row of session %q: %v", tag, e.S("console_session"), e)
		}
		found = found || e.S("id") == created.S("id")
	}
	if !found {
		t.Errorf("q=%s does not return the console's account-created row", tag)
	}
	c2 := h.NewConsole("s27-console-2")
	c2.SignIn(t, h.ConsoleSecret()).Want(200)
	second := harness.Unique("s27b")
	c2.API(t, "POST", "/admin/accounts", harness.JSON(map[string]any{"id": second, "display_name": "S27 second"})).Want(201)
	var tag2 string
	for _, e := range auditEntries(h, t, second, 20) {
		if e.S("operation") == "account-created" {
			tag2 = e.S("console_session")
		}
	}
	if !consoleSessionTag.MatchString(tag2) || tag2 == tag {
		t.Errorf("second console session tag %q (first %q): want a different 16-hex tag", tag2, tag)
	}
	c.Raw(t, "POST", "/auth/signout").Want(204) // ends every console session
	h.Op.Patch(t, "/v1/admin/accounts/"+listener, map[string]any{"disabled": true}).Want(200)
	h.Op.Patch(t, "/v1/admin/accounts/"+second, map[string]any{"disabled": true}).Want(200)
}

// s27OtherOperatorDevices lists active, non-console operator devices of
// enabled accounts other than except.
func s27OtherOperatorDevices(h *harness.H, except string) []string {
	t := h.T
	disabled := map[string]bool{}
	for _, a := range h.Op.Get(t, "/v1/admin/accounts").Want(200).M().Ms("accounts") {
		disabled[a.S("id")] = a.B("disabled")
	}
	var out []string
	for _, d := range h.Op.Get(t, "/v1/admin/devices").Want(200).M().Ms("devices") {
		if d.S("role") == "operator" && d.B("active") && d.S("id") != except && !disabled[d.S("account_id")] &&
			!regexp.MustCompile(`^urn:neptone:console:`).MatchString(d.S("uri")) {
			out = append(out, fmt.Sprintf("%s(%s)", d.S("id"), d.S("uri")))
		}
	}
	return out
}
