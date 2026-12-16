package metadata

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanTextCapOverrun(t *testing.T) {
	got := cleanText("abcde\nf", 5)
	out := cleanText(strings.Repeat("a\n\n", 100), 10)
	if got != "abcde" || utf8.RuneCountInString(out) > 10 || strings.HasSuffix(out, "\n") {
		t.Errorf("cleanText emits a trailing line break or overruns max: %q (cap 5), %q (cap 10)", got, out)
	}
}

func TestCleanLine(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"", 10, ""},
		{"   ", 10, ""},
		{"  a  b\t\nc  ", 10, "a b c"},
		{"abc", 3, "abc"},
		{"abcd", 3, "abc"},
		{"ab cd", 3, "ab"},
		{"ab cd", 4, "ab c"},
		{"ab cd", 3, "ab"}, // a space is never the last rune
		{"ab cd", 5, "ab cd"},
		{"é日\U0001F600x", 3, "é日\U0001F600"},
		{"a\x00b", 10, "ab"},
		{"a\xffb", 10, "ab"},
		{"a\u0085b", 10, "a b"}, // NEL is whitespace
		{"a\u202eb", 10, "ab"},
		{"\ufeffa", 10, "a"},
		{"a\uffffb", 10, "ab"},
		{"x", 0, ""},
		{"x", -1, ""},
	}
	for _, c := range cases {
		if got := cleanLine(c.in, c.max); got != c.want {
			t.Errorf("cleanLine(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

func TestCleanTextCases(t *testing.T) {
	cases := []struct {
		in   string
		max  int
		want string
	}{
		{"a\n\n\n\nb", 100, "a\n\nb"},
		{"a \n b", 100, "a\nb"},
		{"a\r\nb", 100, "a\nb"},
		{"a\rb", 100, "a b"},
		{"\n\n a", 100, "a"},
		{"a\t\tb", 100, "a b"},
		{"a\u2028b", 100, "a\nb"},
		{"a\x00\x01b", 100, "ab"},
		{"  ", 100, ""},
	}
	for _, c := range cases {
		if got := cleanText(c.in, c.max); got != c.want {
			t.Errorf("cleanText(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
	}
}

func TestCleanIdempotent(t *testing.T) {
	for _, s := range []string{"  a  b ", "a\nb", "\u202ex", strings.Repeat("é ", 100), "a\x00\xffb", "x\u00a0y"} {
		a := cleanLine(s, 500)
		if b := cleanLine(a, 500); a != b {
			t.Errorf("cleanLine not idempotent: %q -> %q", a, b)
		}
		c := cleanText(s, 500)
		if d := cleanText(c, 500); c != d {
			t.Errorf("cleanText not idempotent: %q -> %q", c, d)
		}
	}
}

func TestParseDateTable(t *testing.T) {
	cases := []struct {
		in   string
		date string
		year int
		ok   bool
	}{
		{"2010-07-15", "2010-07-15", 2010, true},
		{" 2010-07-15 ", "2010-07-15", 2010, true},
		{"2010-07-15T12:00:00Z", "2010-07-15", 2010, true},
		{"2010-07-15 garbage", "2010-07-15", 2010, true},
		{"2010-07-15Z", "", 0, false},
		{"2010-07", "", 2010, true}, // year-month gives the year (architect decision)
		{"2010-13", "", 0, false},
		{"2010", "", 2010, true},
		{"1800", "", 1800, true},
		{"2200", "", 2200, true},
		{"1799", "", 1799, false},
		{"2201", "", 2201, false},
		{"0000", "", 0, false},
		{"20100715", "2010-07-15", 2010, true},
		{"20101315", "", 0, false},
		{"15/07/2010", "2010-07-15", 2010, true},
		{"07/15/2010", "2010-07-15", 2010, true},
		{"1/2/2010", "", 0, false},
		{"12/12/2010", "2010-12-12", 2010, true},
		{"31/12/2010", "2010-12-31", 2010, true},
		{"31/31/2010", "", 0, false},
		{"29/02/2011", "", 0, false},
		{"2010-00-10", "", 0, false},
		{"2010-10-00", "", 0, false},
		{"2010-1-1", "2010-01-01", 2010, true},
		{"2010-01-01\n", "2010-01-01", 2010, true},
		{"2010-01-01\n2011-01-01", "", 0, false},
		{strings.Repeat("2", 41), "", 0, false},
		{"2010-01-01T" + strings.Repeat("0", 100), "", 0, false},
		{"", "", 0, false},
	}
	for _, c := range cases {
		d, y, ok := parseDate(c.in)
		if d != c.date || ok != c.ok || (ok && y != c.year) {
			t.Errorf("parseDate(%q) = %q,%d,%v want %q,%d,%v", c.in, d, y, ok, c.date, c.year, c.ok)
		}
	}
}
