package naming

import "strings"

// Subtitle is what an external subtitle file name says about the track.
type Subtitle struct {
	Language string // BCP 47 tag such as "en", "pt-BR", "zh-Hant"; "" when unknown
	Forced   bool
	SDH      bool // hearing impaired / closed captions
	Default  bool
	Title    string // remaining words, such as "Commentary"
}

// languages maps codes and names to a BCP 47 primary tag. Each line is the
// tag, then ISO 639-2/B and /T codes, then English and native names.
var languages = func() map[string]string {
	rows := []string{
		"en eng english",
		"es spa spanish español espanol castellano",
		"fr fre fra french français francais",
		"de ger deu german deutsch",
		"it ita italian italiano",
		"pt por portuguese português portugues",
		"ru rus russian русский",
		"ja jpn japanese 日本語",
		"zh chi zho chinese mandarin 中文",
		"ko kor korean 한국어",
		"ar ara arabic العربية",
		"hi hin hindi",
		"nl dut nld dutch nederlands flemish",
		"sv swe swedish svenska",
		"no nor norwegian norsk",
		"nb nob bokmal bokmål",
		"nn nno nynorsk",
		"da dan danish dansk",
		"fi fin finnish suomi",
		"pl pol polish polski",
		"tr tur turkish türkçe turkce",
		"cs cze ces czech čeština cestina",
		"el gre ell greek ελληνικά",
		"he heb iw hebrew עברית",
		"hu hun hungarian magyar",
		"ro rum ron romanian română romana",
		"th tha thai",
		"vi vie vietnamese",
		"id ind indonesian",
		"ms may msa malay",
		"uk ukr ukrainian українська",
		"bg bul bulgarian",
		"hr hrv croatian hrvatski",
		"sr srp serbian srpski",
		"sk slo slk slovak",
		"sl slv slovenian slovene",
		"et est estonian eesti",
		"lv lav latvian",
		"lt lit lithuanian",
		"fa per fas persian farsi",
		"bn ben bengali bangla",
		"ta tam tamil",
		"te tel telugu",
		"ur urd urdu",
		"ca cat catalan català",
		"eu baq eus basque euskara",
		"gl glg galician galego",
		"is ice isl icelandic íslenska",
		"fil filipino",
		"tl tgl tagalog",
		"sw swa swahili",
		"af afr afrikaans",
		"ml mal malayalam",
		"mr mar marathi",
		"kn kan kannada",
		"pa pan punjabi",
		"gu guj gujarati",
	}
	m := map[string]string{}
	for _, r := range rows {
		f := strings.Fields(r)
		for _, k := range f {
			m[k] = f[0]
		}
	}
	// Whole tags that release groups and subtitle sites use, and country
	// codes commonly misused as language codes. None of jp, gr, cz, dk, ua,
	// kr, cn and vn is an ISO 639-1 code, so reading them as the country's
	// language takes nothing away. "se" is officially Northern Sami, which
	// this table does not otherwise know; in file names it is almost always
	// Swedish, so with no better reading available it maps to sv.
	for k, v := range map[string]string{
		"pob": "pt-BR", "brazilian": "pt-BR", "ptbr": "pt-BR",
		"chs": "zh-Hans", "cht": "zh-Hant", "latino": "es-419",
		"jp": "ja", "gr": "el", "cz": "cs", "dk": "da", "ua": "uk", "kr": "ko",
		"cn": "zh", "vn": "vi", "se": "sv",
	} {
		m[k] = v
	}
	return m
}()

// NormalizeLanguage maps a language code or name to a BCP 47 tag.
//
//	NormalizeLanguage("eng")     -> "en", true
//	NormalizeLanguage("English") -> "en", true
//	NormalizeLanguage("pt_br")   -> "pt-BR", true
//	NormalizeLanguage("zh-hant") -> "zh-Hant", true
//	NormalizeLanguage("xx")      -> "", false
func NormalizeLanguage(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(clip(s)))
	if len(s) > 40 || s == "" {
		return "", false
	}
	if t, ok := languages[s]; ok {
		return t, true
	}
	parts := strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == '_' })
	if len(parts) < 2 || len(parts) > 3 {
		return "", false
	}
	primary, ok := languages[parts[0]]
	if !ok || strings.Contains(primary, "-") {
		return "", false
	}
	tag := primary
	for _, p := range parts[1:] {
		switch {
		case len(p) == 4 && allASCIIAlpha(p):
			tag += "-" + strings.ToUpper(p[:1]) + p[1:]
		case len(p) == 2 && allASCIIAlpha(p):
			tag += "-" + strings.ToUpper(p)
		case len(p) == 3 && allDigits(p):
			tag += "-" + p
		default:
			return "", false
		}
	}
	return tag, true
}

