package api

import (
	"bufio"
	"bytes"
	"context"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	apispec "github.com/it-is-i-lobster-tail/mediavault/video/api"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// principal returns the caller the gate authenticated. Its absence on a
// signed-in route would be a wiring bug; answer 401 rather than serve.
func principal(ctx context.Context) (auth.Principal, error) {
	return httpapi.RequirePrincipal(ctx)
}

// Admins browse with the same owner and share rules as everyone else.
func (s *Server) browseAccess(ctx context.Context) (access.Set, error) {
	p, err := principal(ctx)
	if err != nil {
		return access.Set{}, err
	}
	return s.d.Access.For(ctx, p.UserID, p.AccessRevision)
}

// GetHealth is the liveness probe.
func (s *Server) GetHealth(context.Context, apigen.GetHealthRequestObject) (apigen.GetHealthResponseObject, error) {
	return apigen.GetHealth200JSONResponse{Status: "ok"}, nil
}

// GetServerInfo describes the server to clients before sign-in.
func (s *Server) GetServerInfo(ctx context.Context, _ apigen.GetServerInfoRequestObject) (apigen.GetServerInfoResponseObject, error) {
	setup, err := s.core.SetupRequired(ctx)
	if err != nil {
		return nil, err
	}
	return apigen.GetServerInfo200JSONResponse{
		Name: s.d.ServerName, Version: s.d.Version, APIVersion: specVersion(),
		SignIn: apigen.SignInMethods{
			OIDC: s.d.OIDCEnabled, Email: s.d.Auth.EmailEnabled(), Passkey: s.d.Auth.PasskeysEnabled(),
		},
		SetupRequired: setup,
		Downloads:     s.downloadSettings(),
	}, nil
}

// specVersion reads info.version from the embedded spec: the first
// "  version:" line after "info:".
func specVersion() string {
	sc := bufio.NewScanner(bytes.NewReader(apispec.YAML))
	inInfo := false
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "info:":
			inInfo = true
		case inInfo && !strings.HasPrefix(line, " ") && line != "":
			return "unknown"
		case inInfo && strings.HasPrefix(line, "  version:"):
			return strings.Trim(strings.TrimSpace(strings.TrimPrefix(line, "  version:")), `'"`)
		}
	}
	return "unknown"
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
