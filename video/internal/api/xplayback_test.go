package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
)

func xItemUserData(t *testing.T, e *env, userID string) (played, count, pos int64) {
	t.Helper()
	err := e.f.DB.QueryRow(`SELECT played, play_count, position_ms FROM user_data WHERE user_id = ? AND item_id = ?`, userID, e.f.MatrixID).Scan(&played, &count, &pos)
	if err != nil {
		return 0, 0, 0
	}
	return
}

// TestXProgressBodies: strict, required, typed bodies on every new write.
func TestXProgressBodies(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	prog := "/api/v1/playback/sessions/" + ps.ID + "/progress"
	// Put a resume position in place first.
	e.mustJSON(e.do("PUT", "/api/v1/items/"+e.f.MatrixID+"/progress", alice.AccessToken, map[string]any{"position_ms": 2_000_000}), 200, nil)
	if _, _, pos := xItemUserData(t, e, alice.User.ID); pos != 2_000_000 {
		t.Fatalf("setup position %d", pos)
	}
	bad := []struct {
		label string
		body  any
	}{
		{"no position_ms", `{"state":"playing"}`},
		{"no state", `{"position_ms":5000}`},
		{"empty object", `{}`},
		{"null position", `{"position_ms":null,"state":"playing"}`},
		{"negative", `{"position_ms":-1,"state":"playing"}`},
		{"float", `{"position_ms":1.5,"state":"playing"}`},
		{"string position", `{"position_ms":"5","state":"playing"}`},
		{"overflow", `{"position_ms":9223372036854775808,"state":"playing"}`},
		{"state stopped", `{"position_ms":5000,"state":"stopped"}`},
		{"state upper", `{"position_ms":5000,"state":"PLAYING"}`},
		{"state number", `{"position_ms":5000,"state":1}`},
		{"unknown field", `{"position_ms":5000,"state":"playing","x":1}`},
		{"array", `[]`},
		{"not json", `position_ms=5`},
		{"empty body", ``},
		{"trailing junk", `{"position_ms":5000,"state":"playing"} x`},
	}
	for _, b := range bad {
		r := e.do("POST", prog, alice.AccessToken, b.body)
		if r.status != 400 {
			t.Errorf("progress %s: %d %.100s", b.label, r.status, r.body)
		}
	}
	// None of those changed the stored position.
	if _, _, pos := xItemUserData(t, e, alice.User.ID); pos != 2_000_000 {
		t.Errorf("a refused or malformed progress report changed the stored position to %d", pos)
	}
	// Manual progress: same strictness.
	set := "/api/v1/items/" + e.f.MatrixID + "/progress"
	for _, b := range []struct {
		label string
		body  any
	}{
		{"empty object", `{}`}, {"null", `{"position_ms":null}`}, {"negative", `{"position_ms":-5}`}, {"unknown", `{"position_ms":5,"x":1}`},
		{"float", `{"position_ms":2.5}`}, {"string", `{"position_ms":"x"}`}, {"empty", ``}, {"overflow", `{"position_ms":99999999999999999999}`},
	} {
		r := e.do("PUT", set, alice.AccessToken, b.body)
		if r.status != 400 {
			t.Errorf("set progress %s: %d %.100s", b.label, r.status, r.body)
		}
	}
	if _, _, pos := xItemUserData(t, e, alice.User.ID); pos != 2_000_000 {
		t.Errorf("a malformed manual progress changed the stored position to %d", pos)
	}
	// Stop: optional body, strict when present.
	for _, b := range []struct {
		label string
		body  any
		want  int
	}{
		{"negative", `{"position_ms":-1}`, 400}, {"unknown", `{"x":1}`, 400}, {"string", `{"position_ms":"1"}`, 400}, {"null", `{"position_ms":null}`, 204},
	} {
		ps2 := e.startPlay(alice.AccessToken, map[string]any{})
		r := e.do("DELETE", "/api/v1/playback/sessions/"+ps2.ID, alice.AccessToken, b.body)
		if r.status != b.want {
			t.Errorf("stop %s: %d %.100s", b.label, r.status, r.body)
		}
	}
	// Containers have no position.
	r := e.do("PUT", "/api/v1/items/"+e.f.SeriesID+"/progress", alice.AccessToken, map[string]any{"position_ms": 5})
	e.problem(r, 400, "invalid_request")
}

