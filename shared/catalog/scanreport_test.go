//go:build unix

package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func tone(t *testing.T, ffmpeg, file string) {
	t.Helper()
	if e := os.MkdirAll(filepath.Dir(file), 0700); e != nil {
		t.Fatal(e)
	}
	out, e := exec.Command(ffmpeg, "-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1",
		"-metadata", "title="+filepath.Base(file), "-metadata", "artist=Tone", file).CombinedOutput()
	if e != nil {
		t.Fatalf("%s: %s", e, out)
	}
}

func sentinel(t *testing.T, root string) {
	t.Helper()
	if e := os.WriteFile(filepath.Join(root, Sentinel), []byte("demo"), 0600); e != nil {
		t.Fatal(e)
	}
}

// Paths with ':' and '\' are ordinary files; unusable paths and special
// files are reported per file and never fail the scan (D3, D12).
func TestScanReportsPathsAndSpecialFiles(t *testing.T) {
	ffmpeg, e1 := exec.LookPath("ffmpeg")
	ffprobe, e2 := exec.LookPath("ffprobe")
	if e1 != nil || e2 != nil {
		t.Skip("no ffmpeg")
	}
	for _, kind := range []string{"music", "audiobook"} {
		t.Run(kind, func(t *testing.T) {
			root, exchange := t.TempDir(), t.TempDir()
			sentinel(t, root)
			ext := ".flac"
			if kind == "audiobook" {
				ext = ".mp3"
			}
			colon := "Artist: Name/Album \\ Part 2/01 Song: One" + ext
			tone(t, ffmpeg, filepath.Join(root, colon))
			if e := os.Symlink(filepath.Join(root, colon), filepath.Join(root, "Artist: Name/link"+ext)); e != nil {
				t.Fatal(e)
			}
			if e := syscall.Mkfifo(filepath.Join(root, "pipe"+ext), 0600); e != nil {
				t.Fatal(e)
			}
			if e := os.Symlink("/", filepath.Join(root, "escape")); e != nil {
				t.Fatal(e)
			}
			// Invalid UTF-8 names exist on Linux; macOS refuses to create them.
			bad := "Bad \xff Name" + ext
			badOK := os.WriteFile(filepath.Join(root, bad), []byte("x"), 0600) == nil
			m, e := Scan(context.Background(), ScanOptions{Marker: testMarker(t, root), LibraryID: "demo", Root: root, Exchange: exchange, FFprobe: ffprobe, FFmpeg: ffmpeg, Kind: kind, Primary: true})
			if e != nil {
				t.Fatal(e)
			}
			got := map[string]string{}
			for _, x := range m.Errors {
				got[x.Path] = x.Code
			}
			if kind == "music" {
				if len(m.Tracks) != 1 || m.Tracks[0].Path != colon {
					t.Fatalf("tracks %+v", m.Tracks)
				}
			} else if len(m.Books) != 1 || m.Books[0].Tracks[0].Path != colon {
				t.Fatalf("books %+v errors %+v", m.Books, m.Errors)
			}
			want := map[string]string{"Artist: Name/link" + ext: "special_file", "pipe" + ext: "special_file", "escape": "special_file"}
			if badOK {
				want["Bad � Name"+ext] = "invalid_path"
			}
			for p, c := range want {
				if got[p] != c {
					t.Errorf("%q: %q, want %q (all %v)", p, got[p], c, got)
				}
			}
			if len(got) != len(want) {
				t.Errorf("reports %v", got)
			}
			// The published manifest decodes with those reports.
			b, e := os.ReadFile(filepath.Join(exchange, "demo.json"))
			if e != nil {
				t.Fatal(e)
			}
			if _, e = Decode(bytes.NewReader(b)); e != nil {
				t.Fatal(e)
			}
		})
	}
}

