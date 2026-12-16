package downloads

import (
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
)

func TestMediaPolicy(t *testing.T) {
	f := newFx(t, nil, nil)
	const path = "/v1/admin/transcodes/settings"
	book, tracks := f.addBook("Policy", mp3(192, 60000), mp3(192, 600000))
	p := audiotranscode.Defaults()
	p.Music.Mode = "original"
	p.Audiobook.Mode = "cached"
	p.Audiobook.FileMiB = 1
	p.Audiobook.Rules = []audiotranscode.Rule{{Source: "mp3", Encoder: "aac", Profile: "64"}}
	req := settingsRequest{Revision: new(string), Settings: p}
	f.mustStatus(f.as("PUT", path, jsonBody(req), nil), 403)
	f.mustStatus(f.op("PUT", path, jsonBody(req), nil), 200)
	f.mustStatus(f.op("PUT", path, jsonBody(req), nil), 409)
	f.restart(nil)
	req = decode[settingsRequest](t, f.mustStatus(f.op("GET", path, "", nil), 200))
	if req.Revision == nil || *req.Revision == "" || req.Settings.Audiobook.FileMiB != 1 {
		t.Fatal(req)
	}
	v := decode[bookView](t, f.mustStatus(f.as("GET", "/v1/books/"+book+"/representations", "", nil), 200))
	if v.LiveStreaming || !slices.Equal(profiles(v.Tracks[0]), []string{"original", "64"}) || v.Tracks[0].Representations[1].Codec != "aac" || len(v.Tracks[1].Representations) != 1 {
		t.Fatal(v)
	}
	f.mustStatus(f.as("GET", "/v1/tracks/"+tracks[0]+"/audio?profile=64", "", nil), 409)
	download := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "32"), nil), 201))
	if len(download.Files) != 2 || download.Files[0].Profile != "64" || download.Files[1].Profile != "original" {
		t.Fatalf("unexpected download plan: %+v", download.Files)
	}
	caps, _ := f.svc().Capabilities()
	if !slices.Equal(caps.Profiles["music"], []string{"original"}) || len(caps.Profiles["podcast"]) != 4 {
		t.Fatal(caps)
	}
	req.Settings.SharedMiB = 1025
	f.mustStatus(f.op("PUT", path, jsonBody(req), nil), 400)
	req.Settings.SharedMiB = 10
	req.Settings.Audiobook.Rules[0].Profile = "24"
	f.mustStatus(f.op("PUT", path, jsonBody(req), nil), 400)
	req.Settings.Audiobook.Rules[0].Profile = "32"
	f.mustStatus(f.op("PUT", path, jsonBody(req), nil), 200)
	f.mustStatus(f.op("POST", "/v1/admin/transcodes/clear", `{"kind":"other"}`, nil), 400)
}
