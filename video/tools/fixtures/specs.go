package main

import "github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"

// This file declares the whole fixture library as data. plan.go turns these
// tables into both the files to generate and the manifest, so the two cannot
// drift. Paths in specs are relative to their folder (movie dir, series dir,
// channel dir) unless stated.

// Library root names.
const (
	moviesRoot  = "movies"
	showsRoot   = "shows"
	youtubeRoot = "youtube"
)

// fileSpec is one media file to encode.
type fileSpec struct {
	Rel  string
	Clip clip
}

// verSpec is one version of a movie or episode; several Files are parts.
type verSpec struct {
	Label, Edition string
	Files          []fileSpec
}

// imgSpec is one image file to generate.
type imgSpec struct {
	Name string
	Kind string
	W, H int
}

// extSub is an external subtitle named after the movie/episode file.
type extSub struct {
	Suffix string // e.g. ".en.forced.srt"
	Lang   string
	Forced bool
	SDH    bool
}

type extraSpec struct {
	Rel, Kind, Title string
	Clip             clip
}

type movieSpec struct {
	Dir      string // "" = loose file in the library root
	Title    string
	Orig     string
	Year     int
	IDs      map[string]string
	Versions []verSpec
	Extras   []extraSpec
	Subs     []extSub
	Images   []imgSpec
	NFO      string // NFO file name, "" for none
	NFOData  *manifest.MovieNFO
	NFOURL   string // a URL-only NFO when NFOData is nil
}

type epSpec struct {
	Season   int
	Numbers  []int
	Absolute int
	Title    string
	Titles   []string
	AirDate  string
	Versions []verSpec // Rel is relative to the series folder
	NFO      bool
	Thumb    bool
}

type seasonSpec struct {
	Number int
	Dir    string
	Images []imgSpec // relative to the series folder
}

type showSpec struct {
	Dir       string
	Title     string
	Year      int
	IDs       map[string]string
	Numbering string
	NFOData   *manifest.ShowNFO
	Images    []imgSpec
	Seasons   []seasonSpec
	Episodes  []epSpec
}

type ytVideoSpec struct {
	Subdir string
	Date   string // YYYYMMDD
	Title  string
	ID     string
	Info   bool
	Thumb  string // "jpg", "webp" or ""
	VTT    bool
	Dur    float64
}

type channelSpec struct {
	Dir, Name, ID string
	ChannelInfo   bool
	Images        []imgSpec
	Videos        []ytVideoSpec
}

// extraFile is a file with no item of its own: junk to ignore or a problem to
// report. Set Clip for a real media file, otherwise Bytes is written verbatim.
type extraFile struct {
	Rel        string // relative to the library root
	Clip       *clip
	Bytes      []byte
	Ignore     string // why a scan must ignore it
	IgnorePath string // ignore this (parent) path instead of Rel
	Problem    string // problem code
	Why        string // why it is a problem
}

// codecSpec is a stand-alone clip under codecs/ (not part of a library).
type codecSpec struct {
	Rel  string
	Clip clip
}

func poster() imgSpec { return imgSpec{"poster.jpg", manifest.ArtPoster, 600, 900} }
func fanart() imgSpec { return imgSpec{"fanart.jpg", manifest.ArtFanart, 1280, 720} }

func one(rel string, c clip) []verSpec { return []verSpec{{Files: []fileSpec{{rel, c}}}} }

var junkMKV = []byte("ds-store-or-apple-double-junk\x00\x05\x16\x07")