// TestXCreateBodies: the create request's required fields and ranges.
func TestXCreateBodies(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	caps := capsJSON()
	with := func(m map[string]any) map[string]any {
		out := map[string]any{"item_id": e.f.MatrixID, "capabilities": caps}
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	badCaps := func(mut func(c map[string]any)) map[string]any {
		c := map[string]any{}
		for k, v := range capsJSON() {
			c[k] = v
		}
		mut(c)
		return with(map[string]any{"capabilities": c})
	}
	bad := map[string]any{
		"no item":            map[string]any{"capabilities": caps},
		"no caps":            map[string]any{"item_id": e.f.MatrixID},
		"null caps":          map[string]any{"item_id": e.f.MatrixID, "capabilities": nil},
		"empty caps":         with(map[string]any{"capabilities": map[string]any{}}),
		"no video codecs":    badCaps(func(c map[string]any) { delete(c, "video_codecs") }),
		"empty video codecs": badCaps(func(c map[string]any) { c["video_codecs"] = []string{} }),
		"zero width":         badCaps(func(c map[string]any) { c["max_width"] = 0 }),
		"negative height":    badCaps(func(c map[string]any) { c["max_height"] = -1 }),
		"zero channels":      badCaps(func(c map[string]any) { c["max_audio_channels"] = 0 }),
		"negative bitrate":   badCaps(func(c map[string]any) { c["max_video_bit_rate"] = -5 }),
		"unknown cap field":  badCaps(func(c map[string]any) { c["x"] = 1 }),
		"width overflow":     badCaps(func(c map[string]any) { c["max_width"] = 99999999999 }),
		"bad prefer":         with(map[string]any{"prefer": "dash"}),
		"negative audio":     with(map[string]any{"audio_stream": -1}),
		"negative start":     with(map[string]any{"start_position_ms": -1}),
		"audio is a string":  with(map[string]any{"audio_stream": "1"}),
		"item id number":     with(map[string]any{"item_id": 5}),
		"item id empty":      with(map[string]any{"item_id": ""}),
		"unknown field":      with(map[string]any{"x": 1}),
	}
	for label, body := range bad {
		r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body)
		if r.status != 400 {
			t.Errorf("%s: %d %.120s", label, r.status, r.body)
		}
	}
	// Unknown audio stream index and a huge one.
	for _, a := range []int{99, 1 << 30} {
		r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, with(map[string]any{"audio_stream": a}))
		if r.status != 400 && r.status != 404 {
			t.Errorf("audio_stream %d: %d", a, r.status)
		}
	}
	// A huge start position is clamped to the duration.
	r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, with(map[string]any{"start_position_ms": int64(1) << 60}))
	var got struct {
		ResumePositionMs int64 `json:"resume_position_ms"`
		DurationMs       int64 `json:"duration_ms"`
	}
	e.mustJSON(r, 201, &got)
	if got.ResumePositionMs != got.DurationMs {
		t.Errorf("resume %d beyond duration %d", got.ResumePositionMs, got.DurationMs)
	}
}

