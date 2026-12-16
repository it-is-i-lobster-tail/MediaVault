package authapi

import (
	"bufio"
	"bytes"
	"net/http"
	"strings"
	"testing"

	coreapi "github.com/it-is-i-lobster-tail/mediavault/core/api"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// specRoutes reads core.yaml with a deliberately simple line parser,
// independent of the generated code: "METHOD /core/v1/path" -> class.
func specRoutes(t *testing.T) map[string]httpapi.Class {
	t.Helper()
	out := map[string]httpapi.Class{}
	var inPaths bool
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
			path, op = strings.TrimSuffix(trim, ":"), ""
		case indent == 4 && strings.HasSuffix(trim, ":"):
			switch m := strings.TrimSuffix(trim, ":"); m {
			case "get", "post", "put", "patch", "delete":
				op = strings.ToUpper(m) + " " + BaseURL + path
				out[op] = httpapi.ClassUser // the global default
			default:
				op = ""
			}
		case op != "" && indent == 6 && trim == "security: []":
			out[op] = httpapi.ClassPublic
		case op != "" && indent == 6 && trim == "security:":
			t.Fatalf("%s: the core API has only the global bearer scheme", op)
		}
	}
	if len(out) < 20 {
		t.Fatalf("parsed only %d operations from the spec", len(out))
	}
	return out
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
	spec := specRoutes(t)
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
	if table["POST "+BaseURL+"/auth/sign-out"] != httpapi.ClassUser || table["POST "+BaseURL+"/auth/oidc/start"] != httpapi.ClassPublic {
		t.Errorf("sign-out or sign-in start misclassified: %v", table)
	}
}

func TestSpecVersion(t *testing.T) {
	if v := specVersion(); v == "unknown" || v == "" {
		t.Fatalf("specVersion() = %q", v)
	}
}
