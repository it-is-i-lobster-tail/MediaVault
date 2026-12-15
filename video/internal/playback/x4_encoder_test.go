package playback

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func TestOfferFromHealth(t *testing.T) {
	on := &worker.HealthInfo{Video: worker.HealthVideo{NVENC: true, NVENCSlots: 2}}
	for _, c := range []struct {
		name string
		h    *worker.HealthInfo
		err  error
		live int
		want bool
	}{
		{"nvenc offered, pool empty", on, nil, 0, true},
		{"nvenc offered, one place left", on, nil, 1, true},
		{"nvenc offered, pool promised", on, nil, 2, false},
		{"nvenc offered, pool over-promised", on, nil, 3, false},
		// Free slots do not count: sessions between runs hold none.
		{"no free slot, pool has room", &worker.HealthInfo{Video: worker.HealthVideo{NVENC: true, NVENCSlots: 2, NVENCFreeSlots: 0}}, nil, 0, true},
		{"free slots, pool promised", &worker.HealthInfo{Video: worker.HealthVideo{NVENC: true, NVENCSlots: 2, NVENCFreeSlots: 2}}, nil, 2, false},
		{"nvenc offered, no pool", &worker.HealthInfo{Video: worker.HealthVideo{NVENC: true}}, nil, 0, false},
		{"nvenc not offered", &worker.HealthInfo{Video: worker.HealthVideo{NVENCSlots: 3}}, nil, 0, false},
		{"health error", on, errors.New("down"), 0, false},
		{"no answer", nil, nil, 0, false},
	} {
		if got := OfferFromHealth(c.h, c.err, c.live); (got.Hardware == EncoderNVENC) != c.want {
			t.Errorf("%s: offer %+v, want nvenc %v", c.name, got, c.want)
		}
	}
}

// TestOfferFromHealthVendors: a worker names its hardware encoder in
// hw_encoder, which wins over the NVENC fields an older worker sends
// alone; whatever the vendor, the pool's size bounds the live sessions.
func TestOfferFromHealthVendors(t *testing.T) {
	for _, enc := range []string{EncoderNVENC, EncoderVAAPI, EncoderVideoToolbox} {
		h := &worker.HealthInfo{Video: worker.HealthVideo{HWEncoder: enc, HWSlots: 2}}
		if got := OfferFromHealth(h, nil, 1); got.Hardware != enc {
			t.Errorf("%s with room: offer %+v", enc, got)
		}
		if got := OfferFromHealth(h, nil, 2); got.Hardware != "" {
			t.Errorf("%s, pool promised: offer %+v", enc, got)
		}
		if got := OfferFromHealth(&worker.HealthInfo{Video: worker.HealthVideo{HWEncoder: enc}}, nil, 0); got.Hardware != "" {
			t.Errorf("%s without a pool: offer %+v", enc, got)
		}
	}
	for _, bad := range []string{"software", "NVENC", "qsv", "amf", " vaapi", "h264_vaapi"} {
		h := &worker.HealthInfo{Video: worker.HealthVideo{HWEncoder: bad, HWSlots: 4}}
		if got := OfferFromHealth(h, nil, 0); got.Hardware != "" {
			t.Errorf("unknown encoder %q offered: %+v", bad, got)
		}
	}
	// hw_encoder names the pool; the legacy fields are ignored beside it.
	h := &worker.HealthInfo{Video: worker.HealthVideo{HWEncoder: EncoderVAAPI, HWSlots: 1, NVENC: true, NVENCSlots: 5}}
	if got := OfferFromHealth(h, nil, 1); got.Hardware != "" {
		t.Errorf("legacy fields counted beside hw_encoder: %+v", got)
	}
}

// TestDecideEncoder: the offer is an input of the pure decision; it names
// a transcode's encoder and leaves copy plans alone.
func TestDecideEncoder(t *testing.T) {
	probe := directProbe()
	for _, c := range []struct {
		offer EncoderOffer
		want  string
	}{{EncoderOffer{}, EncoderSoftware}, {EncoderOffer{Hardware: EncoderNVENC}, EncoderNVENC},
		{EncoderOffer{Hardware: EncoderVAAPI}, EncoderVAAPI}, {EncoderOffer{Hardware: EncoderVideoToolbox}, EncoderVideoToolbox},
		{EncoderOffer{Hardware: "bogus"}, EncoderSoftware}} {
		p, err := Decide(&probe, transcodeCaps(), Options{Encoders: c.offer})
		if err != nil {
			t.Fatal(err)
		}
		if !p.Transcoded() || p.Video.Encoder != c.want || p.Encoder() != c.want {
			t.Errorf("offer %+v: plan encoder %q (%q)", c.offer, p.Video.Encoder, p.Encoder())
		}
		// Copy (direct and HLS) never takes an encoder.
		for _, prefer := range []string{PreferAuto, PreferHLS} {
			p, err := Decide(&probe, appleTVCaps(), Options{Encoders: c.offer, Prefer: prefer})
			if err != nil {
				t.Fatal(err)
			}
			if p.Transcoded() || p.Video.Encoder != "" || p.Encoder() != "" {
				t.Errorf("copy plan (%s) has encoder %q", prefer, p.Video.Encoder)
			}
		}
	}
	// A transcode plan stored before the field existed is software.
	old := Plan{Video: VideoPlan{Delivery: DeliveryTranscode}}
	if old.Encoder() != EncoderSoftware {
		t.Errorf("old plan encoder %q", old.Encoder())
	}
}

