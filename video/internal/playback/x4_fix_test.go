package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Phase 4 fix round: what a failed nvenc rendition does to later
// sessions, the GPU pool counted from the database, the ladder's sizes
// and the health cache's generations.

// sdrSecondFile gives the fixture's second Matrix file the direct file's
// SDR probe, so both files transcode under transcodeCaps.
func (fx *fixture) sdrSecondFile() string {
	fx.t.Helper()
	ctx := context.Background()
	p := directProbe()
	b, err := json.Marshal(p)
	if err != nil {
		fx.t.Fatal(err)
	}
	d := p.DurationMS
	if err := fx.f.Store.Write(ctx, func(w *library.Writer) error {
		return w.SetProbeResult(ctx, fx.hlsFileID, library.ProbeData{Container: p.Container, DurationMs: &d, Probe: b})
	}); err != nil {
		fx.t.Fatal(err)
	}
	return fx.hlsFileID
}

// x4fCreate creates a transcode of file on a fresh device of alice's.
func (fx *fixture) x4fCreate(dev, file string) View {
	fx.t.Helper()
	p := fx.signIn(fx.f.AliceID, dev, false)
	return fx.create(p, CreateRequest{MediaFileID: file, Capabilities: transcodeCaps()})
}

// TestX4FailedNVENCRunMovesSuccessorToSoftware: a video rendition of an
// nvenc session that fails with a verdict (here its run fails, CodeFailed,
// on a segment, while the worker still offers NVENC) makes every new
// transcode software for 30 s and that file's for 10 minutes, so the
// client's immediate new session is software even for a failure the
// worker has not noticed or that is the file's.
func TestX4FailedNVENCRunMovesSuccessorToSoftware(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name string
		fail func(fx *fixture, sess Session) error
	}{
		{"run fails on a segment", func(fx *fixture, sess Session) error {
			fx.w.SetJobErr(&worker.Error{Code: worker.CodeFailed, Message: "ffmpeg failed"})
			defer fx.w.SetJobErr(nil)
			_, _, err := fx.svc.Segment(ctx, sess, "v0", 1)
			return err
		}},
		{"refused at create", func(fx *fixture, sess Session) error {
			fx.w.SetHealth(worker.HealthVideo{})
			defer fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 8})
			fx.w.Forget()
			_, err := fx.svc.Init(ctx, sess, "v1")
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			fx := newFixture(t)
			other := fx.sdrSecondFile()
			fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 8})
			v := fx.x4fCreate("dev-f1-0", fx.directID)
			if v.Video.Encoder != EncoderNVENC {
				t.Fatalf("first session %q", v.Video.Encoder)
			}
			sess := fx.resolve(v)
			if _, err := fx.svc.Init(ctx, sess, "v0"); err != nil {
				t.Fatal(err)
			}
			var ue *UnsupportedError
			if err := c.fail(fx, sess); !errors.As(err, &ue) {
				t.Fatalf("failure: %v", err)
			}
			// At once: every file is software.
			for i, f := range []string{fx.directID, other} {
				if n := fx.x4fCreate(fmt.Sprintf("dev-f1-a%d", i), f); n.Video.Encoder != EncoderSoftware {
					t.Errorf("file %d right after the failure: %q", i, n.Video.Encoder)
				}
			}
			// After 30 s another file is nvenc again; the failed one
			// stays software for 10 minutes.
			fx.clock.Add(GPUFailureSoftware + time.Second)
			if n := fx.x4fCreate("dev-f1-b0", other); n.Video.Encoder != EncoderNVENC {
				t.Errorf("another file after the window: %q", n.Video.Encoder)
			}
			if n := fx.x4fCreate("dev-f1-b1", fx.directID); n.Video.Encoder != EncoderSoftware {
				t.Errorf("the failed file after 30 s: %q", n.Video.Encoder)
			}
			fx.clock.Add(GPUFileFailureSoftware)
			if n := fx.x4fCreate("dev-f1-c0", fx.directID); n.Video.Encoder != EncoderNVENC {
				t.Errorf("the failed file after 10 minutes: %q", n.Video.Encoder)
			}
		})
	}
}

