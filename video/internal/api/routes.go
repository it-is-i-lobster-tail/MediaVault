package api

import (
	"context"
	"net/http"

	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// BaseURL is where the video API is mounted.
const BaseURL = "/api/v1"

// Class is who may call a route (httpapi's classes).
type Class = httpapi.Class

// RouteTable maps each ServeMux pattern to its class.
type RouteTable = httpapi.RouteTable

// Route classes.
const (
	ClassUnknown = httpapi.ClassUnknown
	ClassPublic  = httpapi.ClassPublic
	ClassUser    = httpapi.ClassUser
	ClassAdmin   = httpapi.ClassAdmin
	ClassSigned  = httpapi.ClassSigned
)

// scopeClass is the route class the generated wrapper marked on ctx.
func scopeClass(ctx context.Context) Class {
	if ctx.Value(apigen.AdminAuthScopes) != nil {
		return ClassAdmin
	}
	if ctx.Value(apigen.BearerAuthScopes) != nil {
		return ClassUser
	}
	return ClassPublic
}

// videoAPI is the generated video API for the host; strict is nil only
// while the host probes the routes.
func videoAPI(strict apigen.ServerInterface) httpapi.API {
	return httpapi.API{
		Register: func(router httpapi.Router, mw func(http.Handler) http.Handler, onError httpapi.ErrorHandler, probing bool) {
			si := strict
			if probing {
				si = nil
			}
			o := apigen.StdHTTPServerOptions{BaseURL: BaseURL, BaseRouter: router, ErrorHandlerFunc: onError}
			if mw != nil {
				o.Middlewares = []apigen.MiddlewareFunc{apigen.MiddlewareFunc(mw)}
			}
			apigen.HandlerWithOptions(si, o)
		},
		Scope: scopeClass,
	}
}

// BuildRouteTable derives every video route's class from the generated
// code (httpapi.BuildRouteTable).
func BuildRouteTable() (RouteTable, error) {
	return httpapi.BuildRouteTable(videoAPI(nil))
}