func allASCIIAlpha(s string) bool {
	for i := 0; i < len(s); i++ {
		if !isASCIIAlpha(s[i]) {
			return false
		}
	}
	return s != ""
}

// ParseSubtitleTags reads the dot-separated tags between a video's base name
// and a subtitle's extension.
//
//	ParseSubtitleTags("eng.forced")     -> {Language: "en", Forced: true}
//	ParseSubtitleTags("pt-BR.sdh")      -> {Language: "pt-BR", SDH: true}
//	ParseSubtitleTags("default.en")     -> {Language: "en", Default: true}
//	ParseSubtitleTags("en.hi")          -> {Language: "en", SDH: true}
//	ParseSubtitleTags("hi")             -> {Language: "hi"} (Hindi)
//	ParseSubtitleTags("en.Commentary")  -> {Language: "en", Title: "Commentary"}
//
// "hi" next to another language means hearing impaired, whichever comes
// first ("en.hi", "hi.en"); "hi" alone is Hindi, and "hi.hi" is Hindi for
// the hearing impaired. Only the first language counts; later
// language-like words join the title.
func ParseSubtitleTags(tags string) Subtitle {
	var sub Subtitle
	var title []string
	pendingHi := false // a "hi" seen before any language
	for n, t := range strings.FieldsFunc(clip(tags), func(r rune) bool { return r == '.' || r == ' ' }) {
		if n > 16 {
			break
		}
		lt := lowerASCII(strings.Trim(t, "[]()"))
		switch {
		case lt == "forced" || lt == "foreign":
			sub.Forced = true
		case lt == "sdh" || lt == "cc" || (lt == "hi" && sub.Language != ""):
			sub.SDH = true
		case lt == "hi" && pendingHi:
			sub.Language, sub.SDH = "hi", true
		case lt == "hi":
			pendingHi = true
		case lt == "default":
			sub.Default = true
		default:
			if sub.Language == "" {
				if tag, ok := NormalizeLanguage(lt); ok {
					sub.Language = tag
					continue
				}
			}
			title = append(title, t)
		}
	}
	if pendingHi {
		if sub.Language == "" {
			sub.Language = "hi"
		} else {
			sub.SDH = true
		}
	}
	sub.Title = strings.Join(title, " ")
	return sub
}

// ParseSubtitle reports whether candidate is a subtitle for the video whose
// base name (without extension) is videoBase, and parses its tags. The
// candidate must have a subtitle extension and be named videoBase or
// videoBase followed by ".tags"; the base comparison ignores case.
//
//	ParseSubtitle("Movie (2010)", "Movie (2010).en.forced.srt") -> {Language: "en", Forced: true}, true
//	ParseSubtitle("Movie (2010)", "Movie (2010).srt")           -> {}, true
//	ParseSubtitle("Movie (2010)", "Other.en.srt")               -> {}, false
//
// Dotted names are ambiguous: "Movie.2.en.srt" matches both "Movie" and
// "Movie.2". ParseSubtitle sees one video at a time and accepts both; a
// scanner with several videos in the folder must use MatchSubtitle and give
// the subtitle to the video with the strongest (longest) match.
func ParseSubtitle(videoBase, candidate string) (Subtitle, bool) {
	sub, _, ok := MatchSubtitle(videoBase, candidate)
	return sub, ok
}

// MatchSubtitle is ParseSubtitle with a match strength: the number of bytes
// of the candidate's name that the video base accounts for, 0 when it does
// not match. Of several videos that match one subtitle, the one with the
// greatest strength owns it: "Movie.2.en.srt" goes to "Movie.2" (strength
// 7) rather than "Movie" (strength 5). Equal strengths cannot occur for two
// different bases.
func MatchSubtitle(videoBase, candidate string) (sub Subtitle, strength int, ok bool) {
	if Classify(candidate) != ClassSubtitle {
		return Subtitle{}, 0, false
	}
	base, _ := SplitExt(candidate)
	vb := clip(videoBase)
	tags, ok := afterBase(vb, base, '.')
	if !ok {
		return Subtitle{}, 0, false
	}
	return ParseSubtitleTags(tags), len(vb), true
}

// afterBase returns what follows videoBase in name when name is videoBase or
// videoBase + sep + something.
func afterBase(videoBase, name string, seps ...byte) (string, bool) {
	if videoBase == "" || len(name) < len(videoBase) || !strings.EqualFold(name[:len(videoBase)], videoBase) {
		return "", false
	}
	rest := name[len(videoBase):]
	if rest == "" {
		return "", true
	}
	for _, s := range seps {
		if rest[0] == s {
			return rest[1:], true
		}
	}
	return "", false
}

