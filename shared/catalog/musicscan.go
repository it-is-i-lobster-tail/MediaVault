package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path"
	"runtime"
	"sort"
	"strings"
	"time"
)

// musicLimit is MaxMusicEntries; tests lower it.
var musicLimit = MaxMusicEntries

// musicFormats maps an accepted extension to its container and codecs.
var musicFormats = map[string]struct {
	container, format string
	codecs            []string
}{
	".flac": {"flac", "flac", []string{"flac"}},
	".mp3":  {"mp3", "mp3", []string{"mp3"}},
	".m4a":  {"m4a", "mov", []string{"aac", "alac"}},
	".ogg":  {"ogg", "ogg", []string{"vorbis", "opus"}},
	".oga":  {"ogg", "ogg", []string{"vorbis", "opus"}},
	".opus": {"ogg", "ogg", []string{"opus"}},
	".wav":  {"wav", "wav", []string{"pcm"}},
}

// Recognised but refused audio extensions are reported, never silently skipped.
var otherAudio = map[string]bool{".aac": true, ".aax": true, ".wma": true, ".m4b": true, ".aiff": true, ".aif": true, ".ape": true, ".wv": true, ".mka": true}

const musicDemuxers = "mov,mp3,flac,ogg,wav"

func FDPath() string {
	if runtime.GOOS == "linux" {
		return "/proc/self/fd/3"
	}
	return "/dev/fd/3"
}

// RunConfined runs a local media tool on a single inherited descriptor with only
// the file protocol and the given demuxers, a clean environment, a deadline
// and a bounded stdout.
func RunConfined(ctx context.Context, binary string, f *os.File, limit int, timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if _, e := f.Seek(0, io.SeekStart); e != nil {
		return nil, e
	}
	cmd := exec.CommandContext(ctx, binary, args...)
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	cmd.ExtraFiles = []*os.File{f}
	cmd.Stderr = io.Discard
	out := &boundedWriter{remaining: limit}
	cmd.Stdout = out
	cmd.WaitDelay = time.Second
	if e := cmd.Run(); e != nil {
		return nil, errors.New("confined media tool failed")
	}
	return out.b.Bytes(), nil
}

func normalizeCodec(c string) string {
	if strings.HasPrefix(c, "pcm_") {
		return "pcm"
	}
	return c
}

// MusicFromProbe validates a probe against the file extension and fills the
// stream properties and tags of t. It does not apply the folder fallback.
func MusicFromProbe(t *MusicTrack, got MusicProbe) error {
	f, ok := musicFormats[strings.ToLower(path.Ext(t.Path))]
	if !ok {
		return errUnsupported
	}
	var audio *probeStream
	for i := range got.Streams {
		s := &got.Streams[i]
		switch {
		case s.CodecType == "audio":
			if audio != nil {
				return errUnsupported
			}
			audio = s
		case s.CodecType == "video" && s.AttachedPic:
			t.Picture = true
		case s.CodecType == "video":
			return errUnsupported
		}
	}
	if audio == nil {
		return errUnsupported
	}
	t.Codec = normalizeCodec(audio.CodecName)
	good := false
	for _, c := range f.codecs {
		good = good || c == t.Codec
	}
	if !good || !strings.Contains(","+got.FormatName+",", ","+f.format+",") {
		return errUnsupported
	}
	t.Container = f.container
	var err error
	if t.DurationMS, err = milliseconds(got.Duration); err != nil || t.DurationMS == 0 {
		return errors.New("invalid media duration")
	}
	t.SampleRate, t.Channels = audio.SampleRate, audio.Channels
	if t.SampleRate > MaxSampleRate || t.Channels < 1 || t.Channels > MaxChannels {
		return errors.New("invalid stream parameters")
	}
	t.Lossless = t.Codec == "flac" || t.Codec == "alac" || t.Codec == "pcm"
	if t.Lossless {
		t.BitDepth = audio.BitsRaw
		if t.BitDepth == 0 {
			t.BitDepth = audio.BitsSample
		}
		if t.BitDepth > 64 {
			t.BitDepth = 0
		}
	}
	rate := audio.BitRate
	if rate == 0 {
		rate = got.BitRate
	}
	if rate == 0 && t.DurationMS > 0 {
		rate = int(t.Size * 8 * 1000 / t.DurationMS)
	}
	t.BitrateKbps = int(math.Min(float64((rate+500)/1000), 100000))
	// Ogg keeps Vorbis comments on the stream; other containers on the format.
	tags := Tags{}
	for k, v := range got.Tags {
		tags[k] = append(tags[k], v...)
	}
	for k, v := range audio.Tags {
		if len(tags[k]) == 0 {
			tags[k] = v
		}
	}
	MusicTags(t, tags)
	return nil
}

