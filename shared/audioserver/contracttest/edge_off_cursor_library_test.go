package contracttest

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audioserver"
)

// A library holding only music is absent from /libraries, /me and sync
// when music is off, and its id is in no sync cursor payload (cursor "g").
func TestAtkLibraryOnlyOfAnOffService(t *testing.T) {
	f := startServerWith(t, func(c *audioserver.Config, d string) {
		c.Libraries["tunes"] = d + "/tunes"
		c.LibraryKinds = map[string]string{"tunes": "music"}
		must(t, os.Mkdir(d+"/tunes", 0700))
		must(t, os.WriteFile(d+"/tunes/.mediavault-library", []byte("tunes"), 0600))
	})
	x := &atkFixture{f: f, direct: f.handler}
	l := f.x.SignIn(t, "lib-device", "libuser")
	if w := x.send(f.operator, "PUT", "/v1/admin/accounts/libuser/grants", `{"libraries":["demo","tunes"]}`); w.Code != 200 {
		t.Fatalf("grant %d %s", w.Code, w.Body)
	}
	directLibs := x.send(l, "GET", "/v1/libraries", "").Body.String()
	if !strings.Contains(directLibs, `"tunes"`) {
		t.Fatalf("direct: %s", directLibs)
	}
	f.handler = x.edgeWith(edge.Music)
	for _, target := range []string{"/v1/libraries", "/v1/me", "/v1/sync"} {
		w := x.send(l, "GET", target, "")
		if w.Code != 200 || strings.Contains(w.Body.String(), "tunes") {
			t.Errorf("%s: %d %s", target, w.Code, w.Body)
		}
		if target == "/v1/sync" {
			var p struct {
				Next string `json:"next_cursor"`
			}
			must(t, json.Unmarshal(w.Body.Bytes(), &p))
			raw, e := base64.RawURLEncoding.DecodeString(p.Next)
			must(t, e)
			if strings.Contains(string(raw[16:]), "tunes") {
				// The known open item: the cursor carries every granted library id.
				t.Errorf("sync cursor names a library only of an off service: %s", raw[16:])
			}
		}
	}
}
