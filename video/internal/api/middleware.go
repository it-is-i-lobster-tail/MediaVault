package api

import (
	"context"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// PrincipalFrom returns the authenticated caller, if any.
func PrincipalFrom(ctx context.Context) (auth.Principal, bool) {
	return httpapi.Principal(ctx)
}

// requiredChecked lists the operations whose required body members are
// enforced (httpapi.StrictBody): those where a missing member, decoded as
// zero, would be taken as a real value and change stored state (a position
// of 0). Elsewhere a missing member is caught by the handler's own checks
// or is harmless as its zero value (an empty refresh token is an unknown
// one, 401), and the access matrix relies on that ordering.
var requiredChecked = map[string]bool{
	"ReportProgress":  true,
	"SetItemProgress": true,
}

func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	s.host.WriteError(w, r, err)
}