var movieSpecs = []movieSpec{
	{
		Dir: "Big Buck Bunny (2008)", Title: "Big Buck Bunny", Orig: "Big Buck Bunny", Year: 2008,
		IDs: map[string]string{"imdb": "tt1254207", "tmdb": "10378"},
		Versions: one("Big Buck Bunny (2008).mp4", clip{Video: "h264-high", Dur: 4, Tags: map[string]string{
			"title": "Big Buck Bunny", "date": "2008", "comment": "Fixture clip"}}),
		Subs: []extSub{
			{Suffix: ".en.srt", Lang: "en"},
			{Suffix: ".en.forced.srt", Lang: "en", Forced: true},
			{Suffix: ".es.sdh.srt", Lang: "es", SDH: true},
			{Suffix: ".pt-BR.ass", Lang: "pt-BR"},
		},
		Images: []imgSpec{poster(), fanart()},
		NFO:    "movie.nfo",
		NFOData: &manifest.MovieNFO{
			Plot:    "A large and lovable rabbit deals with three tiny bullies, led by a flying squirrel, who are determined to squelch his happiness.",
			Tagline: "Open source, open heart.", Genres: []string{"Animation", "Comedy", "Short"}, Studio: "Blender Foundation",
			Director: "Sacha Goedegebure", MPAA: "G", Rating: 6.5, RuntimeMin: 10,
			Actors: []manifest.Actor{{Name: "Big Buck", Role: "Bunny"}, {Name: "Frank Squirrel", Role: "Flying Squirrel"}},
		},
	},
	{
		Dir: "Film (2010)", Title: "Film", Year: 2010,
		Versions: []verSpec{
			{Label: "1080p", Files: []fileSpec{{"Film (2010) - 1080p.mkv", clip{W: 1280, H: 720}}}},
			{Label: "4K", Files: []fileSpec{{"Film (2010) - 4K.mkv", clip{Video: "hevc10", W: 3840, H: 2160, Dur: 1}}}},
			{Edition: "Director's Cut", Files: []fileSpec{{"Film (2010) {edition-Director's Cut}.mkv", clip{Dur: 2}}}},
		},
	},
	{
		Dir: "Long Movie (2005)", Title: "Long Movie", Year: 2005,
		Versions: []verSpec{{Files: []fileSpec{
			{"Long Movie (2005) - part1.mkv", clip{Dur: 2}},
			{"Long Movie (2005) - part2.mkv", clip{Dur: 2}},
		}}},
	},
	{
		Dir: "Old Epic (1998)", Title: "Old Epic", Year: 1998,
		Versions: []verSpec{{Files: []fileSpec{
			{"Old Epic (1998) cd1.mkv", clip{Dur: 2}},
			{"Old Epic (1998) cd2.mkv", clip{Dur: 2}},
		}}},
	},
	{
		Dir: "Extra Rich (2012)", Title: "Extra Rich", Year: 2012,
		Versions: one("Extra Rich (2012).mkv", clip{}),
		Extras: []extraSpec{
			{Rel: "Extra Rich (2012)-trailer.mp4", Kind: manifest.ExtraTrailer, Clip: clip{Dur: 2}},
			{Rel: "Trailers/Official Teaser.mp4", Kind: manifest.ExtraTrailer, Title: "Official Teaser", Clip: clip{Dur: 2}},
			{Rel: "Behind The Scenes/Making Of.mkv", Kind: manifest.ExtraBehindTheScenes, Title: "Making Of", Clip: clip{Dur: 2}},
			{Rel: "Extras/Deleted Scene.mkv", Kind: manifest.ExtraGeneric, Title: "Deleted Scene", Clip: clip{Dur: 2}},
		},
	},
	{Title: "The Matrix", Year: 1999, Versions: one("The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv", clip{Dur: 2})},
	{Dir: "1917 (2019)", Title: "1917", Year: 2019, Versions: one("1917 (2019).mkv", clip{Dur: 2})},
	{
		Dir: "Heat (1995) [imdbid-tt0113277]", Title: "Heat", Year: 1995, IDs: map[string]string{"imdb": "tt0113277"},
		Versions: one("Heat (1995).mkv", clip{Dur: 2}),
	},
	{
		Dir: "Url Only (2015)", Title: "Url Only", Year: 2015, IDs: map[string]string{"tmdb": "12345"},
		Versions: one("Url Only (2015).mp4", clip{Dur: 2}),
		NFO:      "movie.nfo", NFOURL: "https://www.themoviedb.org/movie/12345-url-only",
	},
	{Dir: "Amélie (2001)", Title: "Amélie", Year: 2001, Versions: one("Amélie (2001).mkv", clip{Dur: 2, Audio: []aud{{Lang: "fra"}}})},
	{Dir: "千と千尋の神隠し (2001)", Title: "千と千尋の神隠し", Year: 2001, Versions: one("千と千尋の神隠し (2001).mkv", clip{Dur: 2, Audio: []aud{{Lang: "jpn"}}})},
	// Playback: an MKV that cannot play directly anywhere, with 5.1 AC-3
	// (copied or converted depending on the client), a second audio track,
	// embedded text subtitles of two formats and an external SubRip file. It
	// lasts long enough for more than one HLS segment.
	{
		Dir: "Surround Sound (2016)", Title: "Surround Sound", Year: 2016,
		Versions: one("Surround Sound (2016).mkv", clip{Dur: 14,
			Audio: []aud{{Codec: "ac3", Lang: "eng", Title: "English 5.1", Default: true}, {Codec: "aac", Lang: "fra", Title: "Francais"}},
			Subs:  []sub{{Codec: "subrip", Lang: "eng", Default: true}, {Codec: "ass", Lang: "jpn", Title: "Signs"}}}),
		Subs: []extSub{{Suffix: ".en.srt", Lang: "en"}},
	},
	// Playback: HEVC in MP4 tagged hvc1 with stereo AAC plays directly on a
	// client that accepts HEVC, and is transcoded to H.264 for one that
	// does not.
	{Dir: "HEVC Direct (2018)", Title: "HEVC Direct", Year: 2018, Versions: one("HEVC Direct (2018).mp4", clip{Video: "hevc", Dur: 4})},
}

