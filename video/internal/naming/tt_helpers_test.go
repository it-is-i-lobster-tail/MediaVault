package naming

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"
)

// The table-driven suites in the tt_*_test.go files use compact rows: the
// input, the headline expectation, then "key=value" options. A row carrying
// "ambiguous=<one line>" is a name the parser deliberately reads another way
// (the line says why); the runner skips it. Known defects are fixed, not
// recorded: a "bug=" option fails the row.

func optMap(o []string) map[string]string {
	m := map[string]string{}
	for _, s := range o {
		k, v, _ := strings.Cut(s, "=")
		m[k] = v
	}
	return m
}

// run executes one table row as a subtest, honouring ambiguous= markers.
func run(t *testing.T, i int, name string, o map[string]string, f func(t *testing.T)) {
	t.Helper()
	label := fmt.Sprintf("%03d/%s", i, strings.ReplaceAll(name, "/", "∕"))
	t.Run(label, func(t *testing.T) {
		if b, ok := o["bug"]; ok {
			t.Fatalf("bug= rows are not allowed (fix the parser, or mark the row ambiguous= with the design reason): %s", b)
		}
		if a, ok := o["ambiguous"]; ok {
			t.Skip("AMBIGUOUS (by design): " + a)
		}
		f(t)
	})
}

func intPtrStr(p *int) string {
	if p == nil {
		return "nil"
	}
	return strconv.Itoa(*p)
}

func wantPtr(n int) string {
	if n < 0 {
		return "nil"
	}
	return strconv.Itoa(n)
}

func idsString(ids IDs) string {
	var ks []string
	for k, v := range ids {
		ks = append(ks, k+":"+v)
	}
	sort.Strings(ks)
	return strings.Join(ks, ",")
}

func checkSane(t *testing.T, in string, outs ...string) {
	t.Helper()
	for _, s := range outs {
		if !utf8.ValidString(s) {
			t.Errorf("%q: invalid UTF-8 output %q", in, s)
		}
		if len(s) > 4*MaxElemBytes+64 {
			t.Errorf("%q: output too long: %d bytes", in, len(s))
		}
	}
}
