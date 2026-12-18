package contracttest

import (
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// TestEveryRouteThroughTheEdge walks the routes the audio handler
// registered: each is in core/edge's route table (none reads as naming no
// service), an /admin route is admin, and with every service on at the
// edge exactly the admin routes are refused there.
func TestEveryRouteThroughTheEdge(t *testing.T) {
	f := startServer(t)
	on := func(m string) *edge.ServicePolicy { return &edge.ServicePolicy{Mode: m} }
	all := &edge.Policy{Services: edge.ServicePolicies{
		Video: on(edge.ModeServe), Music: on(edge.ModeServe), Audiobooks: on(edge.ModeServe), Podcasts: on(edge.ModeServe), Web: on(edge.ModePass),
	}}
	for _, r := range f.registeredRoutes(t) {
		method, path, _ := strings.Cut(r, " ")
		segs := strings.Split(path, "/")
		for i, s := range segs {
			if strings.HasPrefix(s, "{") {
				segs[i] = "x"
			}
		}
		p := strings.Join(segs, "/")
		methods := []string{method}
		if method == "GET" {
			methods = append(methods, "HEAD")
		}
		for _, m := range methods {
			c := edge.ServiceOf(m, p, nil)
			admin := strings.HasPrefix(p, "/v1/admin")
			switch {
			case c == edge.ClassNone:
				t.Errorf("%s %s is not in the edge route table", m, p)
			case admin != (c == edge.ClassAdmin):
				t.Errorf("%s %s: class %q", m, p, c)
			case edge.Allows(all, m, p, nil) == admin:
				t.Errorf("%s %s (%q): allowed %v with every service on", m, p, c, !admin)
			}
		}
	}
}
