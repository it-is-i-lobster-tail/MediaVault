package ctl

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// The playback fake implements the play-session, signed-media, progress,
// home and event routes over newFake's sign-in, following the spec: signed
// URLs authorise themselves and every failure on them is the same 404.

const (
	itemMovie  = "aaaaaaaa-0000-4000-8000-000000000001" // MP4, plays directly
	itemEp1    = "aaaaaaaa-0000-4000-8000-000000000002" // MKV, HLS, has a next episode
	itemEp2    = "aaaaaaaa-0000-4000-8000-000000000003"
	itemHEVC   = "aaaaaaaa-0000-4000-8000-000000000004" // HEVC 10-bit MKV
	deviceMain = "33333333-3333-4333-8333-333333333333" // newFake's device
	devicePeer = "44444444-4444-4444-8444-444444444444"
	peerToken  = "secret-peer-access"
	fakeDurMS  = 45_000
)

type fakeItem struct {
	id, kind, title, container, codec string
	bitDepth                          int
	next                              string
	audio                             int // audio tracks
	subs                              []string
}

var fakeItems = []fakeItem{
	{id: itemMovie, kind: "movie", title: "Direct Film", container: "mp4", codec: "h264", bitDepth: 8, audio: 1, subs: []string{"x5"}},
	{id: itemEp1, kind: "episode", title: "Pilot", container: "mkv", codec: "h264", bitDepth: 8, next: itemEp2, audio: 2, subs: []string{"e2", "e3"}},
	{id: itemEp2, kind: "episode", title: "Second", container: "mkv", codec: "h264", bitDepth: 8, audio: 1},
	{id: itemHEVC, kind: "movie", title: "Deep Colour", container: "mkv", codec: "hevc", bitDepth: 10, audio: 1},
}

func fakeItemByID(id string) (fakeItem, bool) {
	for _, it := range fakeItems {
		if it.id == id {
			return it, true
		}
	}
	return fakeItem{}, false
}

type fakeUD struct {
	played    bool
	playCount int
	pos       int64
	last      int64
}

type fakePS struct {
	id, item, device, mode string
	tokens                 []string
	stopped                bool
	state                  string
	pos                    int64
	counted                bool
	created, ended         int64
}

type playFake struct {
	*fakeServer
	t *testing.T

	pmu        sync.Mutex
	sessions   map[string]*fakePS
	ud         map[string]*fakeUD
	streams    map[string]chan string // device -> event frames
	evID       int
	violations []string
	stopBodies []string
	signedHits int

	// Knobs for hostile and broken servers.
	master       func(ps *fakePS) string // replaces the multivariant playlist
	dropUserData bool                    // never publish user_data.changed
	noHeaders    bool                    // omit the signed-response headers
	serveStopped bool                    // keep serving URLs after stop
}

func newPlayFake(t *testing.T) *playFake {
	p := &playFake{fakeServer: newFake(t), t: t, sessions: map[string]*fakePS{}, ud: map[string]*fakeUD{}, streams: map[string]chan string{}}
	p.extra = map[string]string{peerToken: devicePeer}
	p.listItems = func(url.Values) []any {
		var out []any
		for _, it := range fakeItems {
			out = append(out, p.summary(it))
		}
		return out
	}
	p.itemDetail = func(id string) (any, bool) {
		it, ok := fakeItemByID(id)
		if !ok {
			return nil, false
		}
		return p.detailOf(it), true
	}
	m, a := p.mux, p.authed
	m.HandleFunc("POST /api/v1/playback/sessions", a(p.create))
	m.HandleFunc("GET /api/v1/playback/sessions/{id}", a(p.get))
	m.HandleFunc("GET /api/v1/playback/sessions", a(p.list))
	m.HandleFunc("POST /api/v1/playback/sessions/{id}/progress", a(p.progress))
	m.HandleFunc("DELETE /api/v1/playback/sessions/{id}", a(p.stop))
	m.HandleFunc("PUT /api/v1/items/{id}/progress", a(p.setProgress))
	m.HandleFunc("DELETE /api/v1/items/{id}/played", a(p.unplayed))
	m.HandleFunc("GET /api/v1/home", a(p.home))
	m.HandleFunc("GET /api/v1/events", a(p.events))
	m.HandleFunc("GET /api/v1/play/{id}/{tok}/{res...}", p.signed)
	m.HandleFunc("HEAD /api/v1/play/{id}/{tok}/{res...}", p.signed)
	return p
}

// device names the device of the request's bearer token.
func (p *playFake) device(r *http.Request) string {
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	p.mu.Lock()
	defer p.mu.Unlock()
	if d := p.extra[tok]; d != "" {
		return d
	}
	return deviceMain
}

func (p *playFake) userData(id string) *fakeUD {
	u := p.ud[id]
	if u == nil {
		u = &fakeUD{}
		p.ud[id] = u
	}
	return u
}

func udJSON(u *fakeUD) map[string]any {
	return map[string]any{"played": u.played, "play_count": u.playCount, "favourite": false, "position_ms": u.pos, "last_played_at": u.last}
}

func (p *playFake) summary(it fakeItem) map[string]any {
	p.pmu.Lock()
	ud := udJSON(p.userData(it.id))
	p.pmu.Unlock()
	return map[string]any{"id": it.id, "library_id": libID, "kind": it.kind, "title": it.title, "sort_title": strings.ToLower(it.title),
		"child_count": 0, "added_at": 1, "artwork": map[string]any{}, "user_data": ud}
}

func (p *playFake) detailOf(it fakeItem) map[string]any {
	d := p.summary(it)
	vr := "sdr"
	d["genres"], d["studios"], d["people"], d["extras"], d["external_ids"] = []any{}, []any{}, []any{}, []any{}, map[string]any{}
	d["versions"] = []any{map[string]any{
		"id": "bbbbbbbb-0000-4000-8000-" + it.id[24:], "name": "", "size": 5000, "missing": false, "duration_ms": fakeDurMS,
		"parts":         []any{map[string]any{"id": "cccccccc-0000-4000-8000-" + it.id[24:], "index": 0, "size": 5000}},
		"video_streams": []any{map[string]any{"index": 0, "codec": it.codec, "width": 1280, "height": 720, "default": true, "bit_depth": it.bitDepth, "video_range": vr}},
		"audio_streams": []any{}, "subtitle_streams": []any{},
	}}
	if it.next != "" {
		d["next_episode_id"] = it.next
	}
	return d
}

