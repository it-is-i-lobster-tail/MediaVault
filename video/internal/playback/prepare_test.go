package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestKeyframesPreparing: a file whose keyframe index the scan has not
// built yet is indexed on demand in the background. A create that waits
// past PrepareWait is told to retry (ErrPreparing); the index completes
// without it, and a later create uses it without asking the worker again.
func TestKeyframesPreparing(t *testing.T) {
	ctx := context.Background()
	fx := newFixtureWith(t, func(d *Deps) { d.PrepareWait = 50 * time.Millisecond })
	gate := make(chan struct{})
	fx.w.KeyframesGate = gate
	req := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}

	if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrPreparing) {
		t.Fatalf("first create: %v, want ErrPreparing", err)
	}
	// A second caller while the index is still being built joins the same
	// worker call.
	if _, err := fx.svc.Create(ctx, fx.alice2, req); !errors.Is(err, ErrPreparing) {
		t.Fatalf("second create: %v, want ErrPreparing", err)
	}
	if c := fx.w.Counts(); len(c.KeyframesReqs) != 1 {
		t.Fatalf("%d keyframe calls while preparing, want 1", len(c.KeyframesReqs))
	}
	// Nothing was stored for the refused creates.
	var n int
	if err := fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d play sessions after refused creates (%v)", n, err)
	}

	close(gate)
	fx.drain()
	if _, ok, err := fx.f.Store.Keyframes(ctx, fx.hlsFileID, 0); !ok || err != nil {
		t.Fatalf("index not stored in the background: %v %v", ok, err)
	}
	v, err := fx.svc.Create(ctx, fx.alice, req)
	if err != nil || v.Mode != ModeHLS {
		t.Fatalf("create after the index completed: %v %v", v.Mode, err)
	}
	c := fx.w.Counts()
	if len(c.KeyframesReqs) != 1 {
		t.Fatalf("%d keyframe calls, want 1 (the later create used the stored index)", len(c.KeyframesReqs))
	}
	if r := c.KeyframesReqs[0]; r.Priority != worker.PriorityInteractive || r.Root != "films" || r.Stream != 0 {
		t.Fatalf("keyframes request %+v, want the interactive priority", r)
	}
}

// TestKeyframesFastPath: an index built within PrepareWait answers the
// create that asked for it.
func TestKeyframesFastPath(t *testing.T) {
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	if v.Mode != ModeHLS || len(fx.w.Counts().KeyframesReqs) != 1 {
		t.Fatalf("mode %s, %d keyframe calls", v.Mode, len(fx.w.Counts().KeyframesReqs))
	}
	// A file replaced on disk (another size) is indexed again.
	fx.writeFile("The Matrix (1999)/The Matrix (1999) - 4K.mkv", "a longer replacement of the 4K file")
	fx.create(fx.alice2, CreateRequest{MediaFileID: fx.hlsFileID})
	if n := len(fx.w.Counts().KeyframesReqs); n != 2 {
		t.Fatalf("%d keyframe calls after the file changed, want 2", n)
	}
}

// TestKeyframesFailureNotCached: a worker failure in the background
// index is reported to the waiting create and the next create asks again.
func TestKeyframesFailureNotCached(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	fx.w.SetErr(&worker.Error{Status: 503, Code: worker.CodeBusy, Message: "busy"})
	_, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()})
	if !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatalf("create with the worker busy: %v", err)
	}
	fx.w.SetErr(nil)
	fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	if n := len(fx.w.Counts().KeyframesReqs); n != 2 {
		t.Fatalf("%d keyframe calls, want 2", n)
	}
}

// TestSubtitlesPreparing: embedded text subtitles are converted in one
// worker call started at create; a request that comes before it finishes
// waits up to PrepareWait and is then told to retry. Sidecar files are
// converted on request.
func TestSubtitlesPreparing(t *testing.T) {
	ctx := context.Background()
	fx := newFixtureWith(t, func(d *Deps) { d.PrepareWait = 50 * time.Millisecond })
	gate := make(chan struct{})
	fx.w.SubtitlesGate = gate
	v := fx.create(fx.alice, CreateRequest{})
	sess := mustResolve(t, fx, v)
	var embedded, sidecar string
	for _, s := range v.SubtitleTracks {
		switch {
		case !s.Deliverable:
		case strings.HasPrefix(s.Key, "e"):
			embedded = s.Key
		case strings.HasPrefix(s.Key, "x"):
			sidecar = s.Key
		}
	}
	if embedded == "" || sidecar == "" {
		t.Fatalf("fixture lacks an embedded or a sidecar text track: %+v", v.SubtitleTracks)
	}
	if _, err := fx.svc.SubtitleVTT(ctx, sess, embedded); !errors.Is(err, ErrPreparing) {
		t.Fatalf("embedded subtitle before conversion: %v, want ErrPreparing", err)
	}
	if b, err := fx.svc.SubtitleVTT(ctx, sess, sidecar); err != nil || !strings.HasPrefix(string(b), "WEBVTT") {
		t.Fatalf("sidecar while embedded conversion runs: %q %v", b, err)
	}
	close(gate)
	fx.drain()
	if b, err := fx.svc.SubtitleVTT(ctx, sess, embedded); err != nil || !strings.HasPrefix(string(b), "WEBVTT") {
		t.Fatalf("embedded subtitle after conversion: %q %v", b, err)
	}
	c := fx.w.Counts()
	if len(c.SubtitlesReqs) != 1 || c.Subtitle != 1 {
		t.Fatalf("plural calls %d, single calls %d; want 1 and 1", len(c.SubtitlesReqs), c.Subtitle)
	}
	var streams []int
	for _, s := range v.Plan.Subtitles {
		if s.Deliverable && !s.External {
			streams = append(streams, *s.Stream)
		}
	}
	if got := c.SubtitlesReqs[0].Streams; fmt.Sprint(got) != fmt.Sprint(streams) || c.SubtitlesReqs[0].Root != "films" {
		t.Fatalf("plural request %+v, want every embedded text stream %v", c.SubtitlesReqs[0], streams)
	}
}

