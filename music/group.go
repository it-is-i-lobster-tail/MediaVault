package music

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// Deterministic identities: artists, albums and genres are named by a hash of
// their MusicBrainz ID when tagged, else of a normalized name key, so they
// survive rescans. Logical track IDs are random and kept by the matching
// rules in Match.

// norm folds a name for identity: lower case, collapsed white space.
func norm(s string) string { return strings.Join(strings.Fields(strings.ToLower(s)), " ") }

func hexID(parts ...string) string {
	h := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(h[:16])
}

func artistID(name, mbid string) string {
	if mbid != "" {
		return hexID("artist", "mb", mbid)
	}
	return hexID("artist", "name", norm(name))
}
func genreID(name string) string { return hexID("genre", norm(name)) }
func albumID(lib, key string) string {
	return hexID("album", lib, key)
}

const variousArtists = "Various Artists"

// variousArtistsMBID is MusicBrainz's special "Various Artists" artist. It
// and the name "Various Artists" both mean the compilation artist, whose id
// is name-based (artistID(variousArtists, "")) so it never merges with a
// performer that a tagger gave the same identifier.
const variousArtistsMBID = "89ad4ac3-39f7-470e-963a-56509c546377"

func isVarious(name, mbid string) bool {
	return mbid == variousArtistsMBID || norm(name) == norm(variousArtists)
}

var discDir = regexp.MustCompile(`(?i)^(disc|disk|cd)[ _.-]*0*[1-9][0-9]{0,3}$`)

// albumDir is the folder that holds an album, skipping a Disc N folder.
func albumDir(p string) string {
	d := path.Dir(p)
	if discDir.MatchString(path.Base(d)) && d != "." {
		d = path.Dir(d)
	}
	return d
}

// Credit is a named artist with an optional MusicBrainz artist ID.
type Credit struct{ Name, MBID, Sort string }

// Grouped is the album and credits chosen for one incoming file.
type Grouped struct {
	AlbumID     string
	AlbumKey    string
	AlbumArtist Credit
	Compilation bool
	Artists     []Credit
}

// mbNames maps a normalized name to its MusicBrainz ID where every aligned
// occurrence in the manifest agrees, so untagged occurrences of the same
// name join the tagged artist.
func mbNames(tracks []catalog.MusicTrack) map[string]string {
	seen := map[string]map[string]bool{}
	add := func(names, ids []string) {
		if len(names) != len(ids) {
			return
		}
		for i, n := range names {
			if isVarious(n, ids[i]) {
				continue
			}
			k := norm(n)
			if seen[k] == nil {
				seen[k] = map[string]bool{}
			}
			seen[k][ids[i]] = true
		}
	}
	for _, t := range tracks {
		if b := t.MusicBrainz; b != nil {
			add(t.Artists, b.Artists)
			if t.AlbumArtist != "" {
				add([]string{t.AlbumArtist}, b.AlbumArtists)
			}
		}
	}
	out := map[string]string{}
	for k, ids := range seen {
		if len(ids) == 1 {
			for id := range ids {
				out[k] = id
			}
		}
	}
	return out
}

// mbCredited picks, for each MusicBrainz artist ID, the name it is most
// often credited with as a track artist (ties: the smallest name), so an
// artist row's name never depends on which file was written last.
func mbCredited(tracks []catalog.MusicTrack) map[string]string {
	counts := map[string]map[string]int{}
	for _, t := range tracks {
		b := t.MusicBrainz
		if b == nil || len(b.Artists) != len(t.Artists) {
			continue
		}
		for i, n := range t.Artists {
			if isVarious(n, b.Artists[i]) {
				continue
			}
			if counts[b.Artists[i]] == nil {
				counts[b.Artists[i]] = map[string]int{}
			}
			counts[b.Artists[i]][n]++
		}
	}
	out := map[string]string{}
	for id, names := range counts {
		best, n := "", 0
		for name, c := range names {
			if c > n || (c == n && name < best) {
				best, n = name, c
			}
		}
		out[id] = best
	}
	return out
}