func newToken() string {
	b := make([]byte, 40)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newUUID() string {
	b := make([]byte, 16)
	rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// publish sends an event to every open stream of the user. Caller holds pmu.
func (p *playFake) publish(typ string, data any) {
	if typ == "user_data.changed" && p.dropUserData {
		return
	}
	p.evID++
	b, _ := json.Marshal(data)
	frame := fmt.Sprintf("id: %d\nevent: %s\ndata: %s\n\n", p.evID, typ, b)
	for _, ch := range p.streams {
		select {
		case ch <- frame:
		default:
		}
	}
}

func (p *playFake) udEvent(id string) {
	u := p.userData(id)
	p.publish("user_data.changed", map[string]any{"item_id": id, "played": u.played, "play_count": u.playCount, "favourite": false, "position_ms": u.pos, "last_played_at": u.last})
}

// applyProgress follows setItemProgress's rules. Caller holds pmu.
func (p *playFake) applyProgress(id string, pos int64, ps *fakePS) {
	u := p.userData(id)
	u.last = time.Now().UnixMilli()
	switch {
	case pos < 30_000 || pos*20 < fakeDurMS:
		u.pos = 0
	case pos*10 >= fakeDurMS*9:
		u.played, u.pos = true, 0
		if ps == nil || !ps.counted {
			u.playCount++
		}
		if ps != nil {
			ps.counted = true
		}
	default:
		u.pos = pos
	}
}

func (p *playFake) sessionJSON(ps *fakePS) map[string]any {
	it, _ := fakeItemByID(ps.item)
	base := playPrefix + ps.id + "/" + ps.tokens[len(ps.tokens)-1] + "/"
	u := base + "file"
	if ps.mode == "hls" {
		u = base + "hls/master.m3u8"
	}
	var audio, subs []any
	for i := 0; i < it.audio; i++ {
		audio = append(audio, map[string]any{"stream": i + 1, "codec": "aac", "channels": 2, "default": i == 0, "delivery": "copy", "selected": i == 0,
			"name": fmt.Sprintf("Track %d", i+1)})
	}
	for _, k := range it.subs {
		sub := map[string]any{"key": k, "format": "srt", "forced": false, "sdh": false, "default": false, "name": k,
			"external": k[0] == 'x', "deliverable": true}
		if !ps.stopped {
			sub["url"] = base + "subs/" + k + ".vtt"
		}
		subs = append(subs, sub)
	}
	if audio == nil {
		audio = []any{}
	}
	if subs == nil {
		subs = []any{}
	}
	out := map[string]any{"id": ps.id, "item_id": ps.item, "media_file_id": "cccccccc-0000-4000-8000-" + it.id[24:], "mode": ps.mode,
		"device_id": ps.device, "state": ps.state, "position_ms": ps.pos, "created_at": ps.created,
		"duration_ms": fakeDurMS, "resume_position_ms": p.userData(ps.item).pos,
		"part_index": 0, "part_count": 1, "part_offset_ms": 0, "chapters": []any{},
		"video": map[string]any{"codec": it.codec, "width": 1280, "height": 720, "hdr": "sdr", "frame_rate": 24.0, "delivery": "copy",
			"source_codec": it.codec, "source_width": 1280, "source_height": 720, "variants": []any{}},
		"audio_tracks": audio, "subtitle_tracks": subs}
	if ps.stopped {
		out["ended_at"] = ps.ended
	} else {
		out["url"], out["expires_at"] = u, time.UnixMilli(ps.created).Add(24*time.Hour).Truncate(time.Second).UnixMilli()
	}
	if it.next != "" {
		out["next_item_id"] = it.next
	}
	return out
}

func (p *playFake) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ItemID       string `json:"item_id"`
		Prefer       string `json:"prefer"`
		Capabilities struct {
			VideoCodecs []string  `json:"video_codecs"`
			Containers  *[]string `json:"containers"`
		} `json:"capabilities"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Capabilities.VideoCodecs) == 0 {
		problem(w, 400, "Bad request", "bad body", "invalid_request")
		return
	}
	it, ok := fakeItemByID(req.ItemID)
	if !ok {
		problem(w, 404, "Not found", "no such item", "not_found")
		return
	}
	if !slices.Contains(req.Capabilities.VideoCodecs, it.codec) {
		problem(w, 422, "Unprocessable", "needs transcoding", "playback_unsupported")
		return
	}
	mode := "hls"
	if it.container == "mp4" && req.Prefer != "hls" && (req.Capabilities.Containers == nil || slices.Contains(*req.Capabilities.Containers, "mp4")) {
		mode = "direct"
	}
	if req.Prefer == "direct" && mode != "direct" {
		problem(w, 422, "Unprocessable", "cannot play directly", "playback_unsupported")
		return
	}
	dev := p.device(r)
	p.pmu.Lock()
	defer p.pmu.Unlock()
	now := time.Now().UnixMilli()
	for _, old := range p.sessions {
		if old.device == dev && !old.stopped {
			old.stopped, old.state, old.ended = true, "ended", now
		}
	}
	ps := &fakePS{id: newUUID(), item: it.id, device: dev, mode: mode, tokens: []string{newToken()}, state: "playing", created: now}
	p.sessions[ps.id] = ps
	p.publish("playback.started", map[string]any{"play_session_id": ps.id, "device_id": dev, "item_id": it.id, "position_ms": 0, "state": "playing"})
	writeJSON(w, 201, p.sessionJSON(ps))
}

// own finds a live play session of the caller's user; an ended one is 404
// play_session_ended (the fake has one user).
func (p *playFake) own(w http.ResponseWriter, r *http.Request) *fakePS {
	ps := p.sessions[r.PathValue("id")]
	switch {
	case ps == nil:
		problem(w, 404, "Not found", "no such play session", "not_found")
		return nil
	case ps.stopped:
		problem(w, 404, "Not found", "the play session has ended", "play_session_ended")
		return nil
	}
	return ps
}

func (p *playFake) get(w http.ResponseWriter, r *http.Request) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	if ps := p.own(w, r); ps != nil {
		writeJSON(w, 200, p.sessionJSON(ps))
	}
}

func (p *playFake) list(w http.ResponseWriter, r *http.Request) {
	p.pmu.Lock()
	defer p.pmu.Unlock()
	items := []any{}
	for _, ps := range p.sessions {
		if !ps.stopped {
			items = append(items, p.sessionJSON(ps))
		}
	}
	writeJSON(w, 200, map[string]any{"items": items, "next_cursor": nil})
}

func (p *playFake) progress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PositionMS *int64 `json:"position_ms"`
		State      string `json:"state"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PositionMS == nil || (req.State != "playing" && req.State != "paused") {
		problem(w, 400, "Bad request", "bad body", "invalid_request")
		return
	}
	p.pmu.Lock()
	defer p.pmu.Unlock()
	ps := p.own(w, r)
	if ps == nil {
		return
	}
	ps.pos, ps.state = *req.PositionMS, req.State
	p.publish("playback.progress", map[string]any{"play_session_id": ps.id, "device_id": ps.device, "item_id": ps.item, "position_ms": ps.pos, "state": req.State})
	p.applyProgress(ps.item, ps.pos, ps)
	p.udEvent(ps.item)
	w.WriteHeader(204)
}

func (p *playFake) stop(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	var req struct {
		PositionMS *int64 `json:"position_ms"`
	}
	if len(b) > 0 && json.Unmarshal(b, &req) != nil {
		problem(w, 400, "Bad request", "bad body", "invalid_request")
		return
	}
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.stopBodies = append(p.stopBodies, string(b))
	ps := p.own(w, r)
	if ps == nil {
		return
	}
	ps.stopped, ps.state, ps.ended = true, "stopped", time.Now().UnixMilli()
	if req.PositionMS != nil {
		ps.pos = *req.PositionMS
	}
	p.publish("playback.stopped", map[string]any{"play_session_id": ps.id, "device_id": ps.device, "item_id": ps.item, "position_ms": ps.pos, "state": "stopped"})
	p.applyProgress(ps.item, ps.pos, ps)
	p.udEvent(ps.item)
	w.WriteHeader(204)
}

func (p *playFake) setProgress(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PositionMS *int64 `json:"position_ms"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.PositionMS == nil {
		problem(w, 400, "Bad request", "bad body", "invalid_request")
		return
	}
	id := r.PathValue("id")
	if _, ok := fakeItemByID(id); !ok {
		problem(w, 404, "Not found", "no such item", "not_found")
		return
	}
	p.pmu.Lock()
	defer p.pmu.Unlock()
	p.applyProgress(id, *req.PositionMS, nil)
	p.udEvent(id)
	writeJSON(w, 200, udJSON(p.userData(id)))
}

func (p *playFake) unplayed(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p.pmu.Lock()
	defer p.pmu.Unlock()
	u := p.userData(id)
	u.played = false
	p.udEvent(id)
	writeJSON(w, 200, udJSON(u))
}

func (p *playFake) home(w http.ResponseWriter, r *http.Request) {
	var cont, next []any
	for _, it := range fakeItems {
		p.pmu.Lock()
		u := *p.userData(it.id)
		nu := p.userData(it.next)
		nextPlayed := nu.played
		p.pmu.Unlock()
		if u.pos > 0 && !u.played {
			cont = append(cont, p.summary(it))
		}
		if it.next != "" && u.played && !nextPlayed {
			n, _ := fakeItemByID(it.next)
			next = append(next, p.summary(n))
		}
	}
	if cont == nil {
		cont = []any{}
	}
	if next == nil {
		next = []any{}
	}
	writeJSON(w, 200, map[string]any{"continue_watching": cont, "next_up": next, "favourites": []any{}, "latest": []any{}})
}

func (p *playFake) events(w http.ResponseWriter, r *http.Request) {
	dev := p.device(r)
	ch := make(chan string, 64)
	p.pmu.Lock()
	if old := p.streams[dev]; old != nil {
		close(old) // one stream per device
	}
	p.streams[dev] = ch
	p.evID++
	hello := fmt.Sprintf("id: %d\nevent: hello\ndata: {\"server_time\":%d}\n\n", p.evID, time.Now().UnixMilli())
	p.pmu.Unlock()
	defer func() {
		p.pmu.Lock()
		if p.streams[dev] == ch {
			delete(p.streams, dev)
		}
		p.pmu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	fl := w.(http.Flusher)
	io.WriteString(w, "retry: 5000\n\n: ping\n\n"+hello)
	fl.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case f, ok := <-ch:
			if !ok {
				return
			}
			io.WriteString(w, f)
			fl.Flush()
		}
	}
}

var (
	fakeInit = []byte("\x00\x00\x00\x10ftypiso6\x00\x00\x00\x00")
	fakeSeg  = []byte("\x00\x00\x00\x10moof\x00\x00\x00\x08mfhd")
	fakeFile = append([]byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"), bytes.Repeat([]byte{'m'}, 5000)...)
)

// fakeSegments is the fake's segment plan: 45 s in 6 s segments.
var fakeSegments = []float64{6, 6, 6, 6, 6, 6, 6, 3}

func (p *playFake) signed(w http.ResponseWriter, r *http.Request) {
	notFound := func() { problem(w, 404, "Not found", "not found", "not_found") }
	p.pmu.Lock()
	p.signedHits++
	if r.Header.Get("Authorization") != "" {
		p.violations = append(p.violations, "Authorization sent to "+redactPlayPath(r.URL.Path))
	}
	ps := p.sessions[r.PathValue("id")]
	ok := ps != nil && slices.Contains(ps.tokens, r.PathValue("tok")) && (!ps.stopped || p.serveStopped)
	var it fakeItem
	if ok {
		it, _ = fakeItemByID(ps.item)
	}
	master := p.master
	p.pmu.Unlock()
	if !ok {
		notFound()
		return
	}
	res := r.PathValue("res")
	h := w.Header()
	if !p.noHeaders {
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
	}
	cache := func(playlist bool) {
		if p.noHeaders {
			return
		}
		if playlist {
			h.Set("Cache-Control", "private, no-store")
		} else {
			h.Set("Cache-Control", "private, max-age=3600")
		}
	}
	m3u8 := func(s string) {
		cache(true)
		h.Set("Content-Type", "application/vnd.apple.mpegurl")
		io.WriteString(w, s)
	}
	switch {
	case res == "file" && ps.mode == "direct":
		h.Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(fakeFile))
	case strings.HasPrefix(res, "subs/") && strings.HasSuffix(res, ".vtt") && slices.Contains(it.subs, strings.TrimSuffix(strings.TrimPrefix(res, "subs/"), ".vtt")):
		cache(false)
		h.Set("Content-Type", "text/vtt; charset=utf-8")
		io.WriteString(w, "WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n")
	case ps.mode != "hls" || !strings.HasPrefix(res, "hls/"):
		notFound()
	case res == "hls/master.m3u8":
		if master != nil {
			m3u8(master(ps))
			return
		}
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n")
		for i := 0; i < it.audio; i++ {
			fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"Track %d\",DEFAULT=%s,AUTOSELECT=YES,CHANNELS=\"2\",URI=\"a%d/media.m3u8\"\n", i+1, map[bool]string{true: "YES", false: "NO"}[i == 0], i+1)
		}
		for _, k := range it.subs {
			fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"%s\",URI=\"s%s/media.m3u8\"\n", k, k)
		}
		vc := map[string]string{"h264": "avc1.64001f", "hevc": "hvc1.2.4.L93.B0"}[it.codec]
		fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=900000,CODECS=\"%s,mp4a.40.2\",RESOLUTION=1280x720,FRAME-RATE=24.000,VIDEO-RANGE=SDR,AUDIO=\"aud\"\nv/media.m3u8\n", vc)
		m3u8(b.String())
	default:
		parts := strings.Split(strings.TrimPrefix(res, "hls/"), "/")
		if len(parts) != 2 {
			notFound()
			return
		}
		rend, file := parts[0], parts[1]
		isSub := strings.HasPrefix(rend, "s") && slices.Contains(it.subs, rend[1:])
		isAV := rend == "v" || (strings.HasPrefix(rend, "a") && rend[1:] != "" && func() bool { n, err := strconv.Atoi(rend[1:]); return err == nil && n >= 1 && n <= it.audio }())
		switch {
		case file == "media.m3u8" && isSub:
			m3u8(fmt.Sprintf("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:45\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXTINF:45.000,\n../../subs/%s.vtt\n#EXT-X-ENDLIST\n", rend[1:]))
		case file == "media.m3u8" && isAV:
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:6\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-MAP:URI=\"init.mp4\"\n")
			for i, d := range fakeSegments {
				fmt.Fprintf(&b, "#EXTINF:%.3f,\n%d.m4s\n", d, i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			m3u8(b.String())
		case file == "init.mp4" && isAV:
			cache(false)
			h.Set("Content-Type", "video/mp4")
			w.Write(fakeInit)
		case strings.HasSuffix(file, ".m4s") && isAV:
			n, err := strconv.Atoi(strings.TrimSuffix(file, ".m4s"))
			if err != nil || n < 0 || n >= len(fakeSegments) {
				notFound()
				return
			}
			cache(false)
			h.Set("Content-Type", "video/iso.segment")
			w.Write(fakeSeg)
		default:
			notFound()
		}
	}
}

// checkClean asserts that no signed request carried an Authorization header
// and that no request URL held an account token.
func (p *playFake) checkClean(t *testing.T) {
	t.Helper()
	p.pmu.Lock()
	v := slices.Clone(p.violations)
	p.pmu.Unlock()
	for _, s := range v {
		t.Error(s)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, u := range p.urls {
		if strings.Contains(u, "secret-") {
			t.Errorf("an account token in a URL: %s", u)
		}
	}
}

// addPeer writes a second profile, signed in as the same user on another
// device.
func (p *playFake) addPeer(t *testing.T) {
	t.Helper()
	b, _ := json.Marshal(profile{Server: p.srv.URL, AccessToken: peerToken, AccessExpiresAt: time.Now().Add(time.Hour).UnixMilli(),
		RefreshToken: "secret-peer-refresh", RefreshExpiresAt: time.Now().Add(time.Hour).UnixMilli(), UserID: "22222222-2222-4222-8222-222222222222", DeviceID: devicePeer})
	if err := os.WriteFile(filepath.Join(p.cfg, "mediavaultctl", "peer.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newSignedPlayFake(t *testing.T) *playFake {
	p := newPlayFake(t)
	signIn(t, p.fakeServer)
	return p
}

func (p *playFake) play(t *testing.T, args ...string) map[string]any {
	t.Helper()
	r := p.run(append([]string{"play", "--json"}, args...)...)
	if r.code != 0 {
		t.Fatalf("play %v: %d %s", args, r.code, r.stderr)
	}
	var ps map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &ps); err != nil {
		t.Fatalf("play output: %v\n%s", err, r.stdout)
	}
	return ps
}

func TestPlayRequestFromFlags(t *testing.T) {
	req, err := playRequest(itemMovie, "limited", "hls", 2, "dddddddd-0000-4000-8000-000000000001", "1m30s")
	if err != nil {
		t.Fatal(err)
	}
	if req.ItemID != itemMovie || string(*req.Prefer) != "hls" || *req.AudioStream != 2 || *req.MediaFileID == "" || *req.StartPositionMs != 90_000 {
		t.Errorf("request = %+v", req)
	}
	if req.Capabilities.MaxAudioChannels != 2 || len(req.Capabilities.VideoCodecs) != 1 {
		t.Errorf("limited capabilities = %+v", req.Capabilities)
	}
	for _, bad := range [][]string{{"nope", "auto", ""}, {"iphone", "fast", ""}, {"iphone", "auto", "-5"}, {"iphone", "auto", "soon"}} {
		if _, err := playRequest(itemMovie, bad[0], bad[1], -1, "", bad[2]); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	// Profiles are copies: changing one does not change the table.
	c, _ := capabilities("iphone")
	c.VideoCodecs[0] = "vp9"
	if again, _ := capabilities("iphone"); again.VideoCodecs[0] == "vp9" {
		t.Error("capabilities returned the shared table")
	}
}

func TestResumePoint(t *testing.T) {
	for dur, want := range map[int64]bool{0: false, 10_000: false, 35_000: false, 40_000: true, 45_000: true, 120_000: true, 3_600_000: true} {
		p, ok := resumePoint(dur)
		if ok != want {
			t.Errorf("resumePoint(%d) ok = %v", dur, ok)
		}
		if ok && (p < 30_000 || p*20 < dur || p*10 >= dur*9 || (dur > 600_000 && p > dur-60_000)) {
			t.Errorf("resumePoint(%d) = %d breaks the rules", dur, p)
		}
	}
}

func TestPlayAndFetch(t *testing.T) {
	p := newSignedPlayFake(t)
	ps := p.play(t, itemMovie, "--device-profile", "iphone")
	if ps["mode"] != "direct" {
		t.Fatalf("mode %v", ps["mode"])
	}
	r := p.run("play", "fetch", "--verbose", "--json", ps["id"].(string))
	if r.code != 0 {
		t.Fatalf("play fetch: %d %s %s", r.code, r.stdout, r.stderr)
	}
	tok := strings.Split(ps["url"].(string), "/")[5]
	if strings.Contains(r.stdout+r.stderr, tok) {
		t.Errorf("play fetch printed the URL signature:\n%s\n%s", r.stdout, r.stderr)
	}
	var out struct {
		Mode    string `json:"mode"`
		Fetched []struct {
			Resource string `json:"resource"`
			Status   int    `json:"status"`
			Bytes    int    `json:"bytes"`
			Range    string `json:"content_range"`
		} `json:"fetched"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Fetched) != 2 || out.Fetched[0].Resource != "file" || out.Fetched[0].Status != 206 || out.Fetched[0].Range != fmt.Sprintf("bytes 0-%d/%d", len(fakeFile)-1, len(fakeFile)) ||
		out.Fetched[1].Resource != "subs/x5.vtt" || out.Fetched[1].Status != 200 {
		t.Errorf("fetched = %+v", out.Fetched)
	}

	hls := p.play(t, itemEp1, "--prefer", "hls")
	r = p.run("play", "fetch", "--segments", "1", hls["id"].(string))
	if r.code != 0 {
		t.Fatalf("play fetch hls: %d %s %s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{"hls/master.m3u8", "hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "hls/a2/0.m4s", "hls/se3/media.m3u8", "subs/e2.vtt"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("play fetch did not fetch %s:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "hls/v/1.m4s") {
		t.Errorf("--segments 1 fetched a second segment:\n%s", r.stdout)
	}
	// A play session of another device ended this one: the server stopped
	// it, and a fetch now fails.
	if r := p.run("play", "fetch", ps["id"].(string)); r.code == 0 {
		t.Errorf("fetch of an ended play session succeeded:\n%s", r.stdout)
	}
	p.checkClean(t)
}

func TestPlayUnsupported(t *testing.T) {
	p := newSignedPlayFake(t)
	r := p.run("play", itemHEVC, "--device-profile", "limited")
	if r.code != ExitFailure || !strings.Contains(r.stderr, "playback_unsupported") {
		t.Errorf("exit %d: %s", r.code, r.stderr)
	}
	if r := p.run("play", itemHEVC, "--device-profile", "toaster"); r.code != ExitUsage {
		t.Errorf("unknown profile: exit %d", r.code)
	}
	r = p.run("play", itemHEVC)
	if r.code != 0 || !strings.Contains(r.stdout, "hls") || !strings.Contains(r.stdout, "== Audio") {
		t.Errorf("play text: %d %s %s", r.code, r.stdout, r.stderr)
	}
}

func TestProgressAndStop(t *testing.T) {
	p := newSignedPlayFake(t)
	id := p.play(t, itemMovie)["id"].(string)
	if r := p.run("progress", id, "31s", "--paused"); r.code != 0 || !strings.Contains(r.stdout, "31000ms (paused)") {
		t.Fatalf("progress: %d %s %s", r.code, r.stdout, r.stderr)
	}
	p.pmu.Lock()
	pos := p.ud[itemMovie].pos
	p.pmu.Unlock()
	if pos != 31_000 {
		t.Errorf("stored position %d", pos)
	}
	if r := p.run("stop", id); r.code != 0 {
		t.Fatalf("stop: %d %s", r.code, r.stderr)
	}
	if r := p.run("stop", "--position", "40000", id); r.code != ExitFailure || !strings.Contains(r.stderr, "play_session_ended") {
		t.Errorf("second stop: %d %s", r.code, r.stderr)
	}
	p.pmu.Lock()
	bodies := slices.Clone(p.stopBodies)
	p.pmu.Unlock()
	if len(bodies) != 2 || bodies[0] != "" || !strings.Contains(bodies[1], `"position_ms":40000`) {
		t.Errorf("stop bodies = %q (want none, then a position)", bodies)
	}
	if r := p.run("progress", id, "5"); r.code != ExitFailure || !strings.Contains(r.stderr, "play_session_ended") {
		t.Errorf("progress after stop: %d %s", r.code, r.stderr)
	}
	r := p.run("--json", "progress", "--item", itemMovie, "32000")
	if r.code != 0 || !strings.Contains(r.stdout, `"position_ms":32000`) {
		t.Errorf("progress --item: %d %s %s", r.code, r.stdout, r.stderr)
	}
	for _, bad := range [][]string{{"progress", id}, {"progress", id, "-1"}, {"progress", "--item", itemMovie, "1", "--paused"}, {"stop"}, {"stop", id, "--position", "x"}} {
		if r := p.run(bad...); r.code != ExitUsage {
			t.Errorf("%v: exit %d", bad, r.code)
		}
	}
	p.checkClean(t)
}

func TestEventsCommand(t *testing.T) {
	p := newSignedPlayFake(t)
	r := p.run("--json", "events", "--count", "1")
	if r.code != 0 {
		t.Fatalf("events: %d %s", r.code, r.stderr)
	}
	var ev struct {
		ID    string          `json:"id"`
		Event string          `json:"event"`
		Data  json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &ev); err != nil || ev.Event != "hello" || !strings.Contains(string(ev.Data), "server_time") {
		t.Errorf("events output %q: %v", r.stdout, err)
	}
	if r := p.run("events", "--timeout", "300ms"); r.code != 0 || !strings.Contains(r.stdout, "hello") {
		t.Errorf("events --timeout: %d %q %s", r.code, r.stdout, r.stderr)
	}
	if r := p.run("events", "--count", "3", "--timeout", "300ms"); r.code != ExitFailure || !strings.Contains(r.stderr, "1 of 3 events before the timeout") {
		t.Errorf("events short: %d %s", r.code, r.stderr)
	}
	if r := p.run("events", "--count", "-1"); r.code != ExitUsage {
		t.Errorf("negative count: exit %d", r.code)
	}
	p.checkClean(t)
}

func TestEventsNeedSignIn(t *testing.T) {
	p := newPlayFake(t)
	if r := p.run("events", "--count", "1"); r.code != ExitAuth {
		t.Errorf("events signed out: exit %d %s", r.code, r.stderr)
	}
}

func summaryCounts(t *testing.T, out, flow string) (int, int) {
	t.Helper()
	var pass, fail int
	if _, err := fmt.Sscanf(out[strings.LastIndex(out, flow+": "):], flow+": %d passed, %d failed", &pass, &fail); err != nil {
		t.Fatalf("no summary in:\n%s", out)
	}
	return pass, fail
}

func TestCheckPlayback(t *testing.T) {
	p := newSignedPlayFake(t)
	r := p.run("check", "playback", "--profiles", "iphone,limited", "--probe=false")
	t.Logf("check playback:\n%s", r.stdout)
	pass, fail := summaryCounts(t, r.stdout, "playback")
	if r.code != 0 || fail != 0 {
		t.Fatalf("check playback: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{
		"item " + itemMovie + ` "Direct Film" profile iphone: direct`,
		"item " + itemMovie + ` "Direct Film" profile iphone prefer hls: hls`,
		"item " + itemEp1 + ` "Pilot" profile limited: hls`,
		"item " + itemHEVC + ` "Deep Colour" profile limited: playback_unsupported`,
		"item " + itemHEVC + ` "Deep Colour" profile iphone: hls`,
	} {
		if !strings.Contains(r.stdout, "PASS "+want+"\n") {
			t.Errorf("no PASS %s in:\n%s", want, r.stdout)
		}
	}
	if pass < 9 {
		t.Errorf("only %d passes", pass)
	}
	p.pmu.Lock()
	for _, ps := range p.sessions {
		if !ps.stopped {
			t.Errorf("play session %s left running", ps.id)
		}
	}
	p.pmu.Unlock()
	p.checkClean(t)
	if r := p.run("check", "playback", "--profiles", "nope"); r.code != ExitUsage {
		t.Errorf("unknown profile: exit %d", r.code)
	}
}

// TestCheckPlaybackHostile: a server that hands out URIs pointing elsewhere,
// or serves media wrongly, fails the check, and mediavaultctl never requests
// anything outside the play session's signed prefix.
func TestCheckPlaybackHostile(t *testing.T) {
	evil := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "#EXTM3U\n") })
	variant := func(uri string) func(*fakePS) string {
		return func(*fakePS) string {
			return "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1.64001f\",RESOLUTION=1280x720\n" + uri + "\n"
		}
	}
	cases := map[string]struct {
		set  func(p *playFake)
		want string
	}{
		"absolute URI elsewhere": {func(p *playFake) { p.master = variant(evil.srv.URL + "/v/media.m3u8") }, "not a plain relative path"},
		"absolute URI to itself": {func(p *playFake) {
			p.master = func(ps *fakePS) string {
				return variant(p.srv.URL + playPrefix + ps.id + "/" + ps.tokens[len(ps.tokens)-1] + "/hls/v/media.m3u8")(ps)
			}
		}, "not a plain relative path"},
		"network-path URI": {func(p *playFake) { p.master = variant("//" + strings.TrimPrefix(evil.srv.URL, "http://") + "/x") }, "not relative"},
		"absolute path":    {func(p *playFake) { p.master = variant("/core/v1/me") }, "not relative"},
		"escaping path":    {func(p *playFake) { p.master = variant("../../../../me") }, "leaves the play session's signed prefix"},
		"another session": {func(p *playFake) {
			p.master = variant("../../../" + newUUID() + "/" + newToken() + "/hls/v/media.m3u8")
		}, "leaves the play session's signed prefix"},
		"query string":      {func(p *playFake) { p.master = variant("v/media.m3u8?x=1") }, "not a plain relative path"},
		"not a playlist":    {func(p *playFake) { p.master = func(*fakePS) string { return "<html>" } }, "not a playlist"},
		"missing headers":   {func(p *playFake) { p.noHeaders = true }, "want nosniff"},
		"served after stop": {func(p *playFake) { p.serveStopped = true }, "URL still served after stop"},
		"too many variants": {func(p *playFake) {
			p.master = func(*fakePS) string {
				return "#EXTM3U\n" + strings.Repeat("#EXT-X-STREAM-INF:BANDWIDTH=1\nv/media.m3u8\n", 100)
			}
		}, "more than"},
		"oversized playlist": {func(p *playFake) {
			p.master = func(*fakePS) string { return "#EXTM3U\n#" + strings.Repeat("x", maxPlaylist) }
		}, "over"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := newSignedPlayFake(t)
			c.set(p)
			r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
			if r.code != ExitFailure || !strings.Contains(r.stdout, "FAIL ") || !strings.Contains(r.stdout, c.want) {
				t.Errorf("exit %d, want a FAIL mentioning %q:\n%s\n%s", r.code, c.want, r.stdout, r.stderr)
			}
			p.checkClean(t)
		})
	}
	if s := evil.seen(); s != "" {
		t.Errorf("mediavaultctl followed a URI to another server:\n%s", s)
	}
}

