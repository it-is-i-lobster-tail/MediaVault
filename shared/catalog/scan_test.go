package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func fixture(t *testing.T, args ...string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg unavailable")
	}
	cmd := exec.Command(ffmpeg, append([]string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-f", "lavfi", "-i", "sine=duration=1"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg fixture: %v: %s", err, out)
	}
}

func write(t *testing.T, p, s string) {
	t.Helper()
	if e := os.WriteFile(p, []byte(s), 0600); e != nil {
		t.Fatal(e)
	}
}

func TestScannerRealFiles(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux scanner integration test")
	}
	ffprobe, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Skip("ffprobe unavailable")
	}
	root, exchange := t.TempDir(), t.TempDir()
	write(t, filepath.Join(root, Sentinel), "fiction\n")
	for _, disc := range []string{"Disc 1", "Disc 2"} {
		if e = os.MkdirAll(filepath.Join(root, "Folder book", disc), 0700); e != nil {
			t.Fatal(e)
		}
	}
	d1 := filepath.Join(root, "Folder book", "Disc 1")
	d2 := filepath.Join(root, "Folder book", "Disc 2")
	fixture(t, "-metadata", "album=Title from tag", "-metadata", "album_artist=Author", filepath.Join(d1, "Track 2.mp3"))
	fixture(t, filepath.Join(d1, "Track 10.mp3"))
	chapters := filepath.Join(t.TempDir(), "chapters.txt")
	write(t, chapters, ";FFMETADATA1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=400\ntitle=Start\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=400\nEND=1000\ntitle=Next\n")
	fixture(t, "-i", chapters, "-map", "0:a", "-map_chapters", "1", "-c:a", "aac", filepath.Join(d2, "Track 1.m4b"))
	fixture(t, "-metadata", "title=A loose track", filepath.Join(root, "Loose.mp3"))
	write(t, filepath.Join(root, "unsupported.flac"), "not scanned")
	write(t, filepath.Join(root, "broken.mp3"), "invalid")
	if e = os.Symlink(filepath.Join(d1, "Track 2.mp3"), filepath.Join(root, "external.mp3")); e != nil {
		t.Fatal(e)
	}
	opts := ScanOptions{Marker: testMarker(t, root), LibraryID: "fiction", Root: root, Exchange: exchange, FFprobe: ffprobe}
	m, e := Scan(context.Background(), opts)
	if e != nil {
		t.Fatal(e)
	}
	// The symlink is reported as a skipped special file, never followed.
	if !m.Complete || len(m.Books) != 2 || len(m.Errors) != 3 || m.Errors[1] != (FileError{Path: "external.mp3", Code: "special_file"}) {
		t.Fatalf("unexpected scan: %#v", m)
	}
	book := m.Books[0]
	if book.Title != "Title from tag" || book.Author != "Author" || len(book.Tracks) != 3 {
		t.Fatalf("wrong book: %#v", book)
	}
	for i, w := range []string{"Disc 1/Track 2.mp3", "Disc 1/Track 10.mp3", "Disc 2/Track 1.m4b"} {
		if book.Tracks[i].Path != "Folder book/"+w {
			t.Fatalf("wrong track order: %#v", book.Tracks)
		}
	}
	c := book.Tracks[2].Chapters
	if len(c) != 2 || c[0].Title != "Start" || c[1].StartMS != 400 || c[1].EndMS != 1000 {
		t.Fatalf("wrong embedded chapters: %#v", c)
	}
	if m.Books[1].Title != "A loose track" || m.Books[1].Tracks[0].Codec != "mp3" {
		t.Fatalf("wrong loose track: %#v", m.Books[1])
	}
	next, e := Scan(context.Background(), opts)
	if e != nil || next.Generation <= m.Generation {
		t.Fatalf("new manifest: %v %#v", e, next)
	}
	if next.Books[0].Title != book.Title || next.Books[0].Tracks[0].Digest != book.Tracks[0].Digest {
		t.Fatal("unchanged scan changed metadata")
	}
	// Changing the file that held the album name must not resurrect that album
	// from a merged tag cached with an unrelated unchanged track.
	fixture(t, filepath.Join(d1, "Track 2.mp3"))
	edited, e := Scan(context.Background(), opts)
	if e != nil || edited.Books[0].Title != "Folder book" {
		t.Fatalf("stale merged tags: %v %#v", e, edited.Books)
	}
	latest := filepath.Join(exchange, "fiction.json")
	previous, e := os.ReadFile(latest)
	if e != nil {
		t.Fatal(e)
	}
	write(t, filepath.Join(root, Sentinel), "wrong")
	if _, e = Scan(context.Background(), opts); e == nil {
		t.Fatal("bad sentinel accepted")
	}
	final, e := os.ReadFile(latest)
	if e != nil || string(final) != string(previous) {
		t.Fatal("failed scan replaced valid manifest")
	}
}

