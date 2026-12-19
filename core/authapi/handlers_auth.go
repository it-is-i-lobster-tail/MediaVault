package authapi

import (
	"context"
	"errors"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// GetServerInfo describes the server to clients before sign-in.
func (s *Server) GetServerInfo(ctx context.Context, _ coregen.GetServerInfoRequestObject) (coregen.GetServerInfoResponseObject, error) {
	setup, err := s.SetupRequired(ctx)
	if err != nil {
		return nil, err
	}
	// Through the edge, only what its policy offers; a request that came
	// through it without an entry (none passed the edge gate) is offered
	// nothing.
	via := edge.Via(ctx)
	e, _ := edge.EntryOf(ctx)
	services := []coregen.ServiceName{}
	var search coregen.ServerSearch
	for _, sv := range s.d.Services {
		if via && !e.Policy.Available(edge.Service(sv)) {
			continue
		}
		services = append(services, sv)
		at := &coregen.ServiceSearch{At: coregen.EdgeSearchAtCore}
		if via {
			switch e.Policy.SearchAt(edge.Service(sv)) {
			case edge.SearchEdge:
				u := e.ObjectURL
				at = &coregen.ServiceSearch{At: coregen.EdgeSearchAtEdge, URL: &u}
			case edge.SearchOff:
				at = &coregen.ServiceSearch{At: coregen.EdgeSearchAtOff}
			}
		}
		switch sv {
		case coregen.ServiceNameVideo:
			search.Video = at
		case coregen.ServiceNameMusic:
			search.Music = at
		case coregen.ServiceNameAudiobooks:
			search.Audiobooks = at
		case coregen.ServiceNamePodcasts:
			search.Podcasts = at
		}
	}
	return coregen.GetServerInfo200JSONResponse{
		Name: s.d.ServerName, Version: s.d.Version, APIVersion: s.apiVersion,
		SignIn: coregen.SignInMethods{
			OIDC: s.d.OIDCEnabled, Email: s.d.Auth.EmailEnabled(), Passkey: s.d.Auth.PasskeysEnabled(),
		},
		SetupRequired: setup,
		Services:      services,
		Search:        search,
	}, nil
}

// StartOIDCSignIn records a sign-in and returns the issuer URL.
func (s *Server) StartOIDCSignIn(ctx context.Context, req coregen.StartOIDCSignInRequestObject) (coregen.StartOIDCSignInResponseObject, error) {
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
	return coregen.StartOIDCSignIn200JSONResponse{AuthorizationURL: u}, nil
}

// callbackErrorPage is static: nothing from the request is reflected.
const callbackErrorPage = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Sign-in failed</title></head>
<body><h1>Sign-in failed</h1><p>This sign-in link is unknown, already used or expired. Start the sign-in again from the app.</p></body></html>
`

// OIDCCallback receives the issuer's redirect.
func (s *Server) OIDCCallback(ctx context.Context, req coregen.OIDCCallbackRequestObject) (coregen.OIDCCallbackResponseObject, error) {
	p := req.Params
	deref := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	target, err := s.d.Auth.OIDCCallback(ctx, deref(p.State), deref(p.Code), deref(p.Error))
	if target != "" {
		return coregen.OIDCCallback302Response{Headers: coregen.OIDCCallback302ResponseHeaders{Location: target}}, nil
	}
	if errors.Is(err, auth.ErrBadFlowState) {
		return coregen.OIDCCallback400TextHTMLResponse{Body: strings.NewReader(callbackErrorPage), ContentLength: int64(len(callbackErrorPage))}, nil
	}
	if err == nil {
		err = errors.New("api: oidc callback returned neither a redirect nor an error")
	}
	return nil, err
}

// ExchangeOIDCCode redeems a login code.
func (s *Server) ExchangeOIDCCode(ctx context.Context, req coregen.ExchangeOIDCCodeRequestObject) (coregen.ExchangeOIDCCodeResponseObject, error) {
	ts, err := s.d.Auth.OIDCExchange(ctx, req.Body.Code, req.Body.CodeVerifier, httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	out := s.tokenSet(ts)
	return coregen.ExchangeOIDCCode200JSONResponse(out), nil
}

// RefreshTokens rotates a session's tokens.
func (s *Server) RefreshTokens(ctx context.Context, req coregen.RefreshTokensRequestObject) (coregen.RefreshTokensResponseObject, error) {
	ts, err := s.d.Auth.Refresh(ctx, req.Body.RefreshToken, httpapi.ClientIP(ctx))
	if err != nil {
		return nil, err
	}
	out := s.tokenSet(ts)
	return coregen.RefreshTokens200JSONResponse(out), nil
}

// tokenSet is the answer to a sign-in or refresh. Everything in it was
// read in the transaction that issued the tokens: a read after the commit
// could fail and lose a sign-in that already replaced the device's session.
func (s *Server) tokenSet(ts auth.TokenSet) coregen.TokenSet {
	return coregen.TokenSet{
		AccessToken: ts.AccessToken, AccessExpiresAt: ts.AccessExpiresAt,
		RefreshToken: ts.RefreshToken, RefreshExpiresAt: ts.RefreshExpiresAt,
		ServerTime: s.now().UnixMilli(), User: toUser(ts.User), Device: toDevice(ts.Device, ts.DeviceID),
	}
}

// SignOut ends the caller's session.
func (s *Server) SignOut(ctx context.Context, _ coregen.SignOutRequestObject) (coregen.SignOutResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Auth.SignOut(ctx, p); err != nil {
		return nil, err
	}
	return coregen.SignOut204Response{}, nil
}

// GetMe returns the caller.
func (s *Server) GetMe(ctx context.Context, _ coregen.GetMeRequestObject) (coregen.GetMeResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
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
	return coregen.GetMe200JSONResponse(toUser(u)), nil
}

func (s *Server) devicePage(ctx context.Context, userID, currentDevice string, cursor *string, limit *int32) (coregen.DevicePage, error) {
	pg, err := httpapi.ParsePage(cursor, limit)
	if err != nil {
		return coregen.DevicePage{}, err
	}
	devs, err := s.d.Auth.ListDevices(ctx, userID)
	if err != nil {
		return coregen.DevicePage{}, err
	}
	items, next, err := httpapi.PageSlice("devices:"+userID, devs, func(d auth.Device) string { return d.ID }, pg)
	if err != nil {
		return coregen.DevicePage{}, err
	}
	out := coregen.DevicePage{Items: make([]coregen.Device, len(items)), NextCursor: next}
	for i, d := range items {
		out.Items[i] = toDevice(d, currentDevice)
	}
	return out, nil
}

// ListMyDevices lists the caller's devices.
func (s *Server) ListMyDevices(ctx context.Context, req coregen.ListMyDevicesRequestObject) (coregen.ListMyDevicesResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	out, err := s.devicePage(ctx, p.UserID, p.DeviceID, req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	return coregen.ListMyDevices200JSONResponse(out), nil
}

// DeleteMyDevice removes one of the caller's own devices.
func (s *Server) DeleteMyDevice(ctx context.Context, req coregen.DeleteMyDeviceRequestObject) (coregen.DeleteMyDeviceResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	// The /me route never acts with admin rights: another user's device
	// is not found here, even for an admin.
	p.IsAdmin = false
	if err := s.d.Auth.RevokeDevice(ctx, p, req.DeviceID); err != nil {
		return nil, err
	}
	return coregen.DeleteMyDevice204Response{}, nil
}

// ClaimSetup makes the caller the first admin.
func (s *Server) ClaimSetup(ctx context.Context, req coregen.ClaimSetupRequestObject) (coregen.ClaimSetupResponseObject, error) {
	p, err := httpapi.RequirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if len(req.Body.Code) > 64 {
		return nil, auth.ErrBadSetupCode
	}
	if err := s.d.Auth.ClaimAdmin(ctx, p, req.Body.Code); err != nil {
		return nil, err
	}
	s.ForgetAdminCache()
	u, err := s.d.Auth.GetUser(ctx, p.UserID)
	if err != nil {
		return nil, err
	}
	return coregen.ClaimSetup200JSONResponse(toUser(u)), nil
}