func TestCheckProgress(t *testing.T) {
	p := newSignedPlayFake(t)
	p.addPeer(t)
	r := p.run("check", "progress", "--peer", "peer", "--wait", "5s")
	t.Logf("check progress:\n%s", r.stdout)
	_, fail := summaryCounts(t, r.stdout, "progress")
	if r.code != 0 || fail != 0 {
		t.Fatalf("check progress: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{
		"PASS peer stream opens with hello",
		"PASS peer sees playback.started",
		"PASS peer sees playback.progress paused",
		"PASS peer sees the resume position",
		`PASS item ` + itemEp1 + ` "Pilot": in the peer's continue watching`,
		"PASS peer sees the item played",
		`PASS item ` + itemEp1 + ` "Pilot": next up is the next episode ` + itemEp2,
		"progress on a stopped play session is 404",
		"PASS peer sees a manual resume position",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("missing %q in:\n%s", want, r.stdout)
		}
	}
	p.pmu.Lock()
	u := *p.ud[itemEp1]
	p.pmu.Unlock()
	if u.played || u.playCount != 1 {
		t.Errorf("item state not restored (play count stays): %+v", u)
	}
	p.checkClean(t)
}

func TestCheckProgressFailures(t *testing.T) {
	p := newSignedPlayFake(t)
	if r := p.run("check", "progress"); r.code != ExitUsage {
		t.Errorf("without --peer: exit %d", r.code)
	}
	if r := p.run("check", "progress", "--peer", "default"); r.code != ExitUsage {
		t.Errorf("peer is this profile: exit %d", r.code)
	}
	p.addPeer(t)
	p.dropUserData = true
	r := p.run("check", "progress", "--peer", "peer", "--wait", "500ms")
	if r.code != ExitFailure || !strings.Contains(r.stdout, "FAIL peer sees the resume position: user_data.changed: no such event within 500ms") {
		t.Errorf("without user_data events: exit %d\n%s", r.code, r.stdout)
	}
	// A peer on the same device is not a second device.
	p.mu.Lock()
	p.extra[peerToken] = deviceMain
	p.mu.Unlock()
	b, _ := os.ReadFile(filepath.Join(p.cfg, "mediavaultctl", "peer.json"))
	os.WriteFile(filepath.Join(p.cfg, "mediavaultctl", "peer.json"), bytes.Replace(b, []byte(devicePeer), []byte(deviceMain), 1), 0o600)
	if r := p.run("check", "progress", "--peer", "peer"); r.code != ExitFailure || !strings.Contains(r.stdout, "same device") {
		t.Errorf("same device: exit %d\n%s", r.code, r.stdout)
	}
}

