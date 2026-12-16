package enroll_test

import (
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

// /v1/me lists every media kind a granted library serves: its primary root,
// an additional music root, and podcasts when a podcast source targets it,
// the same list the catalog's library objects carry.
func TestMeGrantKindsIncludeExtraRoots(t *testing.T) {
	x := newEnv(t, envOptions{})
	x.app.C.LibraryRoots = map[string]map[string]string{"demo": {core.KindMusic: t.TempDir()}}
	x.app.C.Podcasts = &core.PodcastConfig{Sources: []core.PodcastSource{{ID: "show", Library: "demo", Title: "Show", Online: true}}}
	acct := x.account("Alice")
	c := x.enrollment(acct, "alice-phone")
	res, e := x.redeem(c.QR, newKey(t))
	check(t, e)
	st, me := x.call(&res.ClientCert, "GET", "/v1/me", nil)
	if st != 200 {
		t.Fatalf("me %d %v", st, me)
	}
	grants := me["grants"].([]any)
	want := fmt.Sprint(x.app.LibraryMedia("demo"))
	if len(grants) != 1 || fmt.Sprint(grants[0].(map[string]any)["media_kinds"]) != "[audiobook music podcast]" || want != "[audiobook music podcast]" {
		t.Fatalf("grants %v (library media %s)", grants, want)
	}
}