func ptr[T any](v T) *T { return &v }

var movieJunk = []extraFile{
	{Rel: "@eaDir/Big Buck Bunny (2008).mp4/SYNOPHOTO_THUMB_M.jpg", Bytes: junkMKV, Ignore: "Synology @eaDir thumbnail cache", IgnorePath: "@eaDir"},
	{Rel: "Big Buck Bunny (2008)/.DS_Store", Bytes: []byte("\x00\x00\x00\x01Bud1"), Ignore: "macOS Finder metadata"},
	{Rel: "Big Buck Bunny (2008)/._Big Buck Bunny (2008).mp4", Bytes: []byte("\x00\x05\x16\x07\x00\x02\x00\x00Mac OS X"), Ignore: "AppleDouble resource fork"},
	{Rel: "Thumbs.db", Bytes: junkMKV, Ignore: "Windows thumbnail cache"},
	{Rel: "Film (2010)/Sample/sample.mkv", Clip: ptr(clip{Dur: 1}), Ignore: "sample file, not a movie version"},
	{Rel: "Ignored Folder/.ignore", Bytes: nil, Ignore: "folder opted out with a .ignore file", IgnorePath: "Ignored Folder"},
	{Rel: "Ignored Folder/Should Not Appear (2000).mkv", Clip: ptr(clip{Dur: 1}), Ignore: "inside a folder with .ignore", IgnorePath: "Ignored Folder"},
	{Rel: "Corrupt Text (2001)/Corrupt Text (2001).mkv", Bytes: []byte("this is plain text pretending to be a Matroska file\n"), Problem: "corrupt", Why: "text file named .mkv; probe fails"},
	{Rel: "Zero Bytes (2002)/Zero Bytes (2002).mkv", Bytes: nil, Problem: "empty", Why: "0-byte media file"},
	{Rel: "Truncated (2003)/Truncated (2003).mp4", Clip: ptr(clip{NoFaststart: true, Truncate: true}), Problem: "truncated", Why: "MP4 cut short; moov atom is missing"},
}

func season(n int, dir string) seasonSpec {
	return seasonSpec{Number: n, Dir: dir}
}

func epVersions(rel string, c clip) []verSpec { return one(rel, c) }