// TestPlaySessionURLWithHost: a play session url on another origin than the
// server is refused before anything is fetched.
func TestPlaySessionURLWithHost(t *testing.T) {
	p := newSignedPlayFake(t)
	evil := newRecorder(t, nil)
	p.mux.HandleFunc("GET /api/v1/playback/sessions/evil", p.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"id": "evil", "item_id": itemMovie, "media_file_id": itemMovie, "mode": "direct",
			"url": evil.srv.URL + playPrefix + testPSID + "/" + testToken + "/file", "expires_at": 1, "duration_ms": 1, "resume_position_ms": 0,
			"video": map[string]any{"codec": "h264", "width": 1, "height": 1, "hdr": "sdr"}, "audio_tracks": []any{}, "subtitle_tracks": []any{}})
	}))
	r := p.run("play", "fetch", "evil")
	if r.code != ExitFailure || !strings.Contains(r.stderr, "not a signed path") {
		t.Errorf("exit %d: %s", r.code, r.stderr)
	}
	if evil.seen() != "" {
		t.Errorf("fetched from another origin: %s", evil.seen())
	}
}

// TestCheckAccessCoversSignedRoutes: check access asks for signed resources
// with a made-up signature and wants the same 404 problem for each.
func TestCheckAccessCoversSignedRoutes(t *testing.T) {
	p := newSignedPlayFake(t)
	r := p.run("check", "access")
	for _, res := range []string{"file", "hls/master.m3u8", "hls/v/media.m3u8", "hls/v/init.mp4", "hls/v/0.m4s", "subs/e0.vtt"} {
		if !strings.Contains(r.stdout, "PASS anonymous signed "+res+" GET /play/") {
			t.Errorf("no passing signed check for %s:\n%s", res, r.stdout)
		}
	}
	p.pmu.Lock()
	hits := p.signedHits
	p.pmu.Unlock()
	if hits != 6 {
		t.Errorf("%d signed requests, want 6", hits)
	}
}