// multiPart adds "Long Movie" in two parts (600 s and 400 s) and returns
// the item and its two media file ids.
func (fx *fixture) multiPart() (itemID string, parts [2]string) {
	fx.t.Helper()
	ctx := context.Background()
	err := fx.f.Store.Write(ctx, func(w *library.Writer) error {
		id, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: fx.f.Films.ID, Kind: library.ItemMovie, ScanKey: "Long Movie (2001)", Title: "Long Movie", Year: ip(2001)})
		if err != nil {
			return err
		}
		itemID = id
		for i, dur := range []int64{600_000, 400_000} {
			rel := fmt.Sprintf("Long Movie (2001)/Long Movie (2001) - part%d.mp4", i+1)
			fid, err := w.UpsertMediaFile(ctx, library.MediaFileInput{
				LibraryID: fx.f.Films.ID, FolderID: fx.f.Films.Folders[0].ID, RelPath: rel, FileKey: "key:" + rel, Size: 1000, Mtime: 1,
			})
			if err != nil {
				return err
			}
			p := directProbe()
			p.DurationMS, p.Subtitles = dur, nil
			b, err := json.Marshal(p)
			if err != nil {
				return err
			}
			if err := w.SetProbeResult(ctx, fid, library.ProbeData{Container: p.Container, DurationMs: &dur, Probe: b}); err != nil {
				return err
			}
			if err := w.AttachMediaFile(ctx, fid, id, "", i+1); err != nil { // parts count from 1, as the scan's cd1, cd2
				return err
			}
			parts[i] = fid
			fx.writeFile(rel, "content of "+rel)
		}
		return nil
	})
	if err != nil {
		fx.t.Fatal(err)
	}
	return itemID, parts
}

// TestMultiPartItem: a play session plays one part; the item's position
// is the part's offset plus the position in the file, its duration the sum
// of the parts; create without a media file picks the part that holds the
// resume position, and resume_position_ms is within that file.
func TestMultiPartItem(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	item, parts := fx.multiPart()

	v := fx.create(fx.alice, CreateRequest{ItemID: item})
	want := PartPlan{Index: 0, Count: 2, OffsetMs: 0, ItemDurationMs: 1_000_000, NextMediaFileID: parts[1]}
	if v.MediaFileID != parts[0] || v.Plan.Part != want || v.ResumePositionMs != 0 || v.DurationMs != 600_000 {
		t.Fatalf("fresh start: file %s part %+v resume %d duration %d", v.MediaFileID, v.Plan.Part, v.ResumePositionMs, v.DurationMs)
	}
	// 500 s into part one is 500 s into the item.
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 500_000, State: StatePaused}); err != nil {
		t.Fatal(err)
	}
	if _, _, pos, _ := fx.userData(fx.f.AliceID, item); pos != 500_000 {
		t.Fatalf("item position %d after part one at 500 s", pos)
	}

	// An item position in part two: create picks part two and resumes
	// within it.
	if _, err := fx.svc.SetItemProgress(ctx, fx.alice, item, 700_000); err != nil {
		t.Fatal(err)
	}
	v = fx.create(fx.alice, CreateRequest{ItemID: item})
	want = PartPlan{Index: 1, Count: 2, OffsetMs: 600_000, ItemDurationMs: 1_000_000}
	if v.MediaFileID != parts[1] || v.Plan.Part != want || v.ResumePositionMs != 100_000 {
		t.Fatalf("resume in part two: file %s part %+v resume %d", v.MediaFileID, v.Plan.Part, v.ResumePositionMs)
	}
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 200_000, State: StatePaused}); err != nil {
		t.Fatal(err)
	}
	if _, _, pos, _ := fx.userData(fx.f.AliceID, item); pos != 800_000 {
		t.Fatalf("item position %d after part two at 200 s, want 800 s", pos)
	}
	// Played at 90% of the item, not of the part.
	p := int64(350_000)
	if err := fx.svc.Stop(ctx, fx.alice, v.ID, &p); err != nil {
		t.Fatal(err)
	}
	if played, count, pos, _ := fx.userData(fx.f.AliceID, item); played != 1 || count != 1 || pos != 0 {
		t.Fatalf("after 950 s of 1000: played %d count %d position %d", played, count, pos)
	}

	// Asking for part one by id while the resume point is elsewhere starts
	// it at 0; 90% of part one is not 90% of the item.
	if _, err := fx.svc.SetItemProgress(ctx, fx.alice, item, 800_000); err != nil {
		t.Fatal(err)
	}
	v = fx.create(fx.alice, CreateRequest{ItemID: item, MediaFileID: parts[0]})
	if v.Plan.Part.Index != 0 || v.ResumePositionMs != 0 {
		t.Fatalf("part one by id: part %+v resume %d", v.Plan.Part, v.ResumePositionMs)
	}
	if err := fx.svc.Progress(ctx, fx.alice, v.ID, ProgressReport{PositionMs: 590_000, State: StatePaused}); err != nil {
		t.Fatal(err)
	}
	if _, count, pos, _ := fx.userData(fx.f.AliceID, item); count != 1 || pos != 590_000 {
		t.Fatalf("part one near its end: count %d position %d, want 1 and 590 s", count, pos)
	}
}