func probeMusic(ctx context.Context, binary string, f *os.File, t MusicTrack) (MusicTrack, error) {
	out, e := RunConfined(ctx, binary, f, maxProbeBytes, 12*time.Second, "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", musicDemuxers,
		"-probesize", "4194304", "-analyzeduration", "5000000",
		"-show_entries", "format=format_name,duration,bit_rate:format_tags:stream=codec_type,codec_name,sample_rate,channels,bits_per_sample,bits_per_raw_sample,bit_rate:stream_tags:stream_disposition=attached_pic",
		"-of", "json", FDPath())
	if e != nil {
		return t, errors.New("invalid media probe")
	}
	got, e := ParseMusicProbe(out)
	if e != nil {
		return t, errors.New("malformed probe result")
	}
	if e = MusicFromProbe(&t, got); e != nil {
		return t, e
	}
	FolderFallback(&t)
	return t, nil
}

// ExtractPicture copies the first attached picture of f byte for byte with a
// confined ffmpeg. The result is the embedded image exactly as stored.
func ExtractPicture(ctx context.Context, ffmpeg string, f *os.File) ([]byte, error) {
	b, e := RunConfined(ctx, ffmpeg, f, MaxArtworkBytes, 20*time.Second, "-nostdin", "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", musicDemuxers,
		"-i", FDPath(), "-map", "0:v:0", "-frames:v", "1", "-c", "copy", "-f", "image2pipe", "pipe:1")
	if e != nil || len(b) == 0 {
		return nil, errors.New("no extractable picture")
	}
	return b, nil
}

func usableTool(p string) bool {
	if p == "" || !strings.HasPrefix(p, "/") {
		return false
	}
	s, e := os.Stat(p)
	return e == nil && s.Mode().IsRegular() && s.Mode().Perm()&0111 != 0
}

var coverNames = map[string]int{"cover.jpg": 1, "cover.jpeg": 2, "cover.png": 3, "folder.jpg": 4, "folder.jpeg": 5, "folder.png": 6, "front.jpg": 7, "front.jpeg": 8, "front.png": 9}

// coverFor picks the album folder picture for a track: its own directory, or
// the parent when the track sits in a Disc N folder.
func coverFor(name string, covers map[string]string) string {
	dir := path.Dir(name)
	if c := covers[dir]; c != "" {
		return c
	}
	if discFolder.MatchString(path.Base(dir)) && dir != "." {
		return covers[path.Dir(dir)]
	}
	return ""
}