var showSpecs = []showSpec{
	{
		Dir: "Test Show", Title: "Test Show", Year: 2019, IDs: map[string]string{"tvdb": "900001"}, Numbering: manifest.NumberingSxxExx,
		NFOData: &manifest.ShowNFO{Plot: "A show about testing.", Genres: []string{"Drama", "Comedy"}, Studio: "Fixture TV", Premiered: "2019-03-01", Status: "Continuing"},
		Images:  []imgSpec{poster(), fanart()},
		Seasons: []seasonSpec{
			{1, "Season 01", []imgSpec{{"season01-poster.jpg", manifest.ArtSeasonPoster, 400, 600}}},
			{2, "Season 02", []imgSpec{{"season02-poster.jpg", manifest.ArtSeasonPoster, 400, 600}}},
			{0, "Specials", []imgSpec{{"season-specials-poster.jpg", manifest.ArtSeasonPoster, 400, 600}}},
		},
		Episodes: []epSpec{
			{Season: 1, Numbers: []int{1}, Title: "Pilot", AirDate: "2019-03-01", NFO: true, Thumb: true,
				Versions: epVersions("Season 01/Test Show - S01E01 - Pilot.mkv", clip{Dur: 2})},
			{Season: 1, Numbers: []int{2}, Title: "The Second", AirDate: "2019-03-08", NFO: true, Thumb: true,
				Versions: epVersions("Season 01/Test Show - S01E02 - The Second.mkv", clip{Dur: 2})},
			{Season: 1, Numbers: []int{3, 4}, Title: "Double Trouble", Titles: []string{"Double Trouble (1)", "Double Trouble (2)"}, AirDate: "2019-03-15", NFO: true, Thumb: true,
				Versions: epVersions("Season 01/Test Show - S01E03-E04 - Double Trouble.mkv", clip{Dur: 2})},
			{Season: 2, Numbers: []int{1}, Title: "Return",
				Versions: epVersions("Season 02/Test Show - S02E01 - Return.mkv", clip{Dur: 2})},
			{Season: 2, Numbers: []int{2}, Title: "Choices", Versions: []verSpec{
				{Label: "1080p", Files: []fileSpec{{"Season 02/Test Show - S02E02 - Choices - 1080p.mkv", clip{W: 1280, H: 720, Dur: 2}}}},
				{Label: "720p", Files: []fileSpec{{"Season 02/Test Show - S02E02 - Choices - 720p.mkv", clip{W: 640, H: 360, Dur: 2}}}},
			}},
			{Season: 0, Numbers: []int{1}, Title: "Behind the Scenes",
				Versions: epVersions("Specials/Test Show - S00E01 - Behind the Scenes.mkv", clip{Dur: 2})},
		},
	},
	{
		Dir: "Old Style Show", Title: "Old Style Show", Numbering: manifest.NumberingNxN,
		Seasons: []seasonSpec{season(1, "Season 1")},
		Episodes: []epSpec{
			{Season: 1, Numbers: []int{1}, Title: "Start", Versions: epVersions("Season 1/Old Style Show - 1x01 - Start.mp4", clip{Dur: 2})},
			{Season: 1, Numbers: []int{2}, Title: "Middle", Versions: epVersions("Season 1/Old Style Show - 1x02 - Middle.mp4", clip{Dur: 2})},
		},
	},
	{
		Dir: "Flat Show", Title: "Flat Show", Numbering: manifest.NumberingSxxExx,
		Episodes: []epSpec{
			{Season: 1, Numbers: []int{1}, Versions: epVersions("Flat Show S01E01.mkv", clip{Dur: 2})},
			{Season: 1, Numbers: []int{2}, Versions: epVersions("Flat Show S01E02.mkv", clip{Dur: 2})},
		},
	},
	{
		Dir: "Daily Show", Title: "Daily Show", Numbering: manifest.NumberingDate,
		Episodes: []epSpec{
			{AirDate: "2023-01-15", Versions: epVersions("Daily Show - 2023-01-15.mkv", clip{Dur: 2})},
			{AirDate: "2023-01-16", Versions: epVersions("Daily Show - 2023-01-16.mkv", clip{Dur: 2})},
		},
	},
	{
		Dir: "Anime Show", Title: "Anime Show", Numbering: manifest.NumberingAbsolute,
		Episodes: []epSpec{
			{Absolute: 12, Versions: epVersions("[Group] Anime Show - 012 [1080p][ABCD1234].mkv", clip{Dur: 2, Audio: []aud{{Lang: "jpn"}}})},
			{Absolute: 13, Versions: epVersions("[Group] Anime Show - 013 [1080p][EF012345].mkv", clip{Dur: 2, Audio: []aud{{Lang: "jpn"}}})},
		},
	},
	{
		Dir: "Year Show (2015) [tvdbid-123456]", Title: "Year Show", Year: 2015, IDs: map[string]string{"tvdb": "123456"}, Numbering: manifest.NumberingSxxExx,
		Seasons:  []seasonSpec{season(1, "Season 01")},
		Episodes: []epSpec{{Season: 1, Numbers: []int{1}, Versions: epVersions("Season 01/Year Show (2015) - S01E01.mkv", clip{Dur: 2})}},
	},
	{
		Dir: "Messy Show", Title: "Messy Show", Numbering: manifest.NumberingSxxExx,
		Seasons:  []seasonSpec{season(1, "Season 1")},
		Episodes: []epSpec{{Season: 1, Numbers: []int{1}, Versions: epVersions("Season 1/Messy Show - S01E01.mkv", clip{Dur: 2})}},
	},
	{
		Dir: "UK Show", Title: "UK Show", Numbering: manifest.NumberingSxxExx,
		Seasons: []seasonSpec{season(1, "Series 1"), season(2, "Series 2")},
		Episodes: []epSpec{
			{Season: 1, Numbers: []int{1}, Versions: epVersions("Series 1/UK Show - S01E01.mkv", clip{Dur: 2})},
			{Season: 2, Numbers: []int{1}, Versions: epVersions("Series 2/UK Show - S02E01.mkv", clip{Dur: 2})},
		},
	},
	// Progress and next up: consecutive episodes long enough that a position
	// past the first 30 seconds and before the last 10% exists (shorter items
	// never get a resume position), each several HLS segments long.
	{
		Dir: "Progress Show", Title: "Progress Show", Numbering: manifest.NumberingSxxExx,
		Seasons: []seasonSpec{season(1, "Season 01")},
		Episodes: []epSpec{
			{Season: 1, Numbers: []int{1}, Title: "Start", Versions: epVersions("Season 01/Progress Show - S01E01 - Start.mp4", clip{Dur: progressDur})},
			{Season: 1, Numbers: []int{2}, Title: "Middle", Versions: epVersions("Season 01/Progress Show - S01E02 - Middle.mp4", clip{Dur: progressDur})},
			{Season: 1, Numbers: []int{3}, Title: "End", Versions: epVersions("Season 01/Progress Show - S01E03 - End.mp4", clip{Dur: progressDur})},
		},
	},
}

