// Package catalog implements the bounded, versioned exchange between the
// scheduled indexer and the listening API. Paths are slash-delimited.
package catalog

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	ManifestVersion    = 1
	Sentinel           = ".mediavault-library"
	MaxManifestBytes   = 32 << 20
	MaxEntries         = 50_000
	maxManifestObjects = 250_000
	// Music libraries are larger: a music manifest lists at most
	// MaxMusicEntries files (tracks plus file reports) in at most
	// MaxMusicManifestBytes. Files past the bound are counted in Overflow
	// rather than failing the scan. A typically tagged track encodes to
	// about 0.7 KB and holds about 2.5 KB of heap once decoded (measured:
	// 200,000 tracks, 129 MB, 491 MB in use), so a full music manifest is
	// about 170 MB on disk and about 0.6 GB in memory while it is imported.
	MaxMusicEntries       = 250_000
	MaxMusicManifestBytes = 256 << 20
	maxMusicObjects       = 4*MaxMusicEntries + 16
	MaxChapters           = 512
	MaxTagBytes           = 512
	MaxPathBytes          = 4096
	MaxDurationMS         = 24 * 60 * 60 * 1000
)

var libraryID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)
var sha256Hex = regexp.MustCompile(`^[a-f0-9]{64}$`)

type Manifest struct {
	Version    int    `json:"version"`
	LibraryID  string `json:"library_id"`
	Generation int64  `json:"generation"`
	Complete   bool   `json:"complete"`
	// MediaKind is the scanned root's kind: "" or "audiobook", or "music".
	MediaKind string `json:"media_kind,omitempty"`
	Books     []Book `json:"books"`
	// Tracks are set only in music manifests. Artwork lists the distinct
	// pictures referenced by music tracks or audiobook books.
	Tracks  []MusicTrack `json:"tracks,omitempty"`
	Artwork []Artwork    `json:"artwork,omitempty"`
	Errors  []FileError  `json:"errors"`
	// Overflow counts files left out because the manifest reached its entry
	// or byte bound (MaxMusicEntries/MaxMusicManifestBytes for music,
	// MaxEntries/MaxManifestBytes for audiobooks; a lower bound when the walk
	// itself stopped at its limit). An importer must not treat files missing
	// from an overflowing manifest as removed.
	Overflow int `json:"overflow,omitempty"`
}

type Book struct {
	Title    string  `json:"title"`
	Author   string  `json:"author"`
	Narrator string  `json:"narrator"`
	Series   string  `json:"series"`
	Tracks   []Track `json:"tracks"`
	// Artwork is the hash of the book's cover in Manifest.Artwork: a picture
	// embedded in one of its tracks, else a cover image in its folder.
	Artwork string `json:"artwork,omitempty"`
}

type Track struct {
	Path       string            `json:"path"`
	Digest     string            `json:"digest"`
	Codec      string            `json:"codec"`
	Size       int64             `json:"size"`
	MTimeNS    int64             `json:"mtime_ns"`
	DurationMS int64             `json:"duration_ms"`
	Disc       int               `json:"disc"`
	Number     int               `json:"number"`
	Chapters   []Chapter         `json:"chapters"`
	Embedded   *EmbeddedMetadata `json:"embedded,omitempty"`
}

// EmbeddedMetadata keeps per-file metadata in the scan cache, not API data.
type EmbeddedMetadata struct {
	Title    string `json:"title"`
	Author   string `json:"author"`
	Narrator string `json:"narrator"`
	Series   string `json:"series"`
	// Picture records an attached picture; Probe is the scanner's probe
	// version (cache entries from an older probe are probed again).
	Picture bool `json:"picture,omitempty"`
	Probe   int  `json:"probe,omitempty"`
}

type Chapter struct {
	Title   string `json:"title"`
	StartMS int64  `json:"start_ms"`
	EndMS   int64  `json:"end_ms"`
}

type FileError struct {
	Path string `json:"path"`
	Code string `json:"code"`
}

