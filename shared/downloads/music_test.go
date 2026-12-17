package downloads

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode/transcodetest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// musicSrc is one music file: its manifest tags and the bytes on disk.
type musicSrc struct {
	path          string
	album         string
	disc, number  int
	info          audiotranscode.SourceInfo // fake runner source (when body is nil)
	body          []byte                    // real audio bytes
	codec, contnr string                    // manifest codec and container
}

// addMusic writes music files into the demo library's music root, publishes
// the music manifest (keeping earlier files) and returns path -> track id.
func (f *fx) addMusic(srcs ...musicSrc) map[string]string {
	f.t.Helper()
	for _, s := range srcs {
		b := s.body
		if b == nil {
			b = transcodetest.Source(s.info)
		}
		full := filepath.Join(f.musicRoot, s.path)
		if e := os.MkdirAll(filepath.Dir(full), 0700); e != nil {
			f.t.Fatal(e)
		}
		if e := os.WriteFile(full, b, 0600); e != nil {
			f.t.Fatal(e)
		}
		st, _ := os.Stat(full)
		sum := sha256.Sum256(b)
		codec, contnr := s.codec, s.contnr
		if codec == "" {
			codec, contnr = s.info.Codec, s.info.Container
		}
		f.musicTracks[s.path] = catalog.MusicTrack{Path: s.path, Digest: hex.EncodeToString(sum[:]), Size: st.Size(), MTimeNS: st.ModTime().UnixNano(),
			DurationMS: max(s.info.DurationMS, 1000), Codec: codec, Container: contnr, BitrateKbps: int(s.info.BitRate / 1000), SampleRate: s.info.SampleRate,
			BitDepth: s.info.Bits, Channels: max(s.info.Channels, 1), Lossless: s.info.Lossless(), Title: filepath.Base(s.path), Artists: []string{"Artist"},
			AlbumArtist: "Artist", Album: s.album, Disc: max(s.disc, 1), Number: s.number}
	}
	f.musicGen++
	m := catalog.Manifest{Version: 1, LibraryID: "demo", MediaKind: audiocore.KindMusic, Generation: f.musicGen, Complete: true, Tracks: []catalog.MusicTrack{}}
	paths := make([]string, 0, len(f.musicTracks))
	for p := range f.musicTracks {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		m.Tracks = append(m.Tracks, f.musicTracks[p])
	}
	if e := m.Validate(); e != nil {
		f.t.Fatal(e)
	}
	b, _ := json.Marshal(m)
	if e := os.WriteFile(filepath.Join(f.x.Config.ExchangeDir, catalog.ManifestFile("demo", audiocore.KindMusic, false)), b, 0600); e != nil {
		f.t.Fatal(e)
	}
	if e := f.app.Import(context.Background(), "demo"); e != nil {
		f.t.Fatal(e)
	}
	ids := map[string]string{}
	for _, p := range paths {
		var id string
		if e := f.app.Read().QueryRow("SELECT id FROM music_tracks WHERE path=?", p).Scan(&id); e != nil {
			f.t.Fatalf("%s: %v", p, e)
		}
		ids[p] = id
	}
	return ids
}

func (f *fx) albumOf(track string) string {
	var id string
	if e := f.app.Read().QueryRow("SELECT album_id FROM music_tracks WHERE id=?", track).Scan(&id); e != nil {
		f.t.Fatal(e)
	}
	return id
}

func item(kind, id, profile string) string {
	return `{"items":[{"kind":"` + kind + `","id":"` + id + `","profile":"` + profile + `"}]}`
}

func lossless(codec, container string, rate, bits int) audiotranscode.SourceInfo {
	return audiotranscode.SourceInfo{Container: container, Codec: codec, BitRate: int64(rate * bits * 2 * 6 / 10), SampleRate: rate, Channels: 2, Bits: bits, DurationMS: 30_000}
}

func lossy(codec, container string, kbps int) audiotranscode.SourceInfo {
	return audiotranscode.SourceInfo{Container: container, Codec: codec, BitRate: int64(kbps) * 1000, SampleRate: 48000, Channels: 2, DurationMS: 30_000}
}

type trackView struct {
	TrackID         string    `json:"track_id"`
	AudioVersion    string    `json:"audio_version"`
	Representations []repView `json:"representations"`
	LiveStreaming   bool      `json:"live_streaming"`
}

