//go:build neptone_system

package e2e

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(9, "downloads", parallel, s09Downloads) }

// mediaFetchFiles downloads every file of a ready download, checks the
// complete-file headers and digests, resumes the second half by range and
// returns file id -> sha256.
func mediaFetchFiles(t testing.TB, c *harness.Client, d harness.M) map[string]string {
	t.Helper()
	out := map[string]string{}
	var total int64
	for i, f := range d.Ms("files") {
		if int(f.N("ordinal")) != i {
			t.Errorf("download %s: file %d has ordinal %v", d.S("id"), i, f.N("ordinal"))
		}
		want := f.S("sha256")
		r := c.Get(t, f.S("url")).Want(200)
		if sha(r.Body) != want || r.ETag() != want || r.Header.Get("Content-Length") != strconv.Itoa(len(r.Body)) || int64(f.N("bytes")) != int64(len(r.Body)) {
			t.Errorf("file %s: sha %s etag %q length %q bytes %v (body %d)", f.S("file_id"), sha(r.Body), r.ETag(), r.Header.Get("Content-Length"), f.N("bytes"), len(r.Body))
		}
		if r.Header.Get("X-Neptone-Representation-State") != "cached" || r.Header.Get("X-Neptone-Profile") != f.S("profile") || r.Header.Get("X-Neptone-Media-Revision") != f.S("media_version") {
			t.Errorf("file %s headers: %v", f.S("file_id"), r.Header)
		}
		if f.S("profile") == "original" && want != f.S("media_version") {
			t.Errorf("original file %s sha256 %s differs from media_version %s", f.S("file_id"), want, f.S("media_version"))
		}
		half := len(r.Body) / 2
		rest := c.Get(t, f.S("url"), harness.Range(fmt.Sprintf("bytes=%d-", half)), harness.Header("If-Range", `"`+want+`"`)).Want(206)
		if string(rest.Body) != string(r.Body[half:]) {
			t.Errorf("file %s: resumed range differs", f.S("file_id"))
		}
		whole := c.Get(t, f.S("url"), harness.Range(fmt.Sprintf("bytes=%d-", half)), harness.Header("If-Range", `"`+strings.Repeat("0", 64)+`"`)).Want(200)
		if len(whole.Body) != len(r.Body) {
			t.Errorf("file %s: If-Range mismatch did not return the whole file", f.S("file_id"))
		}
		out[f.S("file_id")] = want
		total += int64(len(r.Body))
	}
	if int64(d.N("bytes")) != total {
		t.Errorf("download %s bytes %v, files sum to %d", d.S("id"), d.N("bytes"), total)
	}
	return out
}

func mediaReady(m harness.M) bool { return m.S("state") == "ready" }