// File report codes. invalid_path names a file whose path cannot be carried
// (ReportPath shows it); special_file a symlink, FIFO, socket or device that
// the scanner skips without opening; unreadable_directory a sub-folder whose
// listing failed (permissions, I/O): the scan skips it and goes on, and the
// importers keep every file they knew under it, so an unreadable folder never
// reads as a removal.
var reportCodes = map[string]bool{"unsupported_codec": true, "malformed_media": true, "media_changed": true, "invalid_path": true, "special_file": true, UnreadableDirectory: true}

// UnreadableDirectory is the report code of a sub-folder the scanner could
// not list.
const UnreadableDirectory = "unreadable_directory"

// UnderDirectory reports whether the file path p lies below dir.
func UnderDirectory(p, dir string) bool {
	return len(p) > len(dir) && p[len(dir)] == '/' && p[:len(dir)] == dir
}

func ValidLibraryID(s string) bool { return libraryID.MatchString(s) }

// ValidPath accepts a clean, relative, slash-separated path of valid UTF-8.
// ':' and '\' are ordinary file name bytes on the Linux filesystems media
// roots live on (album titles often contain ':'), and every open is confined
// by os.Root with no other path parsing, so both are allowed. NUL cannot be
// stored, and invalid UTF-8 cannot be carried in JSON manifests or API
// responses without being altered, so those are rejected.
func ValidPath(s string) bool {
	return s != "." && len(s) <= MaxPathBytes && fs.ValidPath(s) && utf8.ValidString(s) && !strings.ContainsRune(s, 0) && path.Clean(s) == s
}

// ReportPath is how a file report shows a path ValidPath rejects: invalid
// UTF-8 replaced by U+FFFD and cut to MaxPathBytes.
func ReportPath(p string) string {
	s := strings.ToValidUTF8(strings.ReplaceAll(p, "\x00", "\uFFFD"), "\uFFFD")
	for len(s) > MaxPathBytes {
		_, n := utf8.DecodeLastRuneInString(s)
		s = s[:len(s)-n]
	}
	return s
}

