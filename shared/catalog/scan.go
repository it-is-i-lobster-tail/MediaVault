package catalog

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxMediaBytes = int64(64 << 30)
	maxProbeBytes = 2 << 20
)

var discFolder = regexp.MustCompile(`(?i)^(disc|disk|cd)[ _.-]*0*([1-9][0-9]{0,3})$`)

type ScanOptions struct {
	Marker    string
	LibraryID string
	Root      string
	Exchange  string
	FFprobe   string
	// Kind is "" or "audiobook", or "music". Primary is false for an
	// additional root of a mixed library (see ManifestFile).
	Kind    string
	Primary bool
	// FFmpeg extracts embedded music and audiobook artwork; optional.
	FFmpeg string
}

type metadata struct{ title, author, narrator, series string }
type trackMetadata struct {
	track Track
	book  metadata
}

type boundedWriter struct {
	b         bytes.Buffer
	remaining int
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if len(p) > w.remaining {
		return 0, errors.New("probe output exceeds limit")
	}
	n, e := w.b.Write(p)
	w.remaining -= n
	return n, e
}

type probeOutput struct {
	Format struct {
		Name     string `json:"format_name"`
		Duration string
		Tags     map[string]string
	}
	Streams []struct {
		Codec       string `json:"codec_name"`
		Type        string `json:"codec_type"`
		Disposition struct {
			AttachedPic int `json:"attached_pic"`
		} `json:"disposition"`
	}
	Chapters []struct {
		Start string `json:"start_time"`
		End   string `json:"end_time"`
		Tags  map[string]string
	}
}

var errUnsupported = errors.New("unsupported codec")
var errChanged = errors.New("media changed during scan")

func milliseconds(v string) (int64, error) {
	sec, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsNaN(sec) || math.IsInf(sec, 0) || sec < 0 || sec > MaxDurationMS/1000 {
		return 0, errors.New("invalid duration")
	}
	return int64(math.Round(sec * 1000)), nil
}

func normalizeTag(s string) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)), " ")
	if len(s) > MaxTagBytes {
		s = s[:MaxTagBytes]
		for !utf8.ValidString(s) && len(s) > 0 {
			s = s[:len(s)-1]
		}
	}
	return s
}

func getTag(tags map[string]string, names ...string) string {
	for _, name := range names {
		// Prefer exact spelling, then pick the smallest key for stable handling of
		// case variants. ffprobe may preserve case depending on the container.
		if v := normalizeTag(tags[name]); v != "" {
			return v
		}
		key := ""
		for k, v := range tags {
			if strings.EqualFold(k, name) && normalizeTag(v) != "" && (key == "" || k < key) {
				key = k
			}
		}
		if key != "" {
			return normalizeTag(tags[key])
		}
	}
	return ""
}

func sequenceNumber(v string) int {
	n, e := strconv.Atoi(strings.TrimSpace(strings.SplitN(v, "/", 2)[0]))
	if e != nil || n < 1 || n > 9999 {
		return 0
	}
	return n
}

