package api

import (
	"context"
	"errors"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// principal returns the caller the gate authenticated. Its absence on a
// signed-in route would be a wiring bug; answer 401 rather than serve.
func principal(ctx context.Context) (auth.Principal, error) {
	p, ok := PrincipalFrom(ctx)
	if !ok {
		return auth.Principal{}, auth.ErrUnauthenticated
	}
	return p, nil
}

// access is the browse rule for a caller: admins browse under the same
// rule as everyone else.
func access(p auth.Principal) library.Access {
	return library.Access{UserID: p.UserID, AllLibraries: p.AllLibraries}
}

// GetHealth is the liveness probe.
func (s *Server) GetHealth(context.Context, apigen.GetHealthRequestObject) (apigen.GetHealthResponseObject, error) {
	return apigen.GetHealth200JSONResponse{Status: "ok"}, nil
}

// GetServerInfo describes the server to clients before sign-in.
func (s *Server) GetServerInfo(ctx context.Context, _ apigen.GetServerInfoRequestObject) (apigen.GetServerInfoResponseObject, error) {
	setup, err := s.setupRequired(ctx)
	if err != nil {
		return nil, err
	}
	return apigen.GetServerInfo200JSONResponse{
		Name: s.d.ServerName, Version: s.d.Version, APIVersion: s.apiVersion,
		SignIn: apigen.SignInMethods{
			OIDC: s.d.OIDCEnabled, Email: s.d.Auth.EmailEnabled(), Passkey: s.d.Auth.PasskeysEnabled(),
		},
		SetupRequired: setup,
		Downloads:     s.downloadSettings(),
	}, nil
}

// StartOIDCSignIn records a sign-in and returns the issuer URL.
func (s *Server) StartOIDCSignIn(ctx context.Context, req apigen.StartOIDCSignInRequestObject) (apigen.StartOIDCSignInResponseObject, error) {
	b := req.Body
	sp := auth.StartParams{
		RedirectURI: b.RedirectURI, State: b.State, CodeChallenge: b.CodeChallenge, CodeChallengeMethod: "S256",
		DeviceName: b.DeviceName, DevicePlatform: string(b.DevicePlatform),
	}
	if b.AppVersion != nil {
		sp.AppVersion = *b.AppVersion
	}
	if b.DeviceID != nil {
		sp.DeviceID = *b.DeviceID
	}
	u, err := s.d.Auth.OIDCStart(ctx, sp)
	if err != nil {
		return nil, err
	}
	return apigen.StartOIDCSignIn200JSONResponse{AuthorizationURL: u}, nil
}

// callbackErrorPage is static: nothing from the request is reflected.
const callbackErrorPage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Sign-in failed</title></head>
<body><h1>Sign-in failed</h1><p>This sign-in link is unknown, already used or expired. Start the sign-in again from the app.</p></body></html>
`

// OIDCCallback receives the issuer's redirect.
func (s *Server) OIDCCallback(ctx context.Context, req apigen.OIDCCallbackRequestObject) (apigen.OIDCCallbackResponseObject, error) {
	p := req.Params
	deref := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	target, err := s.d.Auth.OIDCCallback(ctx, deref(p.State), deref(p.Code), deref(p.Error))
	if target != "" {
		return apigen.OIDCCallback302Response{Headers: apigen.OIDCCallback302ResponseHeaders{Location: target}}, nil
	}
	if errors.Is(err, auth.ErrBadFlowState) {
		return apigen.OIDCCallback400TextHTMLResponse{Body: strings.NewReader(callbackErrorPage), ContentLength: int64(len(callbackErrorPage))}, nil
	}
	if err == nil {
		err = errors.New("api: oidc callback returned neither a redirect nor an error")
	}
	return nil, err
}

// ExchangeOIDCCode redeems a login code.
func (s *Server) ExchangeOIDCCode(ctx context.Context, req apigen.ExchangeOIDCCodeRequestObject) (apigen.ExchangeOIDCCodeResponseObject, error) {
	ts, err := s.d.Auth.OIDCExchange(ctx, req.Body.Code, req.Body.CodeVerifier, infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	out, err := s.tokenSet(ctx, ts)
	if err != nil {
		return nil, err
	}
	return apigen.ExchangeOIDCCode200JSONResponse(out), nil
}

// RefreshTokens rotates a session's tokens.
func (s *Server) RefreshTokens(ctx context.Context, req apigen.RefreshTokensRequestObject) (apigen.RefreshTokensResponseObject, error) {
	ts, err := s.d.Auth.Refresh(ctx, req.Body.RefreshToken, infoFrom(ctx).clientIP)
	if err != nil {
		return nil, err
	}
	out, err := s.tokenSet(ctx, ts)
	if err != nil {
		return nil, err
	}
	return apigen.RefreshTokens200JSONResponse(out), nil
}

func (s *Server) tokenSet(ctx context.Context, ts auth.TokenSet) (apigen.TokenSet, error) {
	u, err := s.d.Auth.GetUser(ctx, ts.UserID)
	if err != nil {
		return apigen.TokenSet{}, err
	}
	devs, err := s.d.Auth.ListDevices(ctx, ts.UserID)
	if err != nil {
		return apigen.TokenSet{}, err
	}
	out := apigen.TokenSet{
		AccessToken: ts.AccessToken, AccessExpiresAt: ts.AccessExpiresAt,
		RefreshToken: ts.RefreshToken, RefreshExpiresAt: ts.RefreshExpiresAt,
		ServerTime: s.now().UnixMilli(), User: toUser(u),
	}
	for _, d := range devs {
		if d.ID == ts.DeviceID {
			out.Device = toDevice(d, ts.DeviceID)
			return out, nil
		}
	}
	return apigen.TokenSet{}, errors.New("api: new session's device not found")
}

// SignOut ends the caller's session.
func (s *Server) SignOut(ctx context.Context, _ apigen.SignOutRequestObject) (apigen.SignOutResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.SignOut(ctx, p); err != nil {
		return nil, err
	}
	return apigen.SignOut204Response{}, nil
}

// GetMe returns the caller.
func (s *Server) GetMe(ctx context.Context, _ apigen.GetMeRequestObject) (apigen.GetMeResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	u, err := s.d.Auth.GetUser(ctx, p.UserID)
	if errors.Is(err, auth.ErrNotFound) {
		return nil, auth.ErrUnauthenticated // deleted while the token was in flight
	}
	if err != nil {
		return nil, err
	}
	return apigen.GetMe200JSONResponse(toUser(u)), nil
}

func (s *Server) devicePage(ctx context.Context, userID, currentDevice string, cursor *string, limit *int32) (apigen.DevicePage, error) {
	pg, err := page(cursor, limit)
	if err != nil {
		return apigen.DevicePage{}, err
	}
	devs, err := s.d.Auth.ListDevices(ctx, userID)
	if err != nil {
		return apigen.DevicePage{}, err
	}
	items, next, err := pageSlice("devices:"+userID, devs, func(d auth.Device) string { return d.ID }, pg)
	if err != nil {
		return apigen.DevicePage{}, err
	}
	out := apigen.DevicePage{Items: make([]apigen.Device, len(items)), NextCursor: next}
	for i, d := range items {
		out.Items[i] = toDevice(d, currentDevice)
	}
	return out, nil
}

// ListMyDevices lists the caller's devices.
func (s *Server) ListMyDevices(ctx context.Context, req apigen.ListMyDevicesRequestObject) (apigen.ListMyDevicesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.devicePage(ctx, p.UserID, p.DeviceID, req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	return apigen.ListMyDevices200JSONResponse(out), nil
}

// DeleteMyDevice removes one of the caller's own devices.
func (s *Server) DeleteMyDevice(ctx context.Context, req apigen.DeleteMyDeviceRequestObject) (apigen.DeleteMyDeviceResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	// The /me route never acts with admin rights: another user's device
	// is not found here, even for an admin.
	p.IsAdmin = false
	if err := s.d.Auth.RevokeDevice(ctx, p, req.DeviceID); err != nil {
		return nil, err
	}
	return apigen.DeleteMyDevice204Response{}, nil
}

// ClaimSetup makes the caller the first admin.
func (s *Server) ClaimSetup(ctx context.Context, req apigen.ClaimSetupRequestObject) (apigen.ClaimSetupResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if len(req.Body.Code) > 64 {
		return nil, auth.ErrBadSetupCode
	}
	if err := s.d.Auth.ClaimAdmin(ctx, p, req.Body.Code); err != nil {
		return nil, err
	}
	s.forgetAdminCache()
	u, err := s.d.Auth.GetUser(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	return apigen.ClaimSetup200JSONResponse(toUser(u)), nil
}
