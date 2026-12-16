package playback

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// testEncoder is a worker's download encoder as its health reports it.
func testEncoder() *worker.HealthDownloads {
	return &worker.HealthDownloads{
		Preset:  "medium",
		CRF:     map[string]int{LevelHigh: 20, LevelMedium: 19, LevelLow: 19},
		MaxRate: map[string]int{LevelHigh: 25_000_000, LevelMedium: 10_000_000, LevelLow: 5_000_000},
	}
}

func TestDecideEncodedMatrix(t *testing.T) {
	caps := appleTVCaps()
	caps.HDR = []string{"sdr", "hdr10", "hlg"}
	enc := testEncoder()
	hdr := func(edit func(*worker.VideoStream)) worker.ProbeResult {
		p := hlsProbe()
		edit(&p.Video[0])
		return p
	}
	type want struct {
		reason  string
		profile string // Plan.Video.Profile
		depth   int
		hdr, vr string
		rng     string
		w, h    int
		codecs  string
		crf     int
		maxRate int64
	}
	cases := []struct {
		name  string
		probe worker.ProbeResult
		level string
		dr    string
		caps  Capabilities
		set   DownloadSettings
		enc   *worker.HealthDownloads
		want  want
	}{
		// The 5 Mb/s H.264 source's 375 MB hold low's and medium's bound
		// only at 3.872 Mb/s: the peak, and with it medium's level (4.0,
		// not 4.1), follows the source.
		{"sdr 1080 low", directProbe(), LevelLow, "", caps, allLevels(), enc,
			want{profile: "Main", depth: 8, hdr: worker.HDRNone, vr: "SDR", rng: worker.HLSRangeSDR, w: 1280, h: 720, codecs: "hvc1.1.6.L93.90", crf: 19, maxRate: 3_872_000}},
		{"sdr 1080 medium", directProbe(), LevelMedium, "", caps, allLevels(), enc,
			want{profile: "Main", depth: 8, hdr: worker.HDRNone, vr: "SDR", rng: worker.HLSRangeSDR, w: 1920, h: 1080, codecs: "hvc1.1.6.L120.90", crf: 19, maxRate: 3_872_000}},
		// The 18 Mb/s source is under high's 25 Mb/s ceiling.
		{"hdr10 4K high", hlsProbe(), LevelHigh, "", caps, allLevels(), enc,
			want{profile: "Main 10", depth: 10, hdr: worker.HDR10, vr: "PQ", rng: worker.HLSRangePQ, w: 3840, h: 2160, codecs: "hvc1.2.4.L150.90", crf: 20, maxRate: 13_969_000}},
		{"hdr10+ low", hdr(func(v *worker.VideoStream) { v.HDR = worker.HDR10Plus }), LevelLow, "", caps, allLevels(), enc,
			want{profile: "Main 10", depth: 10, hdr: worker.HDR10, vr: "PQ", rng: worker.HLSRangePQ, w: 1280, h: 720, codecs: "hvc1.2.4.L93.90", crf: 19, maxRate: 5_000_000}},
		{"hlg medium", hdr(func(v *worker.VideoStream) { v.HDR = worker.HDRHLG }), LevelMedium, "", caps, allLevels(), enc,
			want{profile: "Main 10", depth: 10, hdr: worker.HDRHLG, vr: "HLG", rng: worker.HLSRangeHLG, w: 1920, h: 1080, codecs: "hvc1.2.4.L123.90", crf: 19, maxRate: 10_000_000}},
		{"dv 8.1 low", hdr(func(v *worker.VideoStream) { v.HDR, v.DVProfile, v.DVBLCompatID = worker.HDRDolbyVision, 8, 1 }), LevelLow, "", caps, allLevels(), enc,
			want{profile: "Main 10", depth: 10, hdr: worker.HDR10, vr: "PQ", rng: worker.HLSRangePQ, w: 1280, h: 720, codecs: "hvc1.2.4.L93.90", crf: 19, maxRate: 5_000_000}},
		{"dv 7 low", hdr(func(v *worker.VideoStream) { v.HDR, v.DVProfile, v.DVBLCompatID = worker.HDRDolbyVision, 7, 6 }), LevelLow, "", caps, allLevels(), enc,
			want{profile: "Main 10", depth: 10, hdr: worker.HDR10, vr: "PQ", rng: worker.HLSRangePQ, w: 1280, h: 720, codecs: "hvc1.2.4.L93.90", crf: 19, maxRate: 5_000_000}},
		{"dv 8.4 low", hdr(func(v *worker.VideoStream) { v.HDR, v.DVProfile, v.DVBLCompatID = worker.HDRDolbyVision, 8, 4 }), LevelLow, "", caps, allLevels(), enc,
			want{profile: "Main 10", depth: 10, hdr: worker.HDRHLG, vr: "HLG", rng: worker.HLSRangeHLG, w: 1280, h: 720, codecs: "hvc1.2.4.L93.90", crf: 19, maxRate: 5_000_000}},
		{"dv 8.2 low is SDR", hdr(func(v *worker.VideoStream) { v.HDR, v.DVProfile, v.DVBLCompatID = worker.HDRDolbyVision, 8, 2 }), LevelLow, "", caps, allLevels(), enc,
			want{profile: "Main", depth: 8, hdr: worker.HDRNone, vr: "SDR", rng: worker.HLSRangeSDR, w: 1280, h: 720, codecs: "hvc1.1.6.L93.90", crf: 19, maxRate: 5_000_000}},
		{"dv 5", hdr(func(v *worker.VideoStream) { v.HDR, v.DVProfile = worker.HDRDolbyVision, 5 }), LevelLow, "", caps, allLevels(), enc,
			want{reason: UnavailableNeedsToneMapping}},
		{"sdr of hdr10", hlsProbe(), LevelLow, RangeSDR, caps, allLevels(), enc, want{reason: UnavailableNeedsToneMapping}},
		{"hlg client lacks hlg", hdr(func(v *worker.VideoStream) { v.HDR = worker.HDRHLG }), LevelLow, "", appleTVCaps(), allLevels(), enc,
			want{reason: UnavailableNeedsToneMapping}},
		{"lossy hdr off", hlsProbe(), LevelLow, "", caps, DownloadSettings{Enabled: true, Levels: DownloadLevels}, enc, want{reason: UnavailableHDRDisabled}},
		{"sdr with lossy hdr off", directProbe(), LevelLow, "", caps, DownloadSettings{Enabled: true, Levels: DownloadLevels}, enc,
			want{profile: "Main", depth: 8, hdr: worker.HDRNone, vr: "SDR", rng: worker.HLSRangeSDR, w: 1280, h: 720, codecs: "hvc1.1.6.L93.90", crf: 19, maxRate: 3_872_000}},
		{"never upscaled", directProbe(), LevelHigh, "", caps, allLevels(), enc, want{reason: UnavailableAboveSource}},
		{"not offered", directProbe(), LevelLow, "", caps, DownloadSettings{Enabled: true, Levels: []string{LevelHighest}}, enc, want{reason: UnavailableNotPermitted}},
		{"no encoder", directProbe(), LevelLow, "", caps, allLevels(), nil, want{reason: UnavailableEncoderUnavailable}},
		{"no hevc on the client", directProbe(), LevelLow, "", Capabilities{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}, allLevels(), enc,
			want{reason: UnavailableVideoUnsupported}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := DecideDownload(&c.probe, c.caps, DownloadChoice{Level: c.level, DynamicRange: c.dr}, c.set, 0, c.enc)
			if c.want.reason != "" {
				if got := reasonOf(t, err); got != c.want.reason {
					t.Fatalf("reason %q, want %q", got, c.want.reason)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			v := p.Video
			if v.Codec != "hevc" || v.Profile != c.want.profile || v.BitDepth != c.want.depth || v.HDR != c.want.hdr ||
				v.VideoRange != c.want.vr || v.Width != c.want.w || v.Height != c.want.h || v.Codecs != c.want.codecs ||
				v.Delivery != DeliveryTranscode || v.Encoder != EncoderSoftware || v.TagHVC1 {
				t.Errorf("video %+v", v)
			}
			if v.Encode == nil || v.Encode.CRF != c.want.crf || v.Encode.Range != c.want.rng || v.Encode.Preset != "medium" {
				t.Errorf("encode %+v", v.Encode)
			}
			if len(p.Variants) != 1 {
				t.Fatalf("variants %+v", p.Variants)
			}
			vv := p.Variants[0]
			if vv.Name != "v0" || vv.MaxBitRate != c.want.maxRate || vv.BufSize != int64(worker.EncodeBufSize(int(c.want.maxRate))) ||
				vv.Codecs != v.Codecs || vv.BitRate <= 0 || vv.BitRate > vv.MaxBitRate {
				t.Errorf("variant %+v", vv)
			}
			// The level CODECS names is the one the worker writes.
			idc := worker.PickHEVCLevel(vv.Width, vv.Height, vv.FrameRate, int(vv.MaxBitRate), int(vv.BufSize))
			prof := worker.HEVCMain
			if c.want.depth == 10 {
				prof = worker.HEVCMain10
			}
			if worker.HEVCCodecs(prof, idc) != vv.Codecs {
				t.Errorf("codecs %s, worker level %d", vv.Codecs, idc)
			}
			if p.Mode != ModeHLS || len(p.Audio) != len(c.probe.Audio) || p.SelectedAudio < 0 {
				t.Errorf("plan %+v", p)
			}
			for _, a := range p.Audio {
				if a.Name == "" {
					t.Errorf("unnamed audio %+v", a)
				}
			}
		})
	}
}

// TestEncodedLevelCeilingsFromWorker: the worker's configured ceilings and
// CRFs, not the defaults, are what a plan stores and the options show.
func TestEncodedLevelCeilingsFromWorker(t *testing.T) {
	enc := testEncoder()
	enc.MaxRate[LevelLow], enc.CRF[LevelLow], enc.Preset = 3_000_000, 24, "slow"
	probe := directProbe()
	p, err := DecideDownload(&probe, appleTVCaps(), DownloadChoice{Level: LevelLow}, allLevels(), 0, enc)
	if err != nil {
		t.Fatal(err)
	}
	if p.Variants[0].MaxBitRate != 3_000_000 || p.Video.Encode.CRF != 24 || p.Video.Encode.Preset != "slow" {
		t.Errorf("plan %+v %+v", p.Variants[0], p.Video.Encode)
	}
	levels, _, err := DownloadOptionsFor(&probe, appleTVCaps(), "", allLevels(), 0, enc)
	if err != nil {
		t.Fatal(err)
	}
	low := levels[3]
	if !low.Available || low.Video.MaxBitRate != 3_000_000 {
		t.Errorf("low %+v %+v", low, low.Video)
	}
	// A worker answer the contract does not allow is no encoder.
	bad := testEncoder()
	bad.Preset = "placebo"
	if _, err := DecideDownload(&probe, appleTVCaps(), DownloadChoice{Level: LevelLow}, allLevels(), 0, bad); reasonOf(t, err) != UnavailableEncoderUnavailable {
		t.Errorf("bad preset: %v", err)
	}
}

// TestEncodedEstimateUnderCeiling: the size estimate of every encoded level
// stays under its ceiling over the duration, and so under the bound of
// worker.EncodedMaxBytes, whatever the source's rate; and a detailed
// source (a high rate per pixel) is estimated at the ceiling, where x265
// at the levels' CRF encodes it, not at a fraction of it (the tester's
// fractal source came out at 1.76x the old estimate).
func TestEncodedEstimateUnderCeiling(t *testing.T) {
	enc := testEncoder()
	for _, rate := range []int64{0, 1_000_000, 18_000_000, 80_000_000, 400_000_000} {
		probe := hlsProbe()
		probe.Video[0].BitRate = rate
		if rate == 0 {
			probe.BitRate = 0
		}
		for _, level := range []string{LevelHigh, LevelMedium, LevelLow} {
			p, err := DecideDownload(&probe, appleTVCaps(), DownloadChoice{Level: level, AudioMode: AudioStereo}, allLevels(), 0, enc)
			if err != nil {
				t.Fatal(err)
			}
			vv := p.Variants[0]
			ceiling := bytesFor(vv.MaxBitRate, p.DurationMs)
			segs, _ := FixedSegments(p.transcodeEndMs())
			bound := worker.EncodedMaxBytes(int(vv.MaxBitRate), p.DurationMs, segs.Len(), vv.FrameRate)
			video := estimateBytes(Plan{Video: p.Video, DurationMs: p.DurationMs}, 0)
			if video <= 0 || video > ceiling || ceiling > bound {
				t.Errorf("rate %d %s: estimate %d, ceiling %d, bound %d", rate, level, video, ceiling, bound)
			}
			// 80 Mb/s and up at 1080p is far more per pixel than any
			// level's CRF output: the estimate is the ceiling.
			if rate >= 80_000_000 && video != ceiling {
				t.Errorf("rate %d %s: a detailed source estimated at %d, its ceiling allows %d", rate, level, video, ceiling)
			}
		}
	}
}

func TestEncodedMasterPlaylist(t *testing.T) {
	probe := hlsProbe()
	p, err := DecideDownload(&probe, appleTVCaps(), DownloadChoice{Level: LevelMedium}, allLevels(), 0, testEncoder())
	if err != nil {
		t.Fatal(err)
	}
	m := string(MasterPlaylist(p))
	vv := p.Variants[0]
	// BANDWIDTH: the VBV bound on a 6 s segment plus the largest audio
	// rate (AAC 5.1 at 384 kb/s).
	peak := vv.MaxBitRate + vv.BufSize*1000/TargetSegmentMs
	for _, want := range []string{
		"VIDEO-RANGE=PQ", `CODECS="hvc1.2.4.L123.90,mp4a.40.2"`, "RESOLUTION=1920x1080",
		"BANDWIDTH=" + itoa64(peak+384_000) + ",", "\nv0/media.m3u8\n",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("master lacks %q:\n%s", want, m)
		}
	}
}

