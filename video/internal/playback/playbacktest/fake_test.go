package playbacktest

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestCheckJobBounds: the fake refuses what the worker refuses, so a server
// test catches a request the real worker would answer bad_request.
func TestCheckJobBounds(t *testing.T) {
	good := func() worker.HLSJobRequest {
		return worker.HLSJobRequest{
			Kind: worker.HLSKindVideo, Stream: 0, SegmentStartsMS: []int64{0, 6000, 12000},
			Video: &worker.HLSVideo{Mode: worker.HLSVideoH264, Width: 640, Height: 360, BitRate: 800_000, MaxRate: 1_000_000},
		}
	}
	if why := checkJob(good()); why != "" {
		t.Fatalf("a valid job refused: %s", why)
	}
	for name, edit := range map[string]func(*worker.HLSJobRequest){
		"lowest rates": func(r *worker.HLSJobRequest) {
			r.Video.BitRate, r.Video.MaxRate = worker.MinHLSVideoBitRate, worker.MinHLSVideoBitRate
		},
		"highest rates": func(r *worker.HLSJobRequest) {
			r.Video.BitRate, r.Video.MaxRate = worker.MaxHLSVideoBitRate, worker.MaxHLSVideoBitRate
		},
		"largest picture": func(r *worker.HLSJobRequest) {
			r.Video.Width, r.Video.Height = worker.MaxHLSVideoWidth, worker.MaxHLSVideoHeight
		},
	} {
		r := good()
		edit(&r)
		if why := checkJob(r); why != "" {
			t.Errorf("%s refused: %s", name, why)
		}
	}
	for name, edit := range map[string]func(*worker.HLSJobRequest){
		"bit rate under the floor": func(r *worker.HLSJobRequest) { r.Video.BitRate = worker.MinHLSVideoBitRate - 1 },
		"bit rate over the ceiling": func(r *worker.HLSJobRequest) {
			r.Video.BitRate, r.Video.MaxRate = worker.MaxHLSVideoBitRate+1, worker.MaxHLSVideoBitRate+1
		},
		"max rate over the ceiling": func(r *worker.HLSJobRequest) { r.Video.MaxRate = worker.MaxHLSVideoBitRate + 1 },
		"max rate under the rate":   func(r *worker.HLSJobRequest) { r.Video.MaxRate = r.Video.BitRate - 1 },
		"odd width":                 func(r *worker.HLSJobRequest) { r.Video.Width = 641 },
		"too tall":                  func(r *worker.HLSJobRequest) { r.Video.Height = worker.MaxHLSVideoHeight + 2 },
		"step too short":            func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 1000, 2000} },
		"step too long":             func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 10_002} },
		"uneven plan":               func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6000, 12_001} },
		"tag hvc1":                  func(r *worker.HLSJobRequest) { r.TagHVC1 = true },
		"start past a week":         func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, maxStartMS + 1}; r.Video = nil },
		"too many segments": func(r *worker.HLSJobRequest) {
			r.SegmentStartsMS = make([]int64, worker.MaxHLSSegments+1)
			for i := range r.SegmentStartsMS {
				r.SegmentStartsMS[i] = int64(i)
			}
			r.Video = nil
		},
		"bad group":        func(r *worker.HLSJobRequest) { r.Group = "x" },
		"negative stream":  func(r *worker.HLSJobRequest) { r.Stream = -1 },
		"copy with a size": func(r *worker.HLSJobRequest) { r.Video.Mode = worker.HLSVideoCopy },
	} {
		r := good()
		edit(&r)
		if why := checkJob(r); why == "" {
			t.Errorf("%s accepted", name)
		}
	}
}

