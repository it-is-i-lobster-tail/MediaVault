package playback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestX3ServiceShapes plays sources of many shapes as transcodes through
// the service, whose fake worker holds every request to the contract of
// worker.HLSJobRequest: each variant's job is valid, the plans of every
// rendition agree, and the last segment exists and none past it.
func TestX3ServiceShapes(t *testing.T) {
	p := func(i int64) *int64 { return &i }
	shapes := []struct {
		name string
		edit func(*worker.ProbeResult)
		caps func(*Capabilities)
		want string // top variant "WxH", "" for a refusal
	}{
		{"rotated phone video", func(r *worker.ProbeResult) { r.Video[0].Rotation = 90 }, nil, "1080x1920"},
		{"ntsc anamorphic", func(r *worker.ProbeResult) {
			r.Video[0].Width, r.Video[0].Height, r.Video[0].DisplayAspect = 720, 480, "16:9"
		}, nil, "854x480"},
		{"21:9 5k", func(r *worker.ProbeResult) {
			r.Video[0].Width, r.Video[0].Height = 5120, 2160
		}, nil, "2560x1080"},
		{"ultra wide beyond the worker's width", func(r *worker.ProbeResult) {
			r.Video[0].Width, r.Video[0].Height = 12000, 1080
		}, nil, "4000x360"},
		{"4k60 hevc 10-bit", func(r *worker.ProbeResult) {
			v := &r.Video[0]
			v.Codec, v.Width, v.Height, v.FrameRate, v.BitDepth = "hevc", 3840, 2160, 60, 10
		}, nil, "1920x1080"},
		{"odd size", func(r *worker.ProbeResult) { r.Video[0].Width, r.Video[0].Height = 1279, 719 }, nil, "1278x718"},
		{"tiny", func(r *worker.ProbeResult) { r.Video[0].Width, r.Video[0].Height = 64, 48 }, nil, "64x48"},
		{"unknown frame rate", func(r *worker.ProbeResult) { r.Video[0].FrameRate = 0 }, nil, "1920x1080"},
		{"video ends early", func(r *worker.ProbeResult) { r.Video[0].StartMS, r.Video[0].DurationMS = p(0), 593_500 }, nil, "1920x1080"},
		{"video starts late", func(r *worker.ProbeResult) { r.Video[0].StartMS, r.Video[0].DurationMS = p(3000), 590_000 }, nil, "1920x1080"},
		{"video of 600.5 s", func(r *worker.ProbeResult) { r.DurationMS = 600_500 }, nil, "1920x1080"},
		{"short file", func(r *worker.ProbeResult) { r.DurationMS = 2500 }, nil, "1920x1080"},
		{"interlaced", func(r *worker.ProbeResult) { r.Video[0].Interlaced = true }, nil, "1920x1080"},
		{"over a size limit", nil, func(c *Capabilities) { c.MaxWidth, c.MaxHeight = 1280, 720 }, "1280x720"},
		{"size limit under every rung", nil, func(c *Capabilities) { c.MaxWidth, c.MaxHeight = 320, 180 }, "320x180"},
		{"rate limit between rungs", nil, func(c *Capabilities) { c.MaxVideoBitRate = 3_000_000 }, "854x480"},
		{"rate limit under 200 kb/s", nil, func(c *Capabilities) { c.MaxVideoBitRate = 150_000 }, ""},
	}
	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			fx := newFixture(t)
			ctx := context.Background()
			pr := directProbe()
			// The source is not copyable: AV1.
			pr.Video[0].Codec, pr.Video[0].Profile = "av1", "Main"
			if s.edit != nil {
				s.edit(&pr)
			}
			setProbe(t, fx, fx.directID, pr)
			caps := Capabilities{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, MaxAudioChannels: 2}
			if s.caps != nil {
				s.caps(&caps)
			}
			v, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.directID, Capabilities: caps})
			if s.want == "" {
				if !errors.Is(err, ErrUnsupported) {
					t.Fatalf("create: %v, want unsupported", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("create: %v", err)
			}
			top := fmt.Sprintf("%dx%d", v.Video.Variants[0].Width, v.Video.Variants[0].Height)
			if !strings.HasPrefix(top, s.want) && top != s.want {
				t.Fatalf("top variant %s, want %s", top, s.want)
			}
			sess := fx.resolve(v)
			end := sess.Plan.transcodeEndMs()
			want, err := FixedSegments(end)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fx.svc.MasterPlaylist(ctx, sess); err != nil {
				t.Fatal(err)
			}
			for _, vv := range v.Video.Variants {
				pl, err := fx.svc.MediaPlaylist(ctx, sess, vv.Name)
				if err != nil || string(pl) != string(MediaPlaylist(want)) {
					t.Fatalf("%s playlist: %v", vv.Name, err)
				}
				if _, err := fx.svc.Init(ctx, sess, vv.Name); err != nil {
					t.Fatalf("init %s: %v", vv.Name, err)
				}
				for _, n := range []int{0, want.Len() - 1} {
					body, _, err := fx.svc.Segment(ctx, sess, vv.Name, n)
					if err != nil {
						t.Fatalf("segment %d of %s: %v", n, vv.Name, err)
					}
					body.Close()
				}
				if _, _, err := fx.svc.Segment(ctx, sess, vv.Name, want.Len()); !errors.Is(err, ErrNotFound) {
					t.Fatalf("segment %d of %s: %v", want.Len(), vv.Name, err)
				}
				req, ok := fx.w.Job(sess.Plan.Jobs[vv.Name])
				if !ok || req.Video == nil || req.Video.Width != vv.Width || req.Video.Height != vv.Height ||
					req.Video.BitRate != int(vv.BitRate) || req.Video.MaxRate != int(vv.MaxBitRate) {
					t.Fatalf("job of %s: %+v", vv.Name, req.Video)
				}
				if req.Video.Deinterlace != pr.Video[0].Interlaced {
					t.Fatalf("job of %s: deinterlace %v for a source with interlaced %v", vv.Name, req.Video.Deinterlace, pr.Video[0].Interlaced)
				}
				if req.Stream != pr.Video[0].Index || req.TagHVC1 || req.Group != sess.ID {
					t.Fatalf("job of %s: %+v", vv.Name, req)
				}
			}
			// Subtitle playlists end where the video's do.
			for _, sp := range sess.Plan.Subtitles {
				if !sp.Deliverable {
					continue
				}
				pl, err := fx.svc.MediaPlaylist(ctx, sess, SubtitleRendition(sp.Key))
				if err != nil || string(pl) != string(SubtitlePlaylist(end, sp.Key)) {
					t.Fatalf("subtitle %s playlist (%v):\n%s\nwant it to end at %d ms", sp.Key, err, pl, end)
				}
			}
			// The audio rendition uses the same plan.
			if _, err := fx.svc.Init(ctx, sess, "a1"); err != nil {
				t.Fatal(err)
			}
			if a, _ := fx.w.Job(sess.Plan.Jobs["a1"]); !slices.Equal(a.SegmentStartsMS, want.StartsMS) {
				t.Fatalf("audio plan %v, video plan %v", a.SegmentStartsMS, want.StartsMS)
			}
			if bad := fx.w.Counts().BadRequests; len(bad) != 0 {
				t.Fatalf("the worker refused requests: %v", bad)
			}
			if c := fx.w.Counts(); c.Keyframes != 0 {
				t.Fatalf("%d keyframe calls for a transcode", c.Keyframes)
			}
		})
	}
}

