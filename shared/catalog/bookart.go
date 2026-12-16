package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path"
	"strings"
)

// Audiobook covers. A book's cover is the first attached picture among its
// tracks in play order (extracted byte for byte with the confined ffmpeg),
// else a cover|folder|front.(jpg|jpeg|png) image in the book's folder (or in
// the folder of its first track, for Disc N layouts). The manifest lists each
// distinct picture once in Manifest.Artwork, as music manifests do; the API
// verifies the source again before it stores renditions.

// validBookArtwork checks the artwork records of an audiobook manifest.
func validBookArtwork(m Manifest) error {
	trackPath := map[string]string{}
	for _, b := range m.Books {
		for _, t := range b.Tracks {
			trackPath[t.Path] = t.Digest
		}
	}
	if len(m.Artwork) > len(m.Books) {
		return errors.New("too much artwork")
	}
	art := map[string]bool{}
	for _, a := range m.Artwork {
		if art[a.Hash] || !sha256Hex.MatchString(a.Hash) || !sha256Hex.MatchString(a.Digest) || !ValidPath(a.Path) || a.Size <= 0 || a.Size > MaxArtworkBytes {
			return errors.New("invalid artwork")
		}
		if a.Embedded {
			if d, ok := trackPath[a.Path]; !ok || d != a.Digest {
				return errors.New("embedded artwork without its track")
			}
		} else if a.Digest != a.Hash {
			return errors.New("invalid folder artwork")
		}
		art[a.Hash] = true
	}
	for _, b := range m.Books {
		if b.Artwork != "" && !art[b.Artwork] {
			return errors.New("book artwork not listed")
		}
	}
	return nil
}

// probeVersion is recorded in EmbeddedMetadata.Probe; cached metadata from an
// older probe (which did not report attached pictures) is probed again.
const probeVersion = 2

// bookCover picks and records the cover of one book. tracks are in play
// order; dirs are the folders to look for a cover image in, best first.
// prior maps "path\x00digest" of embedded pictures in the previous manifest to
// their records, so unchanged files are not extracted again.
func bookCover(ctx context.Context, root *os.Root, ffmpeg string, tracks []Track, dirs []string, covers map[string]string, prior map[string]Artwork, seen map[string]Artwork, folder map[string]string) (*Artwork, error) {
	for _, t := range tracks {
		if t.Embedded == nil || !t.Embedded.Picture {
			continue
		}
		if a, ok := prior[t.Path+"\x00"+t.Digest]; ok {
			a.MTimeNS = t.MTimeNS
			return &a, nil
		}
		if !usableTool(ffmpeg) {
			break
		}
		f, e := OpenRegular(root, t.Path)
		if e != nil {
			continue
		}
		st, e := f.Stat()
		if e != nil || st.Size() != t.Size || st.ModTime().UnixNano() != t.MTimeNS {
			f.Close()
			continue
		}
		b, e := ExtractPicture(ctx, ffmpeg, f)
		f.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if e != nil || len(b) > MaxArtworkBytes {
			continue
		}
		sum := sha256.Sum256(b)
		return &Artwork{Hash: hex.EncodeToString(sum[:]), Path: t.Path, Embedded: true, Digest: t.Digest, Size: int64(len(b)), MTimeNS: t.MTimeNS}, nil
	}
	for _, dir := range dirs {
		c := covers[dir]
		if c == "" {
			continue
		}
		hash, ok := folder[c]
		if !ok {
			if fa, e := hashFile(ctx, root, c); e == nil {
				hash = fa.Hash
				if _, dup := seen[hash]; !dup {
					seen[hash] = fa
				}
			}
			folder[c] = hash
		}
		if hash != "" {
			a := seen[hash]
			return &a, nil
		}
	}
	return nil, nil
}

// coverDirs lists the folders searched for a book's cover image: the book's
// folder (the group key of a folder book) and the folder of its first track.
func coverDirs(key string, tracks []Track) []string {
	var dirs []string
	if d, ok := strings.CutPrefix(key, "dir:"); ok {
		dirs = append(dirs, d)
	}
	if len(tracks) > 0 {
		if d := path.Dir(tracks[0].Path); d != "." && (len(dirs) == 0 || dirs[0] != d) {
			dirs = append(dirs, d)
		}
	}
	return dirs
}