// Music representations follow the music ladder: FLAC-in-MP4 for every
// lossless source (a stream copy from FLAC), every lossy rung below a
// lossless source, and never a rung at or above 90% of a lossy source.
func TestMusicRepresentations(t *testing.T) {
	f := newFx(t, nil, nil)
	ids := f.addMusic(
		musicSrc{path: "A/flac.flac", album: "A", number: 1, info: lossless("flac", "flac", 44100, 16)},
		musicSrc{path: "A/wav.wav", album: "A", number: 2, info: lossless("pcm_s24le", "wav", 96000, 24), codec: "pcm", contnr: "wav"},
		musicSrc{path: "A/alac.m4a", album: "A", number: 3, info: lossless("alac", "mov", 48000, 24), codec: "alac", contnr: "m4a"},
		musicSrc{path: "B/mp3.mp3", album: "B", number: 1, info: lossy("mp3", "mp3", 128)},
		musicSrc{path: "B/aac.m4a", album: "B", number: 2, info: lossy("aac", "mov", 256), codec: "aac", contnr: "m4a"},
		musicSrc{path: "B/vorbis.ogg", album: "B", number: 3, info: lossy("vorbis", "ogg", 160)},
		musicSrc{path: "B/opus.ogg", album: "B", number: 4, info: lossy("opus", "ogg", 96)},
	)
	want := map[string][]string{
		"A/flac.flac":  {"original", "flac", "320", "160", "96", "24"},
		"A/wav.wav":    {"original", "flac", "320", "160", "96", "24"},
		"A/alac.m4a":   {"original", "flac", "320", "160", "96", "24"},
		"B/mp3.mp3":    {"original", "96", "24"},
		"B/aac.m4a":    {"original", "160", "96", "24"},
		"B/vorbis.ogg": {"original", "96", "24"},
		"B/opus.ogg":   {"original", "24"},
	}
	for path, profs := range want {
		v := decode[trackView](t, f.mustStatus(f.as("GET", "/v1/music/tracks/"+ids[path]+"/representations", "", nil), 200))
		got := []string{}
		for _, r := range v.Representations {
			got = append(got, r.Profile)
		}
		if !slices.Equal(got, profs) || v.TrackID != ids[path] || v.AudioVersion != f.musicTracks[path].Digest || !v.LiveStreaming {
			t.Fatalf("%s: offered %v (want %v) %+v", path, got, profs, v)
		}
		for _, r := range v.Representations[1:] {
			switch {
			case r.Profile == "flac" && (r.Codec != "flac" || r.Container != "m4a" || r.MIME != "audio/mp4; codecs=flac"):
				t.Fatalf("%s: lossless row %+v", path, r)
			case r.Profile != "flac" && (r.Codec != "opus" || r.Container != "m4a"):
				t.Fatalf("%s: lossy row %+v", path, r)
			case r.URL != "/v1/music/tracks/"+ids[path]+"/audio?profile="+r.Profile:
				t.Fatalf("%s: url %s", path, r.URL)
			}
		}
	}
	// The lossless row of a FLAC source is a stream copy: its estimate is the
	// source size plus container overhead.
	v := decode[trackView](t, f.mustStatus(f.as("GET", "/v1/music/tracks/"+ids["A/flac.flac"]+"/representations", "", nil), 200))
	if r := v.Representations[1]; r.EstimatedBytes != f.musicTracks["A/flac.flac"].Size+8192 {
		t.Fatalf("flac copy estimate %d", r.EstimatedBytes)
	}

	// The audio route hands profiles to transcoding; the music handler still
	// checks ?version= first.
	track := ids["A/flac.flac"]
	if w := f.as("GET", "/v1/music/tracks/"+track+"/audio?profile=320", "", nil); w.Code != 200 || w.Header().Get(audiotranscode.HeaderState) != "streaming" || w.Header().Get(audiotranscode.HeaderProfile) != "320" {
		t.Fatalf("live music profile %d %v", w.Code, w.Header())
	}
	f.problem(f.as("GET", "/v1/music/tracks/"+track+"/audio?profile=320&version="+f.musicTracks["B/mp3.mp3"].Digest, "", nil), 409, "media_revision_changed")
	f.problem(f.as("GET", "/v1/music/tracks/"+track+"/audio?profile=64", "", nil), 400, "invalid_request") // a spoken rung
	f.problem(f.as("GET", "/v1/music/tracks/"+ids["B/mp3.mp3"]+"/audio?profile=160", "", nil), 409, "profile_unavailable")
	if w := f.mustStatus(f.as("GET", "/v1/music/tracks/"+track+"/audio", "", nil), 200); w.Header().Get("Content-Type") != "audio/flac" || w.Header().Get(audiotranscode.HeaderProfile) != "original" {
		t.Fatalf("original %v", w.Header())
	}
}

