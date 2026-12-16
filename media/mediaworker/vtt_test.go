package mediaworker

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSanitizeVTT(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"plain", "WEBVTT\n\n00:01.000 --> 00:02.000\nhello\n\n", "WEBVTT\n\n00:01.000 --> 00:02.000\nhello\n"},
		{"header text, bom, crlf", "\xef\xbb\xbfWEBVTT - title\r\n\r\n00:01.000 --> 00:02.000\r\nhi\r\n", "WEBVTT\n\n00:01.000 --> 00:02.000\nhi\n"},
		{"hours re-emitted", "WEBVTT\n\n00:00:01.000 --> 01:00:02.500\nx\n", "WEBVTT\n\n00:01.000 --> 01:00:02.500\nx\n"},
		{"kept tags", "WEBVTT\n\n00:01.000 --> 00:02.000\n<i>a</i> <b>b</b> <u>c</u>\n", "WEBVTT\n\n00:01.000 --> 00:02.000\n<i>a</i> <b>b</b> <u>c</u>\n"},
		{"escaped", "WEBVTT\n\n00:01.000 --> 00:02.000\n5 < 6 & a --> b <c.evil>x</c> &amp;\n",
			"WEBVTT\n\n00:01.000 --> 00:02.000\n5 &lt; 6 &amp; a --&gt; b &lt;c.evil&gt;x&lt;/c&gt; &amp;amp;\n"},
		{"timestamp tags dropped", "WEBVTT\n\n00:01.000 --> 00:02.000\na<00:01.200>b<00:00:01.500>c\n", "WEBVTT\n\n00:01.000 --> 00:02.000\nabc\n"},
		{"blank line joined", "WEBVTT\n\n00:01.000 --> 00:02.000\none\n\ntwo\n\nNOTE x\n\n00:03.000 --> 00:04.000\nnext\n",
			"WEBVTT\n\n00:01.000 --> 00:02.000\none\ntwo\nNOTE x\n\n00:03.000 --> 00:04.000\nnext\n"},
		{"note and style before cues dropped", "WEBVTT\n\nNOTE hi\n\nSTYLE\n::cue { color: red }\n\n00:01.000 --> 00:02.000\nx\n", "WEBVTT\n\n00:01.000 --> 00:02.000\nx\n"},
		{"identifier dropped, settings kept", "WEBVTT\n\nid1\n00:01.000 --> 00:02.000 align:start position:10% region:r evil:x line:<b>\nx\n",
			"WEBVTT\n\n00:01.000 --> 00:02.000 align:start position:10%\nx\n"},
		{"bad timing dropped", "WEBVTT\n\n00:01.000 --> 00:0x.000\nx\n\n00:03.000 --> 00:02.000\nbackwards\n\n00:04.000 --> 00:05.000\nok\n", "WEBVTT\n\n00:04.000 --> 00:05.000\nok\n"},
		{"drawing dropped", "WEBVTT\n\n00:01.000 --> 00:02.000\nm 0 0 l 100 0 100 100 0 100\n\n00:03.000 --> 00:04.000\nm 0 0 l 1.5 -2 b 1 2 3 4 5 6 c\n\n00:05.000 --> 00:06.000\nm and l\n",
			"WEBVTT\n\n00:05.000 --> 00:06.000\nm and l\n"},
		{"controls removed", "WEBVTT\n\n00:01.000 --> 00:02.000\na\x00b\x1bc\u0085d\u2028e\tf\n", "WEBVTT\n\n00:01.000 --> 00:02.000\nabcde\tf\n"},
		{"empty payload dropped", "WEBVTT\n\n00:01.000 --> 00:02.000\n\n", "WEBVTT\n"},
	} {
		got, err := sanitizeVTT([]byte(c.in), 1<<20)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if string(got) != c.want {
			t.Errorf("%s:\ngot  %q\nwant %q", c.name, got, c.want)
		}
	}
	for _, bad := range []string{"", "hello", "WEBVTTX\n", "\xff\xfeWEBVTT"} {
		if _, err := sanitizeVTT([]byte(bad), 1<<20); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	big := "WEBVTT\n\n00:01.000 --> 00:02.000\n" + strings.Repeat("&", 1000) + "\n"
	if _, err := sanitizeVTT([]byte(big), 2000); !errors.Is(err, errOutputTooLarge) {
		t.Errorf("escaping past the cap: %v", err)
	}
}

// checkSanitizedVTT holds the invariants of sanitizeVTT's output.
func checkSanitizedVTT(t testing.TB, out []byte) {
	s := string(out)
	if !utf8.ValidString(s) || !strings.HasPrefix(s, "WEBVTT\n") || strings.ContainsAny(s, "\r\x00") {
		t.Fatalf("malformed output %q", s)
	}
	blocks := strings.Split(strings.TrimSuffix(strings.TrimPrefix(s, "WEBVTT\n"), "\n"), "\n\n")
	for _, b := range blocks {
		if b == "" {
			continue
		}
		lines := strings.Split(strings.TrimPrefix(b, "\n"), "\n")
		var c vttCue
		if !parseVTTTiming(lines[0], &c) || c.end <= c.start || len(lines) < 2 {
			t.Fatalf("block %q is not a cue", b)
		}
		for _, l := range lines[1:] {
			if strings.TrimSpace(l) == "" || strings.Contains(l, "-->") {
				t.Fatalf("payload line %q", l)
			}
			rest := l
			for _, tag := range allowedCueTags {
				rest = strings.ReplaceAll(rest, tag, "")
			}
			if strings.ContainsAny(rest, "<>") {
				t.Fatalf("markup left in payload line %q", l)
			}
			for i := strings.IndexByte(rest, '&'); i >= 0; i = strings.IndexByte(rest, '&') {
				r := rest[i:]
				if !strings.HasPrefix(r, "&lt;") && !strings.HasPrefix(r, "&gt;") && !strings.HasPrefix(r, "&amp;") {
					t.Fatalf("unescaped & in payload line %q", l)
				}
				rest = rest[i+1:]
			}
		}
	}
}

func FuzzSanitizeVTT(f *testing.F) {
	f.Add([]byte("WEBVTT\n\n00:01.000 --> 00:02.000\nhello <b>x</b> & <c>\n\nmore\n\n00:00:03.000 --> 00:00:04.000 align:start\n<00:03.500>y\n"))
	f.Add([]byte("WEBVTT\r\rNOTE\r\r00:01.000 --> 00:02.000\rm 0 0 l 1 1\r"))
	f.Add([]byte("WEBVTT\n\nid\n00:01.000 --> 00:02.000\n\n\n-->\n"))
	f.Fuzz(func(t *testing.T, in []byte) {
		out, err := sanitizeVTT(in, 1<<20)
		if err != nil {
			return
		}
		checkSanitizedVTT(t, out)
		// The output is itself accepted, with the same cues.
		again, err := sanitizeVTT(out, 1<<20)
		if err != nil || strings.Count(string(again), " --> ") != strings.Count(string(out), " --> ") {
			t.Fatalf("output not accepted as is: %q -> %q (%v)", out, again, err)
		}
	})
}