// Group assigns albums and artist credits to every track of one library's
// manifest. Tracks without an album artist are grouped by album folder and
// title first: several distinct track artists there make a compilation by
// "Various Artists".
func Group(lib string, tracks []catalog.MusicTrack) []Grouped {
	names := mbNames(tracks)
	credited := mbCredited(tracks)
	credit := func(name, id, sort string, album bool) Credit {
		if isVarious(name, id) {
			return Credit{Name: variousArtists, Sort: variousArtists}
		}
		if id == "" {
			id = names[norm(name)]
		}
		if c, ok := credited[id]; ok && norm(c) != norm(name) {
			if album {
				// An album artist credited with another artist's
				// identifier (a duo under one member's ID, a tagging
				// slip) is its own artist, named as credited.
				id = ""
			} else {
				// Spelling variants of one artist share its row, named
				// as most tracks credit it.
				name, sort = c, ""
			}
		}
		if sort == "" {
			sort = name
		}
		return Credit{Name: name, MBID: id, Sort: sort}
	}
	type folder struct {
		artists     map[string]bool
		compilation bool
	}
	folders := map[string]*folder{}
	fkey := func(t catalog.MusicTrack) string { return albumDir(t.Path) + "\x00" + norm(t.Album) }
	// A folder whose tagged tracks name one release puts its untagged
	// tracks on that release too.
	releases := map[string]map[string]bool{}
	for _, t := range tracks {
		if t.MusicBrainz != nil && t.MusicBrainz.Release != "" {
			if releases[fkey(t)] == nil {
				releases[fkey(t)] = map[string]bool{}
			}
			releases[fkey(t)][t.MusicBrainz.Release] = true
		}
	}
	for _, t := range tracks {
		if t.AlbumArtist != "" {
			continue
		}
		f := folders[fkey(t)]
		if f == nil {
			f = &folder{artists: map[string]bool{}}
			folders[fkey(t)] = f
		}
		f.artists[norm(t.Artists[0])] = true
		f.compilation = f.compilation || t.Compilation
	}
	out := make([]Grouped, len(tracks))
	for i, t := range tracks {
		g := Grouped{Compilation: t.Compilation}
		var mb catalog.MusicBrainzIDs
		if t.MusicBrainz != nil {
			mb = *t.MusicBrainz
		}
		for j, a := range t.Artists {
			id := ""
			if len(mb.Artists) == len(t.Artists) {
				id = mb.Artists[j]
			}
			s := ""
			if j == 0 && len(t.Artists) == 1 {
				s = t.ArtistSort
			}
			g.Artists = append(g.Artists, credit(a, id, s, false))
		}
		switch {
		case t.AlbumArtist != "":
			id := ""
			if len(mb.AlbumArtists) == 1 {
				id = mb.AlbumArtists[0]
			}
			g.AlbumArtist = credit(t.AlbumArtist, id, t.AlbumArtistSort, true)
			g.Compilation = g.Compilation || isVarious(t.AlbumArtist, id)
		case folders[fkey(t)].compilation || len(folders[fkey(t)].artists) > 1:
			g.AlbumArtist, g.Compilation = Credit{Name: variousArtists, Sort: variousArtists}, true
		default:
			g.AlbumArtist = g.Artists[0]
		}
		album := t.Album
		if album == "" {
			album = "Unknown Album"
		}
		release := mb.Release
		if r := releases[fkey(t)]; release == "" && len(r) == 1 {
			for release = range r {
			}
		}
		if release != "" {
			g.AlbumKey = "mb:" + release
		} else {
			g.AlbumKey = "name:" + norm(artistID(g.AlbumArtist.Name, g.AlbumArtist.MBID)) + "\x00" + norm(album)
		}
		g.AlbumID = albumID(lib, g.AlbumKey)
		out[i] = g
	}
	return out
}

// Existing is a logical track already in the catalog.
type Existing struct {
	ID        string
	Recording string
	Release   string
	Available bool
}

// ExistingFile is a file already recorded for a logical track.
type ExistingFile struct {
	Path, Digest, Track string
}