func TestVariantProblems(t *testing.T) {
	fr := 23.976
	ps := &apigen.PlaySession{Video: apigen.PlaybackVideo{Codec: "hevc", Width: 3840, Height: 2160, FrameRate: &fr}}
	good := hlsVariant{URI: "v/media.m3u8", Attrs: map[string]string{"BANDWIDTH": "1", "CODECS": "hvc1.2.4.L150.B0,ec-3", "RESOLUTION": "3840x2160",
		"FRAME-RATE": "23.976", "VIDEO-RANGE": "PQ", "AUDIO": "aud"}}
	if probs := variantProblems(good, ps, map[string]bool{"aud": true}); len(probs) != 0 {
		t.Errorf("good variant: %v", probs)
	}
	bad := hlsVariant{URI: "v/media.m3u8", Attrs: map[string]string{"BANDWIDTH": "1", "CODECS": "avc1.64001f", "RESOLUTION": "1920x1080", "VIDEO-RANGE": "HDR", "AUDIO": "other"}}
	probs := strings.Join(variantProblems(bad, ps, map[string]bool{"aud": true}), "\n")
	for _, want := range []string{"no FRAME-RATE", "VIDEO-RANGE HDR", "RESOLUTION 1920x1080", "names no hevc", "AUDIO group other"} {
		if !strings.Contains(probs, want) {
			t.Errorf("missing %q in:\n%s", want, probs)
		}
	}
}

