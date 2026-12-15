package console

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// decodeQR is an independent reader used only to check the encoder: it reads
// the format information, unmasks, extracts the codewords, verifies every
// Reed-Solomon block has zero syndromes and parses the byte-mode segment.
func decodeQR(t *testing.T, q *QR) []byte {
	t.Helper()
	n := q.Size
	if n != 17+4*q.Version {
		t.Fatalf("size %d for version %d", n, q.Version)
	}
	// Format bits, first copy (same coordinates as drawFormatInto).
	at := func(x, y int) bool { return q.Modules[y][x] }
	var coords [15][2]int
	for i := 0; i <= 5; i++ {
		coords[i] = [2]int{8, i}
	}
	coords[6], coords[7], coords[8] = [2]int{8, 7}, [2]int{8, 8}, [2]int{7, 8}
	for i := 9; i < 15; i++ {
		coords[i] = [2]int{14 - i, 8}
	}
	bits := 0
	for i, c := range coords {
		if at(c[0], c[1]) {
			bits |= 1 << i
		}
	}
	// Second copy must agree.
	bits2 := 0
	for i := 0; i < 8; i++ {
		if at(n-1-i, 8) {
			bits2 |= 1 << i
		}
	}
	for i := 8; i < 15; i++ {
		if at(8, n-15+i) {
			bits2 |= 1 << i
		}
	}
	if bits != bits2 {
		t.Fatalf("format copies differ: %015b %015b", bits, bits2)
	}
	if !at(8, n-8) {
		t.Fatal("dark module missing")
	}
	raw := bits ^ 0x5412
	data := raw >> 10
	// BCH remainder must be zero.
	rem := raw
	for i := 14; i >= 10; i-- {
		if rem>>i&1 == 1 {
			rem ^= 0x537 << (i - 10)
		}
	}
	if rem != 0 {
		t.Fatalf("format BCH check failed: %015b", raw)
	}
	if data>>3 != 0 {
		t.Fatalf("level bits %02b, want M (00)", data>>3)
	}
	mask := data & 7
	// Finder patterns.
	for _, c := range [][2]int{{0, 0}, {n - 7, 0}, {0, n - 7}} {
		for dy := 0; dy < 7; dy++ {
			for dx := 0; dx < 7; dx++ {
				d := max(abs(dx-3), abs(dy-3))
				if at(c[0]+dx, c[1]+dy) != (d != 2) {
					t.Fatalf("finder at %v broken", c)
				}
			}
		}
	}
	// Timing patterns.
	for i := 8; i < n-8; i++ {
		if at(i, 6) != (i%2 == 0) || at(6, i) != (i%2 == 0) {
			t.Fatalf("timing pattern broken at %d", i)
		}
	}
	// Version information (v >= 7), both copies.
	if q.Version >= 7 {
		v1, v2 := 0, 0
		for i := 0; i < 18; i++ {
			a, b := n-11+i%3, i/3
			if at(a, b) {
				v1 |= 1 << i
			}
			if at(b, a) {
				v2 |= 1 << i
			}
		}
		if v1 != v2 || v1>>12 != q.Version {
			t.Fatalf("version info %018b / %018b", v1, v2)
		}
	}
	ref := &QR{Version: q.Version, Size: n}
	fn := ref.functionPatterns()
	var stream []byte
	var cur byte
	cnt := 0
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < n; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				y := vert
				if (right+1)&2 == 0 {
					y = n - 1 - vert
				}
				if fn[y][x] {
					continue
				}
				b := at(x, y) != qrMaskBit(mask, x, y)
				cur <<= 1
				if b {
					cur |= 1
				}
				cnt++
				if cnt == 8 {
					stream = append(stream, cur)
					cur, cnt = 0, 0
				}
			}
		}
	}
	blk := qrBlocks[q.Version]
	ecLen := blk[0]
	var sizes []int
	for g := 0; g < 2; g++ {
		for i := 0; i < blk[1+2*g]; i++ {
			sizes = append(sizes, blk[2+2*g])
		}
	}
	total := 0
	for _, s := range sizes {
		total += s + ecLen
	}
	if len(stream) < total {
		t.Fatalf("stream %d < %d codewords", len(stream), total)
	}
	blocks := make([][]byte, len(sizes))
	k := 0
	for i := 0; i < sizes[len(sizes)-1]; i++ {
		for b, s := range sizes {
			if i < s {
				blocks[b] = append(blocks[b], stream[k])
				k++
			}
		}
	}
	for i := 0; i < ecLen; i++ {
		for b := range sizes {
			blocks[b] = append(blocks[b], stream[k])
			k++
		}
	}
	var dataCW []byte
	for b, s := range sizes {
		// Syndromes: the codeword polynomial evaluated at alpha^0..alpha^(ec-1).
		alpha := byte(1)
		for i := 0; i < ecLen; i++ {
			var acc byte
			for _, c := range blocks[b] {
				acc = gfMul(acc, alpha) ^ c
			}
			if acc != 0 {
				t.Fatalf("block %d syndrome %d nonzero", b, i)
			}
			alpha = gfMul(alpha, 2)
		}
		dataCW = append(dataCW, blocks[b][:s]...)
	}
	// Bit reader.
	pos := 0
	read := func(nb int) int {
		v := 0
		for i := 0; i < nb; i++ {
			v = v<<1 | int(dataCW[pos/8]>>(7-pos%8)&1)
			pos++
		}
		return v
	}
	if m := read(4); m != 4 {
		t.Fatalf("mode %04b, want byte mode", m)
	}
	cb := 8
	if q.Version >= 10 {
		cb = 16
	}
	l := read(cb)
	out := make([]byte, l)
	for i := range out {
		out[i] = byte(read(8))
	}
	return out
}

