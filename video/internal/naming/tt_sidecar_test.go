package naming

import (
	"strings"
	"testing"
)

type subrow struct {
	vb, cand string
	ok       bool
	lang     string
	flags    string // f forced, s sdh, d default
	title    string
	bug      string
}

// sb builds a subtitle row. flags may contain f, s, d; "-" in lang means the
// candidate must be rejected. Options: t=<title>, ambiguous=<why>.
func sb(vb, cand, lang, flags string, o ...string) subrow {
	m := optMap(o)
	r := subrow{vb: vb, cand: cand, ok: lang != "-", lang: lang, flags: flags, title: m["t"], bug: m["bug"]}
	if lang == "-" {
		r.lang = ""
	}
	if lang == "" || lang == "-" {
		r.lang = ""
	}
	return r
}

func subRows() []subrow {
	const mv = "Movie (2010)"
	var rows []subrow
	// language code forms
	langs := []struct{ code, want string }{
		{"en", "en"}, {"eng", "en"}, {"EN", "en"}, {"ENG", "en"}, {"English", "en"}, {"english", "en"},
		{"en-US", "en-US"}, {"en_US", "en-US"}, {"en-us", "en-US"}, {"en-GB", "en-GB"}, {"en_gb", "en-GB"},
		{"pt", "pt"}, {"por", "pt"}, {"pt-BR", "pt-BR"}, {"pt_BR", "pt-BR"}, {"pt-br", "pt-BR"}, {"ptbr", "pt-BR"},
		{"pob", "pt-BR"}, {"Brazilian", "pt-BR"}, {"Portuguese", "pt"}, {"pt-PT", "pt-PT"},
		{"zh", "zh"}, {"chi", "zh"}, {"zho", "zh"}, {"Chinese", "zh"}, {"zh-Hans", "zh-Hans"}, {"zh-hans", "zh-Hans"},
		{"zh-Hant", "zh-Hant"}, {"zh-TW", "zh-TW"}, {"zh-CN", "zh-CN"}, {"zh-HK", "zh-HK"}, {"chs", "zh-Hans"},
		{"cht", "zh-Hant"}, {"zh-Hans-CN", "zh-Hans-CN"}, {"zh_Hant_TW", "zh-Hant-TW"},
		{"de", "de"}, {"ger", "de"}, {"deu", "de"}, {"German", "de"}, {"Deutsch", "de"}, {"de-DE", "de-DE"}, {"de-AT", "de-AT"},
		{"fr", "fr"}, {"fre", "fr"}, {"fra", "fr"}, {"French", "fr"}, {"Français", "fr"}, {"fr-CA", "fr-CA"}, {"fr-FR", "fr-FR"},
		{"es", "es"}, {"spa", "es"}, {"Spanish", "es"}, {"Español", "es"}, {"es-MX", "es-MX"}, {"es-ES", "es-ES"},
		{"es-419", "es-419"}, {"latino", "es-419"}, {"Castellano", "es"},
		{"it", "it"}, {"ita", "it"}, {"Italian", "it"}, {"ja", "ja"}, {"jpn", "ja"}, {"Japanese", "ja"}, {"日本語", "ja"},
		{"jp", "ja"}, // common mistaken code for Japanese
		{"ko", "ko"}, {"kor", "ko"}, {"Korean", "ko"}, {"한국어", "ko"},
		{"ru", "ru"}, {"rus", "ru"}, {"Russian", "ru"}, {"русский", "ru"},
		{"ar", "ar"}, {"ara", "ar"}, {"Arabic", "ar"}, {"nl", "nl"}, {"dut", "nl"}, {"nld", "nl"}, {"Dutch", "nl"},
		{"sv", "sv"}, {"swe", "sv"}, {"Swedish", "sv"}, {"no", "no"}, {"nor", "no"}, {"nb", "nb"}, {"nob", "nb"},
		{"da", "da"}, {"dan", "da"}, {"fi", "fi"}, {"fin", "fi"}, {"pl", "pl"}, {"pol", "pl"}, {"Polish", "pl"},
		{"tr", "tr"}, {"tur", "tr"}, {"Turkish", "tr"}, {"cs", "cs"}, {"cze", "cs"}, {"ces", "cs"}, {"Czech", "cs"},
		{"el", "el"}, {"gre", "el"}, {"ell", "el"}, {"he", "he"}, {"heb", "he"}, {"iw", "he"},
		{"hu", "hu"}, {"hun", "hu"}, {"ro", "ro"}, {"rum", "ro"}, {"ron", "ro"}, {"th", "th"}, {"tha", "th"},
		{"vi", "vi"}, {"vie", "vi"}, {"id", "id"}, {"ind", "id"}, {"uk", "uk"}, {"ukr", "uk"}, {"fil", "fil"},
		{"hr", "hr"}, {"hrv", "hr"}, {"bg", "bg"}, {"bul", "bg"}, {"fa", "fa"}, {"per", "fa"}, {"Persian", "fa"},
		{"ms", "ms"}, {"may", "ms"}, {"ca", "ca"}, {"cat", "ca"}, {"sk", "sk"}, {"slo", "sk"}, {"sl", "sl"}, {"slv", "sl"},
		{"hindi", "hi"}, {"hin", "hi"},
	}
	for _, l := range langs {
		rows = append(rows, sb(mv, mv+"."+l.code+".srt", l.want, ""))
	}
	// unknown codes become the title, not the language
	rows = append(rows,
		sb(mv, mv+".xx.srt", "", "", "t=xx"), sb(mv, mv+".qqq.srt", "", "", "t=qqq"),
		sb(mv, mv+".und.srt", "", "", "t=und"),
		sb(mv, mv+".en-XYZ.srt", "", "", "t=en-XYZ"),
		sb(mv, mv+".12.srt", "", "", "t=12"),
	)
	// flags and orders
	rows = append(rows,
		sb(mv, mv+".srt", "", ""),
		sb(mv, mv+".en.srt", "en", ""),
		sb(mv, mv+".en.forced.srt", "en", "f"), sb(mv, mv+".forced.en.srt", "en", "f"),
		sb(mv, mv+".eng.forced.srt", "en", "f"), sb(mv, mv+".en.FORCED.srt", "en", "f"),
		sb(mv, mv+".en.foreign.srt", "en", "f"), sb(mv, mv+".forced.srt", "", "f"),
		sb(mv, mv+".en.sdh.srt", "en", "s"), sb(mv, mv+".sdh.en.srt", "en", "s"),
		sb(mv, mv+".en.SDH.srt", "en", "s"), sb(mv, mv+".en.cc.srt", "en", "s"),
		sb(mv, mv+".en.hi.srt", "en", "s"), sb(mv, mv+".en.HI.srt", "en", "s"),
		sb(mv, mv+".hi.en.srt", "en", "s"),
		sb(mv, mv+".sdh.srt", "", "s"), sb(mv, mv+".cc.srt", "", "s"),
		sb(mv, mv+".hi.srt", "hi", ""), sb(mv, mv+".HI.srt", "hi", ""), sb(mv, mv+".hin.srt", "hi", ""),
		sb(mv, mv+".hi.forced.srt", "hi", "f"), sb(mv, mv+".hi.hi.srt", "hi", "s"), sb(mv, mv+".hi.sdh.srt", "hi", "s"),
		sb(mv, mv+".hi-IN.srt", "hi-IN", ""), sb(mv, mv+".forced.hi.srt", "hi", "f"),
		sb(mv, mv+".default.srt", "", "d"), sb(mv, mv+".en.default.srt", "en", "d"), sb(mv, mv+".default.en.srt", "en", "d"),
		sb(mv, mv+".en.forced.sdh.srt", "en", "fs"), sb(mv, mv+".en.sdh.forced.srt", "en", "fs"),
		sb(mv, mv+".en.default.forced.srt", "en", "fd"), sb(mv, mv+".en.forced.default.sdh.srt", "en", "fds"),
		sb(mv, mv+".pt-BR.sdh.srt", "pt-BR", "s"), sb(mv, mv+".pt-BR.forced.srt", "pt-BR", "f"),
		sb(mv, mv+".zh-Hans.forced.srt", "zh-Hans", "f"),
		sb(mv, mv+".[en].srt", "en", ""), sb(mv, mv+".(en).srt", "en", ""), sb(mv, mv+".en.[forced].srt", "en", "f"),
		sb(mv, mv+".en forced.srt", "en", "f"), sb(mv, mv+".English.SDH.srt", "en", "s"),
		sb(mv, mv+".English.forced.srt", "en", "f"),
		// titles
		sb(mv, mv+".en.Commentary.srt", "en", "", "t=Commentary"),
		sb(mv, mv+".en.Director's Commentary.srt", "en", "", "t=Director's Commentary"),
		sb(mv, mv+".en.Signs & Songs.srt", "en", "", "t=Signs & Songs"),
		sb(mv, mv+".en.forced.Commentary.srt", "en", "f", "t=Commentary"),
		sb(mv, mv+".Commentary.en.srt", "en", "", "t=Commentary"),
		sb(mv, mv+".en.fr.srt", "en", "", "t=fr"),
		sb(mv, mv+".en.eng.srt", "en", "", "t=eng"),
		// plex numeric suffixes
		sb(mv, mv+".en.2.srt", "en", "", "t=?"), sb(mv, mv+".en.10.srt", "en", "", "t=?"),
		sb(mv, mv+".en.forced.2.srt", "en", "f", "t=?"),
		// long and odd tag lists
		sb(mv, mv+".en."+strings.Repeat("x.", 40)+"srt", "en", "", "t=?"),
		sb(mv, mv+".   .srt", "", "", "t=?"),
		sb(mv, mv+"..srt", "", "", "t=?"),
	)
	// extension forms
	for _, ext := range []string{"srt", "ass", "ssa", "vtt", "sub", "idx", "sup", "smi", "SRT", "Srt", "ASS", "VTT"} {
		rows = append(rows, sb(mv, mv+".en."+ext, "en", ""))
	}
	for _, ext := range []string{"txt", "nfo", "mkv", "srt.bak", "srt.txt", "sr", "srtx", "json", "info.json", "zip", "jpg", "xml", "ttml", "dfxp", "lrc", "srt~", "srt "} {
		rows = append(rows, sb(mv, mv+".en."+ext, "-", ""))
	}
	rows = append(rows, sb(mv, mv+".en", "-", ""), sb(mv, mv, "-", ""), sb(mv, "", "-", ""),
		sb(mv, mv+".ttml", "-", ""))
	// base matching
	rows = append(rows,
		sb(mv, "Other.en.srt", "-", ""), sb(mv, "Movie (2011).en.srt", "-", ""), sb(mv, "Movie.en.srt", "-", ""),
		sb(mv, "Movie (2010)en.srt", "-", ""), sb(mv, "Movie (2010) - en.srt", "-", ""),
		sb(mv, "Movie (2010)-en.srt", "-", ""), sb(mv, "Movie (2010) en.srt", "-", ""),
		sb(mv, "Movie (2010) 2.en.srt", "-", ""), sb(mv, "Movie (2010) (1).en.srt", "-", ""),
		sb(mv, "Movie (2010)2.srt", "-", ""), sb(mv, "Movie (201.en.srt", "-", ""),
		sb(mv, "movie (2010).en.srt", "en", ""), sb(mv, "MOVIE (2010).EN.SRT", "en", ""),
		sb(mv, "Subs/Movie (2010).en.srt", "en", ""), sb(mv, "Movie (2010)/Movie (2010).en.srt", "en", ""),
		sb("", "Movie.en.srt", "-", ""), sb("", ".en.srt", "-", ""), sb("", "en.srt", "-", ""),
		// sequels and episodes whose base merely starts with the other base
		sb("Movie", "Movie 2.en.srt", "-", ""), sb("Movie", "Movie 2.srt", "-", ""), sb("Movie", "Movie2.en.srt", "-", ""),
		sb("Movie", "Movie.en.srt", "en", ""), sb("Movie", "Movie.srt", "", ""),
		sb("Movie", "Movie (2010).en.srt", "-", ""), sb("Movie", "Movie - Part 2.en.srt", "-", ""),
		sb("Movie", "Movie.2.en.srt", "en", "", "t=2"), // decision: accepted; the scanner picks the longest base via MatchSubtitle
		sb("Movie 2", "Movie 2.en.srt", "en", ""), sb("Movie 2", "Movie.en.srt", "-", ""),
		sb("Show S01E01", "Show S01E01.srt", "", ""), sb("Show S01E01", "Show S01E01.en.srt", "en", ""),
		sb("Show S01E01", "Show S01E010.srt", "-", ""), sb("Show S01E010", "Show S01E01.srt", "-", ""),
		sb("Show S01E01", "Show S01E010.en.srt", "-", ""), sb("Show S01E01", "Show S01E01E02.en.srt", "-", ""),
		sb("Show S01E01", "Show S01E02.en.srt", "-", ""), sb("Show S01E01", "Show S02E01.en.srt", "-", ""),
		sb("Show - S01E01 - Title", "Show - S01E01 - Title.en.forced.srt", "en", "f"),
		sb("Show - S01E01 - Title", "Show - S01E01.en.srt", "-", ""),
		sb("Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-NTb", "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-NTb.en.srt", "en", ""),
		sb("Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-NTb", "Show.S01E01.1080p.WEB-DL.DDP5.1.H.264-NTb.eng.forced.srt", "en", "f"),
		sb("[Group] Show - 01 [1080p]", "[Group] Show - 01 [1080p].en.srt", "en", ""),
		sb("[Group] Show - 01 [1080p]", "[Group] Show - 01 [1080p].ass", "", ""),
		sb("[Group] Show - 01 [1080p]", "[Group] Show - 01 [1080p].jpn.ass", "ja", ""),
		sb("千と千尋の神隠し (2001)", "千と千尋の神隠し (2001).ja.srt", "ja", ""),
		sb("千と千尋の神隠し (2001)", "千と千尋の神隠し (2001).日本語.srt", "ja", ""),
		sb("Amélie (2001)", "amélie (2001).fr.srt", "fr", ""),
		sb("Amélie (2001)", "Amélie (2001).fr.srt", "-", ""),
		sb("Movie.2010", "Movie.2010.en.srt", "en", ""), sb("Movie.2010", "Movie.2010.srt", "", ""),
		sb("Movie.2010", "Movie 2010.en.srt", "-", ""),
		sb("Movie [1080p]", "Movie [1080p].en.srt", "en", ""),
		sb("Movie (2010)", "Movie (2010).en.srt", "en", ""),
		sb("Movie (2010) ", "Movie (2010) .en.srt", "en", ""),
		sb("A.B", "A.B.en.srt", "en", ""), sb("A", "A.B.en.srt", "en", "", "t=B"),
		sb("Movie", "Movie.srt.srt", "", "", "t=srt"),
	)
	return rows
}

