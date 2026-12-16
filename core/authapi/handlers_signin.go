package authapi

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey"
)

// Sign-in without OIDC: email codes, passkeys and device pairing. Each
// ends in the same TokenSet as exchangeOidcCode.

func deviceParams(name string, platform coregen.DevicePlatform, appVersion, deviceID *string) auth.DeviceParams {
	d := auth.DeviceParams{Name: name, Platform: string(platform)}
	if appVersion != nil {
		d.AppVersion = *appVersion
	}
	if deviceID != nil {
		d.DeviceID = *deviceID
	}
	return d
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// unb64 decodes a base64url field of a WebAuthn payload (padding
// tolerated, since some platform APIs add it). A field that does not
// decode is a 400 naming it.
func unb64(field, v string, maxLen int) ([]byte, error) {
	if len(v) > maxLen*4/3+4 {
		return nil, httpapi.BadRequest(field + " is too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "="))
	if err != nil {
		return nil, httpapi.BadRequest(field + " is not base64url")
	}
	return b, nil
}

// StartEmailSignIn mails a sign-in code if the address has an account.
func (s *Server) StartEmailSignIn(ctx context.Context, req coregen.StartEmailSignInRequestObject) (coregen.StartEmailSignInResponseObject, error) {
	id, err := s.d.Auth.EmailStart(ctx, req.Body.Email)
	if err != nil {
		return nil, err
	}
	return coregen.StartEmailSignIn202JSONResponse{
		RequestID: id, CodeLength: auth.EmailCodeDigits, ExpiresInMs: auth.EmailCodeTTL.Milliseconds(),
	}, nil
}

// VerifyEmailSignIn signs in with an emailed code.
func (s *Server) VerifyEmailSignIn(ctx context.Context, req coregen.VerifyEmailSignInRequestObject) (coregen.VerifyEmailSignInResponseObject, error) {
	b := req.Body
	ts, err := s.d.Auth.EmailVerify(ctx, b.RequestID, b.Email, b.Code, deviceParams(b.DeviceName, b.DevicePlatform, b.AppVersion, b.DeviceID), httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	out, err := s.tokenSet(ctx, ts)
	if err != nil {
		return nil, err
	}
	return coregen.VerifyEmailSignIn200JSONResponse(out), nil
}

// StartPasskeySignIn opens a usernameless passkey ceremony.
func (s *Server) StartPasskeySignIn(ctx context.Context, _ coregen.StartPasskeySignInRequestObject) (coregen.StartPasskeySignInResponseObject, error) {
	id, o, err := s.d.Auth.PasskeySignInStart(ctx, httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	return coregen.StartPasskeySignIn200JSONResponse{CeremonyID: id, Options: coregen.PasskeyRequestOptions{
		Challenge: b64(o.Challenge), RpID: o.RPID, TimeoutMs: o.Timeout.Milliseconds(), UserVerification: o.UserVerification,
	}}, nil
}

// FinishPasskeySignIn verifies an assertion and signs in.
func (s *Server) FinishPasskeySignIn(ctx context.Context, req coregen.FinishPasskeySignInRequestObject) (coregen.FinishPasskeySignInResponseObject, error) {
	b := req.Body
	c := b.Credential
	if b.CeremonyID == "" {
		return nil, httpapi.BadRequest("ceremony_id is required")
	}
	var (
		r   passkey.AssertionResponse
		err error
	)
	if r.CredentialID, err = unb64("credential.id", c.ID, 1024); err != nil {
		return nil, err
	}
	if r.ClientDataJSON, err = unb64("credential.client_data_json", c.ClientDataJSON, 8192); err != nil {
		return nil, err
	}
	if r.AuthenticatorData, err = unb64("credential.authenticator_data", c.AuthenticatorData, 8192); err != nil {
		return nil, err
	}
	if r.Signature, err = unb64("credential.signature", c.Signature, 1024); err != nil {
		return nil, err
	}
	if r.UserHandle, err = unb64("credential.user_handle", c.UserHandle, 128); err != nil {
		return nil, err
	}
	ts, err := s.d.Auth.PasskeySignInFinish(ctx, b.CeremonyID, r, deviceParams(b.DeviceName, b.DevicePlatform, b.AppVersion, b.DeviceID), httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	out, err := s.tokenSet(ctx, ts)
	if err != nil {
		return nil, err
	}
	return coregen.FinishPasskeySignIn200JSONResponse(out), nil
}

// StartPasskeyRegistration opens a registration ceremony for the caller.
func (s *Server) StartPasskeyRegistration(ctx context.Context, _ coregen.StartPasskeyRegistrationRequestObject) (coregen.StartPasskeyRegistrationResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	id, o, err := s.d.Auth.PasskeyRegisterStart(ctx, p)
	if err != nil {
		return nil, err
	}
	ex := make([]coregen.PasskeyDescriptor, len(o.Exclude))
	for i, d := range o.Exclude {
		ex[i] = coregen.PasskeyDescriptor{ID: b64(d.ID), Transports: nonNil(d.Transports)}
	}
	return coregen.StartPasskeyRegistration200JSONResponse{CeremonyID: id, Options: coregen.PasskeyCreationOptions{
		Challenge: b64(o.Challenge), RpID: o.RPID, RpName: o.RPName, UserID: b64(o.UserHandle),
		UserName: o.UserName, UserDisplayName: o.UserDisplayName, Algorithms: o.Algorithms,
		TimeoutMs: o.Timeout.Milliseconds(), ExcludeCredentials: ex, ResidentKey: o.ResidentKey,
		UserVerification: o.UserVerification, Attestation: o.Attestation,
	}}, nil
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// FinishPasskeyRegistration stores the caller's new passkey.
func (s *Server) FinishPasskeyRegistration(ctx context.Context, req coregen.FinishPasskeyRegistrationRequestObject) (coregen.FinishPasskeyRegistrationResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	b := req.Body
	c := b.Credential
	if b.CeremonyID == "" {
		return nil, httpapi.BadRequest("ceremony_id is required")
	}
	var r passkey.RegistrationResponse
	if r.CredentialID, err = unb64("credential.id", c.ID, 1024); err != nil {
		return nil, err
	}
	if r.ClientDataJSON, err = unb64("credential.client_data_json", c.ClientDataJSON, 8192); err != nil {
		return nil, err
	}
	if r.AttestationObject, err = unb64("credential.attestation_object", c.AttestationObject, 64<<10); err != nil {
		return nil, err
	}
	if c.Transports != nil {
		if len(*c.Transports) > 8 {
			return nil, httpapi.BadRequest("credential.transports has too many entries")
		}
		for _, t := range *c.Transports {
			if len(t) == 0 || len(t) > 32 || strings.ContainsAny(t, ", ") {
				return nil, httpapi.BadRequest("credential.transports has an invalid entry")
			}
		}
		r.Transports = *c.Transports
	}
	if c.AuthenticatorAttachment != nil {
		switch *c.AuthenticatorAttachment {
		case "platform", "cross-platform", "":
			r.Attachment = *c.AuthenticatorAttachment
		default:
			return nil, httpapi.BadRequest("credential.authenticator_attachment must be platform or cross-platform")
		}
	}
	name := ""
	if b.Name != nil {
		name = *b.Name
	}
	pk, err := s.d.Auth.PasskeyRegisterFinish(ctx, p, b.CeremonyID, name, r)
	if err != nil {
		return nil, err
	}
	return coregen.FinishPasskeyRegistration201JSONResponse(toPasskey(pk)), nil
}

func toPasskey(p auth.Passkey) coregen.Passkey {
	out := coregen.Passkey{
		ID: p.ID, Name: p.Name, CreatedAt: p.CreatedAt, UserVerified: p.UserVerified,
		BackupEligible: p.BackupEligible, BackupState: p.BackupState, Transports: nonNil(p.Transports),
	}
	if p.LastUsedAt != 0 {
		v := p.LastUsedAt
		out.LastUsedAt = &v
	}
	return out
}

// ListMyPasskeys lists the caller's passkeys.
func (s *Server) ListMyPasskeys(ctx context.Context, req coregen.ListMyPasskeysRequestObject) (coregen.ListMyPasskeysResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := httpapi.ParsePage(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	all, err := s.d.Auth.ListPasskeys(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	items, next, err := httpapi.PageSlice("passkeys:"+p.UserID, all, func(k auth.Passkey) string { return k.ID }, pg)
	if err != nil {
		return nil, err
	}
	out := coregen.ListMyPasskeys200JSONResponse{Items: make([]coregen.Passkey, len(items)), NextCursor: next}
	for i, k := range items {
		out.Items[i] = toPasskey(k)
	}
	return out, nil
}

// UpdateMyPasskey renames one of the caller's passkeys.
func (s *Server) UpdateMyPasskey(ctx context.Context, req coregen.UpdateMyPasskeyRequestObject) (coregen.UpdateMyPasskeyResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Body.Name) == "" {
		return nil, httpapi.BadRequest("name is required")
	}
	pk, err := s.d.Auth.RenamePasskey(ctx, p.UserID, req.PasskeyID, req.Body.Name)
	if err != nil {
		return nil, err
	}
	return coregen.UpdateMyPasskey200JSONResponse(toPasskey(pk)), nil
}

// DeleteMyPasskey removes one of the caller's passkeys.
func (s *Server) DeleteMyPasskey(ctx context.Context, req coregen.DeleteMyPasskeyRequestObject) (coregen.DeleteMyPasskeyResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.DeletePasskey(ctx, p.UserID, req.PasskeyID); err != nil {
		return nil, err
	}
	return coregen.DeleteMyPasskey204Response{}, nil
}

// StartPairing opens a pairing for a device without a keyboard.
func (s *Server) StartPairing(ctx context.Context, req coregen.StartPairingRequestObject) (coregen.StartPairingResponseObject, error) {
	b := req.Body
	st, err := s.d.Auth.PairStart(ctx, deviceParams(b.DeviceName, b.DevicePlatform, b.AppVersion, nil), httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	return coregen.StartPairing200JSONResponse{
		DeviceCode: st.DeviceCode, UserCode: st.UserCode,
		ExpiresInMs: st.ExpiresIn.Milliseconds(), IntervalMs: st.Interval.Milliseconds(),
	}, nil
}

// PollPairing answers the pairing device's poll.
func (s *Server) PollPairing(ctx context.Context, req coregen.PollPairingRequestObject) (coregen.PollPairingResponseObject, error) {
	r, err := s.d.Auth.PairPoll(ctx, req.Body.DeviceCode, httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	out := coregen.PollPairing200JSONResponse{Status: coregen.PairingStatus(r.Status)}
	if r.Status == auth.PairApproved {
		ts, err := s.tokenSet(ctx, r.Tokens)
		if err != nil {
			return nil, err
		}
		out.Tokens = &ts
	}
	return out, nil
}

// LookupPairing shows the caller what a pairing code would sign in.
func (s *Server) LookupPairing(ctx context.Context, req coregen.LookupPairingRequestObject) (coregen.LookupPairingResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.d.Auth.PairLookup(ctx, p, req.Body.UserCode, httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	out := coregen.LookupPairing200JSONResponse{
		DeviceName: r.DeviceName, DevicePlatform: coregen.DevicePlatform(r.DevicePlatform),
		RequestedIP: r.RequestedIP, RequestedAt: r.RequestedAt, ExpiresAt: r.ExpiresAt,
	}
	if r.AppVersion != "" {
		v := r.AppVersion
		out.AppVersion = &v
	}
	return out, nil
}

// ApprovePairing approves a pairing for the caller.
func (s *Server) ApprovePairing(ctx context.Context, req coregen.ApprovePairingRequestObject) (coregen.ApprovePairingResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.PairDecide(ctx, p, req.Body.UserCode, true, httpapi.ClientIP(ctx)); err != nil {
		return nil, err
	}
	return coregen.ApprovePairing204Response{}, nil
}

// DenyPairing denies a pairing.
func (s *Server) DenyPairing(ctx context.Context, req coregen.DenyPairingRequestObject) (coregen.DenyPairingResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.PairDecide(ctx, p, req.Body.UserCode, false, httpapi.ClientIP(ctx)); err != nil {
		return nil, err
	}
	return coregen.DenyPairing204Response{}, nil
}

// serveAASA answers /.well-known/apple-app-site-association: the apps
// allowed to use this server's passkeys (webcredentials), or 404 when none
// are configured. Registered by hand outside /api/v1 (Apple fetches it at
// that exact path, without redirects) as a public route.
func (s *Server) serveAASA(w http.ResponseWriter, r *http.Request) {
	if s.aasa == nil {
		httpapi.WriteProblem(w, httpapi.RequestID(r.Context()), httpapi.ErrNotFound)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(s.aasa)
	}
}
