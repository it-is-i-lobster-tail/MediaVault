package vault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestOtherPrintPathsKeyWriterReader: slog groups and With, both
// handlers, errors built from the value, []any, and maps keyed by a Key.
func TestOtherPrintPathsKeyWriterReader(t *testing.T) {
	kek := testKey(0xa0)
	marker := []byte("PLAINTEXT-MARKER-0123456789")
	var obj bytes.Buffer
	w, _, err := NewWriter(&obj, kek, testKB.LibraryID, testKB.KEKGeneration, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(marker)
	sealed := testKey(0x90)
	so := seal(t, sealed, testCtx, marker, 0)
	r, err := NewReader(bytes.NewReader(so), int64(len(so)), int64(len(marker)), sealed, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	r.ReadAt(make([]byte, 4), 0)
	kr := keyringOf(t, seq(0xd0, 32), seq(0x81, 32))
	var needles []string
	for _, k := range []Key{kek, sealed, kr.m.server, kr.m.roots[0].wrap} {
		raw := k.raw()[:]
		for i := 0; i+4 <= len(raw); i++ {
			w := raw[i : i+4]
			needles = append(needles, string(w), fmt.Sprintf("%x", w), fmt.Sprintf("%X", w), fmt.Sprintf("%d %d %d %d", w[0], w[1], w[2], w[3]))
		}
	}
	needles = append(needles, string(marker), "80 76 65 73", "50 4c 41 49")
	check := func(what, out string) {
		t.Helper()
		for _, n := range needles {
			if strings.Contains(out, n) {
				t.Errorf("%s prints a needle", what)
				return
			}
		}
	}
	vals := map[string]any{"Key": kek, "*Writer": w, "Writer": *w, "*Reader": r, "Keyring": kr, "slice": []any{kek, w, r}}
	for name, v := range vals {
		for hn, h := range map[string]func(*bytes.Buffer) slog.Handler{
			"text": func(b *bytes.Buffer) slog.Handler { return slog.NewTextHandler(b, nil) },
			"json": func(b *bytes.Buffer) slog.Handler { return slog.NewJSONHandler(b, nil) },
		} {
			var b bytes.Buffer
			l := slog.New(h(&b)).With("with", v).WithGroup("grp")
			l.Info("m", "any", v, slog.Any("a", v), slog.Group("g", "inner", v))
			check("slog "+hn+" "+name, b.String())
		}
		e := errors.Join(fmt.Errorf("a %v", v), fmt.Errorf("b %+v %#v %s %q %x", v, v, v, v, v))
		check("errors.Join "+name, e.Error())
		check("Errorf %w "+name, fmt.Errorf("c %w", errors.New(fmt.Sprint(v))).Error())
		j, _ := json.Marshal(map[string]any{"v": v})
		check("json "+name, string(j))
	}
	check("map keyed by Key", fmt.Sprintf("%v %+v %#v", map[Key]int{kek: 1}, map[Key]int{kek: 1}, map[Key]int{kek: 1}))
	check("map keyed by *Writer", fmt.Sprintf("%v %#v", map[*Writer]int{w: 1}, map[*Writer]int{w: 1}))
}

func TestPrintPathsControl(t *testing.T) {
	// The needles of the test above do find a leak: a key printed raw.
	kek := testKey(0xa0)
	out := fmt.Sprint(*kek.raw())
	w := kek.raw()[:4]
	if !strings.Contains(out, fmt.Sprintf("%d %d %d %d", w[0], w[1], w[2], w[3])) {
		t.Fatal("decimal needle form does not match what fmt prints")
	}
}