// TestRateLimitedRequestIsRetried: a 429 is waited out as Retry-After says
// and the request, body and all, is sent again.
func TestRateLimitedRequestIsRetried(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		n := len(bodies)
		mu.Unlock()
		if n == 1 {
			w.Header().Set("Retry-After", "1")
			problem(w, 429, "Too Many Requests", "slow down", "rate_limited")
			return
		}
		w.WriteHeader(204)
	}))
	defer srv.Close()
	c := &cmdCtx{env: Env{HTTPClient: &http.Client{}, Stderr: io.Discard}}
	req, _ := http.NewRequest("POST", srv.URL+"/x", strings.NewReader(`{"a":1}`))
	start := time.Now()
	resp, err := logDoer{c: c}.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 204 || len(bodies) != 2 || bodies[1] != `{"a":1}` || time.Since(start) < time.Second {
		t.Errorf("status %d, bodies %q after %s", resp.StatusCode, bodies, time.Since(start))
	}
	for in, want := range map[string]time.Duration{"": time.Second, "x": time.Second, "0": time.Second, "3": 3 * time.Second, "3600": 30 * time.Second} {
		if got := retryAfter(in); got != want {
			t.Errorf("retryAfter(%q) = %s", in, got)
		}
	}
}

// TestCheckPlaybackUnderPrefix: a server behind a reverse proxy's path
// prefix. Every request, signed media included, goes below the prefix:
// the play session's url is appended to the whole base URL.
func TestCheckPlaybackUnderPrefix(t *testing.T) {
	p := newPlayFake(t)
	p.prefix = "/media/mediavault"
	signIn(t, p.fakeServer)
	r := p.run("check", "playback", "--profiles", "iphone", "--probe=false")
	if _, fail := summaryCounts(t, r.stdout, "playback"); r.code != 0 || fail != 0 {
		t.Fatalf("check playback under a prefix: exit %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	ps := p.play(t, itemMovie)
	if r := p.run("play", "fetch", ps["id"].(string)); r.code != 0 {
		t.Fatalf("play fetch under a prefix: %d %s", r.code, r.stderr)
	}
	p.pmu.Lock()
	hits := p.signedHits
	p.pmu.Unlock()
	p.mu.Lock()
	outside := slices.Clone(p.unprefixed)
	p.mu.Unlock()
	if hits == 0 || len(outside) != 0 {
		t.Fatalf("%d signed requests; requests outside the prefix: %v", hits, outside)
	}
	p.checkClean(t)
}

// TestPreparingIsRetried: 503 preparing (the server is building what the
// session needs) is waited out like a 429, with the same bounds, and so is
// 503 worker_unavailable on a signed media GET (a worker at its transcode
// cap); any other 503 is not retried.
func TestPreparingIsRetried(t *testing.T) {
	var mu sync.Mutex
	n := 0
	code := "preparing"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		n++
		first, c := n == 1, code
		mu.Unlock()
		if first {
			w.Header().Set("Retry-After", "1")
			problem(w, 503, "Service Unavailable", "preparing the media", c)
			return
		}
		w.WriteHeader(201)
	}))
	defer srv.Close()
	c := &cmdCtx{env: Env{HTTPClient: &http.Client{}, Stderr: io.Discard}}
	req, _ := http.NewRequest("POST", srv.URL+"/x", strings.NewReader(`{"a":1}`))
	resp, err := logDoer{c: c}.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 || n != 2 {
		t.Fatalf("preparing: status %d after %d requests", resp.StatusCode, n)
	}
	mu.Lock()
	n, code = 0, "worker_unavailable"
	mu.Unlock()
	req, _ = http.NewRequest("POST", srv.URL+"/x", strings.NewReader(`{"a":1}`))
	resp, err = logDoer{c: c}.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 503 || n != 1 || !strings.Contains(string(b), "worker_unavailable") {
		t.Fatalf("other 503: status %d after %d requests, body %s", resp.StatusCode, n, b)
	}
	mu.Lock()
	n = 0
	mu.Unlock()
	req, _ = http.NewRequest("GET", srv.URL+"/api/v1/play/x/y/hls/v0/3.m4s", nil)
	resp, err = logDoer{c: c}.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 || n != 2 {
		t.Fatalf("busy worker on a media GET: status %d after %d requests", resp.StatusCode, n)
	}
}

