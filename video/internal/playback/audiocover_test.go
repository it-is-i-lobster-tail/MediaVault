package playback

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestCopyRefusedBeforeMaster: the worker refuses to copy an audio
// rendition (its audio does not cover the video). Before the multivariant
// playlist is served, the session switches that rendition to its
// converting mode with a new job id, stores the plan, and the request
// succeeds; the master playlist, the session view and later requests all
// agree on the new delivery, and no failure is remembered.
func TestCopyRefusedBeforeMaster(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	fx.w.RefuseCopyAudio = true
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	if a, _ := v.Plan.audio(1); a.Delivery != DeliveryCopy {
		t.Fatalf("fixture: stream 1 is delivered %s, want copy", a.Delivery)
	}
	oldJob := v.Plan.Jobs["a1"]
	sess := mustResolve(t, fx, v)
	if _, err := fx.svc.Init(ctx, sess, "a1"); err != nil {
		t.Fatalf("init of a refused copy: %v", err)
	}
	c := fx.w.Counts()
	if c.RefusedCopies != 1 {
		t.Fatalf("%d refused copies, want 1", c.RefusedCopies)
	}
	stored := fx.row(v.ID)
	newJob := stored.Plan.Jobs["a1"]
	a, _ := stored.Plan.audio(1)
	if newJob == oldJob || newJob == "" || a.Delivery != DeliveryEAC3 || a.OutCodec != "eac3" || a.Codecs != "ec-3" {
		t.Fatalf("stored plan: job %s (was %s), audio %+v", newJob, oldJob, a)
	}
	req, ok := fx.w.Job(newJob)
	if !ok || req.Audio == nil || req.Audio.Mode != worker.HLSAudioEAC3 || req.Audio.Channels != 6 || req.Group != v.ID {
		t.Fatalf("converting job %+v %v", req, ok)
	}
	// A request still holding the old plan converges on the new job.
	if _, _, err := fx.svc.Segment(ctx, sess, "a1", 1); err != nil {
		t.Fatalf("segment with the stale plan: %v", err)
	}
	if n := fx.w.Counts().RefusedCopies; n != 2 {
		t.Fatalf("%d refused copies after the stale request, want 2", n)
	}
	if got := fx.row(v.ID).Plan.Jobs["a1"]; got != newJob {
		t.Fatalf("a second conversion minted job %s", got)
	}
	// The playlist and the session report the conversion.
	master, err := fx.svc.MasterPlaylist(ctx, mustResolve(t, fx, v))
	if err != nil || strings.Contains(string(master), "ac-3") || !strings.Contains(string(master), "ec-3") {
		t.Fatalf("master: %v\n%s", err, master)
	}
	g, err := fx.svc.Get(ctx, fx.alice, v.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range g.AudioTracks {
		if at.Stream == 1 && (at.Delivery != DeliveryEAC3 || at.Codec != "eac3") {
			t.Fatalf("view of stream 1: %+v", at)
		}
	}
	// The ended session deletes the converting job.
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, nil); err != nil {
		t.Fatal(err)
	}
	fx.drain()
	if !contains(fx.w.Counts().Deleted, newJob) {
		t.Fatal("converting job not deleted at stop")
	}
}

// TestCopyRefusedAfterMaster: once the multivariant playlist is served its
// CODECS must stay true, so a refused copy is the uniform unsupported
// answer, logged once, remembered like any refusal, and the plan stays.
func TestCopyRefusedAfterMaster(t *testing.T) {
	ctx := context.Background()
	var logs bytes.Buffer
	fx := newFixtureWith(t, func(d *Deps) { d.Logger = slog.New(slog.NewTextHandler(&logs, nil)) })
	fx.w.RefuseCopyAudio = true
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	sess := mustResolve(t, fx, v)
	if _, err := fx.svc.MasterPlaylist(ctx, sess); err != nil {
		t.Fatal(err)
	}
	sess = mustResolve(t, fx, v)
	var unsup *UnsupportedError
	if _, err := fx.svc.Init(ctx, sess, "a1"); !errors.As(err, &unsup) {
		t.Fatalf("init after the master was served: %v, want unsupported", err)
	}
	if _, _, err := fx.svc.Segment(ctx, sess, "a1", 1); !errors.As(err, &unsup) {
		t.Fatalf("segment: %v", err)
	}
	if n := fx.w.Counts().RefusedCopies; n != 1 {
		t.Fatalf("%d refused copies, want 1 (the second answered from memory)", n)
	}
	if got := fx.row(v.ID).Plan; got.Jobs["a1"] != v.Plan.Jobs["a1"] {
		t.Fatal("plan changed after the master playlist was served")
	}
	fx.clock.Add(renditionFailureTTL + 1)
	if _, err := fx.svc.Init(ctx, sess, "a1"); !errors.As(err, &unsup) {
		t.Fatalf("init after the memory expired: %v", err)
	}
	if n := strings.Count(logs.String(), "will not copy an audio rendition"); n != 1 {
		t.Fatalf("logged %d times, want once:\n%s", n, logs.String())
	}
	// Other renditions are unaffected.
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatalf("video: %v", err)
	}
}
