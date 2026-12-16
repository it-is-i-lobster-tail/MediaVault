package api_test

import (
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// S3: a session signed in by pairing cannot approve a pairing (403
// paired_session_cannot_approve); lookup says where the request came
// from; the device list says how each device signed in.
func TestP6PairingOverHTTP(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.emailUser("a@example.com")
	a := e.emailLogin("a@example.com", "phone")
	start := func() coregen.PairStartResponse {
		var st coregen.PairStartResponse
		e.mustJSON(e.do("POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "TV", "device_platform": "tvos"}), 200, &st)
		return st
	}
	st := start()
	var look coregen.PairRequest
	e.mustJSON(e.do("POST", "/core/v1/auth/pair/lookup", a.AccessToken, map[string]any{"user_code": st.UserCode}), 200, &look)
	if look.RequestedIP == "" || look.RequestedAt == 0 {
		t.Fatalf("lookup %+v", look)
	}
	if r := e.do("POST", "/core/v1/auth/pair/approve", a.AccessToken, map[string]any{"user_code": st.UserCode}); r.status != 204 {
		t.Fatalf("approve: %d %s", r.status, r.body)
	}
	var pr coregen.PairPollResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/pair/poll", "", map[string]any{"device_code": st.DeviceCode}), 200, &pr)
	if pr.Tokens == nil {
		t.Fatalf("poll %+v", pr)
	}
	tv := pr.Tokens.AccessToken
	st2 := start()
	e.problem(e.do("POST", "/core/v1/auth/pair/approve", tv, map[string]any{"user_code": st2.UserCode}), 403, "paired_session_cannot_approve")
	// R4: nor register a passkey (which would be a sign-in that may
	// approve); the approver's own session still may.
	e.problem(e.do("POST", "/core/v1/auth/passkeys/register/start", tv, nil), 403, "paired_session_cannot_register")
	var regStart coregen.PasskeyRegistrationStartResponse
	e.mustJSON(e.do("POST", "/core/v1/auth/passkeys/register/start", a.AccessToken, nil), 200, &regStart)
	e.problem(e.do("POST", "/core/v1/auth/passkeys/register/finish", tv, map[string]any{
		"ceremony_id": regStart.CeremonyID,
		"credential":  map[string]any{"id": "AA", "client_data_json": "AA", "attestation_object": "AA"},
	}), 403, "paired_session_cannot_register")
	if r := e.do("POST", "/core/v1/auth/pair/deny", tv, map[string]any{"user_code": st2.UserCode}); r.status != 204 {
		t.Fatalf("deny by a paired session: %d %s", r.status, r.body)
	}
	var devs apigen.DevicePage
	e.mustJSON(e.do("GET", "/core/v1/me/devices", a.AccessToken, nil), 200, &devs)
	got := map[string]string{}
	for _, d := range devs.Items {
		if d.SignInMethod != nil {
			got[d.Name] = string(*d.SignInMethod)
		}
	}
	if got["TV"] != "pairing" || got["phone"] != "email" {
		t.Fatalf("device methods %v", got)
	}
}

// S1: an admin cannot give an OIDC-linked user a sign-in email.
func TestP6AdminEmailOnOIDCUser(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, _, admin := e.personas()
	r := e.do("POST", "/api/v1/admin/users", admin.AccessToken, map[string]any{"display_name": "Z", "email": "z@example.com", "oidc_subject": "sub-z"})
	e.problem(r, 409, "email_oidc_linked")
}
