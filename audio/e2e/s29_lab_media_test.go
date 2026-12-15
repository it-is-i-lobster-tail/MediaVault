//go:build neptone_system

package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(29, "lab_media", serial, s29LabMedia) }

// s29LabMedia adds generated tracks to lab-long: a mono FLAC (its 320
// profile is capped at what the encoder accepts per channel and encodes), a
// FLAC truncated at 40% that still probes (its live stream aborts without
// the Final trailer, its download fails output_verification_failed), and
// tones that are then removed in small steps until the cumulative removal
// bound holds the import for offline approval. It ends with every added
// track removed through approvals, so lab-long is back to its four long
// tones with no unapproved removals. Serial: it rescans, restarts and stops
// the API.
func s29LabMedia(h *harness.H) {
	t := h.T
	tag := harness.Unique("s29")
	artistDir := h.LabPath("lab-music/long/S29 Artist")
	_, dev := h.Listener(t, "s29", "lab-long")

	h.Step("settle lab-long: remove anything a previous run left")
	if _, e := os.Stat(artistDir); e == nil {
		_ = os.RemoveAll(artistDir)
		if s29Scan(h) {
			s29Approve(h)
		}
	}
	baseline := len(pages(t, dev.Client, "/v1/music/tracks?library=lab-long", "tracks"))

	h.Step("generate a mono FLAC, a truncated FLAC and five tones")
	gen := h.LabPath(".s29-" + tag)
	_ = os.MkdirAll(gen, 0o755)
	defer os.RemoveAll(gen)
	genRel := "/lab/.s29-" + tag
	album := "S29 " + tag
	meta := func(n int, title string) []string {
		return []string{"-map_metadata", "-1", "-metadata", "title=" + tag + " " + title, "-metadata", "artist=S29 Artist",
			"-metadata", "album_artist=S29 Artist", "-metadata", "album=" + album, "-metadata", fmt.Sprintf("track=%d", n)}
	}
	h.Ffmpeg(append(append([]string{"-f", "lavfi", "-i", "anoisesrc=d=20:c=pink:a=0.3", "-ac", "1", "-ar", "44100"}, meta(1, "Mono")...), "-c:a", "flac", genRel+"/01.flac")...)
	h.Ffmpeg(append(append([]string{"-f", "lavfi", "-i", "anoisesrc=d=60:c=pink:a=0.3", "-ac", "2", "-ar", "44100"}, meta(2, "Truncated")...), "-c:a", "flac", genRel+"/02.flac")...)
	for i := 3; i <= 7; i++ {
		h.Ffmpeg(append(append([]string{"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=3", 200+50*i)}, meta(i, fmt.Sprintf("Tone %d", i))...),
			"-c:a", "libmp3lame", "-b:a", "128k", "-id3v2_version", "3", fmt.Sprintf("%s/%02d.mp3", genRel, i))...)
	}
	trunc := filepath.Join(gen, "02.flac")
	st, e := os.Stat(trunc)
	if e != nil {
		t.Fatal(e)
	}
	if e = os.Truncate(trunc, st.Size()*4/10); e != nil {
		t.Fatal(e)
	}
	dir := filepath.Join(artistDir, album)
	names := map[int]string{1: "01 Mono.flac", 2: "02 Truncated.flac"}
	for i := 3; i <= 7; i++ {
		names[i] = fmt.Sprintf("%02d Tone %d.mp3", i, i)
	}
	for i, n := range names {
		src := fmt.Sprintf("%02d.flac", i)
		if i >= 3 {
			src = fmt.Sprintf("%02d.mp3", i)
		}
		h.CopyFile(filepath.Join(gen, src), filepath.Join(dir, n))
	}
	defer func() {
		if t.Failed() {
			h.Logf("leaving %s for the next run's settle step", dir)
		}
	}()

	h.Step("scan and import")
	if s29Scan(h) {
		t.Fatalf("adding tracks was held for removal approval")
	}
	byTitle := map[string]harness.M{}
	for _, tr := range pages(t, dev.Client, "/v1/music/tracks?library=lab-long", "tracks") {
		if strings.HasPrefix(tr.S("title"), tag+" ") {
			byTitle[strings.TrimPrefix(tr.S("title"), tag+" ")] = tr
		}
	}
	mono, truncated := byTitle["Mono"], byTitle["Truncated"]
	if mono == nil || truncated == nil || len(byTitle) != 7 {
		t.Fatalf("imported %v, want all seven (the truncated FLAC still probes)", keys(byTitle))
	}
	if mono.N("channels") != 1 || truncated.N("duration_ms") < 55000 {
		t.Errorf("mono channels %v; truncated duration_ms %v (the header says 60 s)", mono.N("channels"), truncated.N("duration_ms"))
	}

	h.Step("mono source: 320 is capped at 256 kbps per channel, and it encodes")
	var r320 harness.M
	for _, r := range dev.Get(t, "/v1/music/tracks/"+mono.S("id")+"/representations").Want(200).M().Ms("representations") {
		if r.S("profile") == "320" {
			r320 = r
		}
		if !r.B("lossless") && r.S("profile") != "original" && r.N("channels") != 1 {
			t.Errorf("mono %s representation has %v channels", r.S("profile"), r.N("channels"))
		}
	}
	if r320 == nil {
		t.Fatalf("mono FLAC offers no 320 profile")
	}
	if r320.N("bitrate_kbps") != 256 || r320.N("channels") != 1 || r320.S("note") != "capped_256k" {
		t.Errorf("mono 320: bitrate %v channels %v note %q, want 256, 1, capped_256k", r320.N("bitrate_kbps"), r320.N("channels"), r320.S("note"))
	}
	live := dev.Get(t, r320.S("url"), harness.Timeout(2*time.Minute)).Want(200)
	if live.Err != nil || len(live.Body) < 100_000 {
		t.Errorf("mono 320 live stream: %d bytes, error %v", len(live.Body), live.Err)
	}
	if fin := live.Trailer.Get("X-Neptone-Representation-Final"); fin != "ready" && fin != "pending" {
		t.Errorf("mono 320 live stream ended without the Final trailer (%q)", fin)
	}

	h.Step("truncated source: the live stream aborts without the Final trailer")
	bad := dev.Get(t, "/v1/music/tracks/"+truncated.S("id")+"/audio?profile=96", harness.Timeout(2*time.Minute))
	switch {
	case bad.Status == 200:
		if fin := bad.Trailer.Get("X-Neptone-Representation-Final"); fin != "" || bad.Err == nil {
			t.Errorf("truncated source live stream completed: %d bytes, error %v, Final %q (want an aborted stream)", len(bad.Body), bad.Err, fin)
		}
		h.Logf("truncated live stream aborted after %d bytes: %v", len(bad.Body), bad.Err)
	case bad.Status == 409 && (bad.Code() == "output_verification_failed" || bad.Code() == "encode_failed"):
		h.Logf("truncated live stream refused before the first byte: %s", bad.Code())
	default:
		t.Errorf("truncated source live stream: %s", bad)
	}

	h.Step("truncated source: its download fails output_verification_failed")
	d := dev.Post(t, "/v1/me/downloads", map[string]any{"items": []map[string]any{{"kind": "music_track", "id": truncated.S("id"), "profile": "160"}}}).Want(201).M().S("downloads.0.id")
	failed := mediaWaitDownload(t, dev.Client, d, 3*time.Minute, "failed", func(m harness.M) bool { return m.S("state") == "failed" || m.S("state") == "ready" })
	if failed.S("state") != "failed" || failed.S("failure_code") != "output_verification_failed" {
		t.Errorf("truncated download: state %s failure_code %q, want failed output_verification_failed", failed.S("state"), failed.S("failure_code"))
	}
	dev.Delete(t, "/v1/me/downloads/"+d).Want(200, 204)

	gone := func(ns ...int) {
		for _, n := range ns {
			h.RemoveFile(filepath.Join(dir, names[n]))
		}
	}
	avail := func(title string) bool {
		tr := dev.Get(t, "/v1/music/tracks/"+byTitle[title].S("id")).Want(200).M()
		return tr.B("available")
	}

	h.Step("two removals (below the cumulative bound) apply without approval")
	gone(3, 4)
	if s29Scan(h) {
		h.Logf("held: a previous run left unapproved removals; approving to continue")
		s29Approve(h)
	}
	if avail("Tone 3") || avail("Tone 4") {
		t.Errorf("removed tones still available")
	}

	h.Step("one more removal reaches the bound: held for offline approval")
	gone(5)
	if !s29Scan(h) {
		t.Fatalf("a third small removal (cumulative 3 of %d) was applied without approval", baseline+7)
	}
	if !avail("Tone 5") {
		t.Errorf("Tone 5 unavailable while its removal is held")
	}
	s29Approve(h)
	if avail("Tone 5") {
		t.Errorf("Tone 5 still available after the approved removal")
	}

	h.Step("remove the rest; held again; approve; lab-long is back to its baseline")
	gone(1, 2, 6, 7)
	_ = os.RemoveAll(artistDir)
	if !s29Scan(h) {
		t.Errorf("removing the last four added tracks was applied without approval")
	} else {
		s29Approve(h)
	}
	if n := len(pages(t, dev.Client, "/v1/music/tracks?library=lab-long", "tracks")); n != baseline {
		t.Errorf("lab-long has %d available tracks, want the baseline %d", n, baseline)
	}
	var audited int
	for _, e := range auditEntries(h, t, "approve-removal", 50) {
		if e.S("actor") == "offline" && strings.HasPrefix(e.S("target"), "lab-long:") {
			audited++
		}
	}
	if audited < 2 {
		t.Errorf("%d offline approve-removal audit entries for lab-long, want at least 2", audited)
	}
}