// Past the entry bound a music scan still publishes, counting the rest in
// Overflow (D3).
func TestMusicScanOverflow(t *testing.T) {
	ffmpeg, e1 := exec.LookPath("ffmpeg")
	ffprobe, e2 := exec.LookPath("ffprobe")
	if e1 != nil || e2 != nil {
		t.Skip("no ffmpeg")
	}
	defer func(n int) { musicLimit = n }(musicLimit)
	musicLimit = 3
	root, exchange := t.TempDir(), t.TempDir()
	sentinel(t, root)
	for i := range 4 {
		tone(t, ffmpeg, filepath.Join(root, fmt.Sprintf("A/%02d.flac", i)))
	}
	if e := os.WriteFile(filepath.Join(root, "A/00.wma"), []byte("x"), 0600); e != nil {
		t.Fatal(e)
	}
	m, e := Scan(context.Background(), ScanOptions{Marker: testMarker(t, root), LibraryID: "demo", Root: root, Exchange: exchange, FFprobe: ffprobe, FFmpeg: ffmpeg, Kind: "music", Primary: true})
	if e != nil {
		t.Fatal(e)
	}
	// The report (walked first) and the first two tracks fit; two overflow.
	if len(m.Errors) != 1 || len(m.Tracks) != 2 || m.Overflow != 2 || m.Tracks[0].Path != "A/00.flac" {
		t.Fatalf("errors %v tracks %d overflow %d", m.Errors, len(m.Tracks), m.Overflow)
	}
}

func genTrack(i int) MusicTrack {
	g := 1.5
	return MusicTrack{Path: fmt.Sprintf("Artist %04d/Album %05d/%02d Track %06d.flac", i/50, i/10, i%10+1, i), Digest: fmt.Sprintf("%064x", i+1), Size: 30 << 20,
		MTimeNS: 1700000000000000000, DurationMS: 240000, Codec: "flac", Container: "flac", BitrateKbps: 1000, SampleRate: 44100, BitDepth: 16, Channels: 2, Lossless: true,
		Title: "Track " + strconv.Itoa(i), Artists: []string{fmt.Sprintf("Artist %04d", i/50)}, AlbumArtist: fmt.Sprintf("Artist %04d", i/50), Album: fmt.Sprintf("Album %05d", i/10),
		Disc: 1, Number: i%10 + 1, TrackTotal: 10, Year: 1990 + i%30, Date: "2001-02-03", Genres: []string{"Rock"},
		ReplayGain:  &ReplayGain{TrackGain: &g, AlbumGain: &g},
		MusicBrainz: &MusicBrainzIDs{Recording: fmt.Sprintf("00000000-0000-4000-8000-%012d", i), Release: fmt.Sprintf("00000000-0000-4000-9000-%012d", i/10)}}
}

// A 200,000-track music manifest decodes and validates; past
// MaxMusicEntries it is refused (D3). MEDIAVAULT_TEST_SCALE_MANIFEST=1 runs it.
func TestMusicManifestAtScale(t *testing.T) {
	if os.Getenv("MEDIAVAULT_TEST_SCALE_MANIFEST") == "" {
		t.Skip("set MEDIAVAULT_TEST_SCALE_MANIFEST=1")
	}
	const n = 200_000
	m := Manifest{Version: 1, LibraryID: "demo", Generation: 1, Complete: true, MediaKind: "music", Books: []Book{}, Errors: []FileError{}}
	for i := range n {
		m.Tracks = append(m.Tracks, genTrack(i))
	}
	b, e := json.Marshal(m)
	if e != nil {
		t.Fatal(e)
	}
	m.Tracks = nil
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	got, e := DecodeBytes(b)
	took := time.Since(start)
	runtime.ReadMemStats(&after)
	if e != nil || len(got.Tracks) != n {
		t.Fatalf("%v %d", e, len(got.Tracks))
	}
	t.Logf("%d tracks: %d MB encoded (%d B each), decoded in %v, %d MB allocated, %d MB heap in use",
		n, len(b)>>20, len(b)/n, took, (after.TotalAlloc-before.TotalAlloc)>>20, after.HeapInuse>>20)
	got.Tracks = append(got.Tracks[:0:0], got.Tracks...)
	for len(got.Tracks) <= MaxMusicEntries {
		got.Tracks = append(got.Tracks, genTrack(len(got.Tracks)))
	}
	if e := got.Validate(); e == nil {
		t.Fatal("over the entry bound accepted")
	}
}

