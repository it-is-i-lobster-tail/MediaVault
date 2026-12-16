package playback

import (
	"fmt"
	"strings"
)

// languageNames are English names of the languages media files commonly
// tag, by ISO 639-1 and 639-2 (B and T) code. A code not listed shows as
// written.
var languageNames = map[string]string{}

func init() {
	for _, l := range []struct{ name, codes string }{
		{"English", "en eng"}, {"French", "fr fre fra"}, {"German", "de ger deu"},
		{"Spanish", "es spa"}, {"Italian", "it ita"}, {"Portuguese", "pt por"},
		{"Dutch", "nl dut nld"}, {"Swedish", "sv swe"}, {"Danish", "da dan"},
		{"Norwegian", "no nor"}, {"Norwegian Bokmål", "nb nob"}, {"Finnish", "fi fin"},
		{"Icelandic", "is ice isl"}, {"Polish", "pl pol"}, {"Czech", "cs cze ces"},
		{"Slovak", "sk slo slk"}, {"Hungarian", "hu hun"}, {"Romanian", "ro rum ron"},
		{"Bulgarian", "bg bul"}, {"Greek", "el gre ell"}, {"Turkish", "tr tur"},
		{"Russian", "ru rus"}, {"Ukrainian", "uk ukr"}, {"Serbian", "sr srp"},
		{"Croatian", "hr hrv"}, {"Slovenian", "sl slv"}, {"Estonian", "et est"},
		{"Latvian", "lv lav"}, {"Lithuanian", "lt lit"}, {"Hebrew", "he heb"},
		{"Arabic", "ar ara"}, {"Persian", "fa per fas"}, {"Hindi", "hi hin"},
		{"Bengali", "bn ben"}, {"Tamil", "ta tam"}, {"Telugu", "te tel"},
		{"Thai", "th tha"}, {"Vietnamese", "vi vie"}, {"Indonesian", "id ind"},
		{"Malay", "ms may msa"}, {"Filipino", "fil"}, {"Chinese", "zh chi zho"},
		{"Japanese", "ja jpn"}, {"Korean", "ko kor"}, {"Catalan", "ca cat"},
		{"Basque", "eu baq eus"}, {"Galician", "gl glg"}, {"Welsh", "cy wel cym"},
		{"Irish", "ga gle"}, {"Latin", "la lat"},
	} {
		for _, c := range strings.Fields(l.codes) {
			languageNames[c] = l.name
		}
	}
}

// languageName names a language tag for a menu: "eng" and "en-GB" are
// "English"; an unknown tag is returned as written, "und" as "".
func languageName(tag string) string {
	if tag == "" || strings.EqualFold(tag, "und") {
		return ""
	}
	base, _, _ := strings.Cut(tag, "-")
	if n, ok := languageNames[strings.ToLower(base)]; ok {
		return n
	}
	return tag
}

// audioFormat describes a source audio track for a menu, as people read
// it on a disc box: "DTS-HD MA 5.1", "AC-3 5.1", "AAC stereo".
func audioFormat(a AudioPlan) string {
	codec := strings.ToLower(a.Codec)
	prof := strings.ToLower(a.Profile)
	label := map[string]string{
		"aac": "AAC", "ac3": "AC-3", "eac3": "E-AC-3", "truehd": "TrueHD", "mlp": "MLP",
		"flac": "FLAC", "alac": "ALAC", "opus": "Opus", "mp3": "MP3", "mp2": "MP2", "vorbis": "Vorbis",
	}[codec]
	switch {
	case codec == "dts" && strings.Contains(prof, "ma"):
		label = "DTS-HD MA"
	case codec == "dts" && strings.Contains(prof, "hra"):
		label = "DTS-HD HRA"
	case codec == "dts" && strings.Contains(prof, "express"):
		label = "DTS Express"
	case codec == "dts":
		label = "DTS"
	case strings.HasPrefix(codec, "pcm_"):
		label = "PCM"
	case label == "":
		label = strings.ToUpper(codec)
	}
	if a.Atmos || strings.Contains(prof, "atmos") {
		label += " Atmos"
	}
	switch a.Channels {
	case 0:
		return label
	case 1:
		return label + " mono"
	case 2:
		return label + " stereo"
	case 6:
		return label + " 5.1"
	case 7:
		return label + " 6.1"
	case 8:
		return label + " 7.1"
	}
	return fmt.Sprintf("%s %dch", label, a.Channels)
}
