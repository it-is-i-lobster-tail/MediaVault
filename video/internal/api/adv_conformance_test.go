package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
)

// TestSpecConformance runs the happy path of every operation and checks the
// response against the spec: status is documented, every required field is
// present, no undocumented field appears, enums, ids and times are sane.
func TestSpecConformance(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	sp := loadSpec(t)
	pc := newProblemChecker(t)
	ctx := context.Background()
	ops := map[string]specOp{}
	for _, op := range sp.operations() {
		ops[op.id] = op
	}
	if len(ops) < 70 {
		t.Fatalf("only %d operations", len(ops))
	}
	covered := map[string]bool{}

	step := func(id, method, path, tok string, body any, want int) result {
		t.Helper()
		op, ok := ops[id]
		if !ok {
			t.Fatalf("no operation %s", id)
		}
		if op.method != method {
			t.Errorf("%s: spec method %s, test used %s", id, op.method, method)
		}
		r := e.do(method, path, tok, body)
		covered[id] = true
		if r.status != want {
			t.Errorf("%s %s: %d, want %d: %.200s", id, path, r.status, want, r.body)
			return r
		}
		if _, documented := asMap(op.node["responses"])[strconv.Itoa(r.status)]; !documented {
			t.Errorf("%s: status %d is not documented", id, r.status)
		}
		if r.status >= 400 {
			pc.check(id, r.status, r.header, r.body)
			return r
		}
		sch := sp.responseSchema(op, strconv.Itoa(r.status))
		if sch == nil {
			if len(r.body) > 0 && !strings.HasPrefix(r.header.Get("Content-Type"), "image/") && !strings.HasPrefix(r.header.Get("Content-Type"), "text/") {
				t.Errorf("%s: %d with a body but no documented schema: %.100s", id, r.status, r.body)
			}
			return r
		}
		if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("%s: Content-Type %q", id, ct)
		}
		v, err := decodeNumbers(r.body)
		if err != nil {
			t.Errorf("%s: %v", id, err)
			return r
		}
		var errs []string
		// Nested references are the operation's own spec's: both specs
		// name a Library.
		sp.forOp(op).validate(sch, v, id, &errs)
		for _, m := range errs {
			// The fixture's seeded users have ids like "u-bob" and zero times;
			// real users do not.
			if (id == "adminListUsers" || id == "listShareRecipients") && (strings.Contains(m, `"u-`) || strings.Contains(m, ": 0 is not a plausible")) {
				continue
			}
			t.Errorf("%s: %s", id, m)
		}
		return r
	}
	var out map[string]any
	get := func(r result) map[string]any {
		out = nil
		if err := json.Unmarshal(r.body, &out); err != nil {
			t.Fatalf("decode: %v: %s", err, r.body)
		}
		return out
	}

	// --- sign-in, through every auth operation.
	step("getHealth", "GET", "/api/v1/healthz", "", nil, 200)
	step("getServerInfo", "GET", "/api/v1/server", "", nil, 200)
	step("core.getServerInfo", "GET", "/core/v1/server", "", nil, 200)
	login := func(sub, name, dev string) (access, refresh string, user map[string]any) {
		v, c := oidctest.PKCE()
		r := step("startOidcSignIn", "POST", "/core/v1/auth/oidc/start", "", map[string]any{"redirect_uri": clientRedirect, "state": "st", "code_challenge": c, "device_id": dev, "device_name": "Conf", "device_platform": "cli"}, 200)
		start := get(r)
		e.is.SetIdentity(map[string]any{"sub": sub, "name": name})
		cb, err := e.is.Authorize(start["authorization_url"].(string))
		if err != nil {
			t.Fatal(err)
		}
		cr := e.do("GET", strings.TrimPrefix(cb.String(), e.ts.URL), "", nil)
		covered["oidcCallback"] = true
		if cr.status != 302 {
			t.Fatalf("callback %d", cr.status)
		}
		loc, _ := url.Parse(cr.header.Get("Location"))
		er := step("exchangeOidcCode", "POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": loc.Query().Get("code"), "code_verifier": v}, 200)
		ts := get(er)
		return ts["access_token"].(string), ts["refresh_token"].(string), ts["user"].(map[string]any)
	}
	// First user, before any admin: claim the setup code.
	code, ok, err := e.auth.EnsureSetupCode(ctx)
	if err != nil || !ok {
		t.Fatalf("setup code: %v %v", ok, err)
	}
	firstTok, _, _ := login("sub-first", "First", "dev-first")
	step("claimSetup", "POST", "/core/v1/setup/claim", firstTok, map[string]any{"code": code}, 200)
	adminTok := firstTok
	if err := e.auth.SetLibraryAccess(ctx, mustUserID(t, e, adminTok), true, nil); err != nil {
		t.Fatal(err)
	}
	_, aliceRefresh, aliceUser := login("sub-alice", "Alice", "dev-a1")
	aliceID := aliceUser["id"].(string)
	if err := e.auth.SetLibraryAccess(ctx, aliceID, false, []string{e.f.Films.ID, e.f.TV.ID}); err != nil {
		t.Fatal(err)
	}
	r := step("refreshTokens", "POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": aliceRefresh}, 200)
	aliceTok := get(r)["access_token"].(string)
	step("getMe", "GET", "/core/v1/me", aliceTok, nil, 200)
	step("listMyDevices", "GET", "/core/v1/me/devices", aliceTok, nil, 200)
	// A second device to delete, and one to sign out.
	secondTok, _, _ := login("sub-alice", "Alice", "dev-a2")
	var devs struct {
		Items []struct {
			ID      string `json:"id"`
			Current bool   `json:"current"`
		} `json:"items"`
	}
	json.Unmarshal(e.do("GET", "/core/v1/me/devices", aliceTok, nil).body, &devs)
	if len(devs.Items) < 2 {
		t.Fatalf("devices %+v", devs)
	}
	for _, d := range devs.Items {
		if !d.Current {
			step("deleteMyDevice", "DELETE", "/core/v1/me/devices/"+d.ID, aliceTok, nil, 204)
			break
		}
	}
	_ = secondTok

	// --- sign-in without OIDC: email codes, passkeys, pairing.
	if _, err := e.auth.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Eve", Email: "eve@example.com"}); err != nil {
		t.Fatal(err)
	}
	reqID := get(step("startEmailSignIn", "POST", "/core/v1/auth/email/start", "", map[string]any{"email": "eve@example.com"}, 202))["request_id"].(string)
	r = step("verifyEmailSignIn", "POST", "/core/v1/auth/email/verify", "", map[string]any{"request_id": reqID, "email": "eve@example.com", "code": e.mail.code("eve@example.com"), "device_name": "Conf", "device_platform": "ios", "app_version": "1.0"}, 200)
	eveTok := get(r)["access_token"].(string)
	step("verifyEmailSignIn", "POST", "/core/v1/auth/email/verify", "", map[string]any{"request_id": reqID, "email": "eve@example.com", "code": "00000000", "device_name": "Conf", "device_platform": "ios"}, 401)
	var regStart coregen.PasskeyRegistrationStartResponse
	json.Unmarshal(step("startPasskeyRegistration", "POST", "/core/v1/auth/passkeys/register/start", eveTok, nil, 200).body, &regStart)
	auth1, err := passkeytest.New(testOrigin)
	if err != nil {
		t.Fatal(err)
	}
	r = step("finishPasskeyRegistration", "POST", "/core/v1/auth/passkeys/register/finish", eveTok, registrationBody(t, auth1, regStart, "Conf key"), 201)
	pkID := get(r)["id"].(string)
	step("listMyPasskeys", "GET", "/core/v1/auth/passkeys", eveTok, nil, 200)
	step("updateMyPasskey", "PATCH", "/core/v1/auth/passkeys/"+pkID, eveTok, map[string]any{"name": "Renamed"}, 200)
	var signStart coregen.PasskeySignInStartResponse
	json.Unmarshal(step("startPasskeySignIn", "POST", "/core/v1/auth/passkey/start", "", nil, 200).body, &signStart)
	step("finishPasskeySignIn", "POST", "/core/v1/auth/passkey/finish", "", assertionBody(t, auth1, signStart, "Conf"), 200)
	step("finishPasskeySignIn", "POST", "/core/v1/auth/passkey/finish", "", assertionBody(t, auth1, signStart, "Conf"), 401)
	step("deleteMyPasskey", "DELETE", "/core/v1/auth/passkeys/"+pkID, eveTok, nil, 204)
	var pair coregen.PairStartResponse
	json.Unmarshal(step("startPairing", "POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "TV", "device_platform": "tvos"}, 200).body, &pair)
	step("pollPairing", "POST", "/core/v1/auth/pair/poll", "", map[string]any{"device_code": pair.DeviceCode}, 200)
	step("lookupPairing", "POST", "/core/v1/auth/pair/lookup", eveTok, map[string]any{"user_code": pair.UserCode}, 200)
	step("approvePairing", "POST", "/core/v1/auth/pair/approve", eveTok, map[string]any{"user_code": pair.UserCode}, 204)
	time.Sleep(60 * time.Millisecond)
	step("pollPairing", "POST", "/core/v1/auth/pair/poll", "", map[string]any{"device_code": pair.DeviceCode}, 200)
	json.Unmarshal(step("startPairing", "POST", "/core/v1/auth/pair/start", "", map[string]any{"device_name": "TV", "device_platform": "tvos"}, 200).body, &pair)
	step("denyPairing", "POST", "/core/v1/auth/pair/deny", eveTok, map[string]any{"user_code": pair.UserCode}, 204)
	step("lookupPairing", "POST", "/core/v1/auth/pair/lookup", eveTok, map[string]any{"user_code": pair.UserCode}, 404)

	// --- browsing, as a user with Films+TV, and as an admin who sees all.
	ownerTok := adminTok
	step("getHome", "GET", "/api/v1/home", aliceTok, nil, 200)
	step("listLibraries", "GET", "/api/v1/libraries", aliceTok, nil, 200)
	step("getLibrary", "GET", "/api/v1/libraries/"+e.f.Films.ID, aliceTok, nil, 200)
	step("listItems", "GET", "/api/v1/items?limit=5&sort=title&order=asc", aliceTok, nil, 200)
	step("listItems", "GET", "/api/v1/items?kind=episode&kind=season&kind=extra", aliceTok, nil, 200)
	step("listItems", "GET", "/api/v1/items?kind=video&kind=channel", ownerTok, nil, 200)
	step("listItems", "GET", "/api/v1/items?person_id="+e.f.KeanuID, aliceTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.MatrixID, aliceTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.SeriesID, aliceTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.EpisodeIDs[1], aliceTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.ChannelID, ownerTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.VideoIDs[0], ownerTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.SeasonIDs[0], aliceTok, nil, 200)
	step("listItemChildren", "GET", "/api/v1/items/"+e.f.SeriesID+"/children", aliceTok, nil, 200)
	step("listItemChildren", "GET", "/api/v1/items/"+e.f.SeasonIDs[0]+"/children", aliceTok, nil, 200)
	step("listSeriesEpisodes", "GET", "/api/v1/items/"+e.f.SeriesID+"/episodes", aliceTok, nil, 200)
	step("markPlayed", "PUT", "/api/v1/items/"+e.f.MatrixID+"/played", aliceTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.MatrixID, aliceTok, nil, 200)
	step("addFavourite", "PUT", "/api/v1/items/"+e.f.MatrixID+"/favourite", aliceTok, nil, 200)
	step("markPlayed", "PUT", "/api/v1/items/"+e.f.SeriesID+"/played", aliceTok, nil, 200)
	step("getItem", "GET", "/api/v1/items/"+e.f.SeriesID, aliceTok, nil, 200)
	step("getHome", "GET", "/api/v1/home", aliceTok, nil, 200)
	step("markUnplayed", "DELETE", "/api/v1/items/"+e.f.MatrixID+"/played", aliceTok, nil, 200)
	step("removeFavourite", "DELETE", "/api/v1/items/"+e.f.MatrixID+"/favourite", aliceTok, nil, 200)
	step("listPeople", "GET", "/api/v1/people", aliceTok, nil, 200)
	step("getPerson", "GET", "/api/v1/people/"+e.f.KeanuID, aliceTok, nil, 200)
	step("listGenres", "GET", "/api/v1/genres", aliceTok, nil, 200)
	step("listStudios", "GET", "/api/v1/studios", aliceTok, nil, 200)
	step("search", "GET", "/api/v1/search?q=matrix", aliceTok, nil, 200)
	step("search", "GET", "/api/v1/search?q=e", ownerTok, nil, 200)

	art := e.f.MatrixPosterID
	dir := filepath.Join(e.dataDir, "artwork", art[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, art+"-s.jpg"), []byte("\xff\xd8\xff conformance"), 0o644); err != nil {
		t.Fatal(err)
	}
	ar := step("getArtwork", "GET", "/api/v1/artwork/"+art+"/small", aliceTok, nil, 200)
	if ar.header.Get("ETag") == "" || ar.header.Get("Cache-Control") == "" {
		t.Errorf("artwork lacks ETag or Cache-Control: %v", ar.header)
	}
	if r := e.doHeaders("GET", "/api/v1/artwork/"+art+"/small", aliceTok, nil, map[string]string{"If-None-Match": ar.header.Get("ETag")}); r.status != 304 {
		t.Errorf("artwork If-None-Match: %d, want 304", r.status)
	} else if len(r.body) != 0 {
		t.Errorf("304 with a body")
	}

	// --- admin.
	step("adminGetStatus", "GET", "/api/v1/admin/status", adminTok, nil, 200)
	step("adminListUsers", "GET", "/api/v1/admin/users", adminTok, nil, 200)
	cr := step("adminCreateUser", "POST", "/api/v1/admin/users", adminTok, map[string]any{"display_name": "Zed", "oidc_subject": "sub-zed", "library_ids": []string{e.f.Films.ID}}, 201)
	zedID := get(cr)["id"].(string)
	step("adminGetUser", "GET", "/api/v1/admin/users/"+zedID, adminTok, nil, 200)
	step("adminUpdateUser", "PATCH", "/api/v1/admin/users/"+zedID, adminTok, map[string]any{"display_name": "Zed2", "disabled": false}, 200)
	step("adminSetUserLibraries", "PUT", "/api/v1/admin/users/"+zedID+"/libraries", adminTok, map[string]any{"all_libraries": false, "library_ids": []string{e.f.TV.ID, e.f.Tube.ID}}, 200)
	step("adminListUserDevices", "GET", "/api/v1/admin/users/"+aliceID+"/devices", adminTok, nil, 200)
	var adevs struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	json.Unmarshal(e.do("GET", "/api/v1/admin/users/"+aliceID+"/devices", adminTok, nil).body, &adevs)
	if len(adevs.Items) == 0 {
		t.Fatal("alice has no device")
	}
	step("adminDeleteDevice", "DELETE", "/api/v1/admin/devices/"+adevs.Items[0].ID, adminTok, nil, 204)
	step("adminDeleteUser", "DELETE", "/api/v1/admin/users/"+zedID, adminTok, nil, 204)

	step("adminListLibraries", "GET", "/api/v1/admin/libraries", adminTok, nil, 200)
	lr := step("adminCreateLibrary", "POST", "/api/v1/admin/libraries", adminTok, map[string]any{"name": "Conf", "kind": "movies", "folders": []any{map[string]any{"root": "more", "path": "Movies"}}}, 201)
	libID := get(lr)["id"].(string)
	step("adminGetLibrary", "GET", "/api/v1/admin/libraries/"+libID, adminTok, nil, 200)
	step("adminUpdateLibrary", "PATCH", "/api/v1/admin/libraries/"+libID, adminTok, map[string]any{"name": "Conf2"}, 200)
	step("adminListMediaRoots", "GET", "/api/v1/admin/media-roots", adminTok, nil, 200)
	step("adminListMediaRootDirectories", "GET", "/api/v1/admin/media-roots/more/directories", adminTok, nil, 200)
	step("adminListMediaRootDirectories", "GET", "/api/v1/admin/media-roots/more/directories?path=Movies", adminTok, nil, 200)
	sr := step("adminStartScan", "POST", "/api/v1/admin/libraries/"+libID+"/scans", adminTok, nil, 202)
	scanID := get(sr)["id"].(string)
	step("adminListScans", "GET", "/api/v1/admin/scans", adminTok, nil, 200)
	step("adminGetScan", "GET", "/api/v1/admin/scans/"+scanID, adminTok, nil, 200)
	step("adminListScanEntries", "GET", "/api/v1/admin/scans/"+scanID+"/entries", adminTok, nil, 200)
	step("adminCancelScan", "POST", "/api/v1/admin/scans/"+scanID+"/cancel", adminTok, nil, 200)
	step("adminDeleteLibrary", "DELETE", "/api/v1/admin/libraries/"+libID, adminTok, nil, 204)
	step("adminListSearchIndexes", "GET", "/api/v1/admin/search-indexes", adminTok, nil, 200)
	step("adminRebuildSearchIndex", "POST", "/api/v1/admin/search-indexes/video/rebuild", adminTok, nil, 202)
	step("adminRebuildSearchIndex", "POST", "/api/v1/admin/search-indexes/music/rebuild", adminTok, nil, 404)

	// --- playback and events.
	e.makePlayable()
	caps := map[string]any{"video_codecs": []string{"h264", "hevc"}, "hdr": []string{"sdr", "hdr10"}, "max_width": 3840, "max_height": 2160,
		"max_video_bit_rate": 0, "audio_codecs": []string{"aac", "ac3", "eac3"}, "max_audio_channels": 6, "containers": []string{"mp4", "mov"}}
	step("createPlaySession", "POST", "/api/v1/playback/sessions", adminTok, map[string]any{"item_id": e.f.MatrixID, "prefer": "auto", "audio_stream": 1, "start_position_ms": 0, "capabilities": caps}, 201)
	step("createPlaySession", "POST", "/api/v1/playback/sessions", adminTok, map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[1], "capabilities": caps}, 201)
	pr := step("createPlaySession", "POST", "/api/v1/playback/sessions", adminTok, map[string]any{"item_id": e.f.MatrixID, "prefer": "direct", "capabilities": caps}, 201)
	psID := get(pr)["id"].(string)
	step("createPlaySession", "POST", "/api/v1/playback/sessions", adminTok, map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[1], "prefer": "direct", "capabilities": caps}, 422)
	step("createPlaySession", "POST", "/api/v1/playback/sessions", adminTok, map[string]any{"item_id": e.f.AlienID, "capabilities": caps}, 422)
	step("createPlaySession", "POST", "/api/v1/playback/sessions", adminTok, map[string]any{"item_id": missingID, "capabilities": caps}, 404)
	step("createPlaySession", "POST", "/api/v1/playback/sessions", adminTok, map[string]any{"item_id": e.f.MatrixID}, 400)
	psGet := step("getPlaySession", "GET", "/api/v1/playback/sessions/"+psID, adminTok, nil, 200)
	// A play session's delivery and subtitle objects carry content keys:
	// the spec promises these answers are never stored by a cache.
	psList := e.do("GET", "/api/v1/playback/sessions", adminTok, nil)
	for _, r := range []result{pr, psGet, psList} {
		if cc := r.header.Get("Cache-Control"); cc != "no-store" {
			t.Errorf("play session answer %d: Cache-Control %q, want no-store", r.status, cc)
		}
	}
	step("getPlaySession", "GET", "/api/v1/playback/sessions/"+missingID, adminTok, nil, 404)
	step("reportProgress", "POST", "/api/v1/playback/sessions/"+psID+"/progress", adminTok, map[string]any{"position_ms": 100000, "state": "paused"}, 204)
	step("reportProgress", "POST", "/api/v1/playback/sessions/"+psID+"/progress", adminTok, map[string]any{"position_ms": 100000, "state": "stopped"}, 400)
	step("listPlaySessions", "GET", "/api/v1/playback/sessions?limit=1", adminTok, nil, 200)
	step("listPlaySessions", "GET", "/api/v1/playback/sessions?cursor=nope", adminTok, nil, 400)
	step("stopPlaySession", "DELETE", "/api/v1/playback/sessions/"+psID, adminTok, map[string]any{"position_ms": 120000}, 204)
	step("stopPlaySession", "DELETE", "/api/v1/playback/sessions/"+psID, adminTok, nil, 404)
	step("getPlaySession", "GET", "/api/v1/playback/sessions/"+psID, adminTok, nil, 404)
	step("reportProgress", "POST", "/api/v1/playback/sessions/"+psID+"/progress", adminTok, map[string]any{"position_ms": 1, "state": "paused"}, 404)
	step("setItemProgress", "PUT", "/api/v1/items/"+e.f.MatrixID+"/progress", adminTok, map[string]any{"position_ms": 60000}, 200)
	step("setItemProgress", "PUT", "/api/v1/items/"+e.f.SeriesID+"/progress", adminTok, map[string]any{"position_ms": 60000}, 400)
	// Offline progress: an older change is answered, not applied.
	step("setItemProgress", "PUT", "/api/v1/items/"+e.f.MatrixID+"/progress", adminTok, map[string]any{"position_ms": 30000, "at": 1}, 200)
	step("markPlayed", "PUT", "/api/v1/items/"+e.f.MatrixID+"/played", adminTok, map[string]any{"at": time.Now().UnixMilli()}, 200)
	step("markUnplayed", "DELETE", "/api/v1/items/"+e.f.MatrixID+"/played", adminTok, map[string]any{"at": 1}, 200)

	// --- downloads.
	step("getDownloadOptions", "POST", "/api/v1/downloads/options", adminTok, map[string]any{"item_id": e.f.MatrixID, "capabilities": caps}, 200)
	step("getDownloadOptions", "POST", "/api/v1/downloads/options", adminTok, map[string]any{"item_id": e.f.MatrixID, "media_file_id": e.f.MatrixFileIDs[1], "capabilities": caps}, 200)
	step("getDownloadOptions", "POST", "/api/v1/downloads/options", adminTok, map[string]any{"item_id": missingID, "capabilities": caps}, 404)
	dr := step("createDownload", "POST", "/api/v1/downloads", adminTok, map[string]any{
		"item_id": e.f.MatrixID, "level": "highest", "dynamic_range": "source",
		"audio": map[string]any{"mode": "stereo", "streams": []int{1}}, "capabilities": caps,
	}, 201)
	dlID := get(dr)["id"].(string)
	step("createDownload", "POST", "/api/v1/downloads", adminTok, map[string]any{"item_id": e.f.MatrixID, "level": "highest", "subtitles": []string{}, "capabilities": caps}, 201)
	step("createDownload", "POST", "/api/v1/downloads", adminTok, map[string]any{"item_id": e.f.MatrixID, "level": "low", "capabilities": caps}, 422)
	step("createDownload", "POST", "/api/v1/downloads", adminTok, map[string]any{"item_id": e.f.MatrixID, "level": "highest", "dynamic_range": "sdr", "media_file_id": e.f.MatrixFileIDs[1], "capabilities": caps}, 422)
	step("createDownload", "POST", "/api/v1/downloads", adminTok, map[string]any{"item_id": e.f.MatrixID, "level": "highest", "subtitles": []string{"nope"}, "capabilities": caps}, 400)
	step("createDownload", "POST", "/api/v1/downloads", adminTok, map[string]any{"item_id": missingID, "level": "highest", "capabilities": caps}, 404)
	step("listDownloads", "GET", "/api/v1/downloads?limit=1", adminTok, nil, 200)
	step("listDownloads", "GET", "/api/v1/downloads?cursor=nope", adminTok, nil, 400)
	step("getDownload", "GET", "/api/v1/downloads/"+dlID, adminTok, nil, 200)
	step("getDownload", "GET", "/api/v1/downloads/"+missingID, adminTok, nil, 404)
	step("renewDownload", "POST", "/api/v1/downloads/"+dlID+"/renew", adminTok, nil, 200)
	step("deleteDownload", "DELETE", "/api/v1/downloads/"+dlID, adminTok, nil, 204)
	step("deleteDownload", "DELETE", "/api/v1/downloads/"+dlID, adminTok, nil, 404)
	step("renewDownload", "POST", "/api/v1/downloads/"+dlID+"/renew", adminTok, nil, 404)
	// The event stream never ends on its own; check its start by hand.
	covered["streamEvents"] = true
	st := e.openEvents(adminTok)
	if st.resp.StatusCode != 200 || st.resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Errorf("streamEvents: %d %q", st.resp.StatusCode, st.resp.Header.Get("Content-Type"))
	} else if ev, ok := st.next(t, "hello"); !ok {
		t.Error("streamEvents: no hello event")
	} else {
		v, err := decodeNumbers([]byte(ev.data))
		if err != nil {
			t.Fatal(err)
		}
		var errs []string
		sp.validate(map[string]any{"$ref": "#/components/schemas/EventHello"}, v, "EventHello", &errs)
		for _, m := range errs {
			t.Error(m)
		}
	}
	st.close()
	if r := e.do("GET", "/api/v1/events", "", nil); r.status != 401 {
		t.Errorf("streamEvents anonymous: %d", r.status)
	}
	// strictBody runs before the handlers: an unknown member is a 400.
	if r := e.do("POST", "/api/v1/playback/sessions/"+missingID+"/progress", adminTok, map[string]any{"position_ms": 1, "state": "paused", "x": 1}); r.status != 400 {
		t.Errorf("reportProgress with an unknown member: %d, want 400", r.status)
	}

	// Without the edge link every search is at the core.
	step("createSearchPass", "POST", "/core/v1/search-passes", adminTok, map[string]any{"service": "video"}, 200)
	// The admin edge operations need the edge link, and the object
	// operations are specified ahead of their handlers: past the access
	// check both answer 501 not_implemented.
	edgePath := "/core/v1/admin/edges/" + missingID
	for _, s := range []struct {
		id, method, path string
		body             any
	}{
		{"listEdges", "GET", "/core/v1/admin/edges", nil},
		{"createEdge", "POST", "/core/v1/admin/edges", map[string]any{"name": "edge", "object_url": "https://objects.example"}},
		{"getEdge", "GET", edgePath, nil},
		{"updateEdge", "PATCH", edgePath, map[string]any{"name": "edge"}},
		{"deleteEdge", "DELETE", edgePath, nil},
		{"createEdgeEnrolmentCode", "POST", edgePath + "/enrolment-code", nil},
		{"getEdgePolicyAdmin", "GET", edgePath + "/policy", nil},
		{"purgeEdge", "POST", edgePath + "/purge", nil},
		{"rebuildEdgeSearch", "POST", edgePath + "/search/video/rebuild", nil},
		{"dropEdgeSearch", "DELETE", edgePath + "/search/video", nil},
		{"listKeptObjects", "POST", "/core/v1/objects/kept", map[string]any{"blob_ids": []string{missingID}}},
		{"getPublication", "GET", "/core/v1/publications/" + missingID, nil},
		{"resolveArtworkObjects", "POST", "/api/v1/artwork/objects", map[string]any{"images": []any{map[string]any{"id": e.f.MatrixPosterID, "size": "small"}}}},
	} {
		step(s.id, s.method, s.path, adminTok, s.body, 501)
	}
	// No core stream is served before the native lane: every ticket gets
	// the uniform 404, with no body and nothing a cache may keep.
	covered["getCoreStream"] = true
	if r := e.do("GET", "/core/v1/streams/"+strings.Repeat("A", 40), "", nil); r.status != 404 || len(r.body) != 0 || r.header.Get("Cache-Control") != "no-store" {
		t.Errorf("getCoreStream: %d %q %q", r.status, r.header.Get("Cache-Control"), r.body)
	}
	// Libraries and sharing, with each of their refusals.
	// Alice's earlier token was signed out; she signs in again.
	aliceTok, _, _ = login("sub-alice", "Alice", "dev-a4")
	revisions := access.New(e.f.DB, testKeys{}, nil)
	libsBefore, _ := revisions.Revision(ctx)
	clr := step("createLibrary", "POST", "/core/v1/libraries", adminTok, map[string]any{"name": "Shared films", "kind": "movies"}, 201)
	coreLibID, _ := get(clr)["id"].(string)
	if get(clr)["source_mode"] != "vault" {
		t.Errorf("createLibrary without source_mode: %s", clr.body)
	}
	step("createLibrary", "POST", "/core/v1/libraries", adminTok, map[string]any{"name": "Pods", "kind": "podcasts", "source_mode": "native", "native_folder": map[string]any{"root": "r", "path": "p"}}, 422)
	step("createLibrary", "POST", "/core/v1/libraries", aliceTok, map[string]any{"name": "Tunes", "kind": "music", "source_mode": "native", "native_folder": map[string]any{"root": "r", "path": "p"}}, 403)
	step("createLibrary", "POST", "/core/v1/libraries", adminTok, map[string]any{"name": "Tunes", "kind": "music", "source_mode": "native", "native_folder": map[string]any{"root": "r", "path": "p"}}, 409)
	step("createLibrary", "POST", "/core/v1/libraries", aliceTok, map[string]any{"name": "Mine", "kind": "music"}, 403)
	step("core.listLibraries", "GET", "/core/v1/libraries", adminTok, nil, 200)
	step("core.listLibraries", "GET", "/core/v1/libraries?all=true", aliceTok, nil, 403)
	step("core.getLibrary", "GET", "/core/v1/libraries/"+coreLibID, adminTok, nil, 200)
	step("core.getLibrary", "GET", "/core/v1/libraries/"+coreLibID, aliceTok, nil, 404)
	step("updateLibrary", "PATCH", "/core/v1/libraries/"+coreLibID, adminTok, map[string]any{"source_mode": "native"}, 400)
	step("updateLibrary", "PATCH", "/core/v1/libraries/"+coreLibID, adminTok, map[string]any{"name": "Shared films 2"}, 200)
	cshr := step("createShare", "POST", "/core/v1/shares", adminTok, map[string]any{"resource": map[string]any{"kind": "library", "id": coreLibID}, "grantee": map[string]any{"kind": "user", "user_id": aliceID}, "action": "view"}, 201)
	shareID, _ := get(cshr)["id"].(string)
	step("createShare", "POST", "/core/v1/shares", adminTok, map[string]any{"resource": map[string]any{"kind": "library", "id": coreLibID}, "grantee": map[string]any{"kind": "user", "user_id": aliceID}, "action": "view"}, 409)
	step("createShare", "POST", "/core/v1/shares", aliceTok, map[string]any{"resource": map[string]any{"kind": "library", "id": coreLibID}, "grantee": map[string]any{"kind": "everyone"}, "action": "view"}, 403)
	step("createShare", "POST", "/core/v1/shares", aliceTok, map[string]any{"resource": map[string]any{"kind": "library", "id": missingID}, "grantee": map[string]any{"kind": "everyone"}, "action": "view"}, 404)
	step("listShares", "GET", "/core/v1/shares?library_id="+coreLibID, adminTok, nil, 200)
	step("getShare", "GET", "/core/v1/shares/"+shareID, aliceTok, nil, 200)
	step("updateShare", "PATCH", "/core/v1/shares/"+shareID, adminTok, map[string]any{"revision": 1, "action": "download"}, 200)
	step("updateShare", "PATCH", "/core/v1/shares/"+shareID, adminTok, map[string]any{"revision": 1, "action": "view"}, 409)
	step("updateShare", "PATCH", "/core/v1/shares/"+shareID, aliceTok, map[string]any{"revision": 2, "action": "view"}, 403)
	step("listSharedWithMe", "GET", "/core/v1/me/shared-with-me", aliceTok, nil, 200)
	step("getMyAccess", "GET", "/core/v1/me/access", aliceTok, nil, 200)
	step("listShareRecipients", "GET", "/core/v1/share-recipients?q=a", adminTok, nil, 200)
	step("core.getLibrary", "GET", "/core/v1/libraries/"+coreLibID, aliceTok, nil, 200)
	step("updateLibrary", "PATCH", "/core/v1/libraries/"+coreLibID, aliceTok, map[string]any{"name": "Taken"}, 403)
	step("updateLibrary", "PATCH", "/core/v1/libraries/"+coreLibID, adminTok, map[string]any{"owner_id": aliceID}, 200)
	step("revokeShare", "DELETE", "/core/v1/shares/"+missingID, aliceTok, nil, 404)
	if r := e.do("DELETE", "/api/v1/admin/users/"+aliceID, adminTok, nil); r.status != 409 || !strings.Contains(string(r.body), "owner_has_libraries") {
		t.Errorf("deleting an owner: %d %s", r.status, r.body)
	}
	step("deleteLibrary", "DELETE", "/core/v1/libraries/"+coreLibID, aliceTok, nil, 204)
	step("deleteLibrary", "DELETE", "/core/v1/libraries/"+coreLibID, aliceTok, nil, 404)
	if libsAfter, _ := revisions.Revision(ctx); libsAfter <= libsBefore {
		t.Errorf("access revision %d after the library changes, was %d", libsAfter, libsBefore)
	}
	covered["putEdgePolicy"] = true
	if r := e.doHeaders("PUT", edgePath+"/policy", adminTok, map[string]any{"revision": 0, "services": map[string]any{}, "hot": map[string]any{"max_bytes": 0}, "cold": map[string]any{"max_bytes": 0}, "placements": []any{}, "purge_seq": 0}, map[string]string{"If-Match": `"0"`}); r.status != 501 {
		t.Errorf("putEdgePolicy: %d %s", r.status, r.body)
	}

	outTok, _, _ := login("sub-alice", "Alice", "dev-a3")
	step("signOut", "POST", "/core/v1/auth/sign-out", outTok, nil, 204)
	step("getMe", "GET", "/core/v1/me", outTok, nil, 401)

	var missing []string
	for id := range ops {
		if !covered[id] {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("operations never exercised: %v", missing)
	}
	t.Logf("%d operations conform; problem codes seen: %v", len(covered), len(pc.seen))
	_ = fmt.Sprint
}

func mustUserID(t *testing.T, e *env, tok string) string {
	t.Helper()
	var u struct {
		ID string `json:"id"`
	}
	e.mustJSON(e.do("GET", "/core/v1/me", tok, nil), 200, &u)
	return u.ID
}