func TestQRRoundTripAllVersions(t *testing.T) {
	seen := map[int]bool{}
	for l := 1; l <= 666; l += 7 {
		in := bytes.Repeat([]byte("neptone://enroll?v=1&"), 40)[:l]
		q, e := EncodeQR(in)
		if e != nil {
			t.Fatalf("len %d: %v", l, e)
		}
		seen[q.Version] = true
		if got := decodeQR(t, q); !bytes.Equal(got, in) {
			t.Fatalf("len %d v%d: round trip mismatch", l, q.Version)
		}
	}
	for v := 1; v <= 20; v++ {
		if !seen[v] {
			t.Errorf("version %d not exercised", v)
		}
	}
	if _, e := EncodeQR(make([]byte, 667)); e != ErrQRTooLong {
		t.Fatalf("667 bytes: %v", e)
	}
}

func TestQRCapacityBoundaries(t *testing.T) {
	// Byte-mode capacities at level M for versions 1-20.
	capacity := []int{0, 14, 26, 42, 62, 84, 106, 122, 152, 180, 213, 251, 287, 331, 362, 412, 450, 504, 560, 624, 666}
	for v := 1; v <= 20; v++ {
		q, e := EncodeQR(make([]byte, capacity[v]))
		if e != nil || q.Version != v {
			t.Errorf("capacity %d: version %d (%v), want %d", capacity[v], q.Version, e, v)
		}
		if v < 20 {
			q, _ = EncodeQR(make([]byte, capacity[v]+1))
			if q.Version != v+1 {
				t.Errorf("capacity %d+1: version %d, want %d", capacity[v], q.Version, v+1)
			}
		}
	}
}

func TestQREveryMaskDecodes(t *testing.T) {
	in := []byte(samplePayload)
	for m := 0; m < 8; m++ {
		q, e := encodeQR(in, m)
		if e != nil || q.Mask != m {
			t.Fatal(e)
		}
		if got := decodeQR(t, q); !bytes.Equal(got, in) {
			t.Fatalf("mask %d mismatch", m)
		}
	}
}

func TestQRSVGPath(t *testing.T) {
	q, _ := EncodeQR([]byte(samplePayload))
	path, size := q.SVGPath()
	if size != q.Size+8 || !strings.HasPrefix(path, "M4 4h7v1h-7z") {
		t.Fatalf("size %d path %.40s", size, path)
	}
	for _, c := range path {
		if !strings.ContainsRune("0123456789Mhvz -", c) {
			t.Fatalf("unexpected %q in path", c)
		}
	}
}

const samplePayload = "neptone://enroll?v=1&n=localhost&e=localhost:18444&a=localhost:18443&ca=47DEQpj8HBSa-_TImW-5JCeuQeRkm5NMpJWZG3hSuFU&c=abcdefgh234567abcdefgh234567abcdef&x=1765580400"

// The fixture lets the frontend tests decode the encoder's output with an
// independent decoder (jsQR). Regenerate with NEPTONE_UPDATE_QR_FIXTURES=1.
const qrFixturePath = "../client/src/test/qr-fixtures.json"

type qrFixture struct {
	Text    string   `json:"text"`
	Version int      `json:"version"`
	Rows    []string `json:"rows"`
}

func qrFixtures(t *testing.T) []byte {
	var out []qrFixture
	for _, text := range []string{
		samplePayload,
		"neptone://enroll?v=1&n=neptone.example.net&e=neptone.example.net:8444&a=neptone.example.net:8443&ca=" + strings.Repeat("Q", 43) + "&c=zzzzzzzz234567zzzzzzzz234567zzzzzz&x=4102444800",
		"neptone://enroll?v=1",
		strings.Repeat("A", 400),
		strings.Repeat("0123456789", 66),
	} {
		q, e := EncodeQR([]byte(text))
		if e != nil {
			t.Fatal(e)
		}
		out = append(out, qrFixture{text, q.Version, q.Rows()})
	}
	b, e := json.MarshalIndent(out, "", " ")
	if e != nil {
		t.Fatal(e)
	}
	return append(b, '\n')
}

func TestQRFixtureCurrent(t *testing.T) {
	want := qrFixtures(t)
	if os.Getenv("NEPTONE_UPDATE_QR_FIXTURES") == "1" {
		if e := os.WriteFile(qrFixturePath, want, 0o644); e != nil {
			t.Fatal(e)
		}
	}
	got, e := os.ReadFile(qrFixturePath)
	if e != nil {
		t.Skipf("fixture missing (%v); run with NEPTONE_UPDATE_QR_FIXTURES=1", e)
	}
	if !bytes.Equal(got, want) {
		t.Fatal(fmt.Sprintf("%s is stale; run with NEPTONE_UPDATE_QR_FIXTURES=1", qrFixturePath))
	}
}
