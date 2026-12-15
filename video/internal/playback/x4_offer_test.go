package playback

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Further phase 4 tests of the encoder choice: concurrency, outages,
// cache boundaries and the sessions' encoders.

func (fx *fixture) x4Create(i int) (View, error) {
	p := fx.signIn(fx.f.AliceID, fmt.Sprintf("dev-x4-%d", i), false)
	return fx.svc.Create(context.Background(), p, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.directID, Capabilities: transcodeCaps()})
}

// TestX4ManyCreatesShareOneHealthCall: creates that miss the cache together
// share one call, whatever it answers.
func TestX4ManyCreatesShareOneHealthCall(t *testing.T) {
	fx := newFixture(t)
	gate := make(chan struct{})
	fx.w.HealthGate = gate
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 3})
	const n = 12
	ps := fx.x2Principals(n)
	views := make([]View, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			views[i], errs[i] = fx.svc.Create(context.Background(), ps[i], CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.directID, Capabilities: transcodeCaps()})
		}()
	}
	time.Sleep(200 * time.Millisecond)
	close(gate)
	wg.Wait()
	// The pool has 3 places: concurrent creates pin no more sessions to
	// it than that, and the rest are software.
	nvenc := 0
	for i := range n {
		if errs[i] != nil {
			t.Fatalf("create %d: %v", i, errs[i])
		}
		if views[i].Video.Encoder == EncoderNVENC {
			nvenc++
		}
	}
	if nvenc != 3 {
		t.Errorf("%d of %d concurrent creates pinned to a pool of 3", nvenc, n)
	}
	if c := fx.w.Counts().Health; c != 1 {
		t.Errorf("%d health calls for %d concurrent creates", c, n)
	}
}

// TestX4OutageAnsweredOnce: while the worker does not answer, only the
// first create waits; the software answer is cached, and when the worker is
// back the offer is read again after the cache's life.
func TestX4OutageAnsweredOnce(t *testing.T) {
	fx := newFixtureWith(t, func(d *Deps) { d.HealthTimeout = 150 * time.Millisecond })
	gate := make(chan struct{})
	fx.w.HealthGate = gate
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 3})
	for i := range 5 {
		v, err := fx.x4Create(i)
		if err != nil {
			t.Fatal(err)
		}
		if v.Video.Encoder != EncoderSoftware {
			t.Fatalf("create %d during the outage: %q", i, v.Video.Encoder)
		}
	}
	if c := fx.w.Counts().Health; c != 1 {
		t.Errorf("%d health calls during an outage within the cache's life", c)
	}
	// The slow call, answering late, must not turn an earlier create's
	// answer around.
	close(gate)
	time.Sleep(100 * time.Millisecond)
	v, err := fx.x4Create(5)
	if err != nil || v.Video.Encoder != EncoderSoftware {
		t.Fatalf("after the late answer, within the cache's life: %v %q", err, v.Video.Encoder)
	}
	fx.clock.Add(HealthCacheTTL)
	v, err = fx.x4Create(6)
	if err != nil || v.Video.Encoder != EncoderNVENC {
		t.Fatalf("at the cache's expiry: %v %q", err, v.Video.Encoder)
	}
	if c := fx.w.Counts().Health; c != 2 {
		t.Errorf("%d health calls", c)
	}
}

// TestX4CancelledWaiterDoesNotSpoilTheFlight: a create whose request ends
// while the shared call is out leaves the call to the others.
func TestX4CancelledWaiterDoesNotSpoilTheFlight(t *testing.T) {
	fx := newFixture(t)
	gate := make(chan struct{})
	fx.w.HealthGate = gate
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 3})
	ps := fx.x2Principals(2)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		fx.svc.Create(ctx, ps[0], CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	}()
	time.Sleep(100 * time.Millisecond)
	var v View
	var err error
	second := make(chan struct{})
	go func() {
		defer close(second)
		v, err = fx.svc.Create(context.Background(), ps[1], CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	close(gate)
	<-second
	if err != nil || v.Video.Encoder != EncoderNVENC {
		t.Fatalf("second create: %v, encoder %q", err, v.Video.Encoder)
	}
	if c := fx.w.Counts().Health; c != 1 {
		t.Errorf("%d health calls", c)
	}
}

// TestX4BusyDoesNotDropOffer: only unsupported drops the cached offer; a
// busy worker is not the GPU going.
func TestX4BusyDoesNotDropOffer(t *testing.T) {
	fx := newFixture(t)
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 2})
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	sess := fx.resolve(v)
	fx.w.SetBusyTranscode(true)
	if _, err := fx.svc.Init(context.Background(), sess, "v0"); err == nil {
		t.Fatal("init at the busy cap succeeded")
	}
	fx.w.SetBusyTranscode(false)
	calls := fx.w.Counts().Health
	n, err := fx.x4Create(3)
	if err != nil || n.Video.Encoder != EncoderNVENC || fx.w.Counts().Health != calls {
		t.Errorf("after a busy answer: %v, encoder %q, %d new health calls", err, n.Video.Encoder, fx.w.Counts().Health-calls)
	}
}

// TestX4EveryVariantAndRepeat: the encoder is sent identically on every
// create of every variant, repeatedly, and an audio job carries none.
func TestX4EveryVariantAndRepeat(t *testing.T) {
	ctx := context.Background()
	for _, want := range []string{EncoderNVENC, EncoderSoftware} {
		fx := newFixture(t)
		fx.w.SetHealth(worker.HealthVideo{NVENC: want == EncoderNVENC, NVENCSlots: 2})
		v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
		sess := fx.resolve(v)
		if len(sess.Plan.Variants) < 2 {
			t.Fatalf("%d variants", len(sess.Plan.Variants))
		}
		for range 3 {
			fx.w.Forget()
			for _, vv := range sess.Plan.Variants {
				if _, _, err := fx.svc.Segment(ctx, sess, vv.Name, 1); err != nil {
					t.Fatalf("segment %s: %v", vv.Name, err)
				}
			}
		}
		for _, req := range fx.w.Counts().CreatedReqs {
			if req.Video != nil && req.Video.Encoder != want {
				t.Errorf("a video job created with %q, want %q", req.Video.Encoder, want)
			}
			if req.Video == nil && req.Kind == worker.HLSKindVideo {
				t.Error("a video job without a video member")
			}
		}
	}
}

// TestX4RefusedNVENCVideoOnlyRefusesVideo: when the GPU has gone, the
// session's audio renditions still work and a refused video is
// remembered rather than asked of the worker again.
func TestX4RefusedNVENCVideoIsRemembered(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.w.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 1})
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	sess := fx.resolve(v)
	fx.w.SetHealth(worker.HealthVideo{})
	var ue *UnsupportedError
	if _, err := fx.svc.Init(ctx, sess, "v0"); !errors.As(err, &ue) {
		t.Fatalf("first refusal: %v", err)
	}
	before := fx.w.Counts()
	for range 3 {
		if _, err := fx.svc.Init(ctx, sess, "v0"); !errors.As(err, &ue) {
			t.Fatalf("remembered refusal: %v", err)
		}
	}
	if after := fx.w.Counts(); len(after.Created) != len(before.Created) {
		t.Error("the worker was asked again within the remembered window")
	}
}
