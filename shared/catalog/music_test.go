package catalog

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestMusicTags(t *testing.T) {
	rec := "8f8d3a9e-1b2c-4d5e-8f90-123456789abc"
	cases := []struct {
		name string
		tags Tags
		want func(MusicTrack) bool
	}{
		{"semicolon artists", Tags{"artist": {"A; B ;a"}}, func(m MusicTrack) bool { return reflect.DeepEqual(m.Artists, []string{"A", "B"}) }},
		{"ARTISTS wins", Tags{"artist": {"A feat. B"}, "artists": {"A", "B"}}, func(m MusicTrack) bool { return reflect.DeepEqual(m.Artists, []string{"A", "B"}) }},
		{"spaced slash", Tags{"artist": {"AC/DC / Guest"}}, func(m MusicTrack) bool { return reflect.DeepEqual(m.Artists, []string{"AC/DC", "Guest"}) }},
		{"album artist variants", Tags{"albumartist": {"X"}}, func(m MusicTrack) bool { return m.AlbumArtist == "X" }},
		{"album artist spaced key", Tags{"album artist": {"Y"}}, func(m MusicTrack) bool { return m.AlbumArtist == "Y" }},
		{"compilation itunes", Tags{"itunescompilation": {"1"}}, func(m MusicTrack) bool { return m.Compilation }},
		{"compilation tcmp", Tags{"tcmp": {"1"}}, func(m MusicTrack) bool { return m.Compilation }},
		{"not compilation", Tags{"compilation": {"0"}}, func(m MusicTrack) bool { return !m.Compilation }},
		{"disc of total", Tags{"disc": {"2/3"}}, func(m MusicTrack) bool { return m.Disc == 2 && m.DiscTotal == 3 }},
		{"disc separate total", Tags{"discnumber": {"1"}, "disctotal": {"2"}}, func(m MusicTrack) bool { return m.Disc == 1 && m.DiscTotal == 2 }},
		{"track padded", Tags{"track": {"03/12"}}, func(m MusicTrack) bool { return m.Number == 3 && m.TrackTotal == 12 }},
		{"track of", Tags{"tracknumber": {"4 of 9"}}, func(m MusicTrack) bool { return m.Number == 4 && m.TrackTotal == 9 }},
		{"track total key", Tags{"track": {"5"}, "totaltracks": {"10"}}, func(m MusicTrack) bool { return m.TrackTotal == 10 }},
		{"bad track", Tags{"track": {"x"}}, func(m MusicTrack) bool { return m.Number == 0 }},
		{"full date", Tags{"date": {"2003-04-05"}}, func(m MusicTrack) bool { return m.Year == 2003 && m.Date == "2003-04-05" }},
		{"bad date", Tags{"date": {"someday"}}, func(m MusicTrack) bool { return m.Year == 0 && m.Date == "" }},
		{"ancient date", Tags{"date": {"0999"}}, func(m MusicTrack) bool { return m.Year == 0 }},
		{"tyer", Tags{"tyer": {"1999"}}, func(m MusicTrack) bool { return m.Year == 1999 }},
		{"original year", Tags{"originaldate": {"1970-01-01"}}, func(m MusicTrack) bool { return m.OriginalYear == 1970 && m.Year == 1970 }},
		{"releasedate", Tags{"releasedate": {"2011-05-06"}}, func(m MusicTrack) bool { return m.Year == 2011 && m.Date == "2011-05-06" }},
		{"originalyear only", Tags{"originalyear": {"1984"}}, func(m MusicTrack) bool { return m.Year == 1984 && m.OriginalYear == 1984 }},
		{"date beats original", Tags{"date": {"2005"}, "originaldate": {"1969"}}, func(m MusicTrack) bool { return m.Year == 2005 && m.OriginalYear == 1969 }},
		{"unusable date then year", Tags{"date": {"unknown"}, "year": {"1999"}}, func(m MusicTrack) bool { return m.Year == 1999 && m.Date == "1999" }},
		{"genres", Tags{"genre": {"Rock;Pop", "(17)", "rock"}}, func(m MusicTrack) bool { return reflect.DeepEqual(m.Genres, []string{"Rock", "Pop"}) }},
		{"replaygain", Tags{"replaygain_track_gain": {"-7.25 dB"}, "replaygain_track_peak": {"0.98"}, "replaygain_album_gain": {"+1.5 dB"}}, func(m MusicTrack) bool {
			return m.ReplayGain != nil && *m.ReplayGain.TrackGain == -7.25 && *m.ReplayGain.TrackPeak == 0.98 && *m.ReplayGain.AlbumGain == 1.5 && m.ReplayGain.AlbumPeak == nil
		}},
		{"bad replaygain", Tags{"replaygain_track_gain": {"loud"}, "replaygain_track_peak": {"-1"}}, func(m MusicTrack) bool { return m.ReplayGain == nil }},
		{"musicbrainz", Tags{"musicbrainz_trackid": {strings.ToUpper(rec)}, "musicbrainz album id": {rec}}, func(m MusicTrack) bool {
			return m.MusicBrainz != nil && m.MusicBrainz.Recording == rec && m.MusicBrainz.Release == rec
		}},
		{"bad mbid", Tags{"musicbrainz_trackid": {"not-a-uuid"}}, func(m MusicTrack) bool { return m.MusicBrainz == nil }},
		{"unicode", Tags{"title": {"  Ça  va\u0000"}, "artist": {"Ångström"}}, func(m MusicTrack) bool { return m.Title != "" && m.Artists[0] == "Ångström" }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var m MusicTrack
			MusicTags(&m, c.tags)
			if !c.want(m) {
				b, _ := json.Marshal(m)
				t.Fatalf("%s", b)
			}
		})
	}
}