func TestManifestDecode(t *testing.T) {
	base := `{"version":1,"library_id":"main","generation":1,"complete":true,"books":[],"errors":[]}`
	if _, err := Decode(strings.NewReader(base)); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		base + "{}",
		strings.Replace(base, `"version":1`, `"version":2`, 1),
		strings.Replace(base, `"complete"`, `"unknown"`, 1),
		strings.Replace(base, `"errors":[]`, `"errors":[{"path":"../outside","code":"media_changed"}]`, 1),
		strings.Replace(base, `"errors":[]`, `"errors":[{"path":"book.m4b","code":"internal-path"}]`, 1),
		strings.Replace(base, `"errors":[]`, `"errors":[{"path":"same.m4b","code":"media_changed"},{"path":"same.m4b","code":"media_changed"}]`, 1),
	} {
		if _, err := Decode(strings.NewReader(raw)); err == nil {
			t.Errorf("invalid manifest accepted: %s", raw)
		}
	}
}

func TestOpenRegularRejectsLinks(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "actual"), "fixture")
	if err := os.Symlink("actual", filepath.Join(dir, "soft")); err != nil {
		t.Skip(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if f, err := OpenRegular(root, "actual"); err != nil {
		t.Fatal(err)
	} else {
		f.Close()
	}
	for _, name := range []string{"../outside", "soft", "no-such-file"} {
		t.Run(name, func(t *testing.T) {
			f, e := OpenRegular(root, name)
			if e == nil {
				f.Close()
				t.Fatal("nonregular file accepted")
			}
		})
	}
	if _, e := OpenRegular(root, "no-such-file"); !errors.Is(e, os.ErrNotExist) {
		t.Fatal(fmt.Sprint(e))
	}
}

func FuzzManifestDecode(f *testing.F) {
	f.Add([]byte(`{"version":1,"library_id":"a","generation":1,"complete":true,"books":[],"errors":[]}`))
	f.Add([]byte(`{"version":1,"version":2}`))
	f.Add([]byte(`{"errors":[{"path":"a/../../other","code":"media_changed"}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 1<<16 {
			t.Skip()
		}
		m, err := Decode(strings.NewReader(string(b)))
		if err == nil {
			if e := m.Validate(); e != nil {
				t.Fatal(e)
			}
		}
	})
}

func TestFailedPublicationCleansTemporaryFile(t *testing.T) {
	dir := t.TempDir()
	dest := filepath.Join(dir, "fiction.json")
	if err := os.Mkdir(dest, 0700); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dest, "keep"), "unchanged")
	exchange, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer exchange.Close()
	manifest := Manifest{Version: 1, LibraryID: "fiction", Generation: 1, Complete: true, Books: []Book{}, Errors: []FileError{}}
	if e := publish(exchange, "fiction.json", manifest); e == nil {
		t.Fatal("publication to a directory succeeded")
	}
	files, e := os.ReadDir(dir)
	if e != nil || len(files) != 1 || files[0].Name() != "fiction.json" {
		t.Fatalf("temporary file leaked: %v %v", files, e)
	}
	b, e := os.ReadFile(filepath.Join(dest, "keep"))
	if e != nil || string(b) != "unchanged" {
		t.Fatal("existing target was modified")
	}
}

func TestCorruptPreviousManifestIsNotOverwritten(t *testing.T) {
	ffprobe, e := exec.LookPath("ffprobe")
	if e != nil {
		t.Skip("ffprobe unavailable")
	}
	root, exchange := t.TempDir(), t.TempDir()
	write(t, filepath.Join(root, Sentinel), "fiction")
	artifact := filepath.Join(exchange, "fiction.json")
	write(t, artifact, "truncated")
	opts := ScanOptions{Marker: testMarker(t, root), LibraryID: "fiction", Root: root, Exchange: exchange, FFprobe: ffprobe}
	if _, e := Scan(context.Background(), opts); e == nil {
		t.Fatal("unexpected replacement of previous corrupted manifest")
	}
	b, e := os.ReadFile(artifact)
	if e != nil || string(b) != "truncated" {
		t.Fatal("evidence of corruption was lost")
	}
}

func testMarker(t *testing.T, dir string) string {
	t.Helper()
	r, e := os.OpenRoot(dir)
	if e != nil {
		t.Fatal(e)
	}
	defer r.Close()
	marker, e := Marker(r)
	if e != nil {
		t.Fatal(e)
	}
	return marker
}
