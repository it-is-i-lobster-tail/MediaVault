package playback

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// transcodeCaps make the direct fixture (H.264 1080p at 5 Mb/s) a
// transcode: the copy is over the cap, which leaves the 720p, 480p and
// 360p rungs.
func transcodeCaps() Capabilities {
	c := appleTVCaps()
	c.MaxVideoBitRate = 4_500_000
	return c
}

func (fx *fixture) resolve(v View) Session {
	fx.t.Helper()
	psid, tok := tokenOf(fx.t, v.URL)
	sess, err := fx.svc.ResolveSigned(context.Background(), psid, tok)
	if err != nil {
		fx.t.Fatal(err)
	}
	return sess
}

func TestTranscodeSession(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	// A keyframe index that never comes: a transcode must not wait for it.
	fx.w.KeyframesGate = make(chan struct{})
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	if v.Mode != ModeHLS || v.Video.Delivery != DeliveryTranscode || v.Video.SourceCodec != "h264" ||
		v.Video.SourceWidth != 1920 || v.Video.SourceHeight != 1080 || v.Video.Width != 1280 || v.Video.Height != 720 || v.Video.Codec != "h264" {
		t.Fatalf("view video %+v mode %s", v.Video, v.Mode)
	}
	if len(v.Video.Variants) != 3 || v.Video.Variants[0].Name != "v0" || v.Video.Variants[2].Height != 360 {
		t.Fatalf("variants %+v", v.Video.Variants)
	}
	var names []string
	for r := range v.Plan.Jobs {
		names = append(names, r)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"a1", "v0", "v1", "v2"}) {
		t.Fatalf("jobs %v, want one per rung and audio stream", names)
	}
	sess := fx.resolve(v)

	master, err := fx.svc.MasterPlaylist(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(master), "#EXT-X-STREAM-INF") != 3 || strings.Contains(string(master), "\nv/media.m3u8") {
		t.Fatalf("master:\n%s", master)
	}
	want, err := FixedSegments(600_000)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []string{"v0", "v1", "v2", "a1"} {
		media, err := fx.svc.MediaPlaylist(ctx, sess, r)
		if err != nil || string(media) != string(MediaPlaylist(want)) {
			t.Fatalf("%s playlist (%v):\n%s", r, err, media)
		}
	}
	for _, bad := range []string{"v", "v3", "v00", "v01", "v-1", "a2"} {
		if _, err := fx.svc.MediaPlaylist(ctx, sess, bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("rendition %q: %v", bad, err)
		}
		if _, err := fx.svc.Init(ctx, sess, bad); !errors.Is(err, ErrNotFound) {
			t.Errorf("init of %q: %v", bad, err)
		}
	}

	// Every rung's job asks the worker for its own picture on the fixed
	// plan; the audio uses the same plan.
	for i, vv := range v.Video.Variants {
		init, err := fx.svc.Init(ctx, sess, vv.Name)
		if err != nil || string(init) != "init:"+sess.Plan.Jobs[vv.Name] {
			t.Fatalf("init %s: %q %v", vv.Name, init, err)
		}
		req, ok := fx.w.Job(sess.Plan.Jobs[vv.Name])
		wantVideo := worker.HLSVideo{Mode: worker.HLSVideoH264, Width: vv.Width, Height: vv.Height, BitRate: int(vv.BitRate), MaxRate: int(vv.MaxBitRate), Encoder: EncoderSoftware}
		if !ok || req.Kind != worker.HLSKindVideo || req.Stream != 0 || req.TagHVC1 || req.Video == nil || *req.Video != wantVideo ||
			!slices.Equal(req.SegmentStartsMS, want.StartsMS) || req.Group != sess.ID || req.Audio != nil {
			t.Fatalf("rung %d job request %+v video %+v", i, req, req.Video)
		}
	}
	body, _, err := fx.svc.Segment(ctx, sess, "a1", 99)
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	if a, _ := fx.w.Job(sess.Plan.Jobs["a1"]); a.Video != nil || !slices.Equal(a.SegmentStartsMS, want.StartsMS) {
		t.Fatalf("audio job %+v", a)
	}
	if _, _, err := fx.svc.Segment(ctx, sess, "v1", 100); !errors.Is(err, ErrNotFound) {
		t.Fatalf("segment past the end: %v", err)
	}
	if c := fx.w.Counts(); c.Keyframes != 0 || len(c.BadRequests) != 0 {
		t.Fatalf("keyframe calls %d, refused requests %v", c.Keyframes, c.BadRequests)
	}

	// Stop deletes every rung's job.
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	fx.drain()
	for r, j := range sess.Plan.Jobs {
		if _, ok := fx.w.Job(j); ok {
			t.Errorf("job of rendition %s survives the stop", r)
		}
	}
}

