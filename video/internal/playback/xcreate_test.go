package playback

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestXFailedCreateKeepsThePreviousSession: a create that fails (worker
// down, unsupported, forced direct impossible) must not end the device's
// current play session or leave a row behind.
func TestXFailedCreateKeepsThePreviousSession(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	cur := fx.create(fx.alice, CreateRequest{})
	count := func() (n int) {
		_ = fx.f.DB.QueryRow(`SELECT COUNT(*) FROM play_sessions WHERE device_id = ?`, fx.alice.DeviceID).Scan(&n)
		return
	}
	before := count()

	fx.w.SetErr(errors.New("connection refused"))
	if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}); !errors.Is(err, ErrWorkerUnavailable) {
		t.Fatalf("worker down: %v", err)
	}
	fx.w.SetErr(nil)
	if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Prefer: PreferDirect, Capabilities: appleTVCaps()}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("forced direct: %v", err)
	}
	caps := appleTVCaps()
	caps.VideoCodecs = []string{"av1"}
	if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, Capabilities: caps}); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unsupported: %v", err)
	}
	if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: "x", Capabilities: appleTVCaps()}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown file: %v", err)
	}
	if g, err := fx.svc.Get(ctx, fx.alice, cur.ID); err != nil || g.EndedAt != nil {
		t.Fatalf("the previous session was ended by failed creates: %v %v", g.EndedAt, err)
	}
	if count() != before {
		t.Fatalf("failed creates left rows: %d -> %d", before, count())
	}
	if xStopped(fx, cur.ID) != 0 {
		t.Fatal("stopped event for a session that was not ended")
	}
}

// TestXCreateWorkerRefusals: what the worker says about the keyframes is
// mapped, not leaked.
func TestXCreateWorkerRefusals(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		err  error
		want error
	}{
		"unsupported": {&worker.Error{Status: 422, Code: worker.CodeUnsupported, Message: "ffprobe said /etc/shadow"}, ErrUnsupported},
		"failed":      {&worker.Error{Status: 500, Code: worker.CodeFailed, Message: "ffmpeg exploded at /media/x"}, ErrUnsupported},
		"busy":        {&worker.Error{Status: 503, Code: "busy", Message: "busy"}, ErrWorkerUnavailable},
		"timeout":     {context.DeadlineExceeded, nil},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newFixture(t)
			fx.w.SetErr(c.err)
			_, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()})
			if err == nil {
				t.Fatal("create succeeded")
			}
			if c.want != nil && !errors.Is(err, c.want) {
				t.Fatalf("err %v, want %v", err, c.want)
			}
			var ue *UnsupportedError
			if errors.As(err, &ue) {
				for _, leak := range []string{"/etc", "/media", "ffmpeg", "ffprobe"} {
					if strings.Contains(ue.Detail, leak) {
						t.Fatalf("worker text leaks to the client: %q", ue.Detail)
					}
				}
			}
		})
	}
}

// TestXCreateStartPosition: resume rules.
func TestXCreateStartPosition(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	huge := int64(1 << 60)
	v, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, StartPositionMs: &huge, Capabilities: appleTVCaps()})
	if err != nil {
		t.Fatal(err)
	}
	if v.ResumePositionMs != v.DurationMs {
		t.Fatalf("resume %d beyond duration %d", v.ResumePositionMs, v.DurationMs)
	}
	neg := int64(-5)
	v, err = fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, StartPositionMs: &neg, Capabilities: appleTVCaps()})
	if err != nil || v.ResumePositionMs != 0 {
		t.Fatalf("negative start: %d %v", v.ResumePositionMs, err)
	}
	// Resume from the stored position, and only for the caller.
	if _, err := fx.svc.SetItemProgress(ctx, fx.alice, fx.f.MatrixID, 1_000_000); err != nil {
		t.Fatal(err)
	}
	v = fx.create(fx.alice, CreateRequest{})
	if v.ResumePositionMs != 600_000 {
		t.Fatalf("resume %d", v.ResumePositionMs)
	}
	v = fx.create(fx.admin, CreateRequest{})
	if v.ResumePositionMs != 0 {
		t.Fatalf("another user's position leaked: %d", v.ResumePositionMs)
	}
}

// TestXCapabilityHostileLists: oversized or odd capability lists.
func TestXCapabilityHostileLists(t *testing.T) {
	ctx := context.Background()
	fx := newFixture(t)
	long := make([]string, 33)
	for i := range long {
		long[i] = "h264"
	}
	for name, mut := range map[string]func(c *Capabilities){
		"33 video codecs": func(c *Capabilities) { c.VideoCodecs = long },
		"empty name":      func(c *Capabilities) { c.AudioCodecs = []string{""} },
		"long name":       func(c *Capabilities) { c.HDR = []string{string(make([]byte, 33))} },
		"neg width":       func(c *Capabilities) { c.MaxWidth = -1 },
		"neg channels":    func(c *Capabilities) { c.MaxAudioChannels = -1 },
		"neg bitrate":     func(c *Capabilities) { c.MaxVideoBitRate = -1 },
	} {
		c := appleTVCaps()
		mut(&c)
		if _, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, Capabilities: c}); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Mixed-case names are folded; an empty containers list means never direct.
	c := appleTVCaps()
	c.VideoCodecs = []string{"H264", " HEVC "}
	c.Containers = []string{}
	v, err := fx.svc.Create(ctx, fx.alice, CreateRequest{ItemID: fx.f.MatrixID, Capabilities: c})
	if err != nil || v.Mode != ModeHLS {
		t.Fatalf("empty containers: %v %v", v.Mode, err)
	}
}