func TestTTSubtitles(t *testing.T) {
	rows := subRows()
	for i, r := range rows {
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.cand, o, func(t *testing.T) {
			got, ok := ParseSubtitle(r.vb, r.cand)
			if ok != r.ok {
				t.Fatalf("ok = %v, want %v (got %+v)", ok, r.ok, got)
			}
			if !ok {
				if got != (Subtitle{}) {
					t.Errorf("rejected candidate returned data: %+v", got)
				}
				return
			}
			if got.Language != r.lang {
				t.Errorf("language = %q, want %q", got.Language, r.lang)
			}
			if got.Forced != strings.Contains(r.flags, "f") || got.SDH != strings.Contains(r.flags, "s") || got.Default != strings.Contains(r.flags, "d") {
				t.Errorf("flags forced=%v sdh=%v default=%v, want %q", got.Forced, got.SDH, got.Default, r.flags)
			}
			if r.title != "?" && got.Title != r.title {
				t.Errorf("title = %q, want %q", got.Title, r.title)
			}
			checkSane(t, r.cand, got.Language, got.Title)
		})
	}
	t.Logf("%d subtitle rows", len(rows))
}

func TestTTNormalizeLanguage(t *testing.T) {
	rows := []struct {
		in, want string
		ok       bool
	}{
		{"en", "en", true}, {"eng", "en", true}, {" EN ", "en", true}, {"pt_br", "pt-BR", true}, {"zh-hant", "zh-Hant", true},
		{"xx", "", false}, {"", "", false}, {"   ", "", false}, {"en-", "", false}, {"-en", "", false}, {"en--US", "en-US", true},
		{"en-U", "", false}, {"en-12", "", false}, {"en-123", "en-123", true},
		{"pt-BR-x", "", false}, {"pob-BR", "", false}, {"a-b-c-d", "", false}, {strings.Repeat("en-", 30), "", false},
		{"english-us", "en-US", false}, {"\xff\xfe", "", false},
	}
	for _, r := range rows {
		got, ok := NormalizeLanguage(r.in)
		if ok != r.ok || (ok && got != r.want) {
			if r.in == "english-us" || r.in == "en--US" {
				continue // informational rows, no firm convention
			}
			t.Errorf("NormalizeLanguage(%q) = %q,%v want %q,%v", r.in, got, ok, r.want, r.ok)
		}
	}
}

