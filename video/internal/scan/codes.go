package scan

// Scan report codes of the video kinds, besides the framework's
// (scanfw.Code*). They are stable: clients and tests match on them.
const (
	// CodeUnparsedEpisode: a video in a shows library has no episode
	// number the scanner could read; it was not added.
	CodeUnparsedEpisode = "unparsed_episode"
	// CodeAmbiguousEpisode: an episode number was read with low
	// confidence (a bare number, "Episode 5" without a season).
	CodeAmbiguousEpisode = "ambiguous_episode"
	// CodeSpecialEpisode: an OVA, OAD, SP, NCOP, ... was filed under
	// season 0 (Specials). Info.
	CodeSpecialEpisode = "special_episode"
	// CodeDuplicateEpisode: two files claim the same episode of one series;
	// they were kept as two versions of it. Info; the message names the
	// other file.
	CodeDuplicateEpisode = "duplicate_episode"
	// CodeDateEpisodes: date-based episodes were put in a season per year,
	// numbered by air date.
	CodeDateEpisodes = "date_based_episodes"
	// CodeAbsoluteEpisodes: absolute-numbered episodes were put in season 1
	// (or their season folder) with the absolute number as index.
	CodeAbsoluteEpisodes = "absolute_episodes"
	// CodeDuplicateSeries: two series folders resolve to the same title and
	// year; both were kept as separate series.
	CodeDuplicateSeries = "duplicate_series"
	// CodeNestedSeries: a folder inside a series looks like a series of its
	// own (tvshow.nfo, or season folders and episodes of another name); it
	// was classified as its own series, keyed by its path. Warning.
	CodeNestedSeries = "nested_series"
	// CodeLooseSeasonFolder: a season folder sits directly in the root of a
	// shows library, with no series folder around it; nothing was added.
	CodeLooseSeasonFolder = "loose_season_folder"
	// CodeOrphanExtra: an extra (by suffix, "X-trailer.mkv", or in an
	// extras folder) has no movie to belong to; it was not added.
	CodeOrphanExtra = "orphan_extra"
	// CodeUnexpectedVideo: a video inside a Subs/Sub/Subtitles folder; it
	// was not added.
	CodeUnexpectedVideo = "unexpected_video"
	// CodeProbeTooLarge: the worker's probe answer was over the library's
	// size cap; only its format-level fields were stored.
	CodeProbeTooLarge = "probe_too_large"
	// CodeKeyframesFailed: the keyframe index of the file's video could not
	// be built or stored. The file is playable; its first HLS play session
	// builds the index (and may wait for it).
	CodeKeyframesFailed = "keyframes_failed"
	// CodeNFOInvalid: an NFO file could not be used.
	CodeNFOInvalid = "nfo_invalid"
	// CodeNFOWarning: an NFO file was used but had problems.
	CodeNFOWarning = "nfo_warning"
	// CodeInfoJSONInvalid: a yt-dlp .info.json file could not be used.
	CodeInfoJSONInvalid = "infojson_invalid"
	// CodeLooseFile: a video sits where the library kind expects folders
	// (the root of a shows or YouTube library); it was not added.
	CodeLooseFile = "loose_file"
	// CodeArtworkFailed: the worker could not make an image from a source,
	// or what it returned was not acceptable; nothing was written.
	CodeArtworkFailed = "artwork_failed"
)
