package api

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
)

// Sign-in without OIDC: email codes, passkeys and device pairing. Each
// ends in the same TokenSet as exchangeOidcCode.

func deviceParams(name string, platform apigen.DevicePlatform, appVersion, deviceID *string) auth.DeviceParams {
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
		return nil, badRequest(field + " is too long")
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(v, "="))
	if err != nil {
		return nil, badRequest(field + " is not base64url")
	}
	return b, nil
}

// StartEmailSignIn mails a sign-in code if the address has an account.
func (s *Server) StartEmailSignIn(ctx context.Context, req apigen.StartEmailSignInRequestObject) (apigen.StartEmailSignInResponseObject, error) {
	id, err := s.d.Auth.EmailStart(ctx, req.Body.Email)
	if err != nil {
		return nil, err
	}
	return apigen.StartEmailSignIn202JSONResponse{
		RequestID: id, CodeLength: auth.EmailCodeDigits, ExpiresInMs: auth.EmailCodeTTL.Milliseconds(),
	}, nil
}

// VerifyEmailSignIn signs in with an emailed code.
func (s *Server) VerifyEmailSignIn(ctx context.Context, req apigen.VerifyEmailSignInRequestObject) (apigen.VerifyEmailSignInResponseObject, error) {
	b := req.Body
	ts, err := s.d.Auth.EmailVerify(ctx, b.RequestID, b.Email, b.Code, deviceParams(b.DeviceName, b.DevicePlatform, b.AppVersion, b.DeviceID), infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	out, err := s.tokenSet(ctx, ts)
	if err != nil {
		return nil, err
	}
	return apigen.VerifyEmailSignIn200JSONResponse(out), nil
}

// StartPasskeySignIn opens a usernameless passkey ceremony.
func (s *Server) StartPasskeySignIn(ctx context.Context, _ apigen.StartPasskeySignInRequestObject) (apigen.StartPasskeySignInResponseObject, error) {
	id, o, err := s.d.Auth.PasskeySignInStart(ctx, infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	return apigen.StartPasskeySignIn200JSONResponse{CeremonyID: id, Options: apigen.PasskeyRequestOptions{
		Challenge: b64(o.Challenge), RpID: o.RPID, TimeoutMs: o.Timeout.Milliseconds(), UserVerification: o.UserVerification,
	}}, nil
}

// FinishPasskeySignIn verifies an assertion and signs in.
func (s *Server) FinishPasskeySignIn(ctx context.Context, req apigen.FinishPasskeySignInRequestObject) (apigen.FinishPasskeySignInResponseObject, error) {
	b := req.Body
	c := b.Credential
	if b.CeremonyID == "" {
		return nil, badRequest("ceremony_id is required")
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
	ts, err := s.d.Auth.PasskeySignInFinish(ctx, b.CeremonyID, r, deviceParams(b.DeviceName, b.DevicePlatform, b.AppVersion, b.DeviceID), infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	out, err := s.tokenSet(ctx, ts)
	if err != nil {
		return nil, err
	}
	return apigen.FinishPasskeySignIn200JSONResponse(out), nil
}

// StartPasskeyRegistration opens a registration ceremony for the caller.
func (s *Server) StartPasskeyRegistration(ctx context.Context, _ apigen.StartPasskeyRegistrationRequestObject) (apigen.StartPasskeyRegistrationResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	id, o, err := s.d.Auth.PasskeyRegisterStart(ctx, p)
	if err != nil {
		return nil, err
	}
	ex := make([]apigen.PasskeyDescriptor, len(o.Exclude))
	for i, d := range o.Exclude {
		ex[i] = apigen.PasskeyDescriptor{ID: b64(d.ID), Transports: nonNil(d.Transports)}
	}
	return apigen.StartPasskeyRegistration200JSONResponse{CeremonyID: id, Options: apigen.PasskeyCreationOptions{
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
func (s *Server) FinishPasskeyRegistration(ctx context.Context, req apigen.FinishPasskeyRegistrationRequestObject) (apigen.FinishPasskeyRegistrationResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	b := req.Body
	c := b.Credential
	if b.CeremonyID == "" {
		return nil, badRequest("ceremony_id is required")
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
			return nil, badRequest("credential.transports has too many entries")
		}
		for _, t := range *c.Transports {
			if len(t) == 0 || len(t) > 32 || strings.ContainsAny(t, ", ") {
				return nil, badRequest("credential.transports has an invalid entry")
			}
		}
		r.Transports = *c.Transports
	}
	if c.AuthenticatorAttachment != nil {
		switch *c.AuthenticatorAttachment {
		case "platform", "cross-platform", "":
			r.Attachment = *c.AuthenticatorAttachment
		default:
			return nil, badRequest("credential.authenticator_attachment must be platform or cross-platform")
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
	return apigen.FinishPasskeyRegistration201JSONResponse(toPasskey(pk)), nil
}

func toPasskey(p auth.Passkey) apigen.Passkey {
	out := apigen.Passkey{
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
func (s *Server) ListMyPasskeys(ctx context.Context, req apigen.ListMyPasskeysRequestObject) (apigen.ListMyPasskeysResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	all, err := s.d.Auth.ListPasskeys(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	items, next, err := pageSlice("passkeys:"+p.UserID, all, func(k auth.Passkey) string { return k.ID }, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.ListMyPasskeys200JSONResponse{Items: make([]apigen.Passkey, len(items)), NextCursor: next}
	for i, k := range items {
		out.Items[i] = toPasskey(k)
	}
	return out, nil
}

// UpdateMyPasskey renames one of the caller's passkeys.
func (s *Server) UpdateMyPasskey(ctx context.Context, req apigen.UpdateMyPasskeyRequestObject) (apigen.UpdateMyPasskeyResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Body.Name) == "" {
		return nil, badRequest("name is required")
	}
	pk, err := s.d.Auth.RenamePasskey(ctx, p.UserID, req.PasskeyID, req.Body.Name)
	if err != nil {
		return nil, err
	}
	return apigen.UpdateMyPasskey200JSONResponse(toPasskey(pk)), nil
}

// DeleteMyPasskey removes one of the caller's passkeys.
func (s *Server) DeleteMyPasskey(ctx context.Context, req apigen.DeleteMyPasskeyRequestObject) (apigen.DeleteMyPasskeyResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.DeletePasskey(ctx, p.UserID, req.PasskeyID); err != nil {
		return nil, err
	}
	return apigen.DeleteMyPasskey204Response{}, nil
}

// StartPairing opens a pairing for a device without a keyboard.
func (s *Server) StartPairing(ctx context.Context, req apigen.StartPairingRequestObject) (apigen.StartPairingResponseObject, error) {
	b := req.Body
	st, err := s.d.Auth.PairStart(ctx, deviceParams(b.DeviceName, b.DevicePlatform, b.AppVersion, nil), infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	return apigen.StartPairing200JSONResponse{
		DeviceCode: st.DeviceCode, UserCode: st.UserCode,
		ExpiresInMs: st.ExpiresIn.Milliseconds(), IntervalMs: st.Interval.Milliseconds(),
	}, nil
}

// PollPairing answers the pairing device's poll.
func (s *Server) PollPairing(ctx context.Context, req apigen.PollPairingRequestObject) (apigen.PollPairingResponseObject, error) {
	r, err := s.d.Auth.PairPoll(ctx, req.Body.DeviceCode, infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	out := apigen.PollPairing200JSONResponse{Status: apigen.PairingStatus(r.Status)}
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
func (s *Server) LookupPairing(ctx context.Context, req apigen.LookupPairingRequestObject) (apigen.LookupPairingResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	r, err := s.d.Auth.PairLookup(ctx, p, req.Body.UserCode, infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	out := apigen.LookupPairing200JSONResponse{
		DeviceName: r.DeviceName, DevicePlatform: apigen.DevicePlatform(r.DevicePlatform),
		RequestedIP: r.RequestedIP, RequestedAt: r.RequestedAt, ExpiresAt: r.ExpiresAt,
	}
	if r.AppVersion != "" {
		v := r.AppVersion
		out.AppVersion = &v
	}
	return out, nil
}

// ApprovePairing approves a pairing for the caller.
func (s *Server) ApprovePairing(ctx context.Context, req apigen.ApprovePairingRequestObject) (apigen.ApprovePairingResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.PairDecide(ctx, p, req.Body.UserCode, true, infoFrom(ctx).clientIP); err != nil {
		return nil, err
	}
	return apigen.ApprovePairing204Response{}, nil
}

// DenyPairing denies a pairing.
func (s *Server) DenyPairing(ctx context.Context, req apigen.DenyPairingRequestObject) (apigen.DenyPairingResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.PairDecide(ctx, p, req.Body.UserCode, false, infoFrom(ctx).clientIP); err != nil {
		return nil, err
	}
	return apigen.DenyPairing204Response{}, nil
}

// serveAASA answers /.well-known/apple-app-site-association: the apps
// allowed to use this server's passkeys (webcredentials), or 404 when none
// are configured. Registered by hand outside /api/v1 (Apple fetches it at
// that exact path, without redirects) as a public route.
func (s *Server) serveAASA(w http.ResponseWriter, r *http.Request) {
	if s.aasa == nil {
		writeProblem(w, infoFrom(r.Context()).id, errNotFound)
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
