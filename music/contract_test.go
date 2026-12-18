package music

import (
	"context"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/getkin/kin-openapi/openapi3"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// strict makes object schemas reject undeclared properties (test-only), so
// fields the server emits but the contract omits are caught.
func strict(doc *openapi3.T) {
	seen := map[*openapi3.Schema]bool{}
	var walk func(*openapi3.SchemaRef)
	walk = func(r *openapi3.SchemaRef) {
		if r == nil || r.Value == nil || seen[r.Value] {
			return
		}
		s := r.Value
		seen[s] = true
		if len(s.OneOf)+len(s.AnyOf)+len(s.AllOf) == 0 && len(s.Properties) > 0 && s.AdditionalProperties.Has == nil && s.AdditionalProperties.Schema == nil {
			f := false
			s.AdditionalProperties.Has = &f
		}
		for _, p := range s.Properties {
			walk(p)
		}
		walk(s.Items)
		for _, x := range slices.Concat(s.OneOf, s.AnyOf, s.AllOf) {
			walk(x)
		}
	}
	for _, s := range doc.Components.Schemas {
		walk(s)
	}
}

// TestResponsesMatchContract validates music responses against the planned
// schemas of shared/audiocore/api/neptone.yaml.
func TestResponsesMatchContract(t *testing.T) {
	doc, e := openapi3.NewLoader().LoadFromFile("../shared/audiocore/api/neptone.yaml")
	if e != nil {
		t.Fatal(e)
	}
	strict(doc)
	l := newLib(t)
	seed(l)
	l.mustPublish()
	track := l.trackID("Band/First Album/02 Second.mp3")
	var tr Track
	l.get(l.alice, "/v1/music/tracks/"+track, 200, &tr)
	w := l.do(l.alice, "POST", "/v1/me/playlists", `{"name":"C","track_ids":["`+track+`"]}`, nil)
	var pl Playlist
	_ = json.Unmarshal(w.Body.Bytes(), &pl)
	l.do(l.alice, "PUT", "/v1/me/favourites/album/"+tr.Album.ID, "", nil)
	l.do(l.alice, "PUT", "/v1/me/ratings/music_track/"+track, `{"rating":3}`, nil)
	l.do(l.alice, "PUT", "/v1/me/music-queue", `{"track_ids":["`+track+`"],"current_index":0,"position_ms":0,"shuffle":true,"repeat":"off","context":{"kind":"album","id":"`+tr.Album.ID+`"}}`, map[string]string{"If-None-Match": "*"})
	cases := []struct{ method, path, template, body string }{
		{"GET", "/v1/artists", "/artists", ""},
		{"GET", "/v1/artists/" + tr.AlbumArtist.ID, "/artists/{id}", ""},
		{"GET", "/v1/albums?sort=-year", "/albums", ""},
		{"GET", "/v1/albums/" + tr.Album.ID, "/albums/{id}", ""},
		{"GET", "/v1/genres", "/genres", ""},
		{"GET", "/v1/music/tracks?limit=2", "/music/tracks", ""},
		{"GET", "/v1/music/tracks/" + track, "/music/tracks/{id}", ""},
		{"GET", "/v1/me/playlists", "/me/playlists", ""},
		{"GET", "/v1/me/playlists/" + pl.ID, "/me/playlists/{id}", ""},
		{"GET", "/v1/me/favourites", "/me/favourites", ""},
		{"GET", "/v1/me/ratings/music_track/" + track, "/me/ratings/{kind}/{id}", ""},
		{"GET", "/v1/me/music-queue", "/me/music-queue", ""},
		{"GET", "/v1/search?scope=music&q=band", "/search", ""},
		{"GET", "/v1/sync?limit=500", "/sync", ""},
		{"GET", "/v1/me/home", "/me/home", ""},
		{"GET", "/v1/admin/libraries/demo/unmatched", "/admin/libraries/{id}/unmatched", ""},
		{"POST", "/v1/me/plays", "/me/plays", `{"plays":[{"play_id":"9b2f1c4e-0a1b-4c2d-8e3f-4a5b6c7d8e9f","kind":"music_track","item_id":"` + track + `","started_at":"` + audiocore.Timestamp(nowNS()) + `","played_ms":1,"completed":false,"profile":"original","source":"stream"}]}`},
		{"POST", "/v1/me/playlists", "/me/playlists", `{"name":"D"}`},
	}
	for _, c := range cases {
		item := doc.Paths.Find(c.template)
		if item == nil {
			t.Errorf("%s: not in contract", c.template)
			continue
		}
		op := item.GetOperation(c.method)
		who := l.alice
		if strings.HasPrefix(c.template, "/admin") {
			who = l.f.Admin
		}
		w := l.do(who, c.method, c.path, c.body, nil)
		res := op.Responses.Status(w.Code)
		if res == nil || res.Value.Content["application/json"] == nil {
			t.Errorf("%s %s: status %d not in contract: %s", c.method, c.path, w.Code, w.Body)
			continue
		}
		var v any
		if e := json.Unmarshal(w.Body.Bytes(), &v); e != nil {
			t.Fatal(e)
		}
		if e := res.Value.Content["application/json"].Schema.Value.VisitJSON(v); e != nil {
			msg := e.Error()
			if len(msg) > 600 {
				msg = msg[:600]
			}
			t.Errorf("%s %s (%s): %s", c.method, c.path, strconv.Itoa(w.Code), msg)
		}
	}
	_ = context.Background
}