// progressDur is the length of the Progress Show episodes in seconds.
const progressDur = 45

var showJunk = []extraFile{
	{Rel: "Messy Show/Season 1/clip.mkv", Clip: ptr(clip{Dur: 1}), Problem: "unparsed_episode", Why: "no episode number in the name; ambiguous in a Season 1 folder"},
	{Rel: "Messy Show/Season 1/final cut v2.mkv", Clip: ptr(clip{Dur: 1}), Problem: "unparsed_episode", Why: "no episode number in the name; ambiguous in a Season 1 folder"},
	{Rel: "Test Show/.DS_Store", Bytes: []byte("\x00\x00\x00\x01Bud1"), Ignore: "macOS Finder metadata"},
}

const (
	chanID1 = "UCabcdefghijklmnopqrstuv"
	chanID2 = "UC0123456789ABCDEFGHIJ_-"
)

var channelSpecs = []channelSpec{
	{
		Dir: "Fixture Channel [" + chanID1 + "]", Name: "Fixture Channel", ID: chanID1, ChannelInfo: true,
		Images: []imgSpec{{"poster.jpg", manifest.ArtChannelPoster, 800, 800}},
		Videos: []ytVideoSpec{
			{Date: "20230115", Title: "First Video Title", ID: "abcdefghijk", Info: true, Thumb: "jpg", VTT: true, Dur: 3},
			{Date: "20230220", Title: "Second Video", ID: "lmnopqrstuv", Info: true, Thumb: "webp", VTT: true, Dur: 2},
			{Date: "20230301", Title: "Third Video With No Info", ID: "wxyzABCDEFG", Thumb: "jpg", Dur: 2},
		},
	},
	{
		Dir: "Second Channel [" + chanID2 + "]", Name: "Second Channel", ID: chanID2, ChannelInfo: true,
		Images: []imgSpec{{"Second Channel [" + chanID2 + "].jpg", manifest.ArtChannelPoster, 800, 800}},
		Videos: []ytVideoSpec{
			{Subdir: "2022", Date: "20221231", Title: "Year In Review", ID: "Hh1_-2Ii3Jj", Info: true, Thumb: "jpg", VTT: true, Dur: 2},
			{Subdir: "2023", Date: "20230704", Title: "Summer Special: Part 1", ID: "k9Zx_4Qw-Lp", Info: true, Thumb: "webp", Dur: 2},
		},
	},
	{
		Dir: "Plain Channel", Name: "Plain Channel",
		Videos: []ytVideoSpec{{Date: "20240105", Title: "Some Video", ID: "Zz9Yy8Xx7Ww", Info: true, Thumb: "jpg", Dur: 2}},
	},
}