// TestFakeEncoder: the encoder is allowlisted, nvenc is accepted only
// while the fake's health offers it, copy takes none, and what was sent
// is recorded.
func TestFakeEncoder(t *testing.T) {
	ctx := context.Background()
	f := New()
	req := func(enc string) worker.HLSJobRequest {
		return worker.HLSJobRequest{
			Kind: worker.HLSKindVideo, SegmentStartsMS: []int64{0, 6000, 12000},
			Video: &worker.HLSVideo{Mode: worker.HLSVideoH264, Width: 640, Height: 360, BitRate: 800_000, MaxRate: 1_000_000, Encoder: enc},
		}
	}
	code := func(err error) string {
		var we *worker.Error
		if errors.As(err, &we) {
			return we.Code
		}
		return fmt.Sprint(err)
	}
	if _, err := f.HLSCreate(ctx, "11111111-1111-4111-8111-111111111111", req("")); err != nil {
		t.Fatalf("empty encoder: %v", err)
	}
	if _, err := f.HLSCreate(ctx, "22222222-2222-4222-8222-222222222222", req(worker.HLSEncoderSoftware)); err != nil {
		t.Fatalf("software: %v", err)
	}
	if _, err := f.HLSCreate(ctx, "33333333-3333-4333-8333-333333333333", req("qsv")); code(err) != worker.CodeBadRequest {
		t.Errorf("unknown encoder: %v", err)
	}
	if _, err := f.HLSCreate(ctx, "44444444-4444-4444-8444-444444444444", req(worker.HLSEncoderNVENC)); code(err) != worker.CodeUnsupported {
		t.Errorf("nvenc without a GPU: %v", err)
	}
	copyReq := worker.HLSJobRequest{Kind: worker.HLSKindVideo, SegmentStartsMS: []int64{0}, Video: &worker.HLSVideo{Mode: worker.HLSVideoCopy, Encoder: worker.HLSEncoderSoftware}}
	if _, err := f.HLSCreate(ctx, "55555555-5555-4555-8555-555555555555", copyReq); code(err) != worker.CodeBadRequest {
		t.Errorf("copy with an encoder: %v", err)
	}
	f.SetHealth(worker.HealthVideo{NVENC: true, NVENCFreeSlots: 1})
	h, err := f.Health(ctx)
	if err != nil || !h.Video.NVENC || h.Video.NVENCFreeSlots != 1 {
		t.Fatalf("health %+v %v", h, err)
	}
	if _, err := f.HLSCreate(ctx, "44444444-4444-4444-8444-444444444444", req(worker.HLSEncoderNVENC)); err != nil {
		t.Fatalf("nvenc with a GPU: %v", err)
	}
	c := f.Counts()
	if c.Health != 1 || len(c.CreatedReqs) != 3 || c.CreatedReqs[2].Video.Encoder != worker.HLSEncoderNVENC {
		t.Fatalf("counts %+v", c)
	}
	f.SetHealthErr(errors.New("down"))
	if _, err := f.Health(ctx); err == nil {
		t.Error("health error not returned")
	}
}

// TestFakeRecreateSameJob: a create for an id the fake holds, with an
// equal request built anew (fresh pointers), is the same job, as on the
// worker; an empty encoder equals software; a different picture or
// encoder is a conflict.
func TestFakeRecreateSameJob(t *testing.T) {
	ctx := context.Background()
	mk := func(enc string, width int) worker.HLSJobRequest {
		return worker.HLSJobRequest{
			Root: "films", Path: "a.mkv", Group: "00000000-0000-4000-8000-0000000000aa", Kind: worker.HLSKindVideo, SegmentStartsMS: []int64{0, 6000, 12000},
			Video: &worker.HLSVideo{Mode: worker.HLSVideoH264, Width: width, Height: 360, BitRate: 800_000, MaxRate: 1_000_000, Encoder: enc},
		}
	}
	f := New()
	const id = "00000000-0000-4000-8000-000000000001"
	if _, err := f.HLSCreate(ctx, id, mk("", 640)); err != nil {
		t.Fatal(err)
	}
	for _, enc := range []string{"", worker.HLSEncoderSoftware} {
		if _, err := f.HLSCreate(ctx, id, mk(enc, 640)); err != nil {
			t.Errorf("re-create with encoder %q: %v", enc, err)
		}
	}
	f.SetHealth(worker.HealthVideo{NVENC: true, NVENCSlots: 1})
	for name, req := range map[string]worker.HLSJobRequest{"nvenc": mk(worker.HLSEncoderNVENC, 640), "wider": mk("", 642)} {
		var we *worker.Error
		if _, err := f.HLSCreate(ctx, id, req); !errors.As(err, &we) || we.Code != worker.CodeConflict {
			t.Errorf("%s: %v, want a conflict", name, err)
		}
	}
	a := worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 1, SegmentStartsMS: []int64{0, 6000}, Audio: &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}}
	b := a
	b.Audio = &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}
	b.SegmentStartsMS = []int64{0, 6000}
	if !SameJob(a, b) {
		t.Error("equal audio requests with different pointers differ")
	}
	b.Audio.Channels = 6
	if SameJob(a, b) {
		t.Error("different audio requests are the same")
	}
}
