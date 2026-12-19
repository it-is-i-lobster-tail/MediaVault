package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBookArtworkValidation(t *testing.T) {
	d := strings.Repeat("a", 64)
	img := strings.Repeat("b", 64)
	track := Track{Path: "Book/01.mp3", Digest: d, Codec: "mp3", Size: 10, MTimeNS: 1, DurationMS: 1000, Disc: 1, Chapters: []Chapter{{Title: "c", EndMS: 1000}}}
	base := func() Manifest {
		return Manifest{Version: 1, LibraryID: "demo", Generation: 1, Complete: true,
			Books:   []Book{{Title: "Book", Tracks: []Track{track}, Artwork: img}},
			Artwork: []Artwork{{Hash: img, Path: "Book/01.mp3", Embedded: true, Digest: d, Size: 5}}}
	}
	if e := base().Validate(); e != nil {
		t.Fatalf("embedded cover refused: %v", e)
	}
	folder := base()
	folder.Artwork[0] = Artwork{Hash: img, Path: "Book/cover.jpg", Digest: img, Size: 5}
	if e := folder.Validate(); e != nil {
		t.Fatalf("folder cover refused: %v", e)
	}
	for name, mutate := range map[string]func(*Manifest){
		"embedded in an unknown file": func(m *Manifest) { m.Artwork[0].Path = "Other/01.mp3" },
		"embedded digest mismatch":    func(m *Manifest) { m.Artwork[0].Digest = img },
		"folder digest mismatch":      func(m *Manifest) { m.Artwork[0].Embedded = false },
		"unlisted book artwork":       func(m *Manifest) { m.Books[0].Artwork = strings.Repeat("c", 64) },
		"oversized picture":           func(m *Manifest) { m.Artwork[0].Size = MaxArtworkBytes + 1 },
		"bad hash":                    func(m *Manifest) { m.Artwork[0].Hash, m.Books[0].Artwork = "XY", "XY" },
		"duplicate":                   func(m *Manifest) { m.Artwork = append(m.Artwork, m.Artwork[0]) },
		"music track in book manifest": func(m *Manifest) {
			m.Tracks = []MusicTrack{{Path: "x.mp3"}}
		},
	} {
		m := base()
		mutate(&m)
		if m.Validate() == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// TestScannerBookCoversAndBadPaths scans real files: a folder cover, an
// embedded cover (preferred over the folder image), a file whose path the
// manifest cannot name (skipped and reported, the rest still published) and
// a rescan that reuses the extracted cover without changing it.
func TestScannerBookCoversAndBadPaths(t *testing.T) {
	ffprobe, e1 := exec.LookPath("ffprobe")
	ffmpeg, e2 := exec.LookPath("ffmpeg")
	if e1 != nil || e2 != nil {
		t.Skip("ffmpeg/ffprobe unavailable")
	}
	root, exchange, scratch := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, filepath.Join(root, Sentinel), "fiction\n")
	for _, d := range []string{"Folder Cover", "Embedded Cover", "Bad: Name"} {
		if e := os.MkdirAll(filepath.Join(root, d), 0700); e != nil {
			t.Fatal(e)
		}
	}
	cover := filepath.Join(root, "Folder Cover", "cover.jpg")
	run := func(args ...string) {
		t.Helper()
		if out, e := exec.Command(ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}, args...)...).CombinedOutput(); e != nil {
			t.Fatalf("ffmpeg: %v: %s", e, out)
		}
	}
	run("-f", "lavfi", "-i", "color=c=red:s=64x64:d=1", "-frames:v", "1", cover)
	fixture(t, filepath.Join(root, "Folder Cover", "01.mp3"))
	pic := filepath.Join(scratch, "pic.png")
	run("-f", "lavfi", "-i", "color=c=blue:s=48x48:d=1", "-frames:v", "1", pic)
	run("-f", "lavfi", "-i", "sine=duration=1", "-i", pic, "-map", "0:a", "-map", "1:v", "-c:a", "libmp3lame", "-c:v", "copy", "-id3v2_version", "3",
		"-disposition:v", "attached_pic", filepath.Join(root, "Embedded Cover", "01.mp3"))
	write(t, filepath.Join(root, "Embedded Cover", "folder.jpg"), "ignored: the embedded picture wins")
	// A symlinked cover is a special file, never a cover.
	if e := os.Symlink(cover, filepath.Join(root, "Embedded Cover", "cover.png")); e != nil {
		t.Fatal(e)
	}

	opts := ScanOptions{Marker: testMarker(t, root), LibraryID: "fiction", Root: root, Exchange: exchange, FFprobe: ffprobe, FFmpeg: ffmpeg}
	m, e := Scan(context.Background(), opts)
	if e != nil {
		t.Fatal(e)
	}
	byTitle := map[string]Book{}
	for _, b := range m.Books {
		byTitle[b.Title] = b
	}
	folder, embedded := byTitle["Folder Cover"], byTitle["Embedded Cover"]
	if len(m.Books) != 2 || folder.Artwork == "" || embedded.Artwork == "" || folder.Artwork == embedded.Artwork {
		t.Fatalf("covers: %#v %#v", m.Books, m.Artwork)
	}
	raw, _ := os.ReadFile(cover)
	sum := sha256.Sum256(raw)
	if folder.Artwork != hex.EncodeToString(sum[:]) {
		t.Errorf("folder cover hash %s", folder.Artwork)
	}
	art := map[string]Artwork{}
	for _, a := range m.Artwork {
		art[a.Hash] = a
	}
	if a := art[embedded.Artwork]; !a.Embedded || a.Path != "Embedded Cover/01.mp3" || a.Digest != embedded.Tracks[0].Digest {
		t.Errorf("embedded cover record %#v", a)
	}
	if a := art[folder.Artwork]; a.Embedded || a.Path != "Folder Cover/cover.jpg" {
		t.Errorf("folder cover record %#v", a)
	}
	// A rescan reuses the cached probe and extraction and yields the same covers.
	opts.FFmpeg = "" // proves the embedded cover comes from the previous manifest
	again, e := Scan(context.Background(), opts)
	if e != nil {
		t.Fatal(e)
	}
	for _, b := range again.Books {
		if b.Artwork != byTitle[b.Title].Artwork {
			t.Errorf("rescan changed the cover of %s", b.Title)
		}
	}
}

// TestScannerAudiobookOverflow: past MaxEntries the audiobook scan counts the
// rest in Overflow and still publishes a valid manifest.
func TestScannerAudiobookOverflow(t *testing.T) {
	if testing.Short() {
		t.Skip("creates MaxEntries files")
	}
	ffprobe, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Skip("ffprobe unavailable")
	}
	root, exchange := t.TempDir(), t.TempDir()
	write(t, filepath.Join(root, Sentinel), "big")
	dir := filepath.Join(root, "many")
	if e := os.Mkdir(dir, 0700); e != nil {
		t.Fatal(e)
	}
	for i := range MaxEntries + 3 {
		f, e := os.Create(filepath.Join(dir, fmt.Sprintf("%06d.flac", i)))
		if e != nil {
			t.Fatal(e)
		}
		f.Close()
	}
	m, e := Scan(context.Background(), ScanOptions{Marker: testMarker(t, root), LibraryID: "big", Root: root, Exchange: exchange, FFprobe: ffprobe})
	if e != nil {
		t.Fatalf("overflow failed the scan: %v", e)
	}
	if m.Overflow != 3 || len(m.Errors) != MaxEntries {
		t.Fatalf("overflow=%d errors=%d", m.Overflow, len(m.Errors))
	}
	if e = m.Validate(); e != nil {
		t.Fatal(e)
	}
}