// TestTranscodeDeinterlace checks an interlaced source's jobs ask for
// deinterlacing.
func TestTranscodeDeinterlace(t *testing.T) {
	fx := newFixture(t)
	p := directProbe()
	p.Video[0].Interlaced = true
	setProbe(t, fx, fx.directID, p)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID})
	if v.Video.Delivery != DeliveryTranscode || len(v.Video.Variants) != 4 {
		t.Fatalf("video %+v", v.Video)
	}
	sess := fx.resolve(v)
	if _, err := fx.svc.Init(context.Background(), sess, "v0"); err != nil {
		t.Fatal(err)
	}
	if req, _ := fx.w.Job(sess.Plan.Jobs["v0"]); req.Video == nil || !req.Video.Deinterlace || req.Video.Width != 1920 {
		t.Fatalf("job video %+v", req.Video)
	}
}

// TestTranscodeBusy: a worker at its transcode cap is a retryable
// worker_unavailable, never remembered as a broken rendition.
func TestTranscodeBusy(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	sess := fx.resolve(v)
	fx.w.SetBusyTranscode(true)
	for range 3 {
		if _, _, err := fx.svc.Segment(ctx, sess, "v0", 3); !errors.Is(err, ErrWorkerUnavailable) {
			t.Fatalf("busy: %v", err)
		}
		if _, err := fx.svc.Init(ctx, sess, "v1"); !errors.Is(err, ErrWorkerUnavailable) {
			t.Fatalf("busy init: %v", err)
		}
	}
	// Audio is no transcode and is served meanwhile.
	if _, err := fx.svc.Init(ctx, sess, "a1"); err != nil {
		t.Fatalf("audio while busy: %v", err)
	}
	fx.w.SetBusyTranscode(false)
	body, _, err := fx.svc.Segment(ctx, sess, "v0", 3)
	if err != nil {
		t.Fatalf("after busy: %v", err)
	}
	body.Close()
}

// TestTranscodeRefusedCopyAudio: the refused-copy audio switch works for a
// transcoded session, and its video renditions are unaffected.
func TestTranscodeRefusedCopyAudio(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.w.RefuseCopyAudio = true
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	sess := fx.resolve(v)
	if _, err := fx.svc.Init(ctx, sess, "a1"); err != nil {
		t.Fatalf("audio after the refused copy: %v", err)
	}
	cur := fx.row(v.ID)
	if cur.Plan.Audio[0].Delivery == DeliveryCopy || !cur.Plan.Transcoded() || len(cur.Plan.Variants) != 3 {
		t.Fatalf("plan after the switch: audio %+v variants %d", cur.Plan.Audio[0], len(cur.Plan.Variants))
	}
	for _, r := range []string{"v0", "v1", "v2"} {
		if cur.Plan.Jobs[r] != sess.Plan.Jobs[r] {
			t.Errorf("rendition %s got a new job id", r)
		}
	}
	master, err := fx.svc.MasterPlaylist(ctx, cur)
	if err != nil || strings.Count(string(master), "#EXT-X-STREAM-INF") != 3 || strings.Contains(string(master), "mp4a.40.2,mp4a") {
		t.Fatalf("master (%v):\n%s", err, master)
	}
}