// TestFLACDeliveryAccepted: a session whose DTS track is delivered as flac
// (and an E-AC-3 Atmos track copied) decodes, and its variant, CODECS
// "fLaC" and CHANNELS="16/JOC" included, has no problems.
func TestFLACDeliveryAccepted(t *testing.T) {
	var ps apigen.PlaySession
	body := `{"video":{"codec":"h264","width":1920,"height":1080,"hdr":"sdr","delivery":"copy"},"audio_tracks":[
		{"stream":1,"codec":"flac","channels":8,"bit_rate":4400000,"default":true,"delivery":"flac","selected":true,"name":"TrueHD 7.1"},
		{"stream":2,"codec":"eac3","channels":6,"default":false,"delivery":"copy","atmos":true,"selected":false,"name":"Atmos"}]}`
	if err := json.Unmarshal([]byte(body), &ps); err != nil {
		t.Fatal(err)
	}
	if ps.AudioTracks[0].Delivery != apigen.AudioDeliveryFlac || ps.AudioTracks[1].Atmos == nil || !*ps.AudioTracks[1].Atmos {
		t.Fatalf("decoded %+v", ps.AudioTracks)
	}
	v := hlsVariant{URI: "v/media.m3u8", Attrs: map[string]string{"BANDWIDTH": "1", "CODECS": "avc1.640028,fLaC,ec-3", "RESOLUTION": "1920x1080",
		"VIDEO-RANGE": "SDR", "AUDIO": "audio"}}
	if probs := variantProblems(v, &ps, map[string]bool{"audio": true}); len(probs) != 0 {
		t.Errorf("variant: %v", probs)
	}
	if probs := audioCodecProblems(v.Attrs["CODECS"], []string{"flac", "eac3"}); len(probs) != 0 {
		t.Errorf("CODECS: %v", probs)
	}
	m, err := parseMaster([]byte("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"TrueHD 7.1\",DEFAULT=YES,AUTOSELECT=YES,CHANNELS=\"8\",URI=\"a1/media.m3u8\"\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",NAME=\"Atmos\",DEFAULT=NO,AUTOSELECT=YES,CHANNELS=\"16/JOC\",URI=\"a2/media.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1.640028,fLaC,ec-3\",RESOLUTION=1920x1080,VIDEO-RANGE=SDR,AUDIO=\"audio\"\nv/media.m3u8\n"))
	if err != nil || len(m.Media) != 2 || m.Media[1].Attrs["CHANNELS"] != "16/JOC" {
		t.Fatalf("parse: %v %+v", err, m)
	}
}