func s09Downloads(h *harness.H) {
	t := h.T
	synthetic := h.Env.FixtureSet == "synthetic"
	acct, dev := h.Listener(t, "s09", "music-main", "books-main", "podcasts", "lab-dl")
	other := h.Enroll(t, acct, harness.Unique("s09-tablet"))

	h.Step("pick the items: an album, a book, an episode and a lab-dl track")
	// The synthetic format matrix and two-part book; on another fixture set
	// the music-main album mixing lossless and lossy tracks with the fewest
	// tracks, and the books-main book of several tracks with the least audio
	// (lab-dl is seeded from the synthetic set on every run).
	var album, book harness.M
	var albumTracks []harness.M
	if synthetic {
		album = mediaAlbum(t, dev.Client, "", albumFormatMatrix)
		albumTracks = dev.Get(t, "/v1/albums/"+album.S("id")).Want(200).M().Ms("tracks")
		book = dev.Get(t, "/v1/books/"+mediaBook(t, dev.Client, "", bookTwoPart).S("id")).Want(200).M()
	} else {
		best := 0
		for _, a := range pages(t, dev.Client, "/v1/albums?library=music-main", "albums") {
			tr := dev.Get(t, "/v1/albums/"+a.S("id"), harness.Quiet()).Want(200).M().Ms("tracks")
			lossless, lossy := 0, 0
			for _, x := range tr {
				if x.B("lossless") {
					lossless++
				} else {
					lossy++
				}
			}
			score := 1
			if lossless > 0 && lossy > 0 {
				score = 1000
			}
			score -= len(tr)
			if album == nil || score > best {
				album, albumTracks, best = a, tr, score
			}
		}
		var least float64
		for _, b := range mediaLegacyPages(t, dev.Client, "/v1/books", "library=books-main", "books") {
			d := dev.Get(t, "/v1/books/"+b.S("id"), harness.Quiet()).Want(200).M()
			if len(d.Ms("tracks")) < 2 {
				continue
			}
			if book == nil || d.N("duration_ms") < least {
				book, least = d, d.N("duration_ms")
			}
		}
	}
	if album == nil || book == nil {
		t.Fatalf("no album (%v) or multi-track book (%v) to download", album != nil, book != nil)
	}
	h.Logf("album %q (%d tracks), book %q (%d tracks)", album.S("title"), len(albumTracks), book.S("title"), len(book.Ms("tracks")))
	lab := pages(t, dev.Client, "/v1/music/tracks?library=lab-dl", "tracks")
	var labMP3 harness.M
	for _, tr := range lab {
		if tr.S("codec") == "mp3" {
			labMP3 = tr
		}
	}
	if labMP3 == nil {
		t.Fatalf("lab-dl has no MP3 track: %v", lab)
	}
	var episode harness.M
	for _, s := range mediaLegacyPages(t, dev.Client, "/v1/shows", "", "shows") {
		for _, e := range mediaLegacyPages(t, dev.Client, "/v1/shows/"+s.S("id")+"/episodes", "", "episodes") {
			if e.S("availability") == "available" && episode == nil {
				episode = e
			}
		}
	}
	items := []map[string]any{
		{"kind": "album", "id": album.S("id"), "profile": "flac"},
		{"kind": "book", "id": book.S("id"), "profile": "32"},
		{"kind": "music_track", "id": labMP3.S("id"), "profile": "original"},
	}
	if episode != nil {
		items = append(items, map[string]any{"kind": "episode", "id": episode.S("id"), "profile": "24"})
	} else {
		h.Logf("no available podcast episode (baseline show not seeded?): episode leg skipped")
	}

	h.Step("request the downloads; a repeated request returns the same downloads")
	key := harness.UUID()
	created := dev.Post(t, "/v1/me/downloads", map[string]any{"items": items}, harness.Idem(key)).Want(201).M().Ms("downloads")
	if len(created) != len(items) {
		t.Fatalf("created %d downloads for %d items", len(created), len(items))
	}
	ids := make([]string, len(created))
	for i, d := range created {
		ids[i] = d.S("id")
		if d.S("item_id") != items[i]["id"] || d.S("kind") != items[i]["kind"] || d.S("device_id") != dev.ID || d.S("profile") != items[i]["profile"] {
			t.Errorf("download %d does not match its item: %v", i, d)
		}
	}
	replay := dev.Post(t, "/v1/me/downloads", map[string]any{"items": items}, harness.Idem(key)).Want(201)
	if replay.Header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("idempotent replay without Idempotent-Replayed")
	}
	again := dev.Post(t, "/v1/me/downloads", map[string]any{"items": items[:1]}).Want(201).M()
	if again.S("downloads.0.id") != ids[0] {
		t.Errorf("a second request for the same album and profile created %s, want %s", again.S("downloads.0.id"), ids[0])
	}
	dev.Post(t, "/v1/me/downloads", map[string]any{"items": []any{map[string]any{"kind": "album", "id": strings.Repeat("0", 32), "profile": "original"}}}).WantProblem(404, "not_found")

	h.Step("long poll until ready")
	first := dev.Get(t, "/v1/me/downloads/"+ids[0]).Want(200)
	if first.ETag() != first.M().S("revision") {
		t.Errorf("download ETag %q, revision %q", first.ETag(), first.M().S("revision"))
	}
	if !mediaReady(first.M()) {
		dev.Get(t, "/v1/me/downloads/"+ids[0], harness.IfNoneMatch(first.ETag())).Want(304, 200)
	}
	ready := make([]harness.M, len(ids))
	for i, id := range ids {
		ready[i] = mediaWaitDownload(t, dev.Client, id, 3*time.Minute, "ready", func(m harness.M) bool {
			if m.S("state") == "failed" || m.S("state") == "stale" {
				t.Fatalf("download %s ended %s (%s)", id, m.S("state"), m.S("failure_code"))
			}
			return mediaReady(m)
		})
	}
	rev := ready[0].S("revision")
	held := dev.Get(t, "/v1/me/downloads/"+ids[0]+"?wait=2", harness.IfNoneMatch(rev)).Want(304)
	if held.Duration < 1500*time.Millisecond {
		t.Errorf("long poll on an unchanged download returned after %s, want ~2 s", held.Duration)
	}

	h.Step("album at flac: lossless tracks as FLAC-in-MP4, lossy tracks as their original, in album order")
	af := ready[0].Ms("files")
	if len(af) != len(albumTracks) {
		t.Fatalf("album download has %d files for %d tracks", len(af), len(albumTracks))
	}
	for i, f := range af {
		tr := albumTracks[i]
		if f.S("item_id") != tr.S("id") || f.S("kind") != "music_track" || f.S("media_version") != tr.S("audio_version") {
			t.Errorf("album file %d is %s/%s, want track %s", i, f.S("kind"), f.S("item_id"), tr.S("id"))
		}
		wantProfile := "original"
		if tr.B("lossless") {
			wantProfile = "flac"
		}
		if f.S("profile") != wantProfile || (wantProfile == "flac" && f.S("mime_type") != "audio/mp4; codecs=flac") {
			t.Errorf("album file %d (%s): profile %q mime %q, want %s", i, tr.S("codec"), f.S("profile"), f.S("mime_type"), wantProfile)
		}
	}
	bf := ready[1].Ms("files")
	if len(bf) != len(book.Ms("tracks")) {
		t.Errorf("book download has %d files for %d tracks", len(bf), len(book.Ms("tracks")))
	}
	for _, f := range bf {
		if f.S("kind") != "book_track" || (f.S("profile") != "32" && f.S("profile") != "24" && f.S("profile") != "original") {
			t.Errorf("book file: %v", f)
		}
	}
	if len(ready) > 3 {
		ef := ready[3].Ms("files")
		if len(ef) != 1 || ef[0].S("kind") != "episode" {
			t.Errorf("episode download files: %v", ef)
		}
	}

	h.Step("fetch every file, resume by range, confirm")
	digests := make([]map[string]string, len(ready))
	for i, d := range ready {
		digests[i] = mediaFetchFiles(t, dev.Client, d)
	}
	var conf []map[string]string
	for id, s := range digests[0] {
		conf = append(conf, map[string]string{"file_id": id, "sha256": s})
	}
	bad := []map[string]string{{"file_id": conf[0]["file_id"], "sha256": strings.Repeat("0", 64)}}
	dev.Post(t, "/v1/me/downloads/"+ids[0]+"/confirm", map[string]any{"files": bad}).WantProblem(409, "digest_mismatch")
	dev.Post(t, "/v1/me/downloads/"+ids[0]+"/confirm", map[string]any{"files": []map[string]string{{"file_id": strings.Repeat("0", 32), "sha256": conf[0]["sha256"]}}}).WantProblem(404, "not_found")
	ck := harness.UUID()
	cd := dev.Post(t, "/v1/me/downloads/"+ids[0]+"/confirm", map[string]any{"files": conf}, harness.Idem(ck)).Want(200).M()
	for _, f := range cd.Ms("files") {
		if f.IsNull("confirmed_at") {
			t.Errorf("file %s not confirmed", f.S("file_id"))
		}
	}
	if r := dev.Post(t, "/v1/me/downloads/"+ids[0]+"/confirm", map[string]any{"files": conf}, harness.Idem(ck)).Want(200); r.Header.Get("Idempotent-Replayed") != "true" {
		t.Errorf("confirm replay without Idempotent-Replayed")
	}

	h.Step("listings: own device, all devices, state filter; operator views")
	mine := pages(t, dev.Client, "/v1/me/downloads", "downloads")
	listed := map[string]bool{}
	for _, d := range mine {
		listed[d.S("id")] = true
		if d.Has("files") {
			t.Errorf("download summary carries files")
		}
	}
	for _, id := range ids {
		if !listed[id] {
			t.Errorf("download %s not listed", id)
		}
	}
	if n := len(pages(t, other.Client, "/v1/me/downloads", "downloads")); n != 0 {
		t.Errorf("the account's other device lists %d downloads for itself", n)
	}
	if n := len(pages(t, other.Client, "/v1/me/downloads?device=all", "downloads")); n != len(ids) {
		t.Errorf("device=all lists %d downloads, want %d", n, len(ids))
	}
	other.Get(t, "/v1/me/downloads/"+ids[0]).WantProblem(404, "not_found")
	if n := len(pages(t, dev.Client, "/v1/me/downloads?state=stale", "downloads")); n != 0 {
		t.Errorf("%d stale downloads before any change", n)
	}
	if n := len(pages(t, h.Op, "/v1/admin/downloads?account="+acct, "downloads")); n != len(ids) {
		t.Errorf("admin lists %d downloads for the account, want %d", n, len(ids))
	}
	for _, d := range h.Op.Get(t, "/v1/admin/devices?account_id="+acct).Want(200).M().Ms("devices") {
		if d.S("id") == dev.ID && d.N("holdings.confirmed_files") != float64(len(conf)) {
			t.Errorf("device holdings %v, want %d confirmed files", d.O("holdings"), len(conf))
		}
	}

	h.Step("the source of a downloaded track changes: the download goes stale; a new request is fresh")
	dir := h.LabPath("lab-music/dl/DL Artist/DL Album")
	scratch := h.LabPath("scratch-s09")
	_ = os.MkdirAll(scratch, 0o755)
	h.Ffmpeg("-i", "/lab/lab-music/dl/DL Artist/DL Album/02 Tone MP3.mp3", "-map_metadata", "0", "-codec:a", "libmp3lame", "-b:a", "64k", "-id3v2_version", "3", "/lab/scratch-s09/02 Tone MP3.mp3")
	_ = os.Chmod(filepath.Join(scratch, "02 Tone MP3.mp3"), 0o644)
	if e := os.Rename(filepath.Join(scratch, "02 Tone MP3.mp3"), filepath.Join(dir, "02 Tone MP3.mp3")); e != nil {
		t.Fatal(e)
	}
	h.Scan()
	var changed harness.M
	harness.Eventually(t, 150*time.Second, "lab-dl track imported with a new audio version", func() bool {
		changed = dev.Get(t, "/v1/music/tracks/"+labMP3.S("id"), harness.Quiet()).Want(200).M()
		return changed.S("audio_version") != labMP3.S("audio_version")
	})
	st := mediaWaitDownload(t, dev.Client, ids[2], 60*time.Second, "stale", func(m harness.M) bool { return m.S("state") == "stale" })
	if st.S("failure_code") != "media_revision_changed" || st.Has("offline_until") {
		t.Errorf("stale download: failure_code %q, offline_until present %v", st.S("failure_code"), st.Has("offline_until"))
	}
	dev.Get(t, st.S("files.0.url")).WantProblem(409, "media_revision_changed")
	if n := len(pages(t, dev.Client, "/v1/me/downloads?state=stale", "downloads")); n != 1 {
		t.Errorf("state=stale lists %d downloads, want 1", n)
	}
	fresh := dev.Post(t, "/v1/me/downloads", map[string]any{"items": items[2:3]}).Want(201).M()
	fid := fresh.S("downloads.0.id")
	if fid == ids[2] {
		t.Errorf("a request after the stale download returned the stale download")
	}
	fd := mediaWaitDownload(t, dev.Client, fid, 2*time.Minute, "ready", mediaReady)
	if fd.S("files.0.media_version") != changed.S("audio_version") {
		t.Errorf("fresh download media_version %s, want %s", fd.S("files.0.media_version"), changed.S("audio_version"))
	}
	mediaFetchFiles(t, dev.Client, fd)
	for i, d := range ready {
		if i == 2 {
			continue
		}
		if s := dev.Get(t, "/v1/me/downloads/"+d.S("id")).Want(200).M().S("state"); s != "ready" {
			t.Errorf("unrelated download %s became %s", d.S("id"), s)
		}
	}

	h.Step("delete")
	dk := harness.UUID()
	dev.Delete(t, "/v1/me/downloads/"+ids[0], harness.Idem(dk)).Want(204)
	dev.Delete(t, "/v1/me/downloads/"+ids[0], harness.Idem(dk)).Want(204)
	dev.Get(t, "/v1/me/downloads/"+ids[0]).WantProblem(404, "not_found")
	dev.Get(t, af[0].S("url")).WantProblem(404, "not_found")
	dev.Delete(t, "/v1/me/downloads/"+ids[0]).WantProblem(404, "not_found")
	for _, id := range append(ids[1:], fid) {
		dev.Delete(t, "/v1/me/downloads/"+id).Want(204)
	}
	if n := len(pages(t, dev.Client, "/v1/me/downloads", "downloads")); n != 0 {
		t.Errorf("%d downloads left after deleting all", n)
	}
}