// TestXPlayHTTPAccess: the 404-not-403 rule and uniform bodies for every
// operation by users who may not see the item or the session.
func TestXPlayHTTPAccess(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, admin := e.personas()
	ps := e.startPlay(alice.AccessToken, map[string]any{})
	missing := missingID
	body := map[string]any{"item_id": e.f.MatrixID, "capabilities": capsJSON()}
	type call struct {
		method, path string
		body         any
	}
	mk := func(id string) []call {
		return []call{
			{"GET", "/api/v1/playback/sessions/" + id, nil},
			{"POST", "/api/v1/playback/sessions/" + id + "/progress", map[string]any{"position_ms": 5000, "state": "playing"}},
			{"DELETE", "/api/v1/playback/sessions/" + id, nil},
			{"DELETE", "/api/v1/playback/sessions/" + id, map[string]any{"position_ms": 5}},
		}
	}
	for _, who := range []tokens{bob, admin} {
		for i, c := range mk(ps.ID) {
			other := mk(missing)[i]
			r1 := e.do(c.method, c.path, who.AccessToken, c.body)
			r2 := e.do(other.method, other.path, who.AccessToken, other.body)
			if r1.status != 404 || r2.status != 404 {
				t.Errorf("%s %s by %s: %d vs missing %d", c.method, c.path, who.User.ID, r1.status, r2.status)
				continue
			}
			var p1, p2 map[string]any
			_ = json.Unmarshal(r1.body, &p1)
			_ = json.Unmarshal(r2.body, &p2)
			delete(p1, "request_id")
			delete(p2, "request_id")
			a, _ := json.Marshal(p1)
			b, _ := json.Marshal(p2)
			if string(a) != string(b) {
				t.Errorf("%s %s: another user's session answers %s but a missing one %s", c.method, c.path, a, b)
			}
		}
	}
	// A user without library access gets the same 404 for a real item as for a missing one.
	r1 := e.do("POST", "/api/v1/playback/sessions", bob.AccessToken, body)
	r2 := e.do("POST", "/api/v1/playback/sessions", bob.AccessToken, map[string]any{"item_id": missing, "capabilities": capsJSON()})
	var p1, p2 map[string]any
	_ = json.Unmarshal(r1.body, &p1)
	_ = json.Unmarshal(r2.body, &p2)
	delete(p1, "request_id")
	delete(p2, "request_id")
	if r1.status != 404 || r2.status != 404 || len(p1) != len(p2) || p1["detail"] != p2["detail"] || p1["code"] != p2["code"] {
		t.Errorf("create for an invisible item: %d %s vs missing %d %s", r1.status, r1.body, r2.status, r2.body)
	}
	// A media_file_id of another item, and of an item alice cannot see, are the same 404.
	for _, mf := range []string{missing, e.f.MatrixFileIDs[0] + "x"} {
		r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, map[string]any{"item_id": e.f.AlienID, "media_file_id": mf, "capabilities": capsJSON()})
		if r.status != 404 {
			t.Errorf("media_file_id %q: %d", mf, r.status)
		}
	}
	// Setting progress of an invisible item.
	for _, id := range []string{e.f.MatrixID, missing} {
		r := e.do("PUT", "/api/v1/items/"+id+"/progress", bob.AccessToken, map[string]any{"position_ms": 1000})
		e.problem(r, 404, "not_found")
	}
	if p, c, pos := xItemUserData(t, e, bob.User.ID); p != 0 || c != 0 || pos != 0 {
		t.Errorf("bob's refused writes left data %d %d %d", p, c, pos)
	}
	// Stop by the owner after they lost access still succeeds.
	if err := e.auth.SetLibraryAccess(context.Background(), alice.User.ID, false, nil); err != nil {
		t.Fatal(err)
	}
	e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, nil), 204, nil)
	// Bad ids: not UUIDs.
	for _, id := range []string{"x", "../x", "%2e%2e", strings.Repeat("a", 36), strings.ToUpper(ps.ID)} {
		for _, c := range mk(id) {
			r := e.do(c.method, c.path, alice.AccessToken, c.body)
			if r.status != 404 && r.status != 400 && r.status != 301 && r.status != 307 {
				t.Errorf("%s %s: %d", c.method, c.path, r.status)
			}
		}
	}
}

// TestXSessionsPerDeviceHTTP: one active play session per device over HTTP,
// concurrently, and the previous session's URLs die.
func TestXSessionsPerDeviceHTTP(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	first := e.startPlay(alice.AccessToken, map[string]any{})
	var wg sync.WaitGroup
	ids := make(chan string, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body := map[string]any{"item_id": e.f.MatrixID, "capabilities": capsJSON()}
			if i%2 == 0 {
				body["media_file_id"] = e.f.MatrixFileIDs[1]
			}
			r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, body)
			if r.status != 201 {
				t.Errorf("concurrent create: %d %.100s", r.status, r.body)
				return
			}
			var ps playSession
			_ = json.Unmarshal(r.body, &ps)
			ids <- ps.ID
		}()
	}
	wg.Wait()
	close(ids)
	live := 0
	for id := range ids {
		r := e.do("GET", "/api/v1/playback/sessions/"+id, alice.AccessToken, nil)
		switch r.status {
		case 200:
			live++
		case 404:
			e.problem(r, 404, "play_session_ended")
		default:
			t.Errorf("get: %d %.100s", r.status, r.body)
		}
	}
	if live != 1 {
		t.Errorf("%d play sessions are live on one device", live)
	}
	signedNotFoundBody(t, e.do("GET", first.URL, "", nil))
	// The replaced session: get, progress and stop say it ended.
	e.problem(e.do("GET", "/api/v1/playback/sessions/"+first.ID, alice.AccessToken, nil), 404, "play_session_ended")
	e.problem(e.do("POST", "/api/v1/playback/sessions/"+first.ID+"/progress", alice.AccessToken, map[string]any{"position_ms": 5, "state": "playing"}), 404, "play_session_ended")
	e.problem(e.do("DELETE", "/api/v1/playback/sessions/"+first.ID, alice.AccessToken, nil), 404, "play_session_ended")
}

// TestXPlayCountOverHTTP: finishing is counted once per play session through
// the API, and again for the next one.
func TestXPlayCountOverHTTP(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	for round := int64(1); round <= 2; round++ {
		ps := e.startPlay(alice.AccessToken, map[string]any{})
		for _, st := range []string{"playing", "paused", "playing", "paused"} {
			e.mustJSON(e.do("POST", "/api/v1/playback/sessions/"+ps.ID+"/progress", alice.AccessToken, map[string]any{"position_ms": 590_000, "state": st}), 204, nil)
		}
		e.mustJSON(e.do("DELETE", "/api/v1/playback/sessions/"+ps.ID, alice.AccessToken, map[string]any{"position_ms": 599_000}), 204, nil)
		played, count, pos := xItemUserData(t, e, alice.User.ID)
		if played != 1 || count != round || pos != 0 {
			t.Fatalf("round %d: played=%d count=%d pos=%d", round, played, count, pos)
		}
	}
}