func validReportPath(s string) bool {
	return s != "" && len(s) <= MaxPathBytes && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func Decode(r io.Reader) (Manifest, error) {
	b, e := io.ReadAll(io.LimitReader(r, MaxMusicManifestBytes+1))
	if e != nil {
		return Manifest{}, e
	}
	return DecodeBytes(b)
}

// DecodeBytes decodes and validates an encoded manifest.
func DecodeBytes(b []byte) (Manifest, error) {
	var m Manifest
	if len(b) > MaxMusicManifestBytes {
		return m, errors.New("manifest exceeds size limit")
	}
	var head struct {
		MediaKind string `json:"media_kind"`
	}
	if e := json.Unmarshal(b, &head); e != nil {
		return m, e
	}
	maxBytes, maxObjects := MaxManifestBytes, maxManifestObjects
	if head.MediaKind == "music" {
		maxBytes, maxObjects = MaxMusicManifestBytes, maxMusicObjects
	}
	if len(b) > maxBytes {
		return m, errors.New("manifest exceeds size limit")
	}
	d := jsontext.NewDecoder(bytes.NewReader(b))
	objects := 0
	for {
		t, err := d.ReadToken()
		if err == io.EOF {
			break
		}
		if err != nil {
			return m, err
		}
		if t.Kind() == '{' {
			objects++
		}
		if objects > maxObjects || d.StackDepth() > 9 {
			return m, errors.New("manifest structure exceeds limit")
		}
	}
	if e := json.Unmarshal(b, &m, json.RejectUnknownMembers(true)); e != nil {
		return m, e
	}
	return m, m.Validate()
}

func (m Manifest) Validate() error {
	if m.Version != ManifestVersion || !ValidLibraryID(m.LibraryID) || m.Generation <= 0 || (m.MediaKind != "" && m.MediaKind != "audiobook" && m.MediaKind != "music") {
		return errors.New("invalid manifest header")
	}
	limit := MaxEntries
	if m.MediaKind == "music" {
		limit = MaxMusicEntries
	}
	if m.Overflow < 0 {
		return errors.New("invalid overflow")
	}
	seen := make(map[string]bool)
	add := func(p string) bool {
		if !ValidPath(p) || seen[p] || len(seen) >= limit {
			return false
		}
		seen[p] = true
		return true
	}
	tag := func(s string) bool { return len(s) <= MaxTagBytes }
	if m.MediaKind == "music" {
		if e := validMusic(m, add, tag); e != nil {
			return e
		}
	} else if len(m.Tracks) != 0 {
		return errors.New("music records in a non-music manifest")
	} else if e := validBookArtwork(m); e != nil {
		return e
	}
	for _, b := range m.Books {
		if len(b.Tracks) == 0 || b.Title == "" || !tag(b.Title) || !tag(b.Author) || !tag(b.Narrator) || !tag(b.Series) {
			return errors.New("invalid book")
		}
		for _, t := range b.Tracks {
			if !add(t.Path) || !sha256Hex.MatchString(t.Digest) || (t.Codec != "mp3" && t.Codec != "aac") || t.Size <= 0 || t.DurationMS <= 0 || t.DurationMS > MaxDurationMS || t.Disc <= 0 || t.Disc > 9999 || t.Number < 0 || t.Number > 9999 || len(t.Chapters) == 0 || len(t.Chapters) > MaxChapters {
				return errors.New("invalid track")
			}
			if e := t.Embedded; e != nil && (!tag(e.Title) || !tag(e.Author) || !tag(e.Narrator) || !tag(e.Series)) {
				return errors.New("invalid embedded metadata")
			}
			var end int64
			for _, c := range t.Chapters {
				if !tag(c.Title) || c.StartMS < end || c.EndMS <= c.StartMS || c.EndMS > t.DurationMS {
					return errors.New("invalid chapter")
				}
				end = c.EndMS
			}
		}
	}
	for _, e := range m.Errors {
		ok := reportCodes[e.Code]
		if e.Code == "invalid_path" {
			// Not a usable path, so it cannot collide with a listed file.
			ok = ok && validReportPath(e.Path) && !seen["\x00"+e.Path] && len(seen) < limit
			seen["\x00"+e.Path] = true
		} else {
			ok = ok && add(e.Path)
		}
		if !ok {
			return errors.New("invalid file report")
		}
	}
	return nil
}

// Marker reads bounded bytes verbatim. Even a changed line ending can
// distinguish two operator-provided disks.
func Marker(root *os.Root) (string, error) {
	f, err := OpenRegular(root, Sentinel)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 129))
	if err != nil || len(b) > 128 || len(strings.TrimSpace(string(b))) == 0 {
		return "", errors.New("invalid library sentinel")
	}
	return base64.StdEncoding.EncodeToString(b), nil
}
func CheckSentinel(root *os.Root, expected string) error {
	got, err := Marker(root)
	if err != nil || got != expected {
		return errors.New("library sentinel mismatch")
	}
	return nil
}

// OpenRegular checks every component and confines the actual open to root.
// Comparing the pre-open and open file guards against simple replacement races;
// operators must still honor the immutable-published-media contract.
func OpenRegular(root *os.Root, name string) (*os.File, error) {
	if !ValidPath(name) {
		return nil, errors.New("invalid relative path")
	}
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		s, err := root.Lstat(strings.Join(parts[:i], "/"))
		if err != nil {
			return nil, err
		}
		if !s.IsDir() {
			return nil, errors.New("non-directory or symlink path component")
		}
	}
	s, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !s.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := openNonblock(root, name)
	if err != nil {
		return nil, err
	}
	actual, err := f.Stat()
	if err != nil || !actual.Mode().IsRegular() || !os.SameFile(s, actual) {
		f.Close()
		return nil, errors.New("file replaced during open")
	}
	return f, nil
}