var codecSpecs = []codecSpec{
	{"h264_main.mp4", clip{}},
	{"h264_high.mkv", clip{Video: "h264-high"}},
	{"h264_720p.mp4", clip{W: 1280, H: 720, Dur: 2}},
	{"hevc_8bit.mp4", clip{Video: "hevc"}},
	{"hevc_10bit.mp4", clip{Video: "hevc10"}},
	{"h264_interlaced.mkv", clip{Video: "h264-interlaced", W: 640, H: 360}},
	// About 20 Mb/s: above a client's video bit rate cap, so it is
	// transcoded even for a client that plays HEVC.
	{"hevc_high_bitrate.mp4", clip{Video: "hevc-hbr", W: 1920, H: 1080, Dur: 2}},
	{"hevc_hdr10.mp4", clip{Video: "hdr10", W: 640, H: 360}},
	{"hevc_hdr10_4k.mkv", clip{Video: "hdr10", W: 3840, H: 2160, Dur: 1}},
	{"hevc_hlg.mp4", clip{Video: "hlg", W: 640, H: 360}},
	{"dolby_vision_p8.mp4", clip{Video: "dv8"}},
	{"av1.mp4", clip{Video: "av1"}},
	{"vp9.webm", clip{Video: "vp9", Audio: []aud{{Codec: "opus"}}}},
	{"mpeg4_xvid.avi", clip{Video: "mpeg4", Audio: []aud{{Codec: "mp3"}}}},
	{"mpeg2.ts", clip{Video: "mpeg2", Audio: []aud{{Codec: "ac3"}}}},
	{"mp4_faststart.mp4", clip{}},
	{"mp4_no_faststart.mp4", clip{NoFaststart: true}},

	{"audio_aac_stereo.mp4", clip{W: 160, H: 90, Dur: 2}},
	{"audio_aac_51.mp4", clip{W: 160, H: 90, Dur: 2, Audio: []aud{{Codec: "aac51"}}}},
	{"audio_ac3_51.mkv", clip{W: 160, H: 90, Dur: 2, Audio: []aud{{Codec: "ac3"}}}},
	{"audio_eac3_51.mkv", clip{W: 160, H: 90, Dur: 2, Audio: []aud{{Codec: "eac3"}}}},
	{"audio_dts_51.mkv", clip{W: 160, H: 90, Dur: 2, Audio: []aud{{Codec: "dts"}}}},
	{"audio_truehd_51.mkv", clip{W: 160, H: 90, Dur: 2, Audio: []aud{{Codec: "truehd"}}}},
	{"audio_flac.mkv", clip{W: 160, H: 90, Dur: 2, Audio: []aud{{Codec: "flac"}}}},
	{"audio_opus.mkv", clip{W: 160, H: 90, Dur: 2, Audio: []aud{{Codec: "opus"}}}},
	{"audio_eng_jpn.mkv", clip{Audio: []aud{{Codec: "ac3", Lang: "eng", Default: true, Title: "English 5.1"}, {Codec: "aac", Lang: "jpn", Title: "Japanese"}}}},
	{"audio_eng_jpn.mp4", clip{Audio: []aud{{Lang: "eng"}, {Lang: "jpn", Default: true}}}},
	{"audio_commentary.mkv", clip{Audio: []aud{{Codec: "eac3", Default: true}, {Codec: "aac", Title: "Director's Commentary", Commentary: true}}}},

	{"subs_embedded_srt_ass.mkv", clip{Subs: []sub{
		{Codec: "subrip", Lang: "eng", Default: true}, {Codec: "subrip", Lang: "eng", Forced: true, Title: "Forced"},
		{Codec: "ass", Lang: "jpn", Title: "Signs"}, {Codec: "subrip", Lang: "spa", SDH: true, Title: "SDH"}}}},
	{"subs_mov_text.mp4", clip{Subs: []sub{{Codec: "mov_text", Lang: "eng", Default: true}, {Codec: "mov_text", Lang: "spa"}}}},
	{"subs_dvdsub_bitmap.mkv", clip{Subs: []sub{{Codec: "dvd_subtitle", Lang: "eng"}}}},

	{"chapters.mkv", clip{Dur: 6, Chapters: []string{"Opening", "Middle", "End"}}},
	{"chapters.mp4", clip{Dur: 6, Chapters: []string{"Opening", "Middle", "End"}}},
	{"cover_attached_pic.mp4", clip{Cover: "attached_pic"}},
	{"cover_attachment.mkv", clip{Cover: "attachment"}},
	{"tags.mp4", clip{Tags: map[string]string{
		"title": "Tagged Episode", "date": "2021-05-04", "show": "Tag Show", "season_number": "1", "episode_sort": "3",
		"episode_id": "S01E03", "network": "Fixture TV", "genre": "Drama", "comment": "A container tag fixture"}}},
}
