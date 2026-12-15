//go:build neptone_system

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(15, "library_changes", serial, s15LibraryChanges) }

// s15LibraryChanges drives lab-music (only this scenario changes it). Each
// run works in its own album folder and ends with its tracks removed through
// the offline approval, so reruns on one stack start from the same baseline
// (the seven seeded lab tracks).
func s15LibraryChanges(h *harness.H) {
	t := h.T
	tag := harness.Unique("s15")
	album := "S15 " + tag
	dirRel := "lab-music/music/S15 Artist/" + album
	dir := h.LabPath(dirRel)
	_, dev := h.Listener(t, "s15", "lab-music")

	h.Step("generate five tagged tones (four with MusicBrainz ids, one without)")
	gen := filepath.Join(h.Env.Lab, ".s15-"+tag)
	_ = os.MkdirAll(gen, 0o755)
	defer os.RemoveAll(gen)
	release := harness.UUID()
	mbid := map[int]string{}
	names := []string{"", "One", "Two", "Three", "Four", "Five"}
	tone := func(out string, n, freq int, title, recording string) {
		args := []string{"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=3", freq), "-map_metadata", "-1",
			"-metadata", "title=" + title, "-metadata", "artist=S15 Artist", "-metadata", "album_artist=S15 Artist",
			"-metadata", "album=" + album, "-metadata", fmt.Sprintf("track=%d", n)}
		if recording != "" {
			args = append(args, "-metadata", "MUSICBRAINZ_TRACKID="+recording, "-metadata", "MUSICBRAINZ_ALBUMID="+release)
		}
		if strings.HasSuffix(out, ".flac") {
			args = append(args, "-c:a", "flac")
		} else {
			args = append(args, "-c:a", "libmp3lame", "-b:a", "96k", "-id3v2_version", "3")
		}
		h.Ffmpeg(append(args, "/lab/"+strings.TrimPrefix(filepath.ToSlash(strings.TrimPrefix(out, h.Env.Lab)), "/"))...)
	}
	for n := 1; n <= 4; n++ {
		mbid[n] = harness.UUID()
		tone(filepath.Join(gen, fmt.Sprintf("%d.flac", n)), n, 200+40*n, tag+" "+names[n], mbid[n])
	}
	tone(filepath.Join(gen, "5.mp3"), 5, 400, tag+" Five", "")
	tone(filepath.Join(gen, "5b.mp3"), 5, 420, tag+" Five", "")                 // in-place replacement
	tone(filepath.Join(gen, "2b.flac"), 2, 300, tag+" Two (Remaster)", mbid[2]) // retag + re-encode
	tone(filepath.Join(gen, "3b.flac"), 3, 330, tag+" Three", harness.UUID())   // re-rip, unrelated id
	place := func(src, rel string) { h.CopyFile(filepath.Join(gen, src), filepath.Join(dir, rel)) }
	place("1.flac", "01 One.flac")
	place("2.flac", "02 Two.flac")
	place("3.flac", "03 Three.flac")
	place("4.flac", "04 Four.flac")
	place("5.mp3", "05 Five.mp3")

	h.Step("baseline scan and import")
	roots, out := runIndexer(h)
	base := roots["lab-music/music"]
	if base.failed {
		t.Fatalf("lab-music scan failed:\n%s", out)
	}
	s15Import(h, base.generation)
	byTitle := s15Tracks(t, dev, tag)
	ids := map[int]harness.M{}
	for n := 1; n <= 5; n++ {
		ids[n] = byTitle[tag+" "+names[n]]
		if ids[n] == nil {
			t.Fatalf("track %d not imported; have %v", n, keys(byTitle))
		}
	}
	h.Step("a playlist and a favourite pin the identities")
	var all []string
	for n := 1; n <= 5; n++ {
		all = append(all, ids[n].S("id"))
	}
	pl := dev.Post(t, "/v1/me/playlists", map[string]any{"name": "S15 " + tag, "track_ids": all}).Want(201).M()
	dev.Put(t, "/v1/me/favourites/music_track/"+ids[1].S("id"), nil).Want(204)

	h.Step("move+rename, retag+re-encode, replace in place, re-rip under an unrelated id")
	h.MoveFile(filepath.Join(dir, "01 One.flac"), filepath.Join(dir, "Moved", "renamed one.flac"))
	h.RemoveFile(filepath.Join(dir, "02 Two.flac"))
	place("2b.flac", "02 Two (Remaster).flac")
	h.RemoveFile(filepath.Join(dir, "05 Five.mp3"))
	place("5b.mp3", "05 Five.mp3")
	h.RemoveFile(filepath.Join(dir, "03 Three.flac"))
	place("3b.flac", "03 Three (re-rip).flac")
	roots, out = runIndexer(h)
	changed := roots["lab-music/music"]
	if changed.failed {
		t.Fatalf("lab-music scan failed:\n%s", out)
	}
	s15Import(h, changed.generation)

	h.Step("identities survive the move, the retag and the in-place replacement")
	got := s15Resolve(t, dev, all)
	if g := got[ids[1].S("id")]; g == nil || !g.B("available") || g.S("audio_version") != ids[1].S("audio_version") || !g.B("favourite") {
		t.Errorf("moved track: %v (was %v)", g, ids[1])
	}
	if g := got[ids[2].S("id")]; g == nil || !g.B("available") || g.S("title") != tag+" Two (Remaster)" || g.S("audio_version") == ids[2].S("audio_version") {
		t.Errorf("retagged track: %v", g)
	} else {
		dev.Get(t, "/v1/music/tracks/"+ids[2].S("id")+"/audio?version="+ids[2].S("audio_version")).WantProblem(409, "media_revision_changed")
		dev.Get(t, "/v1/music/tracks/"+ids[2].S("id")+"/audio?version="+g.S("audio_version"), harness.Range("bytes=0-15")).Want(206)
	}
	if g := got[ids[5].S("id")]; g == nil || !g.B("available") || g.S("audio_version") == ids[5].S("audio_version") {
		t.Errorf("track replaced in place: %v", g)
	}
	if g := got[ids[3].S("id")]; g == nil || g.B("available") {
		t.Errorf("track 3 should be unavailable until linked: %v", g)
	}

	h.Step("the re-ripped file is unmatched with the vanished track as candidate; link it")
	var newID string
	for _, u := range pages(t, h.Op, "/v1/admin/libraries/lab-music/unmatched", "tracks") {
		if u.S("title") != tag+" Three" {
			continue
		}
		newID = u.S("track_id")
		if u.S("media") != "music" || len(u.Ms("candidates")) == 0 || u.S("candidates.0.track_id") != ids[3].S("id") {
			t.Errorf("unmatched entry %v: want track 3 as the best candidate", u)
		}
	}
	if newID == "" {
		t.Fatalf("re-ripped track not listed as unmatched")
	}
	dev.Post(t, "/v1/admin/libraries/lab-music/links", map[string]any{"track_id": newID, "replaces_track_id": ids[3].S("id")}).WantProblem(403, "operator_required")
	h.Op.Post(t, "/v1/admin/libraries/lab-music/links", map[string]any{"track_id": ids[1].S("id"), "replaces_track_id": ids[4].S("id")}).WantProblem(409, "link_conflict")
	lk := h.Op.Post(t, "/v1/admin/libraries/lab-music/links", map[string]any{"track_id": newID, "replaces_track_id": ids[3].S("id")}).Want(200).M()
	if lk.S("track_id") != ids[3].S("id") || lk.S("audit_id") == "" {
		t.Errorf("link receipt %v", lk)
	}
	if g := s15Resolve(t, dev, []string{ids[3].S("id")})[ids[3].S("id")]; g == nil || !g.B("available") || g.S("audio_version") != lk.S("audio_version") {
		t.Errorf("linked track 3: %v", g)
	}
	p := dev.Get(t, "/v1/me/playlists/"+pl.S("id")).Want(200).M()
	for _, e := range p.Ms("entries") {
		if !e.B("available") {
			t.Errorf("playlist entry unavailable after moves and the link: %v", e)
		}
	}
	if len(p.Ms("entries")) != 5 {
		t.Errorf("playlist has %d entries, want 5", len(p.Ms("entries")))
	}

	h.Step("removing most of the run's tracks is held for offline approval")
	activeBefore := len(pages(t, dev.Client, "/v1/music/tracks?library=lab-music", "tracks"))
	_ = os.RemoveAll(dir)
	roots, out = runIndexer(h)
	removal := roots["lab-music/music"]
	if removal.failed {
		t.Fatalf("lab-music scan failed:\n%s", out)
	}
	h.Restart("api") // imports at start instead of waiting for the minute tick
	harness.Eventually(t, 90*time.Second, "lab-music removal held for approval", func() bool {
		for _, s := range h.Op.Get(t, "/v1/admin/scans", harness.Quiet()).Want(200).M().Ms("scans") {
			if s.S("library_id") == "lab-music" && s.S("root") == "primary" {
				return s.S("failure_code") == "manifest_requires_removal_approval" && s.N("last_generation") == float64(changed.generation)
			}
		}
		return false
	})
	if n := len(pages(t, dev.Client, "/v1/music/tracks?library=lab-music", "tracks")); n != activeBefore {
		t.Errorf("tracks visible while the removal is pending: %d, want %d", n, activeBefore)
	}
	raw, err := h.ReadVolumeFile("exchange", "lab-music.json")
	if err != nil {
		t.Fatalf("read manifest: %v", err)
	}
	digest := sha(raw)

	h.Step("approve-removal refuses to run against a live API, then works offline")
	live, e := h.Compose(ctxTimeout(2*time.Minute), "run", "--rm", "--no-deps", "-T", "api", "approve-removal", "-library", "lab-music", "-digest", digest)
	h.WriteArtifact("approve-removal-live.log", []byte(live))
	if e == nil {
		t.Errorf("approve-removal ran while the API holds the state:\n%s", live)
	} else if !strings.Contains(live, "resource temporarily unavailable") {
		t.Errorf("approve-removal against a live API failed for another reason:\n%s", harness.Tail(live, 5))
	}
	if out, e := h.Compose(ctxTimeout(2*time.Minute), "run", "--rm", "--no-deps", "-T", "api", "approve-removal", "-library", "lab-music", "-digest", "nothex"); e == nil {
		t.Errorf("approve-removal accepted a malformed digest:\n%s", out)
	}
	h.Stop("api")
	h.MustCompose(2*time.Minute, "run", "--rm", "--no-deps", "-T", "api", "approve-removal", "-library", "lab-music", "-digest", digest)
	h.Start("api")
	s := waitScanImport(h, t, "lab-music", "primary", removal.generation)
	if s.S("failure_code") != "" {
		t.Errorf("scan status after approval %v", s)
	}
	got = s15Resolve(t, dev, all)
	for n := 1; n <= 5; n++ {
		if g := got[ids[n].S("id")]; g == nil || g.B("available") {
			t.Errorf("track %d after the approved removal: %v (want listed, unavailable)", n, g)
		}
	}
	p = dev.Get(t, "/v1/me/playlists/"+pl.S("id")).Want(200).M()
	if len(p.Ms("entries")) != 5 {
		t.Errorf("playlist lost entries on removal: %v", p.Ms("entries"))
	}
	for _, e := range p.Ms("entries") {
		if e.B("available") {
			t.Errorf("removed track still available in the playlist: %v", e)
		}
	}
	if n := len(pages(t, dev.Client, "/v1/music/tracks?library=lab-music", "tracks")); n != activeBefore-5 {
		t.Errorf("available lab-music tracks %d, want %d", n, activeBefore-5)
	}
	var audited bool
	for _, e := range auditEntries(h, t, "approve-removal", 50) {
		audited = audited || (e.S("actor") == "offline" && e.S("target") == "lab-music:"+digest)
	}
	if !audited {
		t.Errorf("no offline approve-removal audit entry for lab-music:%s", digest)
	}
	var linked bool
	for _, e := range auditEntries(h, t, "music-link", 50) {
		linked = linked || strings.Contains(e.S("target"), ids[3].S("id"))
	}
	if !linked {
		t.Errorf("no music-link audit entry for track 3")
	}
}

// s15Import restarts the API (it imports every manifest at start) and waits
// for the lab-music generation.
func s15Import(h *harness.H, gen int) {
	h.T.Helper()
	h.Restart("api")
	waitScanImport(h, h.T, "lab-music", "primary", gen)
}

// s15Tracks maps this run's track titles to available lab-music tracks.
func s15Tracks(t testing.TB, d *harness.Device, tag string) map[string]harness.M {
	out := map[string]harness.M{}
	for _, tr := range pages(t, d.Client, "/v1/music/tracks?library=lab-music", "tracks") {
		if strings.HasPrefix(tr.S("title"), tag+" ") {
			out[tr.S("title")] = tr
		}
	}
	return out
}

// s15Resolve resolves track ids, including unavailable ones.
func s15Resolve(t testing.TB, d *harness.Device, ids []string) map[string]harness.M {
	out := map[string]harness.M{}
	for _, tr := range d.Get(t, "/v1/music/tracks?ids="+strings.Join(ids, ",")).Want(200).M().Ms("tracks") {
		out[tr.S("id")] = tr
	}
	return out
}