func itoa64(n int64) string { b, _ := json.Marshal(n); return string(b) }

// TestEncodedGrant: a grant of an encoded level is ready once its plan is
// fixed (no keyframe index), its job asks the worker for the HEVC encode
// with the stored settings, and encoded_segments follows what was served
// and what the worker holds.
func TestEncodedGrant(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	// Without a download encoder the level is refused.
	_, err := dx.svc.CreateDownload(ctx, dx.alice, DownloadRequest{
		ItemID: dx.f.MatrixID, MediaFileID: dx.hlsFileID, Capabilities: appleTVCaps(), Choice: DownloadChoice{Level: LevelLow},
	})
	if reasonOf(t, err) != UnavailableEncoderUnavailable {
		t.Fatalf("no encoder: %v", err)
	}
	dx.w.SetDownloads(testEncoder())
	dx.clock.Add(HealthCacheTTL + 1)
	keyframeCalls := dx.w.Counts().Keyframes
	d := dx.createDL(dx.alice, DownloadRequest{Choice: DownloadChoice{Level: LevelLow}})
	if d.State != DownloadReady || d.Level != LevelLow || d.AudioMode != AudioSurround {
		t.Fatalf("grant %+v", d)
	}
	if n := dx.w.Counts().Keyframes; n != keyframeCalls {
		t.Errorf("an encoded grant asked for keyframes (%d calls)", n-keyframeCalls)
	}
	if d.TotalSegments == nil || *d.TotalSegments != 100 || d.EncodedSegments == nil || *d.EncodedSegments != 0 {
		t.Errorf("segments %v / %v", d.EncodedSegments, d.TotalSegments)
	}
	if d.Video.Codec != "hevc" || d.Video.Width != 1280 {
		t.Errorf("video %+v", d.Video)
	}
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dx.svc.MasterPlaylist(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if _, err := dx.svc.MediaPlaylist(ctx, sess, VideoRendition); !errors.Is(err, ErrNotFound) {
		t.Errorf("copy rendition of an encoded grant: %v", err)
	}
	for n := range 3 {
		body, _, err := dx.svc.Segment(ctx, sess, "v0", n)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, body)
		body.Close()
	}
	jobID := sess.Plan.Jobs["v0"]
	req, ok := dx.w.Job(jobID)
	if !ok || req.Video == nil || req.Video.Mode != worker.HLSVideoHEVC || req.Video.CRF != 19 || req.Video.Range != worker.HLSRangePQ ||
		req.Video.Preset != "medium" || req.Video.MaxRate != 5_000_000 || req.Video.BitRate != 0 || !req.Download || req.TagHVC1 {
		t.Fatalf("job %+v %+v", req, req.Video)
	}
	// Served 0..2; the worker holds 3, 4 and 7: 5 leading segments.
	dx.w.SetStored(jobID, []int{3, 4, 7})
	d, err = dx.svc.GetDownload(ctx, dx.alice, d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if d.EncodedSegments == nil || *d.EncodedSegments != 5 {
		t.Errorf("encoded %v, want 5", d.EncodedSegments)
	}
	// The worker restarted (its jobs gone): what was known stays.
	dx.w.Forget()
	d, err = dx.svc.GetDownload(ctx, dx.alice, d.ID)
	if err != nil || d.EncodedSegments == nil || *d.EncodedSegments != 5 {
		t.Errorf("after a worker restart: %v %v", d.EncodedSegments, err)
	}
	// The worker re-creates the job lazily on the next fetch.
	body, _, err := dx.svc.Segment(ctx, sess, "v0", 5)
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	if _, ok := dx.w.Job(jobID); !ok {
		t.Error("job not re-created")
	}
}

// TestEncodedGrantFails: a verdict of the worker on an encoded grant's
// video fails the grant (encode_failed); without a download encoder on the
// worker it says nothing about the file and the grant stays.
func TestEncodedGrantFails(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	dx.w.SetDownloads(testEncoder())
	d := dx.createDL(dx.alice, DownloadRequest{Choice: DownloadChoice{Level: LevelLow}})
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	dx.w.SetJobErr(&worker.Error{Status: 422, Code: worker.CodeFailed, Message: "x265 failed"})
	if _, _, err := dx.svc.Segment(ctx, sess, "v0", 0); err == nil {
		t.Fatal("segment of a failing encode answered")
	}
	d, err = dx.svc.GetDownload(ctx, dx.alice, d.ID)
	if err != nil || d.State != DownloadFailed || d.FailureCode != FailureEncodeFailed || d.URL != "" {
		t.Fatalf("grant %+v %v", d, err)
	}
	// An audio verdict is not the encoder's.
	dx.w.SetJobErr(nil)
	d2 := dx.createDL(dx.alice, DownloadRequest{Choice: DownloadChoice{Level: LevelLow}})
	sess2, err := dx.resolve(d2.URL)
	if err != nil {
		t.Fatal(err)
	}
	dx.w.SetJobErr(&worker.Error{Status: 422, Code: worker.CodeFailed, Message: "audio failed"})
	_, _, _ = dx.svc.Segment(ctx, sess2, AudioRendition(sess2.Plan.Audio[0].Stream), 0)
	if d2, err = dx.svc.GetDownload(ctx, dx.alice, d2.ID); err != nil || d2.State != DownloadReady {
		t.Fatalf("after an audio failure: %+v %v", d2, err)
	}
}

// TestEncodedGrantWorkerWithoutEncoder: a worker that lost its download
// encoder refuses the encode (as unsupported from an older worker); that
// says nothing about the file, so the grant stays and the request is a
// retryable worker outage, never the 422 a downloader may take for final,
// and nothing is remembered: once an encoder is back the segment comes.
func TestEncodedGrantWorkerWithoutEncoder(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	dx.w.SetDownloads(testEncoder())
	d := dx.createDL(dx.alice, DownloadRequest{Choice: DownloadChoice{Level: LevelLow}})
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	dx.w.SetDownloads(nil)
	dx.clock.Add(HealthCacheTTL + 1)
	for _, code := range []string{worker.CodeUnsupported, worker.CodeFailed} {
		dx.w.SetJobErr(&worker.Error{Status: 422, Code: code, Message: "this worker cannot encode downloads (no libx265)"})
		_, _, err = dx.svc.Segment(ctx, sess, "v0", 0)
		var unsup *UnsupportedError
		if !errors.Is(err, ErrWorkerUnavailable) || errors.As(err, &unsup) {
			t.Fatalf("%s without an encoder: %v, want a worker outage", code, err)
		}
	}
	if d, err = dx.svc.GetDownload(ctx, dx.alice, d.ID); err != nil || d.State != DownloadReady {
		t.Fatalf("grant after the refusals: %+v %v", d, err)
	}
	dx.w.SetJobErr(nil)
	dx.w.SetDownloads(testEncoder())
	dx.clock.Add(HealthCacheTTL + 1)
	body, _, err := dx.svc.Segment(ctx, sess, "v0", 0)
	if err != nil {
		t.Fatalf("segment once the encoder is back: %v", err)
	}
	body.Close()
}

// TestEncodedCountsForgotten: a grant's remembered encode progress goes
// with the grant, and a full memory makes room by its least recently
// changed entry, never by forgetting every grant's progress at once.
func TestEncodedCountsForgotten(t *testing.T) {
	dx := newDLFixture(t, nil)
	ctx := context.Background()
	dx.w.SetDownloads(testEncoder())
	d := dx.createDL(dx.alice, DownloadRequest{Choice: DownloadChoice{Level: LevelLow}})
	sess, err := dx.resolve(d.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _, err := dx.svc.Segment(ctx, sess, "v0", 0)
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
	if n := dx.svc.encodedNoted(d.ID); n != 1 {
		t.Fatalf("remembered %d, want 1", n)
	}
	if err := dx.svc.DeleteDownload(ctx, dx.alice, d.ID); err != nil {
		t.Fatal(err)
	}
	dx.svc.dlEncMu.Lock()
	_, kept := dx.svc.dlEncoded[d.ID]
	dx.svc.dlEncMu.Unlock()
	if kept {
		t.Error("a deleted grant's progress is still remembered")
	}

	// Full: the stalest entry goes, the rest stay.
	s := dx.svc
	s.dlEncMu.Lock()
	clear(s.dlEncoded)
	base := dx.clock.Now()
	for i := range dlEncodedMax {
		s.dlEncoded[fmt.Sprintf("g%05d", i)] = encodedCount{n: 3, at: base.Add(time.Duration(i+1) * time.Second)}
	}
	s.dlEncoded["g00007"] = encodedCount{n: 3, at: base}
	s.dlEncMu.Unlock()
	dx.clock.Add(time.Hour)
	s.noteEncoded("new", 0, nil)
	s.dlEncMu.Lock()
	defer s.dlEncMu.Unlock()
	if len(s.dlEncoded) != dlEncodedMax {
		t.Errorf("%d entries, want %d", len(s.dlEncoded), dlEncodedMax)
	}
	if _, ok := s.dlEncoded["g00007"]; ok {
		t.Error("the stalest entry was kept")
	}
	if s.dlEncoded["g00008"].n != 3 || s.dlEncoded["new"].n != 1 {
		t.Error("other grants' progress was lost")
	}
}

// TestEncodedPeakFollowsSource: an encoded level's peak is never more than
// the source's own video allows: the tester's 2160p HDR10 HEVC source at
// 12.7 Mb/s came out of high (25 Mb/s ceiling) at 61 MB against 31.7 MB
// copied. Now the bound of every level fits within the copy, the plan
// carries the lowered peak in its buffer, level and CODECS, the same
// probe always gives the same plan, and the estimate is within the
// documented share of the peak.
func TestEncodedPeakFollowsSource(t *testing.T) {
	caps := appleTVCaps()
	enc := testEncoder()
	probe := hlsProbe()
	probe.DurationMS, probe.BitRate = 20_000, 0
	probe.Video[0].BitRate = 12_700_000
	copyBytes := bytesFor(12_700_000, 20_000)
	for _, gop := range []int64{0, copyBytes} {
		for _, level := range []string{LevelHigh, LevelMedium, LevelLow} {
			p, err := DecideDownload(&probe, caps, DownloadChoice{Level: level}, allLevels(), gop, enc)
			if err != nil {
				t.Fatal(err)
			}
			vv := p.Variants[0]
			segs, _ := FixedSegments(p.transcodeEndMs())
			if bound := worker.EncodedMaxBytes(int(vv.MaxBitRate), p.transcodeEndMs(), segs.Len(), vv.FrameRate); bound > copyBytes {
				t.Errorf("gop %d %s: peak %d bounds %d bytes, the copy is %d", gop, level, vv.MaxBitRate, bound, copyBytes)
			}
			if vv.MaxBitRate > int64(enc.MaxRate[level]) || vv.BufSize != int64(worker.EncodeBufSize(int(vv.MaxBitRate))) {
				t.Errorf("gop %d %s: peak %d buffer %d", gop, level, vv.MaxBitRate, vv.BufSize)
			}
			idc := worker.PickHEVCLevel(vv.Width, vv.Height, vv.FrameRate, int(vv.MaxBitRate), int(vv.BufSize))
			if vv.Codecs != worker.HEVCCodecs(worker.HEVCMain10, idc) {
				t.Errorf("gop %d %s: CODECS %s, the worker writes level %d", gop, level, vv.Codecs, idc)
			}
			if est := vv.BitRate; est < int64(float64(vv.MaxBitRate)*encodedEstimateFloor) || est > vv.MaxBitRate {
				t.Errorf("gop %d %s: estimate %d outside [0.6, 1] x peak %d", gop, level, est, vv.MaxBitRate)
			}
			again, _ := DecideDownload(&probe, caps, DownloadChoice{Level: level}, allLevels(), gop, enc)
			a, _ := json.Marshal(p)
			b, _ := json.Marshal(again)
			if string(a) != string(b) {
				t.Errorf("gop %d %s: two plans of one probe differ", gop, level)
			}
			// The bound fits, but only just: the peak is the highest that
			// does (up to its 1000 b/s step), or the level's ceiling.
			if vv.MaxBitRate < int64(enc.MaxRate[level]) &&
				worker.EncodedMaxBytes(int(vv.MaxBitRate)+1000, p.transcodeEndMs(), segs.Len(), vv.FrameRate) <= copyBytes {
				t.Errorf("gop %d %s: peak %d is not the highest that fits", gop, level, vv.MaxBitRate)
			}
		}
	}
	// A source of unknown size keeps the ceiling; a tiny one gets the
	// floor, not a peak x265 cannot make a picture with.
	unknown := hlsProbe()
	unknown.BitRate, unknown.Video[0].BitRate, unknown.Size = 0, 0, 0
	tiny := directProbe()
	tiny.Video[0].BitRate = 100_000
	for _, c := range []struct {
		name  string
		probe worker.ProbeResult
		want  int64
	}{{"unknown", unknown, 5_000_000}, {"tiny", tiny, encodedMinPeak}} {
		p, err := DecideDownload(&c.probe, caps, DownloadChoice{Level: LevelLow}, allLevels(), 0, enc)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.Variants[0].MaxBitRate; got != c.want {
			t.Errorf("%s: peak %d, want %d", c.name, got, c.want)
		}
	}
}

// TestEncodedEstimateModel: the estimate scales the source by pixels to
// the power 0.75, counts H.264 at 0.6 of HEVC, and stays within
// [0.6, 1] x the peak.
func TestEncodedEstimateModel(t *testing.T) {
	h264 := worker.VideoStream{Codec: "h264"}
	hevc := worker.VideoStream{Codec: "hevc"}
	for _, c := range []struct {
		name         string
		v            worker.VideoStream
		src          int64
		w, h, dw, dh int
		peak, want   int64
	}{
		{"hevc same size under the peak", hevc, 8_000_000, 1920, 1080, 1920, 1080, 10_000_000, 8_000_000},
		{"hevc same size over the peak", hevc, 30_000_000, 1920, 1080, 1920, 1080, 10_000_000, 10_000_000},
		{"h264 same size", h264, 10_000_000, 1920, 1080, 1920, 1080, 10_000_000, 6_000_000},
		{"hevc quarter of the pixels", hevc, 40_000_000, 1920, 1080, 3840, 2160, 20_000_000, int64(40_000_000 * math.Pow(0.25, 0.75))},
		{"easy source held to the floor", h264, 1_000_000, 1280, 720, 1920, 1080, 5_000_000, 3_000_000},
		{"unknown rate", h264, 0, 1280, 720, 1920, 1080, 5_000_000, 3_000_000},
	} {
		if got := encodedEstimate(c.v, c.src, c.w, c.h, c.dw, c.dh, c.peak); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}