var _ = http.StatusOK

// TestXCapabilityEnumsValidated: the spec's enums (video_codecs, audio_codecs,
// hdr, containers, lower case) are enforced: an unknown or differently
// cased value is a 400, not a decision made on junk.
func TestXCapabilityEnumsValidated(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	_, alice, _ := e.personas()
	for label, mut := range map[string]func(c map[string]any){
		"unknown video codec":  func(c map[string]any) { c["video_codecs"] = []string{"h266"} },
		"upper-case codec":     func(c map[string]any) { c["video_codecs"] = []string{"H264"} },
		"unknown audio codec":  func(c map[string]any) { c["audio_codecs"] = []string{"dts-hd"} },
		"unknown hdr":          func(c map[string]any) { c["hdr"] = []string{"hdr20"} },
		"unknown container":    func(c map[string]any) { c["containers"] = []string{"mkv"} },
		"spaces in codec name": func(c map[string]any) { c["video_codecs"] = []string{" h264"} },
	} {
		c := map[string]any{}
		for k, v := range capsJSON() {
			c[k] = v
		}
		mut(c)
		r := e.do("POST", "/api/v1/playback/sessions", alice.AccessToken, map[string]any{"item_id": e.f.MatrixID, "capabilities": c})
		if r.status != 400 {
			t.Errorf("%s: %d %.140s", label, r.status, r.body)
		}
	}
}

// TestXNewRoutesAccessMatrix: every new route against anonymous, a bad
// token, a user without library access, a user with, and an admin: the
// status each must give.
func TestXNewRoutesAccessMatrix(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	bob, alice, _ := e.personas()
	caps := capsJSON()
	type row struct {
		label, method string
		path          func(id string) string
		body          any
		bobWant       int
		aliceWant     int
	}
	sess := func(id string) string { return "/api/v1/playback/sessions/" + id }
	rows := []row{
		{"create", "POST", func(string) string { return "/api/v1/playback/sessions" }, map[string]any{"item_id": e.f.MatrixID, "capabilities": caps}, 404, 201},
		{"get", "GET", sess, nil, 404, 200},
		{"progress", "POST", func(id string) string { return sess(id) + "/progress" }, map[string]any{"position_ms": 1, "state": "playing"}, 404, 204},
		{"list", "GET", func(string) string { return "/api/v1/playback/sessions" }, nil, 200, 200},
		{"set progress", "PUT", func(string) string { return "/api/v1/items/" + e.f.MatrixID + "/progress" }, map[string]any{"position_ms": 1_000_000}, 404, 200},
		{"stop", "DELETE", sess, nil, 404, 204},
	}
	for _, r := range rows {
		for _, who := range []struct {
			name, tok string
			want      int
		}{{"anonymous", "", 401}, {"bad token", "nope", 401}, {"bob", bob.AccessToken, r.bobWant}, {"alice", alice.AccessToken, r.aliceWant}} {
			ps := e.startPlay(alice.AccessToken, map[string]any{})
			res := e.do(r.method, r.path(ps.ID), who.tok, r.body)
			if res.status != who.want {
				t.Errorf("%s as %s: %d, want %d (%.100s)", r.label, who.name, res.status, who.want, res.body)
			}
			if res.status == 401 && res.header.Get("WWW-Authenticate") == "" {
				t.Errorf("%s as %s: 401 without WWW-Authenticate", r.label, who.name)
			}
		}
	}
	// The event stream: 401 without a valid token, open for any signed-in user.
	for who, tc := range map[string]struct {
		tok  string
		want int
	}{"anonymous": {"", 401}, "bad": {"nope", 401}, "bob": {bob.AccessToken, 200}, "alice": {alice.AccessToken, 200}} {
		st := e.openEvents(tc.tok)
		if st.resp.StatusCode != tc.want {
			t.Errorf("events as %s: %d, want %d", who, st.resp.StatusCode, tc.want)
		}
		st.close()
	}
	if r := e.doHeaders("POST", "/api/v1/playback/sessions", alice.AccessToken, "x=1", map[string]string{"Content-Type": "text/plain"}); r.status != 415 && r.status != 400 {
		t.Errorf("text/plain create: %d", r.status)
	}
}