// ArtworkKind is the kind of a local artwork image.
type ArtworkKind string

// Artwork kinds.
const (
	ArtPoster   ArtworkKind = "poster"
	ArtBackdrop ArtworkKind = "backdrop"
	ArtThumb    ArtworkKind = "thumb"
	ArtLogo     ArtworkKind = "logo"
)

// Artwork is what a local image name says.
type Artwork struct {
	Kind    ArtworkKind
	Season  *int   // set for season artwork; 0 is specials
	ForBase string // the video base name it belongs to, "" for folder art
}

// artNames maps local artwork names to kinds. Banner, keyart, clearart,
// discart and season-all images have no kind in the schema and are not
// artwork to MediaVault.
var artNames = map[string]ArtworkKind{
	"poster": ArtPoster, "folder": ArtPoster, "cover": ArtPoster, "movie": ArtPoster, "show": ArtPoster, "cover-art": ArtPoster,
	"fanart": ArtBackdrop, "backdrop": ArtBackdrop, "background": ArtBackdrop, "art": ArtBackdrop,
	"logo": ArtLogo, "clearlogo": ArtLogo,
	"thumb": ArtThumb, "landscape": ArtThumb,
}

// artKind maps a name such as "poster", "fanart2" or "backdrop-1".
func artKind(s string) (ArtworkKind, bool) {
	s = strings.TrimRight(strings.TrimRight(s, "0123456789"), "-_")
	k, ok := artNames[s]
	return k, ok
}

// ParseArtwork reports whether candidate is local artwork, either for the
// folder or for the video whose base name is videoBase (pass "" when there is
// no video in context).
//
//	ParseArtwork("", "poster.jpg")                  -> {Kind: poster}, true
//	ParseArtwork("", "fanart.jpg")                  -> {Kind: backdrop}, true
//	ParseArtwork("", "clearlogo.png")               -> {Kind: logo}, true
//	ParseArtwork("", "season01-poster.jpg")         -> {Kind: poster, Season: 1}, true
//	ParseArtwork("", "season-specials-poster.jpg")  -> {Kind: poster, Season: 0}, true
//	ParseArtwork("", "season02.jpg")                -> {Kind: poster, Season: 2}, true
//	ParseArtwork("Show S01E01", "Show S01E01-thumb.jpg") -> {Kind: thumb, ForBase: "Show S01E01"}, true
//	ParseArtwork("Show S01E01", "Show S01E01.jpg")  -> {Kind: thumb, ForBase: "Show S01E01"}, true
//	ParseArtwork("Movie", "Movie-poster.jpg")       -> {Kind: poster, ForBase: "Movie"}, true
//
// "<base>.jpg" is a thumb; a movie classifier may treat it as the poster.
func ParseArtwork(videoBase, candidate string) (Artwork, bool) {
	if Classify(candidate) != ClassImage {
		return Artwork{}, false
	}
	base, _ := SplitExt(candidate)
	videoBase = clip(videoBase)
	if rest, ok := afterBase(videoBase, base, '-', '.'); ok {
		if rest == "" {
			return Artwork{Kind: ArtThumb, ForBase: videoBase}, true
		}
		if k, ok := artKind(lowerASCII(rest)); ok {
			return Artwork{Kind: k, ForBase: videoBase}, true
		}
	}
	low := lowerASCII(base)
	if k, ok := artKind(low); ok {
		return Artwork{Kind: k}, true
	}
	if strings.HasPrefix(low, "specials") {
		low = "season-" + low // "specials-poster.jpg" is season 0 art
	}
	if strings.HasPrefix(low, "season") {
		rest := low[len("season"):]
		var season int
		switch {
		case strings.HasPrefix(rest, "-specials"):
			rest = rest[len("-specials"):]
		default:
			// "season01", "season-1", "Season 1", "season_01"
			if len(rest) > 1 && strings.ContainsRune(" -_", rune(rest[0])) && isDigit(rest[1]) {
				rest = rest[1:]
			}
			j := digitsAt(rest, 0)
			n, ok := numIn(rest, 0, j, 1, 4)
			if !ok {
				return Artwork{}, false
			}
			season, rest = n, rest[j:]
		}
		if rest == "" {
			return Artwork{Kind: ArtPoster, Season: intp(season)}, true
		}
		if rest[0] == '-' {
			if k, ok := artKind(rest[1:]); ok {
				return Artwork{Kind: k, Season: intp(season)}, true
			}
		}
	}
	return Artwork{}, false
}
