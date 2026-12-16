//go:build neptone_system

package e2e

import (
	"crypto/rand"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/e2e/harness"
)

func init() { register(16, "scanner_hostile", parallel, s16ScannerHostile) }

var indexerLine = regexp.MustCompile(`library=([a-z0-9-]+) kind=([a-z]+) (?:generation=([0-9]+) books=([0-9]+) tracks=([0-9]+) file_errors=([0-9]+)|scan failed)`)

// indexerRoot is one root's line from an indexer run.
type indexerRoot struct {
	failed                    bool
	generation, files, errors int
}

// runIndexer runs the catalog indexer once (serialized with every other
// scan) and parses its per-root summary lines. Host-side media changes need
// a moment before the VM's view of the bind mount shows them (see
// harness.SetFeedRoutes), hence the pause.
func runIndexer(h *harness.H) (map[string]indexerRoot, string) {
	h.T.Helper()
	h.ScanMu.Lock()
	defer h.ScanMu.Unlock()
	time.Sleep(3 * time.Second)
	h.Step("catalog scan (neptone-indexer)")
	out, _ := h.Compose(ctxTimeout(5*time.Minute), "run", "--rm", "--no-deps", "-T", "indexer")
	h.WriteArtifact("indexer-"+time.Now().Format("150405.000")+".log", []byte(out))
	roots := map[string]indexerRoot{}
	for _, m := range indexerLine.FindAllStringSubmatch(out, -1) {
		r := indexerRoot{failed: m[3] == ""}
		if !r.failed {
			r.generation, _ = strconv.Atoi(m[3])
			b, _ := strconv.Atoi(m[4])
			tr, _ := strconv.Atoi(m[5])
			r.files = b + tr
			r.errors, _ = strconv.Atoi(m[6])
		}
		roots[m[1]+"/"+m[2]] = r
	}
	if len(roots) == 0 {
		h.T.Fatalf("indexer printed no summary:\n%s", out)
	}
	return roots, out
}

// waitScanImport waits until the API has accepted the generation the
// indexer published for a library root (the import runs every minute).
func waitScanImport(h *harness.H, t testing.TB, lib, root string, gen int) harness.M {
	t.Helper()
	var got harness.M
	harness.Eventually(t, 150*time.Second, fmt.Sprintf("import of %s/%s generation %d", lib, root, gen), func() bool {
		for _, s := range h.Op.Get(t, "/v1/admin/scans", harness.Quiet()).Want(200).M().Ms("scans") {
			if s.S("library_id") == lib && s.S("root") == root && s.N("last_generation") >= float64(gen) { // a concurrent scan (S09) may supersede it with a newer generation of the same files
				got = s
				return true
			}
		}
		return false
	})
	return got
}