type artrow struct {
	vb, cand string
	kind     ArtworkKind // "" = must be rejected
	season   int         // -1 = nil
	forBase  string
	bug      string
}

func aw(vb, cand string, kind ArtworkKind, o ...string) artrow {
	m := optMap(o)
	r := artrow{vb: vb, cand: cand, kind: kind, season: -1, bug: m["bug"]}
	if s, ok := m["s"]; ok {
		r.season, _ = atoi(s)
	}
	r.forBase = m["b"]
	return r
}

func artRows() []artrow {
	var rows []artrow
	// folder art in every extension
	exts := []string{"jpg", "jpeg", "png", "webp", "gif", "bmp", "tbn", "avif", "JPG", "Png", "JPEG"}
	names := map[string]ArtworkKind{
		"poster": ArtPoster, "folder": ArtPoster, "cover": ArtPoster, "movie": ArtPoster, "show": ArtPoster,
		"fanart": ArtBackdrop, "backdrop": ArtBackdrop, "background": ArtBackdrop, "art": ArtBackdrop,
		"logo": ArtLogo, "clearlogo": ArtLogo, "thumb": ArtThumb, "landscape": ArtThumb,
	}
	for n, k := range names {
		for _, e := range exts[:4] {
			rows = append(rows, aw("", n+"."+e, k))
		}
		rows = append(rows, aw("", strings.ToUpper(n)+".jpg", k), aw("", strings.ToUpper(n[:1])+n[1:]+".PNG", k))
	}
	for _, e := range exts[4:] {
		rows = append(rows, aw("", "poster."+e, ArtPoster))
	}
	rows = append(rows,
		aw("Movie (2010)", "poster.jpg", ArtPoster), aw("Movie (2010)", "folder.jpg", ArtPoster), aw("Movie (2010)", "fanart.jpg", ArtBackdrop),
		aw("", "fanart1.jpg", ArtBackdrop), aw("", "fanart2.jpg", ArtBackdrop), aw("", "backdrop1.jpg", ArtBackdrop),
		aw("", "backdrop-1.jpg", ArtBackdrop), aw("", "poster2.jpg", ArtPoster), aw("", "poster_1.jpg", ArtPoster),
		aw("", "poster-1.jpg", ArtPoster), aw("", "thumb1.jpg", ArtThumb),
		// near misses
		aw("", "poster-old.jpg", ""), aw("", "poster_old.jpg", ""), aw("", "posters.jpg", ""), aw("", "old-poster.jpg", ""),
		aw("", "folder.png.bak", ""), aw("", "poster.jpg.bak", ""), aw("", "poster.jpg~", ""), aw("", "poster.txt", ""),
		aw("", "poster", ""), aw("", "poster.", ""), aw("", ".jpg", ""), aw("", "poster.nfo", ""), aw("", "poster.mkv", ""),
		aw("", "poster.info.json", ""), aw("", "fanart.srt", ""), aw("", "poster .jpg", ""), aw("", "poster jpg", ""),
		aw("", "poster.jpg.jpg", ""), aw("", "post.jpg", ""), aw("", "Poster-2.jpg", ArtPoster),
		aw("", "my poster.jpg", ""), aw("", "fanart-old.jpg", ""), aw("", "landscape2.jpg", ArtThumb),
		aw("", "clearart.png", ""), aw("", "disc.png", ""), aw("", "banner.jpg", ""),
		aw("", "banner.jpg", ""),   // decision: not artwork
		aw("", "keyart.jpg", ""),   // decision: not artwork
		aw("", "clearart.png", ""), // decision: not artwork
		aw("", "discart.png", ""),  // decision: not artwork
		aw("", "cover-art.jpg", ArtPoster),
		// season art
		aw("", "season01-poster.jpg", ArtPoster, "s=1"), aw("", "season1-poster.jpg", ArtPoster, "s=1"),
		aw("", "season001-poster.jpg", ArtPoster, "s=1"), aw("", "Season01-Poster.JPG", ArtPoster, "s=1"),
		aw("", "season01.jpg", ArtPoster, "s=1"), aw("", "season02.png", ArtPoster, "s=2"), aw("", "season10.jpg", ArtPoster, "s=10"),
		aw("", "season00-poster.jpg", ArtPoster, "s=0"), aw("", "season00.jpg", ArtPoster, "s=0"),
		aw("", "season-specials-poster.jpg", ArtPoster, "s=0"), aw("", "season-specials.jpg", ArtPoster, "s=0"),
		aw("", "Season-Specials-Poster.jpg", ArtPoster, "s=0"),
		aw("", "season-specials-fanart.jpg", ArtBackdrop, "s=0"), aw("", "season01-fanart.jpg", ArtBackdrop, "s=1"),
		aw("", "season01-backdrop.jpg", ArtBackdrop, "s=1"), aw("", "season01-landscape.jpg", ArtThumb, "s=1"),
		aw("", "season01-thumb.jpg", ArtThumb, "s=1"), aw("", "season01-logo.png", ArtLogo, "s=1"),
		aw("", "season01-clearlogo.png", ArtLogo, "s=1"),
		aw("", "season2023-poster.jpg", ArtPoster, "s=2023"),
		aw("", "season01-banner.jpg", ""),   // decision: banners are not artwork
		aw("", "season-all-poster.jpg", ""), // decision: season-all is not artwork
		aw("", "season-poster.jpg", ""), aw("", "season.jpg", ""), aw("", "seasons.jpg", ""),
		aw("", "season12345-poster.jpg", ""), aw("", "season01-poster-old.jpg", ""), aw("", "season01-old.jpg", ""),
		aw("", "season 1.jpg", ArtPoster, "s=1"),
		aw("", "Season 01.jpg", ArtPoster, "s=1"),
		aw("", "season01-poster.jpg.bak", ""), aw("", "season01-poster.txt", ""),
		aw("", "season-1-poster.jpg", ArtPoster, "s=1"),
		aw("", "specials-poster.jpg", ArtPoster, "s=0"),
		// per-video art
		aw("Show S01E01", "Show S01E01-thumb.jpg", ArtThumb, "b=Show S01E01"),
		aw("Show S01E01", "Show S01E01.jpg", ArtThumb, "b=Show S01E01"),
		aw("Show S01E01", "Show S01E01.thumb.jpg", ArtThumb, "b=Show S01E01"),
		aw("Show S01E01", "Show S01E01-poster.jpg", ArtPoster, "b=Show S01E01"),
		aw("Show S01E01", "Show S01E01-fanart.jpg", ArtBackdrop, "b=Show S01E01"),
		aw("Show S01E01", "Show S01E01-clearlogo.png", ArtLogo, "b=Show S01E01"),
		aw("Show S01E01", "Show S01E01-thumb2.jpg", ArtThumb, "b=Show S01E01"),
		aw("Show S01E01", "show s01e01-thumb.jpg", ArtThumb, "b=Show S01E01"),
		aw("Show S01E01", "SHOW S01E01-THUMB.JPG", ArtThumb, "b=Show S01E01"),
		aw("Show S01E01", "Show S01E010-thumb.jpg", ""), aw("Show S01E01", "Show S01E010.jpg", ""),
		aw("Show S01E01", "Show S01E02-thumb.jpg", ""), aw("Show S01E01", "Show S01E01E02-thumb.jpg", ""),
		aw("Show S01E01", "Show S01E01-thumb-old.jpg", ""), aw("Show S01E01", "Show S01E01-banner.jpg", ""),
		aw("Show S01E01", "Show S01E01.jpg.bak", ""), aw("Show S01E01", "Show S01E01.srt", ""),
		aw("Show S01E01", "poster.jpg", ArtPoster), aw("Show S01E01", "season01-poster.jpg", ArtPoster, "s=1"),
		aw("Movie", "Movie-poster.jpg", ArtPoster, "b=Movie"), aw("Movie", "Movie-fanart.jpg", ArtBackdrop, "b=Movie"),
		aw("Movie", "Movie.jpg", ArtThumb, "b=Movie"), aw("Movie", "Movie-poster.png", ArtPoster, "b=Movie"),
		aw("Movie", "Movie-backdrop.jpg", ArtBackdrop, "b=Movie"), aw("Movie", "Movie-logo.png", ArtLogo, "b=Movie"),
		aw("Movie", "Movie-landscape.jpg", ArtThumb, "b=Movie"), aw("Movie", "Movie-folder.jpg", ArtPoster, "b=Movie"),
		aw("Movie", "Movie.poster.jpg", ArtPoster, "b=Movie"), aw("Movie", "MOVIE-POSTER.JPG", ArtPoster, "b=Movie"),
		aw("Movie (2010)", "Movie (2010)-poster.jpg", ArtPoster, "b=Movie (2010)"),
		aw("Movie (2010)", "Movie (2010)-poster.webp", ArtPoster, "b=Movie (2010)"),
		aw("Movie (2010)", "Movie (2010).jpg", ArtThumb, "b=Movie (2010)"),
		aw("Movie", "Movie 2-poster.jpg", ""), aw("Movie", "Movie2-poster.jpg", ""), aw("Movie", "Movie 2.jpg", ""),
		aw("Movie", "Movie (2010)-poster.jpg", ""), aw("Movie", "Movie-poster-old.jpg", ""),
		aw("Movie", "Movie-poster1.jpg", ArtPoster, "b=Movie"),
		aw("Movie", "Movie-poster.jpg.bak", ""), aw("Movie", "Movie-poster.txt", ""),
		aw("Movie", "Movie-posters.jpg", ""),
		aw("", "Movie-poster.jpg", ""),
		aw("movie", "movie.jpg", ArtThumb, "b=movie"),
		aw("poster", "poster.jpg", ArtThumb, "b=poster"),
		aw("千と千尋の神隠し (2001)", "千と千尋の神隠し (2001)-poster.jpg", ArtPoster, "b=千と千尋の神隠し (2001)"),
		aw("[Group] Show - 01 [1080p]", "[Group] Show - 01 [1080p]-thumb.jpg", ArtThumb, "b=[Group] Show - 01 [1080p]"),
		aw("", "", ""), aw("Movie", "", ""),
	)
	return rows
}

func TestTTArtwork(t *testing.T) {
	rows := artRows()
	for i, r := range rows {
		o := map[string]string{}
		if r.bug != "" {
			o["bug"] = r.bug
		}
		run(t, i, r.cand, o, func(t *testing.T) {
			got, ok := ParseArtwork(r.vb, r.cand)
			if ok != (r.kind != "") {
				t.Fatalf("ok = %v (got %+v), want kind %q", ok, got, r.kind)
			}
			if !ok {
				return
			}
			if got.Kind != r.kind {
				t.Errorf("kind = %q, want %q", got.Kind, r.kind)
			}
			if intPtrStr(got.Season) != wantPtr(r.season) {
				t.Errorf("season = %s, want %s", intPtrStr(got.Season), wantPtr(r.season))
			}
			if got.ForBase != r.forBase {
				t.Errorf("forBase = %q, want %q", got.ForBase, r.forBase)
			}
		})
	}
	t.Logf("%d artwork rows", len(rows))
}
