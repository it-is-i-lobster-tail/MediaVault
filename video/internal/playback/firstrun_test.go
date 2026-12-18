package playback

import (
	"context"
	"regexp"
	"strconv"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// TestSegmentPeakBitRate: the peak is the busiest planned segment's rate,
// padded for fMP4 boxes; a short tail counts as a second.
func TestSegmentPeakBitRate(t *testing.T) {
	idx := library.KeyframeIndex{TimesMS: []int64{0, 3000, 6000, 9000, 12000}, GOPBytes: []int64{1e6, 1e6, 3e6, 3e6, 100_000}}
	seg := Segments{StartsMS: []int64{0, 6000, 12000}, DurationMs: 12500}
	// Segment 1: 6 MB over 6 s = 8 Mb/s; the 0.5 s tail: 0.1 MB over 1 s = 0.8 Mb/s.
	if got, want := SegmentPeakBitRate(idx, seg), int64(8_000_000*fmp4Overhead); got != want {
		t.Fatalf("peak %d, want %d", got, want)
	}
	idx.GOPBytes = nil
	if got := SegmentPeakBitRate(idx, seg); got != 0 {
		t.Fatalf("peak without bytes %d", got)
	}
}

// TestMasterBandwidthMeasured: a copy session's BANDWIDTH comes from the
// keyframe index's bytes once it has them; an index stored without them is
// rebuilt in the background and meanwhile the estimate is used.
func TestMasterBandwidthMeasured(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	// 2 s keyframes; every fifth interval (one per 10 s) is ten times busier.
	fx.w.GOPBytes = func(t int64) int64 {
		if t%10_000 == 0 {
			return 15_000_000
		}
		return 500_000
	}
	bandwidth := func() int64 {
		t.Helper()
		v := fx.create(fx.alice, CreateRequest{MediaFileID: fx.hlsFileID})
		sess := mustResolve(t, fx, v)
		if _, err := fx.svc.MediaPlaylist(ctx, sess, "v"); err != nil { // builds the index
			t.Fatal(err)
		}
		m, err := fx.svc.MasterPlaylist(ctx, sess)
		if err != nil {
			t.Fatal(err)
		}
		bw := regexp.MustCompile(`#EXT-X-STREAM-INF:BANDWIDTH=([0-9]+)`).FindSubmatch(m)
		n, _ := strconv.ParseInt(string(bw[1]), 10, 64)
		return n
	}
	// Segments of 6 s (three intervals) hold at most one busy interval:
	// 16 MB over 6 s = 21.3 Mb/s, padded 3%, plus the 640 kb/s audio; the
	// estimate from the probe's 18 Mb/s average would be 27.6 Mb/s.
	if got, want := bandwidth(), int64(21_973_333)+640_000; got < want-1000 || got > want+1000 {
		t.Fatalf("BANDWIDTH %d, want the measured %d", got, want)
	}

	// An index stored without bytes: estimated, and rebuilt for later.
	fx2 := newFixture(t)
	v := fx2.create(fx2.alice, CreateRequest{MediaFileID: fx2.hlsFileID})
	sess := mustResolve(t, fx2, v)
	if _, err := fx2.svc.MediaPlaylist(ctx, sess, "v"); err != nil {
		t.Fatal(err)
	}
	// As an index stored before migration 4 reads.
	if _, err := fx2.f.DB.Exec(`UPDATE media_keyframes SET gop_bytes = NULL`); err != nil {
		t.Fatal(err)
	}
	calls := fx2.w.Counts().Keyframes
	fx2.w.GOPBytes = func(int64) int64 { return 1000 }
	if _, err := fx2.svc.MasterPlaylist(ctx, sess); err != nil {
		t.Fatal(err)
	}
	fx2.drain()
	if fx2.w.Counts().Keyframes != calls+1 {
		t.Fatalf("index without bytes not rebuilt (%d calls)", fx2.w.Counts().Keyframes-calls)
	}
	if idx, ok, _ := fx2.f.Store.Keyframes(ctx, sess.MediaFileID, sess.Plan.Video.Stream); !ok || idx.GOPBytes == nil {
		t.Fatal("rebuilt index has no bytes")
	}
}

// TestTrackMenuNames: readable NAMEs (CueMark API note 23).
func TestTrackMenuNames(t *testing.T) {
	audio := []AudioPlan{
		{Stream: 1, Codec: "dts", Profile: "DTS-HD MA", Channels: 6, Language: "eng"},
		{Stream: 2, Codec: "ac3", Channels: 6, Language: "eng"},
		{Stream: 3, Codec: "aac", Channels: 2, Language: "eng", Title: "Commentary"},
		{Stream: 4, Codec: "eac3", Channels: 6, Language: "deu", Title: "Dolby Digital Plus 5.1"},
		{Stream: 5, Codec: "truehd", Profile: "Dolby TrueHD + Dolby Atmos", Channels: 8, Language: "und"},
		{Stream: 6, Codec: "opus", Channels: 1, Language: "xx-Latn"},
	}
	nameAudio(audio)
	want := []string{"English (DTS-HD MA 5.1)", "English (AC-3 5.1)", "Commentary (AAC stereo)", "Dolby Digital Plus 5.1",
		"TrueHD Atmos 7.1", "xx-Latn (Opus mono)"}
	for i, a := range audio {
		if a.Name != want[i] {
			t.Errorf("audio %d: %q, want %q", a.Stream, a.Name, want[i])
		}
	}
	subs := []SubtitlePlan{
		{Language: "eng"}, {Language: "fre"}, {Language: "eng", Forced: true}, {Language: "en", SDH: true},
		{Language: "eng", Title: "English SDH", SDH: true}, {Language: "eng"}, {},
	}
	nameSubtitles(subs)
	wantS := []string{"English", "French", "English (Forced)", "English (SDH)", "English SDH", "English (6)", "Subtitles 7"}
	for i, s := range subs {
		if s.Name != wantS[i] {
			t.Errorf("subtitle %d: %q, want %q", i, s.Name, wantS[i])
		}
	}
}