// TestX3CopyUnaffected: a session whose video is copied makes the same job
// requests as before: no video part, the keyframe plan, rendition v.
func TestX3CopyUnaffected(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
	if v.Video.Delivery != DeliveryCopy || len(v.Video.Variants) != 0 {
		t.Fatalf("video %+v", v.Video)
	}
	sess := fx.resolve(v)
	if _, err := fx.svc.Init(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	req, _ := fx.w.Job(sess.Plan.Jobs["v"])
	if req.Video != nil || !req.TagHVC1 || req.Kind != worker.HLSKindVideo {
		t.Fatalf("copy job request %+v", req)
	}
	if len(req.SegmentStartsMS) < 2 || req.SegmentStartsMS[1] != 6000 {
		t.Fatalf("keyframe plan %v", req.SegmentStartsMS[:min(3, len(req.SegmentStartsMS))])
	}
	for _, r := range []string{"v0", "v1"} {
		if _, err := fx.svc.MediaPlaylist(ctx, sess, r); !errors.Is(err, ErrNotFound) {
			t.Errorf("%s of a copy session: %v", r, err)
		}
	}
}

// TestX3WorkerRefusesTranscode: a worker without the decoder (CodeUnsupported
// at create) is a 422 for that rendition and the others are served; the
// refusal is remembered, not asked again per request.
func TestX3WorkerRefusesTranscode(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.directID, Capabilities: transcodeCaps()})
	sess := fx.resolve(v)
	fx.w.SetErr(&worker.Error{Status: 422, Code: worker.CodeUnsupported, Message: "no decoder"})
	_, err := fx.svc.Init(ctx, sess, "v0")
	if err == nil || !errors.Is(err, ErrUnsupported) {
		t.Fatalf("init with a worker that cannot decode: %v", err)
	}
	fx.w.SetErr(nil)
	// Remembered: still refused for a moment, without asking the worker.
	before := fx.w.Counts().Init
	if _, err := fx.svc.Init(ctx, sess, "v0"); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("second init: %v", err)
	}
	if after := fx.w.Counts().Init; after != before {
		t.Fatalf("the refused rendition went to the worker again (%d init calls, then %d)", before, after)
	}
	if _, err := fx.svc.Init(ctx, sess, "v1"); err != nil {
		t.Fatalf("another rung of the session: %v", err)
	}
}