// TestX4NoVerdictKeepsNVENC: busy answers, a worker that cannot answer, a
// failed audio rendition and a software session's failure say nothing
// about the GPU.
func TestX4NoVerdictKeepsNVENC(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 8})
	v := fx.x4fCreate("dev-nv-0", fx.directID)
	sess := fx.resolve(v)
	if _, err := fx.svc.Init(ctx, sess, "v0"); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{
		&worker.Error{Code: worker.CodeBusy, Message: "busy"},
		&worker.Error{Code: worker.CodeProtocol, Message: "garbled"},
		errors.New("connection refused"),
	} {
		fx.w.SetJobErr(err)
		if _, _, serr := fx.svc.Segment(ctx, sess, "v0", 2); serr == nil {
			t.Fatalf("%v: segment served", err)
		}
		fx.w.SetJobErr(nil)
	}
	fx.w.SetJobErr(&worker.Error{Code: worker.CodeFailed, Message: "audio broke"})
	if _, _, err := fx.svc.Segment(ctx, sess, AudioRendition(1), 2); err == nil {
		t.Fatal("audio segment served")
	}
	fx.w.SetJobErr(nil)
	if n := fx.x4fCreate("dev-nv-1", fx.directID); n.Video.Encoder != EncoderNVENC {
		t.Errorf("after answers without a verdict on the GPU: %q", n.Video.Encoder)
	}
	// A software session's failed video is no verdict on the GPU either.
	fx.w.SetHealth(worker.HealthVideo{})
	fx.clock.Add(HealthCacheTTL)
	sw := fx.resolve(fx.x4fCreate("dev-nv-2", fx.directID))
	if sw.Plan.Encoder() != EncoderSoftware {
		t.Fatalf("software session %q", sw.Plan.Encoder())
	}
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 8})
	fx.clock.Add(HealthCacheTTL)
	fx.w.SetJobErr(&worker.Error{Code: worker.CodeFailed, Message: "x264 broke"})
	if _, _, err := fx.svc.Segment(ctx, sw, "v0", 2); err == nil {
		t.Fatal("software segment served")
	}
	fx.w.SetJobErr(nil)
	if n := fx.x4fCreate("dev-nv-3", fx.directID); n.Video.Encoder != EncoderNVENC {
		t.Errorf("after a software session's failure: %q", n.Video.Encoder)
	}
}