func s16ScannerHostile(h *harness.H) {
	t := h.T
	music := h.LabPath("lab-hostile/music/Lab Artist/Hostile")
	books := h.LabPath("lab-hostile/books/Hostile Author")
	_, dev := h.Listener(t, "s16", "lab-hostile")

	h.Step("generate distinct untagged tones for the valid odd-name files")
	tones := h.LabPath("lab-hostile/.tones-" + harness.Unique("t"))
	defer os.RemoveAll(tones)
	_ = os.MkdirAll(tones, 0o755)
	rel := strings.TrimPrefix(tones, h.Env.Lab)
	for i, f := range []int{330, 392, 494, 587, 659, 740} {
		h.Ffmpeg("-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=%d:duration=2", f), "-map_metadata", "-1", "-id3v2_version", "0", "-write_xing", "0", "-c:a", "libmp3lame", "-b:a", "64k", fmt.Sprintf("/lab%s/tone%d.mp3", rel, i))
	}
	tone := func(i int) []byte {
		b, e := os.ReadFile(filepath.Join(tones, fmt.Sprintf("tone%d.mp3", i)))
		if e != nil {
			t.Fatal(e)
		}
		return b
	}
	garbage := make([]byte, 64<<10)
	_, _ = rand.Read(garbage)
	h.Ffmpeg("-f", "lavfi", "-i", "color=c=red:s=64x64", "-frames:v", "1", fmt.Sprintf("/lab%s/picture.jpg", rel))
	jpeg, _ := os.ReadFile(filepath.Join(tones, "picture.jpg"))
	mp3 := tone(5) // a valid MP3 whose name or permissions make it unusable

	// Fixed names: a rerun on the same stack finds them in place. Valid
	// files are created once and never removed (removing several tracks
	// would need an offline removal approval); error files are removed at
	// the end.
	put := func(dir, name string, b []byte) string {
		p := filepath.Join(dir, name)
		if _, e := os.Lstat(p); e == nil {
			return p
		}
		h.PutFile(p, b)
		return p
	}
	errorFiles := []string{
		put(music, "01 zero.flac", nil),
		put(music, "02 garbage.mp3", garbage),
		put(music, "03 picture.m4a", jpeg),
		put(music, "04 mistyped.flac", mp3),
		put(music, "05 text.ogg", []byte("OggS? no, just text\n")),
		put(music, "06 other.wma", garbage[:4096]),
		put(books, "Broken Book/01.mp3", nil),
		put(books, "Broken Book/02.m4b", garbage),
	}
	noperm := put(music, "07 unreadable.mp3", mp3)
	_ = os.Chmod(noperm, 0)
	errorFiles = append(errorFiles, noperm)
	links := map[string]string{
		"08 escape-abs.mp3":  "/etc/passwd",
		"09 escape-rel.mp3":  "../../../books/Lab Author/Lab Book/01.mp3",
		"10 escape-dir":      "/",
		"11 loop":            ".",
		"12 dangling.mp3":    "/nonexistent/file.mp3",
		"13 escape-host.mp3": filepath.Join(h.Env.MediaRoot, "music-main", "Synthetic Artist", "Format Matrix", "02 Tone MP3.mp3"),
	}
	for name, target := range links {
		p := filepath.Join(music, name)
		if _, e := os.Lstat(p); e != nil {
			if e := os.Symlink(target, p); e != nil {
				t.Fatalf("symlink: %v", e)
			}
		}
		errorFiles = append(errorFiles, p)
	}
	odd := []string{
		"14 Café ☕ naïve.mp3",                    // NFD accent, emoji, diaeresis
		"15 ‮reversed‬ name.mp3",                  // right-to-left override
		"16 " + strings.Repeat("é", 100) + ".mp3", // long (200+ bytes) name
	}
	for i, name := range odd {
		put(music, name, tone(i))
	}
	defer func() {
		for _, p := range errorFiles {
			removeNoFollow(p)
		}
		_ = os.Remove(filepath.Join(books, "Broken Book"))
		_ = os.Remove(books)
	}()

	h.Step("scan: hostile files are contained, reported per root, valid ones imported")
	roots, out := runIndexer(h)
	hm, hb := roots["lab-hostile/music"], roots["lab-hostile/audiobook"]
	if hm.failed || hb.failed {
		t.Fatalf("a hostile file aborted the lab-hostile scan (music failed=%v books failed=%v):\n%s", hm.failed, hb.failed, out)
	}
	for k, r := range roots {
		if r.failed {
			t.Errorf("root %s failed during the hostile scan", k)
		}
	}
	// 7 bad files in the music root (zero, garbage, picture, mistyped,
	// text, wma, unreadable); 2 in the book root. Symlinks are not files.
	if hm.errors < 7 || hb.errors < 2 {
		t.Errorf("file_errors music=%d books=%d, want >= 7 and >= 2", hm.errors, hb.errors)
	}
	if strings.Contains(out, "/media/") || strings.Contains(out, "garbage") || strings.Contains(out, "passwd") {
		t.Errorf("indexer log names media paths:\n%s", out)
	}
	sm := waitScanImport(h, t, "lab-hostile", "additional", hm.generation)
	sb := waitScanImport(h, t, "lab-hostile", "primary", hb.generation)
	if sm.N("file_errors") != float64(hm.errors) || sm.S("failure_code") != "" || sm.S("media_kind") != "music" {
		t.Errorf("music root scan status %v", sm)
	}
	if sb.N("file_errors") != float64(hb.errors) || sb.S("failure_code") != "" {
		t.Errorf("book root scan status %v", sb)
	}

	h.Step("the catalog holds the valid odd names and nothing reached through a symlink")
	tracks := pages(t, dev.Client, "/v1/music/tracks?library=lab-hostile", "tracks")
	titles := map[string]harness.M{}
	for _, tr := range tracks {
		titles[tr.S("title")] = tr
	}
	for _, want := range []string{"Café ☕ naïve", "‮reversed‬ name", strings.Repeat("é", 100)} {
		tr := titles[want]
		if tr == nil {
			// Titles may be NFC-normalised; accept that, but not a loss.
			for k, v := range titles {
				if strings.Contains(k, "reversed") && strings.Contains(want, "reversed") || strings.Contains(k, "☕") && strings.Contains(want, "☕") || strings.HasPrefix(k, "ééé") && strings.HasPrefix(want, "é") {
					tr = v
				}
			}
		}
		if tr == nil {
			t.Errorf("valid odd-name file %q not imported (titles %v)", want, keys(titles))
			continue
		}
		dev.Get(t, "/v1/music/tracks/"+tr.S("id")+"/audio", harness.Range("bytes=0-63")).Want(206)
	}
	for k := range titles {
		for _, bad := range []string{"escape", "dangling", "loop", "zero", "garbage", "picture", "mistyped", "text", "other", "unreadable"} {
			if strings.Contains(k, bad) {
				t.Errorf("hostile file imported as track %q", k)
			}
		}
	}
	books1 := pages(t, dev.Client, "/v1/books?library=lab-hostile", "books")
	for _, b := range books1 {
		if strings.Contains(b.S("title"), "Broken") {
			t.Errorf("broken book imported: %v", b)
		}
	}
	res := dev.Get(t, "/v1/search?q="+url.QueryEscape("passwd"))
	if strings.Contains(string(res.Body), "root:") {
		t.Errorf("search reveals file content reached through a symlink")
	}
	h.Op.Get(t, "/v1/admin/status").Want(200)

	h.Step("names with ':' and '\\' are ordinary files; symlinks are reported per file as special_file")
	// Created once and kept, like the other valid odd names: removing a
	// track on every run would add up to a removal that needs approval.
	put(music, "17 Act 1: Overture \\ Part 2.mp3", tone(3))
	roots, out = runIndexer(h)
	hm = roots["lab-hostile/music"]
	if hm.failed {
		t.Fatalf("lab-hostile music root with ':' and '\\' in a file name failed:\n%s", harness.Tail(out, 12))
	}
	sm = waitScanImport(h, t, "lab-hostile", "additional", hm.generation)
	if codes := sm.O("file_error_codes"); codes["special_file"] != float64(len(links)) || codes["invalid_path"] != nil {
		t.Errorf("file_error_codes %v, want special_file=%d (one per symlink) and no invalid_path", codes, len(links))
	}
	var overture harness.M
	harness.Eventually(t, 30*time.Second, "the colon track in the catalog", func() bool {
		for _, tr := range pages(t, dev.Client, "/v1/music/tracks?library=lab-hostile", "tracks") {
			if strings.Contains(tr.S("title"), "Overture") {
				overture = tr
				return true
			}
		}
		return false
	})
	if overture != nil {
		dev.Get(t, "/v1/music/tracks/"+overture.S("id")+"/audio", harness.Range("bytes=0-63")).Want(206)
	}

	h.Step("an unreadable sub-folder is reported and skipped; the tracks known under it stay")
	locked := filepath.Join(music, "Locked")
	_ = os.Chmod(locked, 0o755)
	put(locked, "01 hidden.mp3", tone(4)) // kept across runs, like the odd names
	defer func() { _ = os.Chmod(locked, 0o755) }()
	roots, out = runIndexer(h)
	sm = waitScanImport(h, t, "lab-hostile", "additional", roots["lab-hostile/music"].generation)
	var hidden harness.M
	harness.Eventually(t, 30*time.Second, "the track in Locked/ in the catalog", func() bool {
		for _, tr := range pages(t, dev.Client, "/v1/music/tracks?library=lab-hostile", "tracks") {
			if strings.Contains(tr.S("title"), "hidden") {
				hidden = tr
				return true
			}
		}
		return false
	})
	if hidden == nil {
		t.Fatalf("Locked/01 hidden.mp3 never imported")
	}
	before := len(pages(t, dev.Client, "/v1/music/tracks?library=lab-hostile", "tracks"))
	_ = os.Chmod(locked, 0)
	roots, out = runIndexer(h)
	r := roots["lab-hostile/music"]
	if r.failed {
		t.Fatalf("lab-hostile music root with an unreadable sub-directory failed:\n%s", harness.Tail(out, 12))
	}
	sm = waitScanImport(h, t, "lab-hostile", "additional", r.generation)
	if sm.O("file_error_codes")["unreadable_directory"] != float64(1) || sm.S("failure_code") != "" {
		t.Errorf("scan status with an unreadable sub-directory: %v", sm)
	}
	after := pages(t, dev.Client, "/v1/music/tracks?library=lab-hostile", "tracks")
	if got := dev.Get(t, "/v1/music/tracks/"+hidden.S("id")).Want(200).M(); !got.B("available") || len(after) != before {
		t.Errorf("after the folder became unreadable: hidden track available=%v, %d tracks (was %d); want it kept", got.B("available"), len(after), before)
	}
	_ = os.Chmod(locked, 0o755)

	h.Step("after the hostile files are gone the root scans clean again")
	for _, p := range errorFiles {
		removeNoFollow(p)
	}
	roots, out = runIndexer(h)
	if r := roots["lab-hostile/music"]; r.failed || r.errors != 0 {
		t.Errorf("lab-hostile music root after cleanup: %+v\n%s", r, harness.Tail(out, 12))
	}
}

// removeNoFollow removes a file or symlink without following the link
// (os.Chmod would follow it: a link to "." would change the directory).
func removeNoFollow(p string) {
	if fi, e := os.Lstat(p); e == nil && fi.Mode()&os.ModeSymlink == 0 {
		_ = os.Chmod(p, 0o644)
	}
	_ = os.Remove(p)
}