// A walk over 200,000 generated files keeps every report entry within the
// bound. MEDIAVAULT_TEST_SCALE_SCAN=1 runs it (creates 200k empty files).
func TestMusicScanWalkAtScale(t *testing.T) {
	if os.Getenv("MEDIAVAULT_TEST_SCALE_SCAN") == "" {
		t.Skip("set MEDIAVAULT_TEST_SCALE_SCAN=1")
	}
	const n = 200_000
	root, exchange := t.TempDir(), t.TempDir()
	sentinel(t, root)
	for i := range n {
		dir := filepath.Join(root, fmt.Sprintf("Artist %04d/Album %05d", i/500, i/10))
		if i%10 == 0 {
			if e := os.MkdirAll(dir, 0700); e != nil {
				t.Fatal(e)
			}
		}
		// Unsupported audio: reported without probing, so the walk and the
		// report path are what is measured.
		if e := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%02d.wma", i%10)), nil, 0600); e != nil {
			t.Fatal(e)
		}
	}
	start := time.Now()
	m, e := Scan(context.Background(), ScanOptions{Marker: testMarker(t, root), LibraryID: "demo", Root: root, Exchange: exchange, FFprobe: "/bin/false", FFmpeg: "/bin/false", Kind: "music", Primary: true})
	if e != nil {
		t.Fatal(e)
	}
	if len(m.Errors) != n || m.Overflow != 0 {
		t.Fatalf("reports %d overflow %d", len(m.Errors), m.Overflow)
	}
	t.Logf("walked and published %d entries in %v", n, time.Since(start))
}

// A sub-folder that cannot be listed is reported as unreadable_directory and
// skipped; the rest of the root is scanned and the manifest publishes.
func TestScanSkipsUnreadableDirectory(t *testing.T) {
	ffmpeg, e1 := exec.LookPath("ffmpeg")
	ffprobe, e2 := exec.LookPath("ffprobe")
	if e1 != nil || e2 != nil {
		t.Skip("no ffmpeg")
	}
	if os.Getuid() == 0 {
		t.Skip("root reads every directory")
	}
	for _, kind := range []string{"music", "audiobook"} {
		t.Run(kind, func(t *testing.T) {
			root, exchange := t.TempDir(), t.TempDir()
			sentinel(t, root)
			ext := ".flac"
			if kind == "audiobook" {
				ext = ".mp3"
			}
			tone(t, ffmpeg, filepath.Join(root, "Good/01 Song"+ext))
			tone(t, ffmpeg, filepath.Join(root, "Locked: Away/01 Song"+ext))
			locked := filepath.Join(root, "Locked: Away")
			if e := os.Chmod(locked, 0); e != nil {
				t.Fatal(e)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
			m, e := Scan(context.Background(), ScanOptions{Marker: testMarker(t, root), LibraryID: "demo", Root: root, Exchange: exchange, FFprobe: ffprobe, FFmpeg: ffmpeg, Kind: kind, Primary: true})
			if e != nil {
				t.Fatal(e)
			}
			if len(m.Errors) != 1 || m.Errors[0] != (FileError{Path: "Locked: Away", Code: UnreadableDirectory}) {
				t.Fatalf("reports %+v", m.Errors)
			}
			if kind == "music" && (len(m.Tracks) != 1 || m.Tracks[0].Path != "Good/01 Song"+ext) {
				t.Fatalf("tracks %+v", m.Tracks)
			}
			if kind == "audiobook" && (len(m.Books) != 1 || m.Books[0].Tracks[0].Path != "Good/01 Song"+ext) {
				t.Fatalf("books %+v", m.Books)
			}
			b, e := os.ReadFile(filepath.Join(exchange, "demo.json"))
			if e != nil {
				t.Fatal(e)
			}
			if _, e = Decode(bytes.NewReader(b)); e != nil {
				t.Fatal(e)
			}
		})
	}
}