// Album and playlist downloads expand to their tracks in play order; a
// playlist download is a snapshot of the playlist at request time.
func TestMusicDownloads(t *testing.T) {
	f := newFx(t, nil, nil)
	ids := f.addMusic(
		musicSrc{path: "Album/d2-1.mp3", album: "Album", disc: 2, number: 1, info: lossy("mp3", "mp3", 320)},
		musicSrc{path: "Album/d1-2.mp3", album: "Album", disc: 1, number: 2, info: lossy("mp3", "mp3", 320)},
		musicSrc{path: "Album/d1-1.flac", album: "Album", disc: 1, number: 1, info: lossless("flac", "flac", 44100, 16)},
		musicSrc{path: "Other/x.mp3", album: "Other", number: 1, info: lossy("mp3", "mp3", 128)},
	)
	album := f.albumOf(ids["Album/d1-1.flac"])
	order := []string{ids["Album/d1-1.flac"], ids["Album/d1-2.mp3"], ids["Album/d2-1.mp3"]}

	// Album at 160: one file per track, disc/number order, all Opus in MP4.
	a := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", item("album", album, "160"), nil), 201))
	if a.Kind != "album" || a.ItemID != album || a.FilesTotal != 3 {
		t.Fatalf("album download %+v", a)
	}
	for i, fl := range a.Files {
		if fl.ItemID != order[i] || fl.Kind != "music_track" || fl.Ordinal != i || fl.Profile != "160" || fl.Codec != "opus" || fl.Container != "m4a" {
			t.Fatalf("album file %d %+v", i, fl)
		}
	}
	f.eventually("album ready", func() bool { return f.dl(a.ID).State == "ready" })

	// Album at flac: the lossless source gets FLAC-in-MP4, the lossy tracks
	// fall back to their originals (a download never upscales).
	l := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", item("album", album, "flac"), nil), 201))
	if got := []string{l.Files[0].Codec + "/" + l.Files[0].Container + "/" + l.Files[0].Profile, l.Files[1].Profile, l.Files[2].Profile}; !slices.Equal(got, []string{"flac/m4a/flac", "original", "original"}) {
		t.Fatalf("lossless album files %v", got)
	}

	// A single track.
	one := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", item("music_track", ids["Other/x.mp3"], "96"), nil), 201))
	if one.FilesTotal != 1 || one.Files[0].ItemID != ids["Other/x.mp3"] || one.Files[0].Profile != "96" {
		t.Fatalf("track download %+v", one)
	}

	// Playlist: duplicates collapse to the first occurrence.
	tracks, _ := json.Marshal([]string{ids["Other/x.mp3"], ids["Album/d2-1.mp3"], ids["Other/x.mp3"]})
	w := f.mustStatus(f.as("POST", "/v1/me/playlists", `{"name":"Mix","track_ids":`+string(tracks)+`}`, nil), 201)
	pl := decode[struct{ ID string }](t, w)
	p := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", item("playlist", pl.ID, "24"), nil), 201))
	if p.Kind != "playlist" || p.FilesTotal != 2 || p.Files[0].ItemID != ids["Other/x.mp3"] || p.Files[1].ItemID != ids["Album/d2-1.mp3"] {
		t.Fatalf("playlist download %+v", p)
	}
	// Editing the playlist does not change the download (the app re-requests).
	more, _ := json.Marshal(map[string][]string{"track_ids": {ids["Album/d1-1.flac"]}})
	f.mustStatus(f.as("POST", "/v1/me/playlists/"+pl.ID+"/items", string(more), map[string]string{"If-Match": w.Header().Get("ETag")}), 200)
	if again := f.dl(p.ID); again.FilesTotal != 2 || again.State == "stale" {
		t.Fatalf("playlist snapshot changed %+v", again)
	}
	// A new request after the edit is a new download (the old one is still
	// active for the same item and profile, so it is returned again); after
	// deleting it, the re-request holds the edited playlist.
	f.mustStatus(f.as("DELETE", "/v1/me/downloads/"+p.ID, "", nil), 204)
	p2 := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", item("playlist", pl.ID, "24"), nil), 201))
	if p2.FilesTotal != 3 || p2.Files[2].ItemID != ids["Album/d1-1.flac"] {
		t.Fatalf("re-requested playlist %+v", p2)
	}

	// Other accounts cannot download someone's playlist, or ungranted music.
	other, _ := f.x.Enroll(t, f.h, "other", "other")
	f.problem(f.req(other, "POST", "/v1/me/downloads", item("playlist", pl.ID, "24"), nil), 404, "not_found")
	f.problem(f.req(other, "POST", "/v1/me/downloads", item("album", album, "24"), nil), 404, "not_found")
	f.problem(f.as("POST", "/v1/me/downloads", item("album", audiocore.NewID(), "24"), nil), 404, "not_found")

	// Finish encoding before removing the source. Otherwise the worker can
	// detect a changed file before the scanner publishes the removal.
	f.eventually("single track ready", func() bool { return f.dl(one.ID).State == "ready" })

	// Removing a track from the library marks its file stale with a reason.
	delete(f.musicTracks, "Other/x.mp3")
	_ = os.Remove(filepath.Join(f.musicRoot, "Other/x.mp3"))
	f.addMusic()
	got := f.dl(one.ID)
	if got.State != "stale" || str(got.Files[0].FailureCode) != "item_removed" || str(got.FailureCode) != "item_removed" {
		t.Fatalf("removed track %+v (%s/%s)", got, str(got.FailureCode), str(got.Files[0].FailureCode))
	}
}