// videoJobs initialises every variant of a transcode session and returns
// the encoder each job was created with.
func (fx *fixture) videoEncoders(sess Session) map[string]string {
	fx.t.Helper()
	out := map[string]string{}
	for _, vv := range sess.Plan.Variants {
		if _, err := fx.svc.Init(context.Background(), sess, vv.Name); err != nil {
			fx.t.Fatalf("init %s: %v", vv.Name, err)
		}
		req, ok := fx.w.Job(sess.Plan.Jobs[vv.Name])
		if !ok || req.Video == nil {
			fx.t.Fatalf("no video job for %s", vv.Name)
		}
		out[vv.Name] = req.Video.Encoder
	}
	return out
}

func TestCreateChoosesEncoder(t *testing.T) {
	for _, c := range []struct {
		name   string
		health worker.HealthVideo
		err    error
		want   string
	}{
		{"nvenc offered and free", worker.HealthVideo{NVENC: true, NVENCSlots: 2}, nil, EncoderNVENC},
		{"nvenc offered, zero free", worker.HealthVideo{NVENC: true}, nil, EncoderSoftware},
		{"nvenc not offered", worker.HealthVideo{}, nil, EncoderSoftware},
		{"health error", worker.HealthVideo{NVENC: true, NVENCSlots: 2}, &worker.Error{Code: worker.CodeInternal, Message: "x"}, EncoderSoftware},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			fx.w.SetHealth(c.health)
			fx.w.SetHealthErr(c.err)
			v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
			if v.Video.Encoder != c.want || v.Plan.Video.Encoder != c.want {
				t.Fatalf("view encoder %q, plan %q, want %s", v.Video.Encoder, v.Plan.Video.Encoder, c.want)
			}
			if n := fx.w.Counts().Health; n != 1 {
				t.Errorf("%d health calls", n)
			}
			// Every variant is created with the session's encoder, which
			// the stored plan keeps.
			for r, enc := range fx.videoEncoders(fx.resolve(v)) {
				if enc != c.want {
					t.Errorf("%s created with encoder %q", r, enc)
				}
			}
			if got := fx.row(v.ID).Plan.Video.Encoder; got != c.want {
				t.Errorf("stored plan encoder %q", got)
			}
		})
	}
}

// TestCreateHealthSlow: a worker that does not answer its health call in
// time costs a create the timeout at most, and the session is software.
func TestCreateHealthSlow(t *testing.T) {
	fx := newFixtureWith(t, func(d *Deps) { d.HealthTimeout = 50 * time.Millisecond })
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	fx.w.HealthGate = gate
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 2})
	start := time.Now()
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("create took %v", d)
	}
	if v.Video.Encoder != EncoderSoftware {
		t.Fatalf("encoder %q", v.Video.Encoder)
	}
}

// TestCopyNeverAsksHealth: direct and HLS copy sessions do not wait on the
// worker's health.
func TestCopyNeverAsksHealth(t *testing.T) {
	fx := newFixture(t)
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 2})
	d := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID})
	h := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	if d.Mode != ModeDirect || h.Mode != ModeHLS || h.Video.Delivery != DeliveryCopy {
		t.Fatalf("modes %s %s/%s", d.Mode, h.Mode, h.Video.Delivery)
	}
	if d.Video.Encoder != "" || h.Video.Encoder != "" {
		t.Errorf("copy encoders %q %q", d.Video.Encoder, h.Video.Encoder)
	}
	if _, err := fx.svc.Init(context.Background(), fx.resolve(h), VideoRendition); err != nil {
		t.Fatal(err)
	}
	if req, _ := fx.w.Job(h.Plan.Jobs[VideoRendition]); req.Video != nil {
		t.Errorf("copy job video %+v", req.Video)
	}
	if n := fx.w.Counts().Health; n != 0 {
		t.Errorf("%d health calls for copy sessions", n)
	}
}

