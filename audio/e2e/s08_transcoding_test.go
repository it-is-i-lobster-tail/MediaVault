//go:build neptone_system

package e2e

import (
	"bytes"
	"fmt"

	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(8, "transcoding", parallel, s08Transcoding) }

type mediaTarget struct {
	path    string // audio route
	reps    string // representations route
	listKey string // where representations sit in the representations body
	digest  string
	name    string
}

func (rt mediaTarget) rep(t testing.TB, c *harness.Client, profile string) harness.M {
	t.Helper()
	m := c.Get(t, rt.reps, harness.Quiet()).Want(200).M()
	for _, r := range m.Ms(rt.listKey) {
		if r.S("profile") == profile {
			return r
		}
	}
	return nil
}

// mediaPickUnready returns a target and profile whose representation is offered
// and not cached yet (other scenarios share the content-addressed cache).
func mediaPickUnready(t testing.TB, c *harness.Client, targets []mediaTarget, profiles []string, avoid map[string]bool) (mediaTarget, string, bool) {
	t.Helper()
	for _, p := range profiles {
		for _, rt := range targets {
			if avoid[rt.name+"/"+p] {
				continue
			}
			if r := rt.rep(t, c, p); r != nil && !r.B("ready") {
				avoid[rt.name+"/"+p] = true
				return rt, p, true
			}
		}
	}
	return mediaTarget{}, "", false
}

func mediaMetric(t testing.TB, h *harness.H, name string) float64 {
	t.Helper()
	return h.Op.Get(t, "/v1/admin/metrics", harness.Quiet()).Want(200).M().N("counters." + name)
}

