package mediaworker

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func xbox(typ string, payload int) []byte {
	b := make([]byte, 8+payload)
	binary.BigEndian.PutUint32(b, uint32(8+payload))
	copy(b[4:], typ)
	return b
}

func xcat(bs ...[]byte) []byte {
	var out []byte
	for _, b := range bs {
		out = append(out, b...)
	}
	return out
}

// xbigbox is a box with a 64-bit size field.
func xbigbox(typ string, payload int, declared uint64) []byte {
	b := make([]byte, 16+payload)
	binary.BigEndian.PutUint32(b, 1)
	copy(b[4:], typ)
	binary.BigEndian.PutUint64(b[8:], declared)
	return b
}

// xCheckSplit holds the invariants of splitSegmentFile on any input: no
// panic, and on success the two parts tile the file, the init part is a
// well-formed ftyp+moov box sequence, and the media part starts at a moof
// box header.
func xCheckSplit(t testing.TB, data []byte) {
	p := filepath.Join(t.TempDir(), "s.m4s")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	init, media, err := splitSegmentFile(p)
	if err != nil {
		return
	}
	if int64(len(init))+media != int64(len(data)) {
		t.Fatalf("init %d + media %d != file %d", len(init), media, len(data))
	}
	if len(init) > worker.MaxHLSInitBytes || media > worker.MaxHLSSegmentBytes || media < 8 {
		t.Fatalf("sizes out of bounds: init %d media %d", len(init), media)
	}
	// Walk the init part: boxes must tile it exactly.
	var off int
	var ftyp, moov bool
	for off < len(init) {
		if off+8 > len(init) {
			t.Fatalf("init ends inside a box header at %d", off)
		}
		sz := int(binary.BigEndian.Uint32(init[off:]))
		hdr := 8
		if sz == 1 {
			if off+16 > len(init) {
				t.Fatalf("init ends inside a large box header")
			}
			sz64 := binary.BigEndian.Uint64(init[off+8:])
			if sz64 > uint64(len(init)) {
				t.Fatalf("large box %d larger than init", sz64)
			}
			sz, hdr = int(sz64), 16
		}
		if sz < hdr || off+sz > len(init) {
			t.Fatalf("box at %d has size %d inside init of %d", off, sz, len(init))
		}
		switch string(init[off+4 : off+8]) {
		case "ftyp":
			ftyp = off == 0
		case "moov":
			moov = true
		}
		off += sz
	}
	if !ftyp || !moov {
		t.Fatalf("init lacks ftyp first or moov")
	}
	if string(data[len(init)+4:len(init)+8]) != "moof" {
		t.Fatalf("media part starts with %q", data[len(init)+4:len(init)+8])
	}
}

func FuzzXSplitSegmentFile(f *testing.F) {
	good := xcat(xbox("ftyp", 16), xbox("moov", 100), xbox("moof", 50), xbox("mdat", 1000))
	f.Add(good)
	f.Add(xcat(xbox("ftyp", 8), xbigbox("moov", 20, 36), xbox("moof", 8), xbox("mdat", 4)))
	f.Add(xcat(xbox("ftyp", 8), xbox("free", 0), xbox("moov", 8), []byte{0, 0, 0, 0, 'm', 'o', 'o', 'f'}))
	f.Add(xcat(xbox("ftyp", 8), xbox("moov", 8), []byte{0, 0, 0, 8, 'm', 'o', 'o', 'f'}))
	f.Add(xcat(xbox("ftyp", 8), xbox("moov", 8), []byte{0, 0, 0, 1, 'm', 'o', 'o', 'f'}))
	f.Add(xcat(xbox("ftyp", 8), []byte{0xff, 0xff, 0xff, 0xff, 'm', 'o', 'o', 'v'}))
	f.Add([]byte{})
	f.Add(good[:12])
	f.Fuzz(func(t *testing.T, data []byte) { xCheckSplit(t, data) })
}

