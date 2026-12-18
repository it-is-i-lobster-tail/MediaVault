package authapi

import (
	"bufio"
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"

	coreapi "github.com/it-is-i-lobster-tail/mediavault/core/api"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// specRoutes reads core.yaml with a deliberately simple line parser,
// independent of the generated code: "METHOD /core/v1/path" -> class.
// Operations tagged edge live on another origin and are left out; they
// are returned apart, with their classes.
func specRoutes(t *testing.T) (map[string]httpapi.Class, map[string]httpapi.Class) {
	t.Helper()
	out := map[string]httpapi.Class{}
	edge := map[string]httpapi.Class{}
	var inPaths, inSecurity bool
	var path, op string
	sc := bufio.NewScanner(bytes.NewReader(coreapi.YAML))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "paths:":
			inPaths = true
			continue
		case inPaths && line != "" && !strings.HasPrefix(line, " "):
			inPaths = false
		}
		if !inPaths {
			continue
		}
		trim := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		switch {
		case indent == 2 && strings.HasSuffix(trim, ":"):
			path, op, inSecurity = strings.TrimSuffix(trim, ":"), "", false
		case indent == 4 && strings.HasSuffix(trim, ":"):
			inSecurity = false
			switch m := strings.TrimSuffix(trim, ":"); m {
			case "get", "post", "put", "patch", "delete":
				op = strings.ToUpper(m) + " " + BaseURL + path
				out[op] = httpapi.ClassUser // the global default
			default:
				op = ""
			}
		case op != "" && indent == 6:
			inSecurity = false
			switch trim {
			case "security: []":
				out[op] = httpapi.ClassPublic
			case "security:":
				inSecurity = true
			case "tags: [edge]":
				edge[op] = 0
			}
		case op != "" && inSecurity && indent == 8:
			switch trim {
			case "- adminAuth: []":
				out[op] = httpapi.ClassAdmin
			case "- bearerAuth: []":
				out[op] = httpapi.ClassUser
			default:
				t.Fatalf("%s: unexpected security entry %q", op, trim)
			}
		}
	}
	for op := range edge {
		edge[op] = out[op]
		delete(out, op)
	}
	if len(out) < 20 {
		t.Fatalf("parsed only %d operations from the spec", len(out))
	}
	return out, edge
}

// TestRouteTableMatchesSpec fails if any generated route is unclassified or
// its class differs from what the spec says.
func TestRouteTableMatchesSpec(t *testing.T) {
	table, err := httpapi.BuildRouteTable(httpapi.API{
		Register: func(router httpapi.Router, mw func(http.Handler) http.Handler, onError httpapi.ErrorHandler, _ bool) {
			coregen.HandlerWithOptions(nil, coregen.StdHTTPServerOptions{
				BaseURL: BaseURL, BaseRouter: router, ErrorHandlerFunc: onError,
				Middlewares: []coregen.MiddlewareFunc{coregen.MiddlewareFunc(mw)},
			})
		},
		Scope: Scope,
	})
	if err != nil {
		t.Fatal(err)
	}
	spec, edge := specRoutes(t)
	if len(edge) != 2 {
		t.Errorf("edge operations: %v", edge)
	}
	for op, c := range edge {
		if c != httpapi.ClassPublic {
			t.Errorf("%s: an edge operation's credential is its ticket or pass, so it must be security: []", op)
		}
	}
	for pat, c := range spec {
		if strings.Contains(pat, "/admin/") && c != httpapi.ClassAdmin {
			t.Errorf("%s: an admin route must use adminAuth, not %v", pat, c)
		}
	}
	for pat, c := range table {
		if sc, ok := spec[pat]; !ok {
			t.Errorf("%s is served but not in the spec", pat)
		} else if sc != c {
			t.Errorf("%s: class %v, spec says %v", pat, c, sc)
		}
	}
	for pat := range spec {
		if _, ok := table[pat]; !ok {
			t.Errorf("%s is in the spec but not served", pat)
		}
	}
	// The public routes are fixed: a new one is a decision, not a side
	// effect of a spec edit. getCoreStream's ticket is its credential.
	var public []string
	for pat, c := range spec {
		if c == httpapi.ClassPublic {
			method, path, _ := strings.Cut(pat, " ")
			public = append(public, method+" "+strings.TrimPrefix(path, BaseURL))
		}
	}
	slices.Sort(public)
	wantPublic := []string{
		"GET /auth/oidc/callback", "GET /server", "GET /streams/{ticket}",
		"POST /auth/email/start", "POST /auth/email/verify", "POST /auth/oidc/exchange",
		"POST /auth/oidc/start", "POST /auth/pair/poll", "POST /auth/pair/start",
		"POST /auth/passkey/finish", "POST /auth/passkey/start", "POST /auth/refresh",
	}
	if !slices.Equal(public, wantPublic) {
		t.Errorf("public routes:\n got %q\nwant %q", public, wantPublic)
	}
	if table["POST "+BaseURL+"/auth/sign-out"] != httpapi.ClassUser || table["POST "+BaseURL+"/auth/oidc/start"] != httpapi.ClassPublic {
		t.Errorf("sign-out or sign-in start misclassified: %v", table)
	}
}

func TestSpecVersion(t *testing.T) {
	if v := specVersion(); v == "unknown" || v == "" {
		t.Fatalf("specVersion() = %q", v)
	}
}