func probe(ctx context.Context, binary string, f *os.File, t Track, defaultDisc int) (trackMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	fd := "/proc/self/fd/3"
	if runtime.GOOS != "linux" {
		fd = "/dev/fd/3"
	}
	// Only selected local-file demuxers/protocols, fixed descriptor input, and
	// bounded output. Build the production image without network protocols too.
	cmd := exec.CommandContext(ctx, binary, "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "mov,mp3", "-probesize", "1048576", "-analyzeduration", "5000000", "-show_entries", "format=format_name,duration:format_tags:stream=codec_type,codec_name:stream_disposition=attached_pic:chapter=start_time,end_time:chapter_tags=title", "-of", "json", fd)
	cmd.Env = []string{"LANG=C", "LC_ALL=C"}
	cmd.ExtraFiles = []*os.File{f}
	cmd.Stderr = io.Discard
	output := &boundedWriter{remaining: maxProbeBytes}
	cmd.Stdout = output
	cmd.WaitDelay = time.Second
	if err := cmd.Run(); err != nil {
		return trackMetadata{}, errors.New("invalid media probe")
	}
	var got probeOutput
	if err := json.Unmarshal(output.b.Bytes(), &got); err != nil {
		return trackMetadata{}, errors.New("malformed probe result")
	}
	count, picture := 0, false
	for _, s := range got.Streams {
		if s.Type == "video" && s.Disposition.AttachedPic == 1 {
			picture = true
		}
		if s.Type != "audio" {
			continue
		}
		count++
		t.Codec = s.Codec
	}
	if count != 1 {
		return trackMetadata{}, errUnsupported
	}
	good := false
	switch strings.ToLower(path.Ext(t.Path)) {
	case ".mp3":
		good = t.Codec == "mp3" && got.Format.Name == "mp3"
	case ".m4a", ".m4b":
		good = t.Codec == "aac" && strings.Contains(","+got.Format.Name+",", ",mov,")
	}
	if !good {
		return trackMetadata{}, errUnsupported
	}
	var err error
	t.DurationMS, err = milliseconds(got.Format.Duration)
	if err != nil || t.DurationMS == 0 || len(got.Chapters) > MaxChapters {
		return trackMetadata{}, errors.New("invalid media duration or chapter count")
	}
	tags := got.Format.Tags
	t.Disc = sequenceNumber(getTag(tags, "disc", "discnumber", "disk", "disknumber"))
	if t.Disc == 0 {
		t.Disc = defaultDisc
	}
	t.Number = sequenceNumber(getTag(tags, "track", "tracknumber"))
	last := int64(0)
	for _, c := range got.Chapters {
		start, e := milliseconds(c.Start)
		if e != nil {
			return trackMetadata{}, e
		}
		end, e := milliseconds(c.End)
		if e != nil {
			return trackMetadata{}, e
		}
		if end > t.DurationMS && end-t.DurationMS <= 10 {
			end = t.DurationMS
		}
		if start < last || end <= start || end > t.DurationMS {
			return trackMetadata{}, errors.New("invalid embedded chapter boundaries")
		}
		title := getTag(c.Tags, "title")
		if title == "" {
			title = fmt.Sprintf("Chapter %d", len(t.Chapters)+1)
		}
		t.Chapters = append(t.Chapters, Chapter{Title: title, StartMS: start, EndMS: end})
		last = end
	}
	if len(t.Chapters) == 0 {
		title := getTag(tags, "title")
		if title == "" {
			title = normalizeTag(strings.TrimSuffix(path.Base(t.Path), path.Ext(t.Path)))
		}
		t.Chapters = []Chapter{{Title: title, EndMS: t.DurationMS}}
	}
	title := getTag(tags, "album", "book", "booktitle")
	if title == "" && path.Dir(t.Path) == "." {
		title = getTag(tags, "title")
	}
	t.Embedded = &EmbeddedMetadata{Title: title, Author: getTag(tags, "album_artist", "albumartist", "author", "artist", "composer"), Narrator: getTag(tags, "narrator", "performer"), Series: getTag(tags, "series", "grouping"), Picture: picture, Probe: probeVersion}
	return trackMetadata{track: t, book: fromEmbedded(t.Embedded)}, nil
}

func fromEmbedded(e *EmbeddedMetadata) metadata {
	return metadata{title: e.Title, author: e.Author, narrator: e.Narrator, series: e.Series}
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(b []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(b)
}

func readTrack(ctx context.Context, root *os.Root, binary, name string, disc int, prior map[string]trackMetadata) (trackMetadata, error) {
	f, err := OpenRegular(root, name)
	if err != nil {
		return trackMetadata{}, errChanged
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil || stat.Size() <= 0 || stat.Size() > maxMediaBytes {
		return trackMetadata{}, errors.New("invalid media file size")
	}
	result := Track{Path: name, Size: stat.Size(), MTimeNS: stat.ModTime().UnixNano()}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(contextReader{ctx, f}, stat.Size()+1))
	if err != nil || n != stat.Size() {
		return trackMetadata{}, errChanged
	}
	result.Digest = hex.EncodeToString(h.Sum(nil))
	got, ok := prior[name]
	if !(ok && got.track.Size == result.Size && got.track.MTimeNS == result.MTimeNS && got.track.Digest == result.Digest) {
		if _, err = f.Seek(0, io.SeekStart); err != nil {
			return trackMetadata{}, errChanged
		}
		got, err = probe(ctx, binary, f, result, disc)
		if err != nil {
			return trackMetadata{}, err
		}
	}
	after, err := root.Lstat(name)
	if err != nil || !os.SameFile(stat, after) || after.Size() != stat.Size() || !after.ModTime().Equal(stat.ModTime()) {
		return trackMetadata{}, errChanged
	}
	return got, nil
}

func bookKey(name string) (group, fallback string, disc int) {
	dir := path.Dir(name)
	if dir == "." {
		return "file:" + name, strings.TrimSuffix(path.Base(name), path.Ext(name)), 1
	}
	if hit := discFolder.FindStringSubmatch(path.Base(dir)); len(hit) == 3 && path.Dir(dir) != "." {
		dir = path.Dir(dir)
		return "dir:" + dir, path.Base(dir), sequenceNumber(hit[2])
	}
	return "dir:" + dir, path.Base(dir), 1
}

// NaturalLess orders ASCII digit runs by their numeric magnitude, preserving
// a stable total order with a raw path fallback.
func NaturalLess(a, b string) bool {
	x, y := strings.ToLower(a), strings.ToLower(b)
	for len(x) > 0 && len(y) > 0 {
		if x[0] >= '0' && x[0] <= '9' && y[0] >= '0' && y[0] <= '9' {
			i, j := 0, 0
			for i < len(x) && x[i] >= '0' && x[i] <= '9' {
				i++
			}
			for j < len(y) && y[j] >= '0' && y[j] <= '9' {
				j++
			}
			u, v := strings.TrimLeft(x[:i], "0"), strings.TrimLeft(y[:j], "0")
			if len(u) != len(v) {
				return len(u) < len(v)
			}
			if u != v {
				return u < v
			}
			x, y = x[i:], y[j:]
			continue
		}
		if x[0] != y[0] {
			return x[0] < y[0]
		}
		x, y = x[1:], y[1:]
	}
	if len(x) != len(y) {
		return len(x) < len(y)
	}
	return a < b
}

func loadPrevious(exchange *os.Root, name, id string) (Manifest, error) {
	f, e := OpenRegular(exchange, name)
	if errors.Is(e, fs.ErrNotExist) {
		return Manifest{}, nil
	}
	if e != nil {
		return Manifest{}, e
	}
	defer f.Close()
	m, e := Decode(f)
	if e != nil || m.LibraryID != id || !m.Complete {
		return Manifest{}, errors.New("invalid previous manifest; operator review required")
	}
	return m, nil
}

// Scan publishes one full library generation. A failed walk cannot replace a
// previous manifest. Individual malformed or changing files are represented as
// errors and must not be interpreted by the importer as deletions.
func Scan(ctx context.Context, opt ScanOptions) (Manifest, error) {
	var m Manifest
	if !ValidLibraryID(opt.LibraryID) || !filepath.IsAbs(opt.Root) || !filepath.IsAbs(opt.Exchange) {
		return m, errors.New("invalid scan options")
	}
	if opt.FFprobe == "" {
		opt.FFprobe = "/usr/bin/ffprobe"
	}
	if !filepath.IsAbs(opt.FFprobe) {
		return m, errors.New("ffprobe path must be absolute")
	}
	if s, e := os.Stat(opt.FFprobe); e != nil || !s.Mode().IsRegular() || s.Mode().Perm()&0111 == 0 {
		return m, errors.New("ffprobe executable unavailable")
	}
	root, err := os.OpenRoot(opt.Root)
	if err != nil {
		return m, errors.New("library root unavailable")
	}
	defer root.Close()
	if err = CheckSentinel(root, opt.Marker); err != nil {
		return m, errors.New("library sentinel unavailable or invalid")
	}
	exchange, err := os.OpenRoot(opt.Exchange)
	if err != nil {
		return m, errors.New("exchange unavailable")
	}
	defer exchange.Close()
	if opt.Kind != "" && opt.Kind != "audiobook" && opt.Kind != "music" {
		return m, errors.New("invalid media kind")
	}
	name := ManifestFile(opt.LibraryID, opt.Kind, opt.Primary || opt.Kind == "")
	previous, err := loadPrevious(exchange, name, opt.LibraryID)
	if err != nil {
		return m, err
	}
	if (previous.MediaKind == "music") != (opt.Kind == "music") && previous.Generation > 0 {
		return m, errors.New("previous manifest has another media kind; operator review required")
	}
	gen := time.Now().UTC().UnixNano()
	if previous.Generation >= gen {
		if previous.Generation == math.MaxInt64 {
			return m, errors.New("generation limit reached")
		}
		gen = previous.Generation + 1
	}
	if opt.Kind == "music" {
		return scanMusic(ctx, opt, root, exchange, name, previous, gen)
	}
	m = Manifest{Version: ManifestVersion, LibraryID: opt.LibraryID, Generation: gen, Complete: true, Books: []Book{}, Errors: []FileError{}}
	cache := map[string]trackMetadata{}
	for _, b := range previous.Books {
		for _, t := range b.Tracks {
			if t.Embedded != nil && t.Embedded.Probe >= probeVersion {
				cache[t.Path] = trackMetadata{track: t, book: fromEmbedded(t.Embedded)}
			}
		}
	}
	type group struct {
		fallback string
		tracks   []trackMetadata
	}
	groups := map[string]*group{}
	covers := map[string]string{}
	coverRank := map[string]int{}
	entries, walked, budget, objects := 0, 0, 256, 1
	invalid := map[string]bool{}
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			// A sub-folder that cannot be listed is reported and skipped (the
			// importer keeps the files it knew under it); the root itself
			// failing still fails the scan.
			if d == nil || !d.IsDir() || p == "." || ctx.Err() != nil {
				return walkErr
			}
			code, rp := UnreadableDirectory, p
			if !ValidPath(p) {
				code, rp = "invalid_path", ReportPath(p)
				if invalid[rp] {
					return fs.SkipDir
				}
				invalid[rp] = true
			}
			if entries+1 > MaxEntries || budget+6*len(rp)+128 > MaxManifestBytes || objects+1 > maxManifestObjects {
				m.Overflow++
				return fs.SkipDir
			}
			entries++
			objects++
			budget += 6*len(rp) + 128
			m.Errors = append(m.Errors, FileError{Path: rp, Code: code})
			return fs.SkipDir
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		walked++
		if walked > MaxEntries*4 {
			m.Overflow++ // the rest of the tree is not walked
			return fs.SkipAll
		}
		if d.IsDir() {
			return nil
		}
		if r := coverNames[strings.ToLower(path.Base(p))]; r > 0 && d.Type().IsRegular() {
			dir := path.Dir(p)
			if ValidPath(p) && (coverRank[dir] == 0 || r < coverRank[dir]) {
				covers[dir], coverRank[dir] = p, r
			}
			return nil
		}
		// A path that cannot be carried, or a symlink, FIFO, socket or
		// device, is reported and skipped instead of failing the scan.
		code, rp := "", p
		ext := strings.ToLower(path.Ext(p))
		supported := ext == ".m4b" || ext == ".m4a" || ext == ".mp3"
		if !d.Type().IsRegular() {
			if p == Sentinel {
				return nil
			}
			code = "special_file"
		} else if !supported && ext != ".flac" && ext != ".ogg" && ext != ".opus" && ext != ".wav" && ext != ".aac" && ext != ".aax" && ext != ".wma" {
			return nil
		}
		if !ValidPath(p) {
			code, rp = "invalid_path", ReportPath(p)
			if invalid[rp] {
				return nil
			}
			invalid[rp] = true
		}
		// Past the manifest's entry or byte bound a file is counted in
		// Overflow and left out; the scan still publishes.
		if entries+1 > MaxEntries || budget+6*len(rp)+128 > MaxManifestBytes || objects+1 > maxManifestObjects {
			m.Overflow++
			return nil
		}
		entries++
		objects++
		budget += 6*len(rp) + 128
		if code != "" {
			m.Errors = append(m.Errors, FileError{Path: rp, Code: code})
			return nil
		}
		if !supported {
			m.Errors = append(m.Errors, FileError{Path: p, Code: "unsupported_codec"})
			return nil
		}
		key, fallback, disc := bookKey(p)
		result, err := readTrack(ctx, root, opt.FFprobe, p, disc, cache)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			code := "malformed_media"
			if errors.Is(err, errUnsupported) {
				code = "unsupported_codec"
			}
			if errors.Is(err, errChanged) {
				code = "media_changed"
			}
			m.Errors = append(m.Errors, FileError{Path: p, Code: code})
			return nil
		}
		encoded, err := json.Marshal(result.track)
		if err != nil {
			return err
		}
		// Each book can only repeat one copy of its chosen metadata. Reserving
		// twice each track record keeps in-memory aggregate input bounded.
		if budget+2*len(encoded) > MaxManifestBytes || objects+2+len(result.track.Chapters) > maxManifestObjects {
			m.Overflow++
			return nil
		}
		budget += 2 * len(encoded)
		objects += 2 + len(result.track.Chapters) // embedded tags and worst-case one book per track
		if groups[key] == nil {
			groups[key] = &group{fallback: fallback}
		}
		groups[key].tracks = append(groups[key].tracks, result)
		return nil
	})
	if err != nil {
		return m, errors.New("library walk incomplete; previous generation not replaced")
	}
	if err = CheckSentinel(root, opt.Marker); err != nil {
		return m, errors.New("library sentinel changed; previous generation not replaced")
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool { return NaturalLess(keys[i], keys[j]) })
	priorArt := map[string]Artwork{}
	for _, a := range previous.Artwork {
		if a.Embedded {
			priorArt[a.Path+"\x00"+a.Digest] = a
		}
	}
	seenArt := map[string]Artwork{}
	folderArt := map[string]string{}
	m.Artwork = []Artwork{}
	for _, key := range keys {
		g := groups[key]
		sort.Slice(g.tracks, func(i, j int) bool {
			a, b := g.tracks[i].track, g.tracks[j].track
			if a.Disc != b.Disc {
				return a.Disc < b.Disc
			}
			if a.Number != b.Number {
				if a.Number == 0 {
					return false
				}
				if b.Number == 0 {
					return true
				}
				return a.Number < b.Number
			}
			return NaturalLess(a.Path, b.Path)
		})
		b := Book{}
		for _, t := range g.tracks {
			b.Tracks = append(b.Tracks, t.track)
			if b.Title == "" {
				b.Title = t.book.title
			}
			if b.Author == "" {
				b.Author = t.book.author
			}
			if b.Narrator == "" {
				b.Narrator = t.book.narrator
			}
			if b.Series == "" {
				b.Series = t.book.series
			}
		}
		if b.Title == "" {
			b.Title = normalizeTag(g.fallback)
		}
		if b.Title == "" {
			b.Title = "Untitled"
		}
		cover, err := bookCover(ctx, root, opt.FFmpeg, b.Tracks, coverDirs(key, b.Tracks), covers, priorArt, seenArt, folderArt)
		if err != nil {
			return m, err
		}
		if cover != nil {
			b.Artwork = cover.Hash
			if _, dup := seenArt[cover.Hash]; !dup || cover.Embedded {
				seenArt[cover.Hash] = *cover
			}
			if !slices.ContainsFunc(m.Artwork, func(a Artwork) bool { return a.Hash == cover.Hash }) {
				m.Artwork = append(m.Artwork, *cover)
			}
		}
		m.Books = append(m.Books, b)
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

func publish(exchange *os.Root, name string, m Manifest) error {
	data, err := json.Marshal(m)
	limit := MaxManifestBytes
	if m.MediaKind == "music" {
		limit = MaxMusicManifestBytes
	}
	if err != nil || len(data) > limit {
		return errors.New("manifest exceeds size limit or cannot be encoded")
	}
	nonce := make([]byte, 16)
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	temp := "." + name + ".tmp-" + hex.EncodeToString(nonce)
	f, err := exchange.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0640)
	if err != nil {
		return errors.New("cannot create manifest temp file")
	}
	defer exchange.Remove(temp)
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	if err = exchange.Rename(temp, name); err != nil {
		return err
	}
	dir, err := exchange.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