// TestEncoderOfferCached: sessions created within HealthCacheTTL share one
// health call (and its answer); a later one asks again.
func TestEncoderOfferCached(t *testing.T) {
	fx := newFixture(t)
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 2})
	a := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	fx.w.SetHealth(worker.HealthVideo{})
	fx.clock.Add(HealthCacheTTL - time.Second)
	b := fx.create(fx.admin, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	if n := fx.w.Counts().Health; n != 1 {
		t.Fatalf("%d health calls within the cache's life", n)
	}
	if a.Video.Encoder != EncoderNVENC || b.Video.Encoder != EncoderNVENC {
		t.Fatalf("encoders %q %q, want the cached nvenc", a.Video.Encoder, b.Video.Encoder)
	}
	fx.clock.Add(2 * time.Second)
	c := fx.create(fx.alice2, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	if n := fx.w.Counts().Health; n != 2 || c.Video.Encoder != EncoderSoftware {
		t.Fatalf("after the cache's life: %d calls, encoder %q", n, c.Video.Encoder)
	}
	// A failed answer is cached as software too, so an outage does not
	// make every create wait for the timeout.
	fx.clock.Add(HealthCacheTTL)
	fx.w.SetHealthErr(errors.New("down"))
	fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	fx.create(fx.admin, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	if n := fx.w.Counts().Health; n != 3 {
		t.Fatalf("%d health calls with a failed answer cached", n)
	}
}

// TestPinnedEncoderSurvivesRecreate: a job re-created after job_not_found
// keeps the session's encoder whatever the worker offers new sessions
// now; when the GPU has gone the video fails as unsupported (remembered)
// rather than switching encoder, and a new session, even within the
// offer's cache life, is software.
func TestPinnedEncoderSurvivesRecreate(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 1})
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	sess := fx.resolve(v)
	fx.videoEncoders(sess)

	// The GPU is full: new sessions would be software, this one stays.
	fx.w.SetHealth(worker.HealthVideo{NVENC: true})
	fx.w.Forget()
	for r, enc := range fx.videoEncoders(sess) {
		if enc != EncoderNVENC {
			t.Errorf("%s re-created with %q", r, enc)
		}
	}

	// The GPU is gone: the re-create is refused, never sent as software.
	fx.w.SetHealth(worker.HealthVideo{})
	fx.w.Forget()
	before := len(fx.w.Counts().Created)
	_, err := fx.svc.Init(ctx, sess, "v0")
	var ue *UnsupportedError
	if !errors.As(err, &ue) {
		t.Fatalf("init after the GPU went: %v", err)
	}
	if _, _, err := fx.svc.Segment(ctx, sess, "v0", 1); !errors.As(err, &ue) {
		t.Fatalf("segment after the GPU went: %v", err)
	}
	c := fx.w.Counts()
	if len(c.Created) != before {
		t.Errorf("%d jobs created without a GPU", len(c.Created)-before)
	}
	for _, req := range c.CreatedReqs {
		if req.Video != nil && req.Video.Encoder != EncoderNVENC {
			t.Errorf("a video job of the nvenc session went out as %q", req.Video.Encoder)
		}
	}
	// The refusal makes the next sessions software for a while: the
	// client's next one, made at once, is software without asking the
	// worker (which may not have noticed yet).
	calls := c.Health
	n := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	if got := fx.w.Counts().Health; got != calls {
		t.Errorf("%d health calls for the new session within the software window", got-calls)
	}
	if n.Video.Encoder != EncoderSoftware {
		t.Fatalf("new session encoder %q", n.Video.Encoder)
	}
	for r, enc := range fx.videoEncoders(fx.resolve(n)) {
		if enc != EncoderSoftware {
			t.Errorf("new session %s created with %q", r, enc)
		}
	}
}

// TestOldTranscodePlanIsSoftware: a transcode plan stored without an
// encoder reads as software and its jobs are created as before.
func TestOldTranscodePlanIsSoftware(t *testing.T) {
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	editJSON(t, fx.f.DB, "play_sessions", "plan", v.ID, func(m map[string]any) {
		video, _ := m["video"].(map[string]any)
		delete(video, "encoder")
	})
	got, err := fx.svc.Get(context.Background(), fx.alice, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Plan.Video.Encoder != "" || got.Video.Encoder != EncoderSoftware {
		t.Fatalf("old plan: stored %q, view %q", got.Plan.Video.Encoder, got.Video.Encoder)
	}
	for r, enc := range fx.videoEncoders(fx.resolve(got)) {
		if enc != "" {
			t.Errorf("%s of an old plan created with %q", r, enc)
		}
	}
}