// Match assigns a logical track ID to every incoming file, in three passes:
//  1. the same digest as a recorded file (unchanged, renamed or moved);
//  2. the same MusicBrainz recording ID (and release ID when both carry one)
//     as a recorded track (retagged or re-encoded): a new audio version;
//  3. the same path as a recorded file whose track nothing else claimed.
//
// Anything else is a new track; new files sharing recording and release IDs
// become versions of one new track. newID allocates fresh IDs. fresh reports
// which returned IDs are new.
func Match(incoming []catalog.MusicTrack, tracks []Existing, files []ExistingFile, newID func() string) (ids []string, fresh map[string]bool) {
	ids = make([]string, len(incoming))
	fresh = map[string]bool{}
	byDigest := map[string]map[string]bool{}
	byPath := map[string]string{}
	for _, f := range files {
		if byDigest[f.Digest] == nil {
			byDigest[f.Digest] = map[string]bool{}
		}
		byDigest[f.Digest][f.Track] = true
		byPath[f.Path] = f.Track
	}
	byRecording := map[string][]Existing{}
	for _, t := range tracks {
		if t.Recording != "" {
			byRecording[t.Recording] = append(byRecording[t.Recording], t)
		}
	}
	claimed := map[string]bool{}
	mbOf := func(t catalog.MusicTrack) (string, string) {
		if t.MusicBrainz == nil {
			return "", ""
		}
		return t.MusicBrainz.Recording, t.MusicBrainz.Release
	}
	for i, t := range incoming {
		if set := byDigest[t.Digest]; len(set) == 1 {
			for id := range set {
				ids[i] = id
			}
			claimed[ids[i]] = true
		}
	}
	for i, t := range incoming {
		rec, rel := mbOf(t)
		if ids[i] != "" || rec == "" {
			continue
		}
		var same, loose []Existing
		for _, c := range byRecording[rec] {
			switch {
			case rel != "" && c.Release == rel:
				same = append(same, c)
			case rel == "" || c.Release == "":
				loose = append(loose, c)
			}
		}
		if len(same) == 1 {
			ids[i] = same[0].ID
		} else if len(same) == 0 && len(loose) == 1 {
			ids[i] = loose[0].ID
		}
		if ids[i] != "" {
			claimed[ids[i]] = true
		}
	}
	for i, t := range incoming {
		if ids[i] != "" {
			continue
		}
		if id, ok := byPath[t.Path]; ok && !claimed[id] {
			ids[i] = id
			claimed[id] = true
		}
	}
	newByMB := map[string]string{}
	for i, t := range incoming {
		if ids[i] != "" {
			continue
		}
		rec, rel := mbOf(t)
		if rec != "" {
			if id, ok := newByMB[rec+"\x00"+rel]; ok {
				ids[i] = id
				continue
			}
		}
		ids[i] = newID()
		fresh[ids[i]] = true
		if rec != "" {
			newByMB[rec+"\x00"+rel] = ids[i]
		}
	}
	return ids, fresh
}

// better reports whether a is a higher-quality copy than b: lossless first,
// then bit depth, sample rate and bitrate; the path breaks ties.
func better(a, b catalog.MusicTrack) bool {
	if a.Lossless != b.Lossless {
		return a.Lossless
	}
	if a.BitDepth != b.BitDepth {
		return a.BitDepth > b.BitDepth
	}
	if a.SampleRate != b.SampleRate {
		return a.SampleRate > b.SampleRate
	}
	if a.BitrateKbps != b.BitrateKbps {
		return a.BitrateKbps > b.BitrateKbps
	}
	return catalog.NaturalLess(a.Path, b.Path)
}

// DefaultVersion picks the index of the best copy among the indexes given.
func DefaultVersion(incoming []catalog.MusicTrack, idx []int) int {
	best := idx[0]
	for _, i := range idx[1:] {
		if better(incoming[i], incoming[best]) {
			best = i
		}
	}
	return best
}

// sortedKeys returns map keys in order, for deterministic iteration.
func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