// sharingFails are the starts of a failure line of each sharing check.
func sharingFails() []string {
	var out []string
	for _, c := range sharingChecks {
		out = append(out, "FAIL user "+c.id+" ")
	}
	return out
}

// TestCheckAccessSharingRoutes: check access wants a 404 for a library or a
// share the user cannot see and a 200 for its own; a 403 that confirms
// someone else's library exists fails, and so does a body it did not send
// as valid.
func TestCheckAccessSharingRoutes(t *testing.T) {
	for _, tc := range []struct {
		name       string
		unseenLib  int
		want, deny []string
	}{
		{"designed", http.StatusNotFound, []string{
			"PASS user listLibraries GET /libraries: 200",
			"PASS user listLibraries GET /libraries: 403",
			"PASS user createLibrary POST /libraries: 403",
			"PASS user getLibrary GET /libraries/{library_id}: 404",
			"PASS user updateLibrary PATCH /libraries/{library_id}: 404",
			"PASS user deleteLibrary DELETE /libraries/{library_id}: 404",
			"PASS user listShares GET /shares: 200",
			"PASS user createShare POST /shares: 404",
			"PASS user getShare GET /shares/{share_id}: 404",
			"PASS user updateShare PATCH /shares/{share_id}: 404",
			"PASS user revokeShare DELETE /shares/{share_id}: 404",
			"PASS user listSharedWithMe GET /me/shared-with-me: 200",
			"PASS user getMyAccess GET /me/access: 200",
			"PASS user listShareRecipients GET /share-recipients: 200",
			"PASS user getLibrary GET /libraries/lib-own: 200",
			"PASS user getShare GET /shares/sh-own: 200",
			"PASS user getShare GET /shares/sh-held: 200",
			"PASS anonymous getMyAccess GET /me/access: 401",
		}, sharingFails()},
		{"forbidden", http.StatusForbidden, []string{
			"FAIL user getLibrary GET /libraries/{library_id}: got 403, want 404",
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSignedPlayFake(t)
			m, a := p.mux, p.authed
			page := func(items ...any) http.HandlerFunc {
				return a(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("all") == "true" {
						problem(w, 403, "Forbidden", "", "forbidden")
						return
					}
					writeJSON(w, 200, map[string]any{"items": items})
				})
			}
			ownLib := map[string]any{"id": "lib-own", "name": "Mine", "kind": "movies", "source_mode": "vault",
				"owner": map[string]any{"id": "u", "display_name": "U"}, "my_role": "owner", "can_download": true, "created_at": 1, "updated_at": 1}
			m.HandleFunc("GET /core/v1/libraries", page(ownLib))
			m.HandleFunc("GET /core/v1/shares", page(map[string]any{"id": "sh-own"}))
			m.HandleFunc("GET /core/v1/me/shared-with-me", page(map[string]any{"share_id": "sh-held"}))
			m.HandleFunc("GET /core/v1/share-recipients", page())
			m.HandleFunc("GET /core/v1/me/access", a(func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{"revision": 1}) }))
			byID := func(known string, unseen int, bodyOK func(map[string]any) bool) http.HandlerFunc {
				return a(func(w http.ResponseWriter, r *http.Request) {
					if r.Body != nil && r.ContentLength != 0 {
						var b map[string]any
						if err := json.NewDecoder(r.Body).Decode(&b); err != nil || !bodyOK(b) {
							problem(w, 400, "Bad request", "", "bad_request")
							return
						}
					}
					for _, id := range strings.Fields(known) {
						if r.PathValue("id") == id {
							writeJSON(w, 200, map[string]any{"id": id})
							return
						}
					}
					problem(w, unseen, "Not found", "", "not_found")
				})
			}
			whatever := func(map[string]any) bool { return true }
			m.HandleFunc("GET /core/v1/libraries/{id}", byID("lib-own", tc.unseenLib, whatever))
			m.HandleFunc("PATCH /core/v1/libraries/{id}", byID("", 404, func(b map[string]any) bool { return b["name"] != nil }))
			m.HandleFunc("DELETE /core/v1/libraries/{id}", byID("", 404, whatever))
			m.HandleFunc("GET /core/v1/shares/{id}", byID("sh-own sh-held", 404, whatever))
			m.HandleFunc("PATCH /core/v1/shares/{id}", byID("", 404, func(b map[string]any) bool { return b["revision"] != nil }))
			m.HandleFunc("DELETE /core/v1/shares/{id}", byID("", 404, whatever))
			m.HandleFunc("POST /core/v1/libraries", byID("", 403, func(b map[string]any) bool { return b["name"] != nil && b["kind"] != nil && b["owner_id"] != nil }))
			m.HandleFunc("POST /core/v1/shares", byID("", 404, func(b map[string]any) bool { return b["resource"] != nil && b["grantee"] != nil && b["action"] != nil }))
			r := p.run("check", "access")
			for _, w := range tc.want {
				if !strings.Contains(r.stdout, w) {
					t.Errorf("no %q in:\n%s", w, r.stdout)
				}
			}
			for _, d := range tc.deny {
				if strings.Contains(r.stdout, d) {
					t.Errorf("unexpected %q in:\n%s", d, r.stdout)
				}
			}
		})
	}
}

// TestCheckAccessTicketRoutes: check access sends a ticket route a made-up
// ticket of a ticket's shape and wants the uniform 404 with no body; a 200,
// or a 404 that carries a problem document, fails.
func TestCheckAccessTicketRoutes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter)
		want   string
	}{
		{"uniform", func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) }, "PASS anonymous getCoreStream GET /streams/{ticket}: uniform 404"},
		{"ok", func(w http.ResponseWriter) { w.WriteHeader(http.StatusOK) }, "FAIL anonymous getCoreStream GET /streams/{ticket}: got 200, want the uniform 404"},
		{"problem", func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"code":"not_found"}`))
		}, "FAIL anonymous getCoreStream GET /streams/{ticket}: 404 with 20 body bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newSignedPlayFake(t)
			var got []string
			var mu sync.Mutex
			p.mux.HandleFunc("GET /core/v1/streams/{ticket}", func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, r.PathValue("ticket"))
				mu.Unlock()
				tc.answer(w)
			})
			r := p.run("check", "access")
			if !strings.Contains(r.stdout, tc.want) {
				t.Errorf("no %q in:\n%s", tc.want, r.stdout)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(got) != 1 {
				t.Fatalf("%d stream requests, want 1", len(got))
			}
			b, err := base64.RawURLEncoding.DecodeString(got[0])
			if err != nil || len(got[0]) != 110 || len(b) != 82 || b[0] != 1 {
				t.Errorf("ticket %q is not shaped like one (%v)", got[0], err)
			}
		})
	}
}