// TestX4PoolCountedFromSessions: the GPU pool's size caps the live
// sessions pinned to nvenc, whatever the worker says of its free slots;
// a stopped session gives its place back, and a device's new session
// does not count the one it replaces.
func TestX4PoolCountedFromSessions(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	// The worker reports every slot free (no run is going): the decision
	// must not believe that means room.
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 2, NVENCFreeSlots: 2})
	pa := fx.signIn(fx.f.AliceID, "dev-pool-a", false)
	a := fx.create(pa, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	b := fx.x4fCreate("dev-pool-b", fx.directID)
	c := fx.x4fCreate("dev-pool-c", fx.directID)
	if a.Video.Encoder != EncoderNVENC || b.Video.Encoder != EncoderNVENC || c.Video.Encoder != EncoderSoftware {
		t.Fatalf("encoders %q %q %q, want nvenc nvenc software", a.Video.Encoder, b.Video.Encoder, c.Video.Encoder)
	}
	// Device a starts again: its old session ends with the create, so the
	// new one takes its place.
	a2 := fx.create(pa, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	if a2.Video.Encoder != EncoderNVENC {
		t.Errorf("a device's next session: %q", a2.Video.Encoder)
	}
	if err := fx.svc.Stop(ctx, pa, a2.ID, nil); err != nil {
		t.Fatal(err)
	}
	if d := fx.x4fCreate("dev-pool-d", fx.directID); d.Video.Encoder != EncoderNVENC {
		t.Errorf("after a stop: %q", d.Video.Encoder)
	}
	if e := fx.x4fCreate("dev-pool-e", fx.directID); e.Video.Encoder != EncoderSoftware {
		t.Errorf("with the pool full again: %q", e.Video.Encoder)
	}
	// An idle session no longer counts.
	fx.clock.Add(IdleTimeout + time.Minute)
	if f := fx.x4fCreate("dev-pool-f", fx.directID); f.Video.Encoder != EncoderNVENC {
		t.Errorf("after the others idled out: %q", f.Video.Encoder)
	}
}

// TestX4PoolConcurrentCreates: creates racing for the last places never
// pin more sessions than the pool holds, the health answer cached or not.
func TestX4PoolConcurrentCreates(t *testing.T) {
	for _, cached := range []bool{false, true} {
		fx := newFixture(t)
		fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 3})
		if cached {
			fx.x4fCreate("dev-warm", fx.directID) // takes one place
		}
		const n = 16
		ps := fx.x2Principals(n)
		views := make([]View, n)
		errs := make([]error, n)
		var wg sync.WaitGroup
		for i := range n {
			wg.Go(func() {
				views[i], errs[i] = fx.svc.Create(context.Background(), ps[i], CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.directID, Capabilities: transcodeCaps()})
			})
		}
		wg.Wait()
		nvenc := 0
		for i := range n {
			if errs[i] != nil {
				t.Fatal(errs[i])
			}
			if views[i].Video.Encoder == EncoderNVENC {
				nvenc++
			}
		}
		want := 3
		if cached {
			want = 2
		}
		var live int
		if err := fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE ended_at IS NULL AND json_extract(plan, '$.video.encoder') = 'nvenc'`).Scan(&live); err != nil {
			t.Fatal(err)
		}
		if nvenc != want || live != 3 {
			t.Errorf("cached %v: %d new nvenc sessions (want %d), %d live in all (want 3)", cached, nvenc, want, live)
		}
	}
}

// TestX4LadderTooSmallForNVENC: NVENC is offered only for a ladder whose
// every rung is at least 256x144 (the size the worker's check encodes).
func TestX4LadderTooSmallForNVENC(t *testing.T) {
	for _, c := range []struct {
		w, h int
		caps func(*Capabilities)
		want string
	}{
		{1920, 1080, nil, EncoderNVENC},
		{256, 144, nil, EncoderNVENC},
		{144, 256, nil, EncoderNVENC}, // portrait: the longer side is 256
		{254, 144, nil, EncoderSoftware},
		{256, 142, nil, EncoderSoftware},
		{320, 120, nil, EncoderSoftware},
		{176, 144, nil, EncoderSoftware},
		// The client's limits drop the ladder to a rung too small.
		{1920, 1080, func(c *Capabilities) { c.MaxWidth, c.MaxHeight = 240, 135 }, EncoderSoftware},
	} {
		p := directProbe()
		p.Video[0].Width, p.Video[0].Height = c.w, c.h
		caps := transcodeCaps()
		if c.caps != nil {
			c.caps(&caps)
		}
		plan, err := Decide(&p, caps, Options{Encoders: EncoderOffer{Hardware: EncoderNVENC}})
		if err != nil {
			t.Fatalf("%dx%d: %v", c.w, c.h, err)
		}
		if !plan.Transcoded() || plan.Video.Encoder != c.want {
			var rungs []string
			for _, v := range plan.Variants {
				rungs = append(rungs, fmt.Sprintf("%dx%d", v.Width, v.Height))
			}
			t.Errorf("%dx%d (rungs %v): encoder %q, want %q", c.w, c.h, rungs, plan.Video.Encoder, c.want)
		}
	}
}

// TestX4HealthFlightOlderThanFailure: a health answer that was on its way
// when an NVENC failure came in is not cached over it.
func TestX4HealthFlightOlderThanFailure(t *testing.T) {
	fx := newFixtureWith(t, func(d *Deps) { d.HealthTimeout = 100 * time.Millisecond })
	gate := make(chan struct{})
	fx.w.HealthGate = gate
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 4})
	// This create gives up on the health call, which goes on.
	if v := fx.x4fCreate("dev-gen-0", fx.directID); v.Video.Encoder != EncoderSoftware {
		t.Fatalf("encoder %q while health hangs", v.Video.Encoder)
	}
	fx.svc.gpuFailed("another-file")
	close(gate)
	fx.drain()
	c := &fx.svc.encCache
	c.mu.Lock()
	valid := c.valid
	c.mu.Unlock()
	if valid {
		t.Fatal("the answer read before the failure was cached")
	}
	// Once the window is over a create asks the worker afresh.
	fx.clock.Add(GPUFailureSoftware + time.Second)
	calls := fx.w.Counts().Health
	if v := fx.x4fCreate("dev-gen-1", fx.directID); v.Video.Encoder != EncoderNVENC {
		t.Errorf("after the window: %q", v.Video.Encoder)
	}
	if got := fx.w.Counts().Health; got != calls+1 {
		t.Errorf("%d health calls after the window, want 1", got-calls)
	}
}

// TestX4FileFailuresBounded: the files remembered as software are
// bounded.
func TestX4FileFailuresBounded(t *testing.T) {
	fx := newFixture(t)
	for i := range gpuFileFailuresMax + 10 {
		fx.svc.gpuFailed(fmt.Sprintf("file-%d", i))
		if n := len(fx.svc.encCache.softFiles); n > gpuFileFailuresMax {
			t.Fatalf("%d files remembered", n)
		}
	}
	if _, ok := fx.svc.encCache.softFiles[fmt.Sprintf("file-%d", gpuFileFailuresMax+9)]; !ok {
		t.Error("the newest file is not remembered")
	}
}