func s08Transcoding(h *harness.H) {
	t := h.T
	synthetic := h.Env.FixtureSet == "synthetic"
	_, dev := h.Listener(t, "s08", "music-main", "books-main")
	liveBefore := mediaMetric(t, h, "transcode_live_started")

	h.Step("GET /v1/me reports the transcoder and each kind's ladder")
	me := dev.Get(t, "/v1/me").Want(200).M()
	if me.S("transcoding.lossy_codec") != "opus-mp4" || me.S("transcoding.lossless_codec") != "flac-mp4" || !me.B("transcoding.live_streaming") ||
		!slices.Equal(strs(me.L("transcoding.profiles.music")), []string{"original", "flac", "320", "160", "96", "24"}) ||
		!slices.Equal(strs(me.L("transcoding.profiles.audiobook")), []string{"original", "64", "32", "24"}) {
		t.Errorf("/v1/me transcoding: %v", me.O("transcoding"))
	}

	h.Step("representations: lossless source offers the whole ladder; lossy never upscales")
	// One track per codec: the synthetic format matrix, or on another
	// fixture set the shortest stereo track of each codec in music-main
	// (stereo, so the per-channel bitrate cap does not apply).
	var tracks []harness.M
	if synthetic {
		album := mediaAlbum(t, dev.Client, "", albumFormatMatrix)
		tracks = dev.Get(t, "/v1/albums/"+album.S("id")).Want(200).M().Ms("tracks")
	} else {
		tracks = pages(t, dev.Client, "/v1/music/tracks?library=music-main", "tracks")
	}
	byCodec := map[string]harness.M{}
	for _, tr := range tracks {
		cur := byCodec[tr.S("codec")]
		stereo, curStereo := tr.N("channels") >= 2, cur != nil && cur.N("channels") >= 2
		if cur == nil || (stereo && !curStereo) || (stereo == curStereo && tr.N("duration_ms") < cur.N("duration_ms")) {
			byCodec[tr.S("codec")] = tr
		}
	}
	h.Logf("codecs: %v", keys(byCodec))
	target := func(codec string) mediaTarget {
		tr := byCodec[codec]
		if tr == nil {
			t.Fatalf("no %s track among %d candidates", codec, len(tracks))
		}
		id := tr.S("id")
		return mediaTarget{path: "/v1/music/tracks/" + id + "/audio", reps: "/v1/music/tracks/" + id + "/representations", listKey: "representations", digest: tr.S("audio_version"), name: codec}
	}
	flac := dev.Get(t, target("flac").reps).Want(200).M()
	var profs []string
	for _, r := range flac.Ms("representations") {
		p := r.S("profile")
		profs = append(profs, p)
		if !strings.HasSuffix(r.S("url"), "/audio?profile="+p) && !(p == "original" && strings.HasSuffix(r.S("url"), "/audio")) {
			t.Errorf("representation %s url %q", p, r.S("url"))
		}
		switch p {
		case "original":
			if !r.B("ready") || r.S("sha256") != byCodec["flac"].S("audio_version") || r.IsNull("bytes") || !r.B("lossless") {
				t.Errorf("original representation: %v", r)
			}
		case "flac":
			if r.S("mime_type") != "audio/mp4; codecs=flac" || r.S("container") != "m4a" || !r.B("lossless") || r.IsNull("bit_depth") {
				t.Errorf("flac representation: %v", r)
			}
		default:
			if r.S("mime_type") != "audio/mp4; codecs=opus" || r.S("codec") != "opus" || r.S("container") != "m4a" || r.B("lossless") || !r.IsNull("bit_depth") || r.N("bitrate_kbps") != mediaAtoi(p) {
				t.Errorf("%s representation: %v", p, r)
			}
		}
		if !r.B("ready") && (!r.IsNull("bytes") || !r.IsNull("sha256")) {
			t.Errorf("unready %s representation with bytes/sha256: %v", p, r)
		}
	}
	if !slices.Equal(profs, []string{"original", "flac", "320", "160", "96", "24"}) || flac.S("audio_version") != byCodec["flac"].S("audio_version") || !flac.B("live_streaming") {
		t.Errorf("FLAC representations: profiles %v, body %v", profs, flac)
	}
	mp3 := target("mp3")
	mp3Bitrate := byCodec["mp3"].N("bitrate_kbps")
	var mp3Profiles []string
	for _, r := range dev.Get(t, mp3.reps).Want(200).M().Ms("representations") {
		p := r.S("profile")
		mp3Profiles = append(mp3Profiles, p)
		if p == "flac" {
			t.Errorf("a lossy source offers flac")
		}
		if n, e := strconv.Atoi(p); e == nil && float64(n) > 0.9*mp3Bitrate {
			t.Errorf("profile %s offered for a %v kbps MP3 (over 90%%)", p, mp3Bitrate)
		}
	}
	h.Logf("MP3 at %v kbps offers %v", mp3Bitrate, mp3Profiles)
	for _, p := range []string{"flac", "320", "160", "96"} {
		if !slices.Contains(mp3Profiles, p) {
			dev.Get(t, mp3.path+"?profile="+p).WantProblem(409, "profile_unavailable")
		}
	}

	h.Step("parameter errors")
	ft := target("flac")
	dev.Get(t, ft.path+"?profile=128", harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Get(t, ft.path+"?profile=96&profile=24", harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Get(t, ft.path+"?profile=96&t=1.2345", harness.Invalid()).WantProblem(400, "invalid_request")
	dev.Get(t, ft.path+"?profile=original&t=1").WantProblem(400, "t_requires_transcode")
	dev.Get(t, ft.path+"?t=1").WantProblem(400, "t_requires_transcode")
	dev.Get(t, ft.path+fmt.Sprintf("?profile=96&t=%d", int(byCodec["flac"].N("duration_ms")/1000)+10)).WantProblem(400, "start_out_of_range")
	orig := dev.Get(t, ft.path+"?profile=original", harness.Range("bytes=0-99")).Want(206)
	if orig.Header.Get("X-Neptone-Profile") != "original" || orig.Header.Get("X-Neptone-Representation-State") != "cached" {
		t.Errorf("profile=original headers: %v", orig.Header)
	}

	var targets []mediaTarget
	for _, c := range []string{"pcm", "alac", "flac", "aac", "vorbis"} {
		if byCodec[c] != nil {
			targets = append(targets, target(c))
		}
	}
	avoid := map[string]bool{}
	lossy := []string{"24", "96", "160", "320"}

	h.Step("uncached profile: live stream (a range from byte 0 is ignored), then cached with ranges")
	rt, prof, ok := mediaPickUnready(t, dev.Client, targets, lossy, avoid)
	if !ok {
		h.Logf("every candidate representation is already cached (warm stack): live-stream steps skipped")
	} else {
		h.Logf("live target %s profile %s", rt.name, prof)
		live := dev.Get(t, rt.path+"?profile="+prof, harness.Range("bytes=0-")).Want(200)
		mediaLiveHeaders(t, live, prof, rt.digest, "0.000", false)
		if len(live.Body) < 200 || !bytes.Equal(live.Body[4:8], []byte("ftyp")) {
			t.Errorf("live %s body (%d bytes) is not fragmented MP4", prof, len(live.Body))
		}
		if fin := live.Trailer.Get("X-Neptone-Representation-Final"); fin != "ready" && fin != "pending" {
			t.Errorf("live trailer X-Neptone-Representation-Final %q", fin)
		}
		var rep harness.M
		harness.Eventually(t, 120*time.Second, "representation "+prof+" cached after the live stream", func() bool {
			rep = rt.rep(t, dev.Client, prof)
			return rep != nil && rep.B("ready")
		})
		cached := dev.Get(t, rt.path+"?profile="+prof).Want(200)
		if sha(cached.Body) != rep.S("sha256") || cached.ETag() != rep.S("sha256") || int64(len(cached.Body)) != int64(rep.N("bytes")) ||
			cached.Header.Get("Content-Length") != strconv.Itoa(len(cached.Body)) || cached.Header.Get("Accept-Ranges") != "bytes" ||
			cached.Header.Get("X-Neptone-Representation-State") != "cached" || cached.Header.Get("X-Neptone-Profile") != prof {
			t.Errorf("cached %s: sha %s etag %q bytes %d/%v headers %v", prof, sha(cached.Body), cached.ETag(), len(cached.Body), rep.N("bytes"), cached.Header)
		}
		if i, j := bytes.Index(cached.Body, []byte("moov")), bytes.Index(cached.Body, []byte("mdat")); i < 0 || j < 0 || i > j {
			t.Errorf("cached MP4 is not faststart (moov at %d, mdat at %d)", i, j)
		}
		part := dev.Get(t, rt.path+"?profile="+prof, harness.Range("bytes=10-99")).Want(206)
		if !bytes.Equal(part.Body, cached.Body[10:100]) {
			t.Errorf("cached range returned the wrong bytes")
		}
		dev.Get(t, rt.path+"?profile="+prof, harness.IfNoneMatch(rep.S("sha256"))).Want(304)

		h.Step("?t= starts a live stream at the requested time, even when cached")
		seek := dev.Get(t, rt.path+"?profile="+prof+"&t=1.5").Want(200)
		mediaLiveHeaders(t, seek, prof, rt.digest, "", true)
		if st, e := strconv.ParseFloat(seek.Header.Get("X-Neptone-Start-Time"), 64); e != nil || st < 1.0 || st > 1.6 {
			t.Errorf("X-Neptone-Start-Time %q for t=1.5", seek.Header.Get("X-Neptone-Start-Time"))
		}
		if len(seek.Body) == 0 || len(seek.Body) >= len(live.Body)+4096 {
			t.Errorf("seek body %d bytes vs whole live stream %d", len(seek.Body), len(live.Body))
		}
	}

	h.Step("uncached profile with a range after byte 0: 409 representation_not_ready, completes in the background")
	rt2, prof2, ok2 := mediaPickUnready(t, dev.Client, targets, lossy, avoid)
	if !ok2 {
		h.Logf("no uncached representation left: not-ready step skipped")
	} else {
		nr := dev.Get(t, rt2.path+"?profile="+prof2, harness.Range("bytes=1000-")).WantProblem(409, "representation_not_ready")
		if nr.Header.Get("Retry-After") != "5" {
			t.Errorf("representation_not_ready Retry-After %q", nr.Header.Get("Retry-After"))
		}
		harness.Eventually(t, 120*time.Second, "background completion of "+rt2.name+"/"+prof2, func() bool {
			r := rt2.rep(t, dev.Client, prof2)
			return r != nil && r.B("ready")
		})
		dev.Get(t, rt2.path+"?profile="+prof2, harness.Range("bytes=1000-")).Want(206)
	}

	h.Step("HEAD on an uncached profile returns headers without starting an encoder")
	rt3, prof3, ok3 := mediaPickUnready(t, dev.Client, targets, lossy, avoid)
	if ok3 {
		hd := dev.Head(t, rt3.path+"?profile="+prof3).Want(200)
		if hd.Header.Get("X-Neptone-Profile") != prof3 || hd.Header.Get("X-Neptone-Media-Revision") != rt3.digest || len(hd.Body) != 0 {
			t.Errorf("HEAD %s: %v", prof3, hd.Header)
		}
		time.Sleep(3 * time.Second)
		after := rt3.rep(t, dev.Client, prof3)
		if after == nil || after.B("ready") {
			t.Errorf("HEAD made %s/%s ready (an encoder ran)", rt3.name, prof3)
		}

	}

	h.Step("player flow at 160 kbps: HEAD, one plain GET to the end, then that track is cached with ranges and ETag")
	// What the iOS player does on Standard quality: HEAD decides live versus
	// cached, then one GET with no Range reads the live stream to the end.
	// Readiness is per track id: a track with the same title (another file)
	// must not become ready, so a client polls the id it played.
	var lossless []mediaTarget
	for _, rt := range targets {
		if rt.name == "pcm" || rt.name == "alac" || rt.name == "flac" {
			lossless = append(lossless, rt)
		}
	}
	if pt, _, okp := mediaPickUnready(t, dev.Client, lossless, []string{"160"}, avoid); !okp {
		h.Logf("every lossless 160 kbps representation is already cached (warm stack): player-flow step skipped")
	} else {
		h.Logf("player-flow target %s", pt.name)
		hd := dev.Head(t, pt.path+"?profile=160").Want(200)
		if hd.Header.Get("X-Neptone-Representation-State") != "streaming" || hd.Header.Get("X-Neptone-Representation-Ready") != "false" {
			t.Errorf("HEAD before play: %v", hd.Header)
		}
		live := dev.Get(t, pt.path+"?profile=160").Want(200)
		mediaLiveHeaders(t, live, "160", pt.digest, "0.000", false)
		var rep harness.M
		harness.Eventually(t, 120*time.Second, pt.name+"/160 cached after a complete live play", func() bool {
			rep = pt.rep(t, dev.Client, "160")
			return rep != nil && rep.B("ready")
		})
		hd = dev.Head(t, pt.path+"?profile=160").Want(200)
		if hd.Header.Get("X-Neptone-Representation-State") != "cached" || hd.ETag() != rep.S("sha256") || hd.Header.Get("Accept-Ranges") != "bytes" {
			t.Errorf("HEAD after play: %v", hd.Header)
		}
		whole := dev.Get(t, pt.path+"?profile=160").Want(200)
		if sha(whole.Body) != rep.S("sha256") || whole.ETag() != rep.S("sha256") || whole.Header.Get("X-Neptone-Representation-State") != "cached" {
			t.Errorf("cached 160: sha %s etag %q headers %v", sha(whole.Body), whole.ETag(), whole.Header)
		}
		if n := len(whole.Body); n > 4100 {
			part := dev.Get(t, pt.path+"?profile=160", harness.Range("bytes=100-4099"), harness.Header("If-Range", `"`+rep.S("sha256")+`"`)).Want(206)
			if !bytes.Equal(part.Body, whole.Body[100:4100]) || part.Header.Get("Content-Range") != fmt.Sprintf("bytes 100-4099/%d", n) {
				t.Errorf("cached 160 range: %v", part.Header)
			}
		}
		dev.Get(t, pt.path+"?profile=160", harness.IfNoneMatch(rep.S("sha256"))).Want(304)
	}

	h.Step("spoken ladder: a book at 32 kbps is mono Opus in MP4")
	var book harness.M
	if synthetic {
		book = mediaBook(t, dev.Client, "", bookChaptered)
	} else {
		// The first book whose first track is long enough to start at t=3
		// and whose source is over 40 kbps (so the 32 profile is offered).
	books:
		for _, b := range mediaLegacyPages(t, dev.Client, "/v1/books", "library=books-main", "books") {
			d := dev.Get(t, "/v1/books/"+b.S("id")).Want(200).M()
			if d.N("tracks.0.duration_ms") <= 5000 {
				continue
			}
			for _, r := range dev.Get(t, "/v1/books/"+b.S("id")+"/representations").Want(200).M().Ms("tracks.0.representations") {
				if r.S("profile") == "original" && r.N("bitrate_kbps") > 40 {
					book = d
					break books
				}
			}
		}
		if book == nil {
			t.Fatalf("no book in books-main with a first track over 5 s at over 40 kbps")
		}
	}
	reps := dev.Get(t, "/v1/books/"+book.S("id")+"/representations").Want(200).M()
	btrack := reps.S("tracks.0.track_id")
	var spoken []string
	srcKbps := 0.0
	for _, r := range reps.Ms("tracks.0.representations") {
		p := r.S("profile")
		spoken = append(spoken, p)
		if p == "original" {
			srcKbps = r.N("bitrate_kbps")
		}
		if (p == "32" || p == "24") && r.N("channels") != 1 {
			t.Errorf("spoken %s representation has %v channels, want mono", p, r.N("channels"))
		}
		if n := mediaAtoi(p); n > 0 && n > 0.9*srcKbps {
			t.Errorf("spoken profile %s offered for a %v kbps source", p, srcKbps)
		}
		if p != "original" && p != "64" && p != "32" && p != "24" {
			t.Errorf("spoken representation with profile %q", p)
		}
	}
	h.Logf("book %q at %v kbps offers %v", book.S("title"), srcKbps, spoken)
	if len(spoken) < 2 || spoken[0] != "original" || !slices.Contains(spoken, "32") {
		t.Errorf("spoken ladder %v", spoken)
	}
	sp := dev.Get(t, "/v1/tracks/"+btrack+"/audio?profile=32&t=3").Want(200)
	if sp.Header.Get("X-Neptone-Profile") != "32" || sp.Header.Get("X-Neptone-Representation-State") != "streaming" || len(sp.Body) == 0 {
		t.Errorf("spoken live stream from t=3: %v (%d bytes)", sp.Header, len(sp.Body))
	}
	dev.Get(t, "/v1/tracks/"+btrack+"/audio?profile=160").WantProblem(400, "invalid_request") // not in the spoken ladder
	if !slices.Contains(spoken, "64") {
		dev.Get(t, "/v1/tracks/"+btrack+"/audio?profile=64").WantProblem(409, "profile_unavailable")
	}

	h.Step("admin view and metrics account for the work")
	tc := h.Op.Get(t, "/v1/admin/transcodes").Want(200).M()
	if !tc.B("encoder.available") || tc.N("workers") != 2 || tc.N("live_streams.limit") != 4 {
		t.Errorf("admin transcodes: %v", tc)
	}
	if ok || ok2 {
		stream := 0
		for _, j := range tc.Ms("jobs") {
			if j.S("reason") == "stream" && j.S("state") == "done" {
				stream++
			}
		}
		if stream == 0 {
			t.Errorf("no finished stream job in /v1/admin/transcodes: %v", tc.Ms("jobs"))
		}
		if after := mediaMetric(t, h, "transcode_live_started"); after <= liveBefore {
			t.Errorf("transcode_live_started did not move (%v -> %v)", liveBefore, after)
		}
	}
}

func mediaAtoi(s string) float64 {
	n, _ := strconv.Atoi(s)
	return float64(n)
}

// mediaLiveHeaders asserts the live-stream response headers.
func mediaLiveHeaders(t testing.TB, r *harness.Resp, profile, digest, start string, ready bool) {
	t.Helper()
	want := map[string]string{
		"X-Neptone-Representation-State": "streaming",
		"Accept-Ranges":                  "none",
		"Cache-Control":                  "no-store",
		"X-Neptone-Profile":              profile,
		"X-Neptone-Media-Revision":       digest,
		"X-Neptone-Representation-Ready": strconv.FormatBool(ready),
	}
	if start != "" {
		want["X-Neptone-Start-Time"] = start
	}
	for k, v := range want {
		if got := r.Header.Get(k); got != v {
			t.Errorf("live %s: %s %q, want %q", profile, k, got, v)
		}
	}
	if r.Header.Get("Content-Length") != "" || r.Header.Get("ETag") != "" {
		t.Errorf("live %s carries Content-Length %q / ETag %q", profile, r.Header.Get("Content-Length"), r.Header.Get("ETag"))
	}
	if r.Header.Get("X-Neptone-Duration-MS") == "" {
		t.Errorf("live %s without X-Neptone-Duration-MS", profile)
	}
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "audio/mp4") {
		t.Errorf("live %s Content-Type %q", profile, r.Header.Get("Content-Type"))
	}

}