func hashFile(ctx context.Context, root *os.Root, name string) (Artwork, error) {
	f, e := OpenRegular(root, name)
	if e != nil {
		return Artwork{}, e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || st.Size() <= 0 || st.Size() > MaxArtworkBytes {
		return Artwork{}, errors.New("invalid artwork size")
	}
	h := sha256.New()
	if n, e := io.Copy(h, io.LimitReader(contextReader{ctx, f}, st.Size()+1)); e != nil || n != st.Size() {
		return Artwork{}, errChanged
	}
	sum := hex.EncodeToString(h.Sum(nil))
	return Artwork{Hash: sum, Path: name, Digest: sum, Size: st.Size(), MTimeNS: st.ModTime().UnixNano()}, nil
}

func readMusic(ctx context.Context, root *os.Root, opt ScanOptions, name string, prior map[string]MusicTrack, priorArt map[string]Artwork) (MusicTrack, *Artwork, error) {
	f, err := OpenRegular(root, name)
	if err != nil {
		return MusicTrack{}, nil, errChanged
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || stat.Size() <= 0 || stat.Size() > maxMediaBytes {
		return MusicTrack{}, nil, errors.New("invalid media file size")
	}
	t := MusicTrack{Path: name, Size: stat.Size(), MTimeNS: stat.ModTime().UnixNano()}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(contextReader{ctx, f}, stat.Size()+1))
	if err != nil || n != stat.Size() {
		return MusicTrack{}, nil, errChanged
	}
	t.Digest = hex.EncodeToString(h.Sum(nil))
	var art *Artwork
	if got, ok := prior[name]; ok && got.Size == t.Size && got.MTimeNS == t.MTimeNS && got.Digest == t.Digest {
		t = got
		t.Fallback = append([]string(nil), got.Fallback...)
		// Embedded artwork is re-anchored on this file; folder artwork is
		// resolved again by the caller.
		if a, ok := priorArt[t.Artwork]; ok && a.Embedded && t.Picture {
			a.Path, a.Digest, a.MTimeNS = name, t.Digest, t.MTimeNS
			art = &a
		} else {
			t.Artwork = ""
		}
	} else {
		if t, err = probeMusic(ctx, opt.FFprobe, f, t); err != nil {
			return MusicTrack{}, nil, err
		}
		if t.Picture && usableTool(opt.FFmpeg) {
			if b, e := ExtractPicture(ctx, opt.FFmpeg, f); e == nil {
				sum := sha256.Sum256(b)
				a := Artwork{Hash: hex.EncodeToString(sum[:]), Path: name, Embedded: true, Digest: t.Digest, Size: int64(len(b)), MTimeNS: t.MTimeNS}
				t.Artwork, art = a.Hash, &a
			}
		}
	}
	after, err := root.Lstat(name)
	if err != nil || !os.SameFile(stat, after) || after.Size() != stat.Size() || !after.ModTime().Equal(stat.ModTime()) {
		return MusicTrack{}, nil, errChanged
	}
	return t, art, nil
}

// scanMusic is Scan for a music root: one record per accepted file.
func scanMusic(ctx context.Context, opt ScanOptions, root, exchange *os.Root, name string, previous Manifest, gen int64) (Manifest, error) {
	m := Manifest{Version: ManifestVersion, LibraryID: opt.LibraryID, Generation: gen, Complete: true, MediaKind: "music", Books: []Book{}, Tracks: []MusicTrack{}, Artwork: []Artwork{}, Errors: []FileError{}}
	prior := map[string]MusicTrack{}
	for _, t := range previous.Tracks {
		prior[t.Path] = t
	}
	priorArt := map[string]Artwork{}
	for _, a := range previous.Artwork {
		priorArt[a.Hash] = a
	}
	covers := map[string]string{}
	coverRank := map[string]int{}
	var files []string
	// entries counts listed files (tracks and reports) against
	// MaxMusicEntries; budget the encoded manifest bytes. Past either bound
	// files are counted in Overflow and the scan still publishes.
	entries, walked, budget := 0, 0, 1024
	report := func(p, code string) {
		if entries >= musicLimit || budget+len(p)+64 > MaxMusicManifestBytes {
			m.Overflow++
			return
		}
		entries++
		budget += 2*len(p) + 64
		m.Errors = append(m.Errors, FileError{Path: p, Code: code})
	}
	invalid := map[string]bool{}
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// A sub-folder that cannot be listed is reported and skipped; the
			// root itself failing still fails the scan.
			if d == nil || !d.IsDir() || p == "." || ctx.Err() != nil {
				return walkErr
			}
			if ValidPath(p) {
				report(p, UnreadableDirectory)
			} else if r := ReportPath(p); !invalid[r] {
				invalid[r] = true
				report(r, "invalid_path")
			}
			return fs.SkipDir
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		walked++
		if walked > 4*musicLimit {
			m.Overflow++ // the rest of the tree is not walked
			return fs.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			// Symlinks, FIFOs, sockets and devices are never followed or
			// opened; the report says they were skipped.
			if p != Sentinel {
				if ValidPath(p) {
					report(p, "special_file")
				} else if r := ReportPath(p); !invalid[r] {
					invalid[r] = true
					report(r, "invalid_path")
				}
			}
			return nil
		}
		ext := strings.ToLower(path.Ext(p))
		if r := coverNames[strings.ToLower(path.Base(p))]; r > 0 {
			dir := path.Dir(p)
			if ValidPath(p) && (coverRank[dir] == 0 || r < coverRank[dir]) {
				covers[dir], coverRank[dir] = p, r
			}
			return nil
		}
		_, ok := musicFormats[ext]
		if !ok && !otherAudio[ext] {
			return nil
		}
		if !ValidPath(p) {
			if r := ReportPath(p); !invalid[r] {
				invalid[r] = true
				report(r, "invalid_path")
			}
			return nil
		}
		if !ok {
			report(p, "unsupported_codec")
			return nil
		}
		files = append(files, p)
		return nil
	})
	if err != nil {
		return m, errors.New("library walk incomplete; previous generation not replaced")
	}
	sort.Slice(files, func(i, j int) bool { return NaturalLess(files[i], files[j]) })
	art := map[string]Artwork{}
	folderArt := map[string]string{} // cover path -> hash, "" when unusable
	for _, p := range files {
		if entries >= musicLimit || budget >= MaxMusicManifestBytes {
			m.Overflow++
			continue
		}
		t, a, err := readMusic(ctx, root, opt, p, prior, priorArt)
		if err != nil {
			if ctx.Err() != nil {
				return m, ctx.Err()
			}
			code := "malformed_media"
			if errors.Is(err, errUnsupported) {
				code = "unsupported_codec"
			}
			if errors.Is(err, errChanged) {
				code = "media_changed"
			}
			report(p, code)
			continue
		}
		before := len(m.Artwork)
		if a != nil {
			if _, dup := art[a.Hash]; !dup {
				art[a.Hash] = *a
				m.Artwork = append(m.Artwork, *a)
			}
		}
		if c := coverFor(p, covers); c != "" && t.Artwork == "" {
			hash, seen := folderArt[c]
			if !seen {
				if fa, e := hashFile(ctx, root, c); e == nil {
					hash = fa.Hash
					if _, dup := art[fa.Hash]; !dup {
						art[fa.Hash] = fa
						m.Artwork = append(m.Artwork, fa)
					}
				}
				folderArt[c] = hash
			}
			t.Artwork = hash
		}
		size := 0
		if b, e := json.Marshal(t); e == nil {
			size = len(b)
		}
		added := m.Artwork[before:]
		for _, x := range added {
			size += len(x.Path) + 256
		}
		if budget+size > MaxMusicManifestBytes {
			// Does not fit: leave the track and its new artwork out.
			for _, x := range added {
				delete(art, x.Hash)
			}
			m.Artwork = m.Artwork[:before]
			for c, h := range folderArt {
				if _, ok := art[h]; !ok && h != "" {
					delete(folderArt, c)
				}
			}
			budget = MaxMusicManifestBytes
			m.Overflow++
			continue
		}
		budget += size
		entries++
		m.Tracks = append(m.Tracks, t)
	}
	if err = CheckSentinel(root, opt.LibraryID); err != nil {
		return m, errors.New("library sentinel changed; previous generation not replaced")
	}
	if err = ctx.Err(); err != nil {
		return m, err
	}
	if err = m.Validate(); err != nil {
		return m, err
	}
	if err = publish(exchange, name, m); err != nil {
		return m, err
	}
	return m, nil
}