// TestPhase2StoredPlanServesAsCopy stores a plan written before
// transcoding existed in a live session and checks it plays as a copy.
func TestPhase2StoredPlanServesAsCopy(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	old := `{"mode":"hls","container":"mkv","duration_ms":600000,` +
		`"video":{"stream":0,"codec":"hevc","profile":"Main 10","width":3840,"height":2160,"frame_rate":24,"bit_depth":10,` +
		`"hdr":"hdr10","video_range":"PQ","bit_rate":18000000,"codecs":"hvc1.2.4.L150.B0","tag_hvc1":true},` +
		`"audio":[{"stream":1,"codec":"ac3","profile":"","channels":6,"language":"en","title":"","default":true,"selected":true,` +
		`"delivery":"copy","out_codec":"ac3","out_channels":6,"bit_rate":640000,"codecs":"ac-3","name":"en"}],` +
		`"selected_audio":1,"subtitles":[],"jobs":{"v":"` + v.Plan.Jobs["v"] + `","a1":"` + v.Plan.Jobs["a1"] + `"},` +
		`"part":{"index":0,"count":1,"offset_ms":0,"item_duration_ms":600000}}`
	if _, err := fx.f.DB.Exec(`UPDATE play_sessions SET plan = ? WHERE id = ?`, old, v.ID); err != nil {
		t.Fatal(err)
	}
	got, err := fx.svc.Get(ctx, fx.alice, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Video.Delivery != DeliveryCopy || got.Video.SourceCodec != "hevc" || got.Video.SourceWidth != 3840 ||
		got.Video.SourceHeight != 2160 || len(got.Video.Variants) != 0 {
		t.Fatalf("view of an old plan %+v", got.Video)
	}
	sess := fx.resolve(got)
	if _, err := fx.svc.MediaPlaylist(ctx, sess, "v"); err != nil {
		t.Fatalf("v of an old plan: %v", err)
	}
	if _, err := fx.svc.MediaPlaylist(ctx, sess, "v0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("v0 of an old plan: %v", err)
	}
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	if req, _ := fx.w.Job(sess.Plan.Jobs["v"]); req.Video != nil || !req.TagHVC1 {
		t.Fatalf("old plan job request %+v", req)
	}
}

// TestFakeWorkerChecksTranscodeRequests: the fake refuses requests that
// break the contract, so a server sending one fails its tests.
func TestFakeWorkerChecksTranscodeRequests(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	uniform := []int64{0, 6000, 12000}
	good := worker.HLSJobRequest{Root: "films", Path: "x.mkv", Kind: worker.HLSKindVideo, SegmentStartsMS: uniform,
		Video: &worker.HLSVideo{Mode: worker.HLSVideoH264, Width: 1280, Height: 720, BitRate: 4_000_000, MaxRate: 5_000_000}}
	if _, err := fx.w.HLSCreate(ctx, "33333333-3333-4333-8333-333333333333", good); err != nil {
		t.Fatalf("good request: %v", err)
	}
	bad := map[string]func(r *worker.HLSJobRequest){
		"odd width":            func(r *worker.HLSJobRequest) { r.Video.Width = 1279 },
		"too tall":             func(r *worker.HLSJobRequest) { r.Video.Height = 2306 },
		"max under bit rate":   func(r *worker.HLSJobRequest) { r.Video.MaxRate = 3_000_000 },
		"hvc1 tag":             func(r *worker.HLSJobRequest) { r.TagHVC1 = true },
		"uneven starts":        func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6000, 12500} },
		"step too short":       func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 1000, 2000} },
		"copy with a size":     func(r *worker.HLSJobRequest) { r.Video.Mode = worker.HLSVideoCopy },
		"video on audio":       func(r *worker.HLSJobRequest) { r.Kind, r.Audio = worker.HLSKindAudio, &worker.HLSAudio{Mode: "aac"} },
		"unknown mode":         func(r *worker.HLSJobRequest) { r.Video.Mode = "hevc" },
		"no bit rate":          func(r *worker.HLSJobRequest) { r.Video.BitRate, r.Video.MaxRate = 0, 0 },
		"first start not zero": func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{6000, 12000} },
	}
	for name, edit := range bad {
		r := good
		v := *good.Video
		r.Video = &v
		edit(&r)
		_, err := fx.w.HLSCreate(ctx, "44444444-4444-4444-8444-444444444444", r)
		var we *worker.Error
		if !errors.As(err, &we) || we.Code != worker.CodeBadRequest {
			t.Errorf("%s: %v, want bad_request", name, err)
		}
	}
	if _, err := fx.w.HLSCreate(ctx, "55555555-5555-4555-8555-555555555555",
		worker.HLSJobRequest{Kind: worker.HLSKindVideo, SegmentStartsMS: uniform, Video: &worker.HLSVideo{Mode: worker.HLSVideoCopy}}); err != nil {
		t.Errorf("explicit copy: %v", err)
	}
	if n := len(fx.w.Counts().BadRequests); n != len(bad) {
		t.Errorf("%d refused requests counted, want %d", n, len(bad))
	}
}

// setProbe replaces a media file's stored probe.
func setProbe(t *testing.T, fx *fixture, id string, p worker.ProbeResult) {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fx.f.DB.Exec(`UPDATE media_files SET probe = ? WHERE id = ?`, string(b), id); err != nil {
		t.Fatal(err)
	}
}