// TestXSplitSegmentFileCorpus runs the invariants over hand-made hostile
// files and checks the ones that must be refused.
func TestXSplitSegmentFileCorpus(t *testing.T) {
	good := xcat(xbox("ftyp", 16), xbox("moov", 100), xbox("moof", 50), xbox("mdat", 1000))
	for name, b := range map[string][]byte{
		"empty":                       {},
		"good":                        good,
		"large moov box":              xcat(xbox("ftyp", 8), xbigbox("moov", 20, 36), xbox("moof", 8), xbox("mdat", 4)),
		"large size under header":     xcat(xbox("ftyp", 8), xbigbox("moov", 20, 5), xbox("moof", 8)),
		"large size beyond file":      xcat(xbox("ftyp", 8), xbigbox("moov", 20, 1<<40), xbox("moof", 8)),
		"large size max":              xcat(xbox("ftyp", 8), xbigbox("moov", 20, 1<<63), xbox("moof", 8)),
		"large size 2^64-1":           xcat(xbox("ftyp", 8), xbigbox("moov", 20, ^uint64(0)), xbox("moof", 8)),
		"large moof header cut":       xcat(xbox("ftyp", 8), xbox("moov", 8), []byte{0, 0, 0, 1, 'm', 'o', 'o', 'f', 0, 0}),
		"moov after moof":             xcat(xbox("ftyp", 8), xbox("moof", 8), xbox("moov", 8)),
		"ftyp only":                   xbox("ftyp", 8),
		"seven bytes after moov":      xcat(xbox("ftyp", 8), xbox("moov", 8), make([]byte, 7)),
		"mdat before moof":            xcat(xbox("ftyp", 8), xbox("moov", 8), xbox("mdat", 8), xbox("moof", 8)),
		"size 1..7":                   xcat(xbox("ftyp", 8), []byte{0, 0, 0, 7, 'm', 'o', 'o', 'v'}, xbox("moof", 8)),
		"size smaller than large hdr": xcat(xbox("ftyp", 8), []byte{0, 0, 0, 1, 'm', 'o', 'o', 'v', 0, 0, 0, 0, 0, 0, 0, 12}, xbox("moof", 8)),
		"nul types":                   xcat([]byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 0, 0, 0, 0, 0, 0, 0, 0}, []byte{0, 0, 0, 8, 0, 0, 0, 0}, xbox("moof", 8)),
	} {
		xCheckSplit(t, b)
		_ = name
	}
}

func xSplitErr(t *testing.T, b []byte) error {
	p := filepath.Join(t.TempDir(), "x.m4s")
	os.WriteFile(p, b, 0o644)
	_, _, err := splitSegmentFile(p)
	return err
}

// TestXSplitRejectsMdatInInit: media data before the first moof is not an
// init segment; the init part would carry sample bytes to every player.
func TestXSplitRejectsMdatInInit(t *testing.T) {
	if err := xSplitErr(t, xcat(xbox("ftyp", 8), xbox("moov", 8), xbox("mdat", 64), xbox("moof", 8))); err == nil {
		t.Error("mdat before the first moof was accepted into the init segment")
	}
}

// TestXSplitRejectsTruncatedMediaPart: boxes from the first moof on are
// not walked, so a file ffmpeg left cut short is served as a segment.
func TestXSplitRejectsTruncatedMediaPart(t *testing.T) {
	for name, b := range map[string][]byte{
		"moof claims 1000 bytes, 28 follow": xcat(xbox("ftyp", 8), xbox("moov", 8), []byte{0, 0, 3, 232, 'm', 'o', 'o', 'f'}, make([]byte, 20)),
		"moof without mdat":                 xcat(xbox("ftyp", 8), xbox("moov", 8), xbox("moof", 40)),
		"mdat claims 64 KiB, 108 present":   xcat(xbox("ftyp", 8), xbox("moov", 8), xbox("moof", 40), []byte{0, 1, 0, 0, 'm', 'd', 'a', 't'}, make([]byte, 100)),
	} {
		t.Run(name, func(t *testing.T) {
			if err := xSplitErr(t, b); err == nil {
				t.Error("accepted as a complete media segment")
			}
		})
	}
}