// s29Scan runs the indexer, restarts the API so it imports at once, and
// reports whether the import is held for removal approval (true) or
// accepted (false).
func s29Scan(h *harness.H) bool {
	t := h.T
	t.Helper()
	roots, out := runIndexer(h)
	r := roots["lab-long/music"]
	if r.failed {
		t.Fatalf("lab-long scan failed:\n%s", out)
	}
	h.Restart("api")
	held := false
	harness.Eventually(t, 150*time.Second, fmt.Sprintf("lab-long generation %d accepted or held", r.generation), func() bool {
		for _, s := range h.Op.Get(t, "/v1/admin/scans", harness.Quiet()).Want(200).M().Ms("scans") {
			if s.S("library_id") == "lab-long" && s.S("root") == "primary" {
				if s.N("last_generation") >= float64(r.generation) {
					return true
				}
				if s.S("failure_code") == "manifest_requires_removal_approval" {
					held = true
					return true
				}
			}
		}
		return false
	})
	return held
}

// s29Approve approves the held lab-long manifest offline (API stopped) and
// waits for its import.
func s29Approve(h *harness.H) {
	t := h.T
	t.Helper()
	raw, e := h.ReadVolumeFile("exchange", "lab-long.json")
	if e != nil {
		t.Fatalf("read manifest: %v", e)
	}
	var gen int
	if m := (harness.M{}); json.Unmarshal(raw, &m) == nil {
		gen = int(m.N("generation"))
	}
	h.Stop("api")
	h.MustCompose(2*time.Minute, "run", "--rm", "--no-deps", "-T", "api", "approve-removal", "-library", "lab-long", "-digest", sha(raw))
	h.Start("api")
	if s := waitScanImport(h, t, "lab-long", "primary", gen); s.S("failure_code") != "" {
		t.Errorf("lab-long after approval: %v", s)
	}
}