func TestParseMusicProbe(t *testing.T) {
	// ID3v2.4 multi-value frames arrive as repeated keys or NUL-joined values.
	raw := `{"streams":[{"codec_type":"audio","codec_name":"mp3","sample_rate":"44100","channels":2,"bit_rate":"320000","tags":{"ARTIST":"A\u0000B"}},
 {"codec_type":"video","codec_name":"png","disposition":{"attached_pic":1}}],
 "format":{"format_name":"mp3","duration":"12.5","bit_rate":"321000","tags":{"GENRE":"Rock","genre":"Pop","title":"T"}}}`
	p, e := ParseMusicProbe([]byte(raw))
	if e != nil {
		t.Fatal(e)
	}
	if len(p.Streams) != 2 || !p.Streams[1].AttachedPic || p.Streams[0].SampleRate != 44100 || p.BitRate != 321000 || p.Duration != "12.5" {
		t.Fatalf("%+v", p)
	}
	if !reflect.DeepEqual(p.Streams[0].Tags["artist"], []string{"A", "B"}) || !reflect.DeepEqual(p.Tags["genre"], []string{"Rock", "Pop"}) {
		t.Fatalf("tags %+v %+v", p.Streams[0].Tags, p.Tags)
	}
	var m MusicTrack
	m.Path = "x.mp3"
	if e = MusicFromProbe(&m, p); e != nil {
		t.Fatal(e)
	}
	if m.Codec != "mp3" || m.DurationMS != 12500 || !reflect.DeepEqual(m.Artists, []string{"A", "B"}) {
		t.Fatalf("%+v", m)
	}
	for _, bad := range []string{``, `[]`, `{"streams":{}}`, `{} {}`, `{"streams":[` + strings.Repeat(`{},`, 64) + `{}]}`} {
		if _, e := ParseMusicProbe([]byte(bad)); e == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	// A wrong container for the extension is refused.
	m = MusicTrack{Path: "x.flac"}
	if MusicFromProbe(&m, p) == nil {
		t.Fatal("mp3 accepted as flac")
	}
}

func TestFolderFallback(t *testing.T) {
	cases := []struct {
		path, title, artist, album string
		number, disc               int
	}{
		{"Artist/Album/03 Song Name.flac", "Song Name", "Artist", "Album", 3, 1},
		{"Artist/Album/Disc 2/01 - Intro.mp3", "Intro", "Artist", "Album", 1, 2},
		{"Artist/Album/CD3/7.Other.mp3", "Other", "Artist", "Album", 7, 3},
		{"Loose.mp3", "Loose", "Unknown Artist", "", 0, 1},
		{"Album/01 T.mp3", "T", "Unknown Artist", "Album", 1, 1},
	}
	for _, c := range cases {
		m := MusicTrack{Path: c.path}
		FolderFallback(&m)
		if m.Title != c.title || len(m.Artists) != 1 || m.Artists[0] != c.artist || m.Album != c.album || m.Number != c.number || m.Disc != c.disc {
			t.Errorf("%s: %+v", c.path, m)
		}
	}
	// Tags win over the folder.
	m := MusicTrack{Path: "Artist/Album/03 Song.mp3", Title: "Tagged", Artists: []string{"Tagged Artist"}, Number: 9}
	FolderFallback(&m)
	if m.Title != "Tagged" || m.Artists[0] != "Tagged Artist" || m.Number != 9 || m.Album != "Album" {
		t.Fatalf("%+v", m)
	}
}

func FuzzParseMusicProbe(f *testing.F) {
	f.Add([]byte(`{"streams":[{"codec_type":"audio","codec_name":"flac","tags":{"ARTIST":"A;B"}}],"format":{"format_name":"flac","duration":"1.0"}}`))
	f.Add([]byte(`{"format":{"tags":{"a":"b","a":"c"}}}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		p, e := ParseMusicProbe(b)
		if e != nil {
			return
		}
		m := MusicTrack{Path: "a/b/01 c.flac"}
		if MusicFromProbe(&m, p) != nil {
			return
		}
		FolderFallback(&m)
		if len(m.Artists) > MaxArtists || len(m.Genres) > MaxGenres || m.Title == "" || m.Disc < 1 {
			t.Fatalf("%+v", m)
		}
	})
}

func FuzzMusicTags(f *testing.F) {
	f.Add("A; B / C", "3/12", "2/2", "2001-01-01", "-6.5 dB")
	f.Fuzz(func(t *testing.T, artist, track, disc, date, gain string) {
		var m MusicTrack
		m.Path = "x/y/z.mp3"
		MusicTags(&m, Tags{"artist": {artist}, "track": {track}, "disc": {disc}, "date": {date}, "replaygain_track_gain": {gain}})
		FolderFallback(&m)
		if m.Number < 0 || m.Number > 9999 || m.Disc < 1 || m.Year < 0 || m.Year > 9999 || len(m.Artists) == 0 {
			t.Fatalf("%+v", m)
		}
		if g := m.ReplayGain; g != nil && g.TrackGain != nil && (*g.TrackGain > 64 || *g.TrackGain < -64) {
			t.Fatal(*g.TrackGain)
		}
	})
}

func FuzzMusicManifest(f *testing.F) {
	f.Add([]byte(`{"version":1,"library_id":"demo","media_kind":"music","generation":1,"complete":true,"tracks":[{"path":"a.mp3","digest":"` + strings.Repeat("a", 64) + `","size":1,"mtime_ns":1,"duration_ms":1,"codec":"mp3","container":"mp3","channels":2,"title":"t","artists":["a"],"disc":1}]}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		m, e := Decode(bytes.NewReader(b))
		if e != nil {
			return
		}
		out, _ := json.Marshal(m)
		again, e := Decode(bytes.NewReader(out))
		twice, _ := json.Marshal(again)
		if e != nil || !bytes.Equal(out, twice) {
			t.Fatalf("round trip: %v", e)
		}
	})
}

// TestScanEveryFormat scans real synthetic files of every accepted format,
// generated with ffmpeg (sine tones only).
func TestScanEveryFormat(t *testing.T) {
	ffmpeg, e1 := exec.LookPath("ffmpeg")
	ffprobe, e2 := exec.LookPath("ffprobe")
	if e1 != nil || e2 != nil {
		t.Skip("no ffmpeg")
	}
	root, exchange := t.TempDir(), t.TempDir()
	if e := os.WriteFile(filepath.Join(root, ".mediavault-library"), []byte("demo"), 0600); e != nil {
		t.Fatal(e)
	}
	dir := filepath.Join(root, "Tone Artist", "Tone Album")
	if e := os.MkdirAll(dir, 0700); e != nil {
		t.Fatal(e)
	}
	formats := []struct {
		file, codec string
		args        []string
	}{
		{"01 Flac.flac", "flac", []string{"-c:a", "flac", "-sample_fmt", "s16"}},
		{"02 Mp3.mp3", "mp3", []string{"-c:a", "libmp3lame", "-id3v2_version", "4"}},
		{"03 Aac.m4a", "aac", []string{"-c:a", "aac"}},
		{"04 Alac.m4a", "alac", []string{"-c:a", "alac"}},
		{"05 Opus.opus", "opus", []string{"-c:a", "libopus"}},
		{"06 Wav.wav", "pcm", []string{"-c:a", "pcm_s16le"}},
		{"07 Vorbis.ogg", "vorbis", []string{"-c:a", "libvorbis"}},
	}
	made := map[string]string{}
	for i, f := range formats {
		args := append([]string{"-nostdin", "-loglevel", "error", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-metadata", "title=Tone " + f.codec, "-metadata", "artist=Tone Artist;Second",
			"-metadata", "album=Tone Album", "-metadata", "track=" + string(rune('1'+i)) + "/7", "-metadata", "date=2020"}, f.args...)
		args = append(args, filepath.Join(dir, f.file))
		if out, e := exec.Command(ffmpeg, args...).CombinedOutput(); e != nil {
			t.Logf("skip %s: %s", f.file, out)
			continue
		}
		made[f.file] = f.codec
	}
	if len(made) < 5 {
		t.Fatalf("only %d formats generated", len(made))
	}
	m, e := Scan(context.Background(), ScanOptions{Marker: testMarker(t, root), LibraryID: "demo", Root: root, Exchange: exchange, FFprobe: ffprobe, FFmpeg: ffmpeg, Kind: "music", Primary: true})
	if e != nil {
		t.Fatal(e)
	}
	if len(m.Tracks) != len(made) || len(m.Errors) != 0 {
		t.Fatalf("tracks %d errors %+v", len(m.Tracks), m.Errors)
	}
	for _, tr := range m.Tracks {
		codec := made[filepath.Base(tr.Path)]
		if tr.Codec != codec || tr.Album != "Tone Album" || tr.Year != 2020 || tr.DurationMS < 900 || tr.DurationMS > 1100 || tr.SampleRate == 0 {
			t.Errorf("%s: %+v", tr.Path, tr)
		}
		if codec != "mp3" && !reflect.DeepEqual(tr.Artists, []string{"Tone Artist", "Second"}) {
			t.Errorf("%s artists %v", tr.Path, tr.Artists)
		}
		if lossless := codec == "flac" || codec == "alac" || codec == "pcm"; tr.Lossless != lossless {
			t.Errorf("%s lossless %v", tr.Path, tr.Lossless)
		}
	}
	if _, e := os.Stat(filepath.Join(exchange, "demo.json")); e != nil {
		t.Fatal(e)
	}
	// Unsupported audio is reported, not imported.
	if e := os.WriteFile(filepath.Join(dir, "08 Fake.flac"), []byte("not audio"), 0600); e != nil {
		t.Fatal(e)
	}
	m, e = Scan(context.Background(), ScanOptions{Marker: testMarker(t, root), LibraryID: "demo", Root: root, Exchange: exchange, FFprobe: ffprobe, FFmpeg: ffmpeg, Kind: "music", Primary: true})
	if e != nil || len(m.Errors) != 1 || len(m.Tracks) != len(made) {
		t.Fatalf("%v %+v", e, m.Errors)
	}
}
