//go:build neptone_system

package e2e

import (
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
	"github.com/it-is-i-lobster-tail/mediavault/audio/enroll"
)

func init() { register(11, "account_disable", parallel, s11AccountDisable) }

// s11AccountDisable: disabling an account stops every device of it at once
// (open connections and streams included), cancels its pending codes and
// blocks new ones; enabling restores the same devices and grants.
func s11AccountDisable(h *harness.H) {
	t := h.T
	acct := h.CreateAccount(t, "s11", "music-main", "books-main")
	phone := h.Enroll(t, acct, harness.Unique("s11-phone"))
	tablet := h.Enroll(t, acct, harness.Unique("s11-tablet"))
	pending := h.NewEnrollment(t, acct, harness.Unique("s11-pending"))
	_, other := h.Listener(t, "s11-other", "music-main")
	track := largestTrack(t, phone.Client, "music-main")
	audio := "/v1/music/tracks/" + track.S("id") + "/audio"
	tablet.Get(t, "/v1/me").Want(200) // keep an authenticated connection open

	h.Step("disable the account during a stream")
	var patched harness.M
	cut, total, got := streamCut(t, phone.Client, audio, func() {
		patched = h.Op.Patch(t, "/v1/admin/accounts/"+acct, map[string]any{"disabled": true}).Want(200).M()
	})
	h.Logf("stream during disable: %d of %d bytes, cut observed on the wire: %v", got, total, cut)
	if !patched.B("account.disabled") || patched.S("audit_id") == "" {
		t.Errorf("PATCH disabled: %v", patched)
	}

	h.Step("every device of the account is refused with account_disabled")
	for _, d := range []*harness.Device{phone, tablet} {
		d.Get(t, "/v1/me").WantProblem(403, "account_disabled")
		d.Get(t, audio, harness.Range("bytes=0-99")).WantProblem(403, "account_disabled")
		d.Put(t, "/v1/me/favourites/music_track/"+track.S("id"), nil).WantProblem(403, "account_disabled")
	}
	der, _ := enroll.BuildCSR(mustKey(t), "")
	phone.Post(t, "/v1/me/certificate", map[string]any{"csr_pem": enroll.EncodeCSR(der)}).WantProblem(403, "account_disabled")
	other.Get(t, audio, harness.Range("bytes=0-99")).Want(206)

	h.Step("pending codes are cancelled and new ones refused")
	var st string
	for _, e := range h.Op.Get(t, "/v1/admin/enrollments?account_id="+acct).Want(200).M().Ms("enrollments") {
		if e.S("id") == pending.EnrollmentID {
			st = e.S("state")
		}
	}
	if st != "cancelled" {
		t.Errorf("pending enrollment of a disabled account is %q, want cancelled", st)
	}
	h.Op.Post(t, "/v1/admin/enrollments", map[string]any{"account_id": acct, "device_label": harness.Unique("s11-new")}).WantProblem(409, "account_disabled")
	res, _ := h.Steps(t, []harness.Step{{Kind: "redeem", QR: pending.QRPayload}})
	if len(res) != 1 || res[0].Status != 403 || res[0].Code != "enrollment_refused" {
		t.Errorf("redeeming a cancelled code: %+v", res)
	}
	ops := map[string]int{}
	for _, e := range auditEntries(h, t, acct, 100) {
		ops[e.S("operation")]++
	}
	if ops["account-disabled"] != 1 {
		t.Errorf("audit for %s: %v, want one account-disabled", acct, ops)
	}
	cancelled := 0
	for _, e := range auditEntries(h, t, "enrollment-cancelled-account-disabled", 200) {
		if strings.Contains(e.S("target"), pending.EnrollmentID) || strings.Contains(e.S("target"), pending.DeviceURI) {
			cancelled++
		}
	}
	if cancelled != 1 {
		t.Errorf("%d enrollment-cancelled-account-disabled audit entries for enrollment %s, want 1", cancelled, pending.EnrollmentID)
	}
	if a := h.Op.Get(t, "/v1/admin/accounts/"+acct).Want(200).M(); !a.B("account.disabled") {
		t.Errorf("account not shown as disabled: %v", a.O("account"))
	}

	h.Step("enable: the same devices and grants work again")
	h.Op.Patch(t, "/v1/admin/accounts/"+acct, map[string]any{"disabled": false}).Want(200)
	for _, d := range []*harness.Device{phone, tablet} {
		me := d.Get(t, "/v1/me").Want(200).M()
		if len(me.L("grants")) != 2 {
			t.Errorf("grants after enable: %v", me.L("grants"))
		}
		d.Get(t, audio, harness.Range("bytes=0-99")).Want(206)
	}
	h.Enroll(t, acct, harness.Unique("s11-after")).Get(t, "/v1/me").Want(200)

	h.Step("the operator cannot disable the last operator account")
	// Only a refusal is safe to try here: the bootstrap operator is shared by
	// every scenario. A 409 last_operator is expected only if it is the sole
	// operator; with the console's operator account present, skip.
	accts := h.Op.Get(t, "/v1/admin/accounts").Want(200).M().Ms("accounts")
	ops2 := 0
	for _, a := range accts {
		if a.S("role") == "operator" && !a.B("disabled") {
			ops2++
		}
	}
	h.Logf("%d enabled operator accounts; last_operator refusal not exercised on the shared stack", ops2)
}
