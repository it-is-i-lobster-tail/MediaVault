package naming

import "strings"

// FileClass says what a file is by its extension.
type FileClass string

// File classes. The empty class means the scanner has no use for the file.
const (
	ClassUnknown  FileClass = ""
	ClassVideo    FileClass = "video"
	ClassSubtitle FileClass = "subtitle"
	ClassImage    FileClass = "image"
	ClassNFO      FileClass = "nfo"
	ClassInfoJSON FileClass = "info_json"
)

// Marker file names. A folder holding either is skipped with everything below
// it; .nomedia is the Android/Kodi convention, .ignore the MediaVault one.
const (
	MarkerIgnore  = ".ignore"
	MarkerNoMedia = ".nomedia"
)

var extClass = map[string]FileClass{
	"mkv": ClassVideo, "mp4": ClassVideo, "m4v": ClassVideo, "mov": ClassVideo,
	"avi": ClassVideo, "webm": ClassVideo, "ts": ClassVideo, "m2ts": ClassVideo,
	"mts": ClassVideo, "mpg": ClassVideo, "mpeg": ClassVideo, "mpe": ClassVideo,
	"wmv": ClassVideo, "flv": ClassVideo, "ogv": ClassVideo, "ogm": ClassVideo,
	"vob": ClassVideo, "3gp": ClassVideo, "divx": ClassVideo, "m2v": ClassVideo,
	"asf": ClassVideo,
	"srt": ClassSubtitle, "ass": ClassSubtitle, "ssa": ClassSubtitle,
	"vtt": ClassSubtitle, "sub": ClassSubtitle, "idx": ClassSubtitle,
	"sup": ClassSubtitle, "smi": ClassSubtitle,
	"jpg": ClassImage, "jpeg": ClassImage, "png": ClassImage, "webp": ClassImage,
	"gif": ClassImage, "bmp": ClassImage, "tbn": ClassImage, "avif": ClassImage,
	"nfo":       ClassNFO,
	"info.json": ClassInfoJSON,
}

// SplitExt splits a file name into base and lower-cased extension without the
// dot. The yt-dlp double extension ".info.json" is kept whole.
//
//	SplitExt("Movie (2010).MKV")        -> "Movie (2010)", "mkv"
//	SplitExt("Title [id].info.json")    -> "Title [id]", "info.json"
//	SplitExt("README")                  -> "README", ""
func SplitExt(name string) (base, ext string) {
	name = lastElem(name)
	const ij = ".info.json"
	if len(name) > len(ij) && strings.EqualFold(name[len(name)-len(ij):], ij) {
		return name[:len(name)-len(ij)], "info.json"
	}
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return name, ""
	}
	return name[:i], lowerASCII(name[i+1:])
}

// Classify returns the class of a file by its extension.
//
//	Classify("Movie.mkv")            -> ClassVideo
//	Classify("Movie.en.srt")         -> ClassSubtitle
//	Classify("Title [id].info.json") -> ClassInfoJSON
//	Classify("notes.json")           -> ClassUnknown
func Classify(name string) FileClass {
	_, ext := SplitExt(name)
	return extClass[ext]
}

// stripKnownExt removes the extension only when it is one the scanner knows,
// so dotted scene names without an extension keep their last word.
//
// A blank base (" .mkv") keeps the whole name, so a title can still be read
// from it.
func stripKnownExt(name string) string {
	base, ext := SplitExt(name)
	if extClass[ext] != ClassUnknown && strings.TrimSpace(base) != "" {
		return base
	}
	return lastElem(name)
}

// junkNames are folder or file names that NAS boxes and desktop systems leave
// behind; compared case-insensitively.
var junkNames = map[string]bool{
	"@eadir": true, "#recycle": true, "#snapshot": true, "@recycle": true,
	"@recently-snapshot": true, "@synoresource": true, "lost+found": true,
	"$recycle.bin": true, "system volume information": true,
	"thumbs.db": true, "desktop.ini": true, "recycler": true,
}

// IsIgnoredName reports whether one path element (file or folder) is never
// media: hidden names (including macOS "._" resource forks and .DS_Store),
// NAS and OS junk such as "@eaDir", "#recycle", "$RECYCLE.BIN", "lost+found"
// and "System Volume Information", and sample files.
//
//	IsIgnoredName(".DS_Store")              -> true
//	IsIgnoredName("@eaDir")                 -> true
//	IsIgnoredName("movie-sample.mkv")       -> true
//	IsIgnoredName("The Matrix (1999).mkv")  -> false
func IsIgnoredName(elem string) bool {
	elem = lastElem(elem)
	if elem == "" || elem[0] == '.' {
		return elem != ""
	}
	if junkNames[lowerASCII(elem)] {
		return true
	}
	return IsSample(elem)
}

// IsIgnoredPath reports whether any element of a relative path is ignored.
func IsIgnoredPath(rel string) bool {
	for n, e := range strings.Split(rel, "/") {
		if n > 64 {
			break
		}
		if e != "" && IsIgnoredName(e) {
			return true
		}
	}
	return false
}

// IsSample reports whether "sample" appears as its own word in a name, as in
// "movie-sample.mkv", "Sample/clip.mkv" or "movie.SAMPLE.mkv", but not in
// "Samples" or "Sampler". Checking the file size is the caller's job.
func IsSample(name string) bool {
	for _, w := range normWords(stripKnownExt(name)) {
		if w == "sample" {
			return true
		}
	}
	return false
}
