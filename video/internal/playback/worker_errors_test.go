package playback

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func protocolErr() error {
	return &worker.Error{Status: http.StatusFound, Code: worker.CodeProtocol, Message: "/v1/hls/jobs/x/init.mp4: the worker answered with a redirect"}
}

func failedErr() error {
	return &worker.Error{Status: http.StatusUnprocessableEntity, Code: worker.CodeFailed, Message: "stream ended before the last planned segment"}
}

// TestWorkerProtocolErrorIsUnavailable: a worker that breaks the protocol
// (a redirect, a malformed answer) is treated as an unavailable worker on
// every call the playback service makes, never as a verdict on the file or
// a missing resource, and is not remembered: the next request asks again.
func TestWorkerProtocolErrorIsUnavailable(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	sess := mustResolve(t, fx, v)
	// The segment plan is cached by the playlist, as a player fetches it
	// before any segment.
	if _, err := fx.svc.MediaPlaylist(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	// The embedded subtitles converted at create are dropped from the
	// cache, so the subtitle request below asks the worker.
	fx.drain()
	if err := os.RemoveAll(filepath.Join(fx.dataDir, "subtitles")); err != nil {
		t.Fatal(err)
	}
	fx.w.SetErr(protocolErr())
	check := func(what string, err error) {
		t.Helper()
		var unsup *UnsupportedError
		switch {
		case !errors.Is(err, ErrWorkerUnavailable):
			t.Errorf("%s: %v, want ErrWorkerUnavailable", what, err)
		case errors.Is(err, ErrNotFound), errors.As(err, &unsup):
			t.Errorf("%s: %v is also a not-found or unsupported error", what, err)
		case !worker.IsProtocolError(err):
			t.Errorf("%s: %v no longer carries the protocol error for the log", what, err)
		}
	}
	_, err := fx.svc.Init(ctx, sess, "v")
	check("init", err)
	_, _, err = fx.svc.Segment(ctx, sess, "a1", 2)
	check("segment", err)
	_, err = fx.svc.SubtitleVTT(ctx, sess, "e3")
	check("subtitle", err)
	_, err = fx.svc.Create(ctx, fx.alice2, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()})
	// Create needs no worker call when the keyframes are cached; when it
	// does call, the answer is the same.
	if err != nil {
		check("create", err)
	}

	before := fx.w.Counts().Init
	fx.w.SetErr(nil)
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatalf("init after the worker recovered: %v", err)
	}
	if got := fx.w.Counts().Init; got == before {
		t.Error("the protocol failure was remembered: the recovered worker was not asked")
	}
}

// TestFailedJobAfterRecreateIsNotRetried: a job that fails, is removed by the
// worker, and fails again after the one re-create returns the real error
// (the file cannot be played) and is not re-created in a loop. The failure
// is then remembered for the rendition: further requests within the window
// do not reach the worker at all, other renditions are unaffected, and a
// refresh or the window passing asks the worker again.
func TestFailedJobAfterRecreateIsNotRetried(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	sess := mustResolve(t, fx, v)
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.Init(ctx, sess, "a1"); err != nil {
		t.Fatal(err)
	}
	fx.w.SetJobErr(failedErr())
	c0 := fx.w.Counts()

	// The job exists and fails: the waiting request gets the failure.
	_, _, err := fx.svc.Segment(ctx, sess, "v", 1)
	var unsup *UnsupportedError
	if !errors.As(err, &unsup) || unsup.Reason != ReasonMedia {
		t.Fatalf("segment of a failing job: %v, want an UnsupportedError (media)", err)
	}
	c1 := fx.w.Counts()
	if c1.Segment-c0.Segment != 1 || len(c1.Created) != len(c0.Created) {
		t.Fatalf("first failure: %d segment calls, %d creates; want 1 and 0", c1.Segment-c0.Segment, len(c1.Created)-len(c0.Created))
	}

	// Within the window every request for the rendition, init or any
	// segment, is answered from memory.
	for n := 0; n < 20; n++ {
		if _, _, err := fx.svc.Segment(ctx, sess, "v", n); !errors.As(err, &unsup) {
			t.Fatalf("segment %d: %v, want the remembered failure", n, err)
		}
	}
	if _, err := fx.svc.Init(ctx, sess, "v"); !errors.As(err, &unsup) {
		t.Fatalf("init: %v, want the remembered failure", err)
	}
	c2 := fx.w.Counts()
	if c2.Segment != c1.Segment || c2.Init != c1.Init || len(c2.Created) != len(c1.Created) {
		t.Fatalf("the worker was asked %d segments, %d inits, %d creates while the failure was remembered",
			c2.Segment-c1.Segment, c2.Init-c1.Init, len(c2.Created)-len(c1.Created))
	}

	// After the window: the worker has removed the failed job, so the
	// service re-creates it once; it fails again, and that real error is
	// returned without another re-create.
	fx.clock.Add(renditionFailureTTL + time.Second)
	_, _, err = fx.svc.Segment(ctx, sess, "v", 2)
	if !errors.As(err, &unsup) {
		t.Fatalf("segment after the window: %v, want an UnsupportedError", err)
	}
	c3 := fx.w.Counts()
	if got := len(c3.Created) - len(c2.Created); got != 1 {
		t.Errorf("%d re-creates after the job had failed, want exactly 1", got)
	}
	if got := c3.Segment - c2.Segment; got != 2 {
		t.Errorf("%d segment calls (before and after the re-create), want 2", got)
	}
	if _, _, err := fx.svc.Segment(ctx, sess, "v", 3); !errors.As(err, &unsup) {
		t.Fatalf("segment right after: %v, want the remembered failure", err)
	}
	if c4 := fx.w.Counts(); c4.Segment != c3.Segment || len(c4.Created) != len(c3.Created) {
		t.Error("the second failure was not remembered")
	}

	// The audio rendition of the same session is not affected by the
	// video's failure (its job still exists until it fails itself).
	fx.w.SetJobErr(nil)
	if _, _, err := fx.svc.Segment(ctx, sess, "a1", 1); err != nil {
		t.Errorf("audio segment: %v", err)
	}

	// Once the window has passed the worker is asked again.
	fx.clock.Add(renditionFailureTTL + time.Second)
	if _, _, err := fx.svc.Segment(ctx, sess, "v", 3); err != nil {
		t.Errorf("segment after the window (worker healthy again): %v", err)
	}
}

// TestRememberedFailureIsPerSession: one play session's failed rendition does
// not answer for another session of the same file.
func TestRememberedFailureIsPerSession(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	s1 := mustResolve(t, fx, fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID}))
	s2 := mustResolve(t, fx, fx.create(fx.alice2, CreateRequest{MediaFileID: fx.hlsFileID}))
	if _, err := fx.svc.Init(ctx, s1, "v"); err != nil {
		t.Fatal(err)
	}
	fx.w.SetJobErr(failedErr())
	if _, _, err := fx.svc.Segment(ctx, s1, "v", 1); err == nil {
		t.Fatal("segment of a failing job succeeded")
	}
	fx.w.SetJobErr(nil)
	if _, _, err := fx.svc.Segment(ctx, s2, "v", 1); err != nil {
		t.Errorf("another session's segment: %v", err)
	}
}
