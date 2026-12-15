package console

import (
	"errors"
	"strconv"
	"strings"
)

// QR code encoder (ISO/IEC 18004): byte mode, error correction level M,
// versions 1–20. It exists so the console can draw the enrollment QR code
// without a third-party library in the browser or the binary. The enrollment
// payload is 180–220 bytes (version 9–10).

// qrBlocks per version for level M: EC codewords per block, then (count,
// data codewords) for group 1 and group 2.
var qrBlocks = [21][5]int{
	{},
	{10, 1, 16, 0, 0}, {16, 1, 28, 0, 0}, {26, 1, 44, 0, 0}, {18, 2, 32, 0, 0}, {24, 2, 43, 0, 0},
	{16, 4, 27, 0, 0}, {18, 4, 31, 0, 0}, {22, 2, 38, 2, 39}, {22, 3, 36, 2, 37}, {26, 4, 43, 1, 44},
	{30, 1, 50, 4, 51}, {22, 6, 36, 2, 37}, {22, 8, 37, 1, 38}, {24, 4, 40, 5, 41}, {24, 5, 41, 5, 42},
	{28, 7, 45, 3, 46}, {28, 10, 46, 1, 47}, {26, 9, 43, 4, 44}, {26, 3, 44, 11, 45}, {26, 3, 41, 13, 42},
}

var qrAlign = [21][]int{
	{}, {}, {6, 18}, {6, 22}, {6, 26}, {6, 30}, {6, 34}, {6, 22, 38}, {6, 24, 42}, {6, 26, 46}, {6, 28, 50},
	{6, 30, 54}, {6, 32, 58}, {6, 34, 62}, {6, 26, 46, 66}, {6, 26, 48, 70}, {6, 26, 50, 74}, {6, 30, 54, 78},
	{6, 30, 56, 82}, {6, 30, 58, 86}, {6, 34, 62, 90},
}

func qrDataCodewords(v int) int {
	b := qrBlocks[v]
	return b[1]*b[2] + b[3]*b[4]
}

// QR is an encoded symbol: Modules[y][x] is true for a dark module.
type QR struct {
	Version int
	Mask    int
	Size    int
	Modules [][]bool
}

// ErrQRTooLong is returned for input beyond version 20-M (666 bytes).
var ErrQRTooLong = errors.New("qr: data too long")

// EncodeQR encodes data in byte mode at level M with the smallest version
// that fits and the mask with the lowest penalty.
func EncodeQR(data []byte) (*QR, error) {
	return encodeQR(data, -1)
}

func encodeQR(data []byte, forceMask int) (*QR, error) {
	v := 0
	for ver := 1; ver <= 20; ver++ {
		countBits := 8
		if ver >= 10 {
			countBits = 16
		}
		if 4+countBits+8*len(data) <= 8*qrDataCodewords(ver) {
			v = ver
			break
		}
	}
	if v == 0 {
		return nil, ErrQRTooLong
	}
	// Data bit stream.
	var bits []bool
	put := func(val, n int) {
		for i := n - 1; i >= 0; i-- {
			bits = append(bits, val>>i&1 == 1)
		}
	}
	put(0b0100, 4)
	if v >= 10 {
		put(len(data), 16)
	} else {
		put(len(data), 8)
	}
	for _, b := range data {
		put(int(b), 8)
	}
	capBits := 8 * qrDataCodewords(v)
	put(0, min(4, capBits-len(bits)))
	for len(bits)%8 != 0 {
		bits = append(bits, false)
	}
	for pad := 0xEC; len(bits) < capBits; pad ^= 0xEC ^ 0x11 {
		put(pad, 8)
	}
	cw := make([]byte, len(bits)/8)
	for i, b := range bits {
		if b {
			cw[i/8] |= 1 << (7 - i%8)
		}
	}
	all := qrInterleave(v, cw)

	q := &QR{Version: v, Size: 17 + 4*v}
	fn := q.functionPatterns()
	q.placeData(all, fn)
	best, bestScore := 0, -1
	if forceMask >= 0 {
		best = forceMask
	} else {
		for m := 0; m < 8; m++ {
			t := q.clone()
			t.applyMask(m, fn)
			t.drawFormat(m)
			if s := t.penalty(); bestScore < 0 || s < bestScore {
				best, bestScore = m, s
			}
		}
	}
	q.applyMask(best, fn)
	q.drawFormat(best)
	q.Mask = best
	return q, nil
}

// qrInterleave splits data codewords into blocks, appends Reed-Solomon EC
// codewords and interleaves both.
func qrInterleave(v int, data []byte) []byte {
	b := qrBlocks[v]
	ecLen := b[0]
	var blocks [][]byte
	off := 0
	for g := 0; g < 2; g++ {
		for i := 0; i < b[1+2*g]; i++ {
			n := b[2+2*g]
			blocks = append(blocks, data[off:off+n])
			off += n
		}
	}
	gen := rsGenerator(ecLen)
	ecs := make([][]byte, len(blocks))
	for i, blk := range blocks {
		ecs[i] = rsRemainder(blk, gen)
	}
	var out []byte
	maxLen := b[2]
	if b[3] > 0 {
		maxLen = b[4]
	}
	for i := 0; i < maxLen; i++ {
		for _, blk := range blocks {
			if i < len(blk) {
				out = append(out, blk[i])
			}
		}
	}
	for i := 0; i < ecLen; i++ {
		for _, ec := range ecs {
			out = append(out, ec[i])
		}
	}
	return out
}

// GF(256) with the QR primitive polynomial x^8+x^4+x^3+x^2+1.
func gfMul(a, b byte) byte {
	var p byte
	for b > 0 {
		if b&1 == 1 {
			p ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1D
		}
		b >>= 1
	}
	return p
}

// rsGenerator returns the monic generator polynomial of the given degree
// (coefficients from x^(degree-1) down to x^0; the leading 1 is implied).
func rsGenerator(degree int) []byte {
	g := make([]byte, degree)
	g[degree-1] = 1
	root := byte(1)
	for i := 0; i < degree; i++ {
		for j := 0; j < degree; j++ {
			g[j] = gfMul(g[j], root)
			if j+1 < degree {
				g[j] ^= g[j+1]
			}
		}
		root = gfMul(root, 2)
	}
	return g
}

func rsRemainder(data, gen []byte) []byte {
	r := make([]byte, len(gen))
	for _, d := range data {
		f := d ^ r[0]
		copy(r, r[1:])
		r[len(r)-1] = 0
		for i := range r {
			r[i] ^= gfMul(gen[i], f)
		}
	}
	return r
}

func (q *QR) clone() *QR {
	c := &QR{Version: q.Version, Size: q.Size, Modules: make([][]bool, q.Size)}
	for y := range q.Modules {
		c.Modules[y] = append([]bool(nil), q.Modules[y]...)
	}
	return c
}

// functionPatterns draws finders, separators, timing, alignment, the dark
// module and version information, and reserves the format areas. It returns
// the function-module map.
func (q *QR) functionPatterns() [][]bool {
	n := q.Size
	q.Modules = make([][]bool, n)
	fn := make([][]bool, n)
	for y := range n {
		q.Modules[y] = make([]bool, n)
		fn[y] = make([]bool, n)
	}
	set := func(x, y int, dark bool) { q.Modules[y][x] = dark; fn[y][x] = true }
	for i := 0; i < n; i++ {
		set(6, i, i%2 == 0)
		set(i, 6, i%2 == 0)
	}
	finder := func(cx, cy int) {
		for dy := -4; dy <= 4; dy++ {
			for dx := -4; dx <= 4; dx++ {
				x, y := cx+dx, cy+dy
				if x < 0 || y < 0 || x >= n || y >= n {
					continue
				}
				d := max(abs(dx), abs(dy))
				set(x, y, d != 2 && d != 4)
			}
		}
	}
	finder(3, 3)
	finder(n-4, 3)
	finder(3, n-4)
	al := qrAlign[q.Version]
	for i, ay := range al {
		for j, ax := range al {
			if i == 0 && j == 0 || i == 0 && j == len(al)-1 || i == len(al)-1 && j == 0 {
				continue
			}
			for dy := -2; dy <= 2; dy++ {
				for dx := -2; dx <= 2; dx++ {
					set(ax+dx, ay+dy, max(abs(dx), abs(dy)) != 1)
				}
			}
		}
	}
	// Reserve format areas (drawn per mask later).
	q.drawFormatInto(0, set)
	if q.Version >= 7 {
		rem := q.Version
		for i := 0; i < 12; i++ {
			rem = rem<<1 ^ (rem>>11)*0x1F25
		}
		bits := q.Version<<12 | rem
		for i := 0; i < 18; i++ {
			dark := bits>>i&1 == 1
			a, b := n-11+i%3, i/3
			set(a, b, dark)
			set(b, a, dark)
		}
	}
	return fn
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func (q *QR) drawFormat(mask int) {
	q.drawFormatInto(mask, func(x, y int, dark bool) { q.Modules[y][x] = dark })
}

// drawFormatInto writes the 15 format bits (level M = 00, mask) twice and
// the always-dark module.
func (q *QR) drawFormatInto(mask int, set func(x, y int, dark bool)) {
	data := 0<<3 | mask
	rem := data
	for i := 0; i < 10; i++ {
		rem = rem<<1 ^ (rem>>9)*0x537
	}
	bits := (data<<10 | rem) ^ 0x5412
	bit := func(i int) bool { return bits>>i&1 == 1 }
	n := q.Size
	for i := 0; i <= 5; i++ {
		set(8, i, bit(i))
	}
	set(8, 7, bit(6))
	set(8, 8, bit(7))
	set(7, 8, bit(8))
	for i := 9; i < 15; i++ {
		set(14-i, 8, bit(i))
	}
	for i := 0; i < 8; i++ {
		set(n-1-i, 8, bit(i))
	}
	for i := 8; i < 15; i++ {
		set(8, n-15+i, bit(i))
	}
	set(8, n-8, true)
}

// placeData writes the codewords in the zigzag order, skipping function
// modules; remainder bits stay light.
func (q *QR) placeData(data []byte, fn [][]bool) {
	n := q.Size
	i := 0
	for right := n - 1; right >= 1; right -= 2 {
		if right == 6 {
			right = 5
		}
		for vert := 0; vert < n; vert++ {
			for j := 0; j < 2; j++ {
				x := right - j
				upward := (right+1)&2 == 0
				y := vert
				if upward {
					y = n - 1 - vert
				}
				if !fn[y][x] && i < len(data)*8 {
					q.Modules[y][x] = data[i>>3]>>(7-i&7)&1 == 1
					i++
				}
			}
		}
	}
}

func qrMaskBit(m, x, y int) bool {
	switch m {
	case 0:
		return (x+y)%2 == 0
	case 1:
		return y%2 == 0
	case 2:
		return x%3 == 0
	case 3:
		return (x+y)%3 == 0
	case 4:
		return (x/3+y/2)%2 == 0
	case 5:
		return x*y%2+x*y%3 == 0
	case 6:
		return (x*y%2+x*y%3)%2 == 0
	default:
		return ((x+y)%2+x*y%3)%2 == 0
	}
}

func (q *QR) applyMask(m int, fn [][]bool) {
	for y := 0; y < q.Size; y++ {
		for x := 0; x < q.Size; x++ {
			if !fn[y][x] && qrMaskBit(m, x, y) {
				q.Modules[y][x] = !q.Modules[y][x]
			}
		}
	}
}

// penalty implements the four mask evaluation rules.
func (q *QR) penalty() int {
	n := q.Size
	at := func(x, y int, transpose bool) bool {
		if transpose {
			return q.Modules[x][y]
		}
		return q.Modules[y][x]
	}
	score := 0
	for _, tr := range []bool{false, true} {
		for y := 0; y < n; y++ {
			run := 1
			for x := 1; x <= n; x++ {
				if x < n && at(x, y, tr) == at(x-1, y, tr) {
					run++
					continue
				}
				if run >= 5 {
					score += 3 + run - 5
				}
				run = 1
			}
			// Finder-like 1:1:3:1:1 with four light modules on one side.
			for x := 0; x+11 <= n; x++ {
				a := [11]bool{}
				for k := range 11 {
					a[k] = at(x+k, y, tr)
				}
				p1 := [11]bool{true, false, true, true, true, false, true, false, false, false, false}
				p2 := [11]bool{false, false, false, false, true, false, true, true, true, false, true}
				if a == p1 || a == p2 {
					score += 40
				}
			}
		}
	}
	dark := 0
	for y := 0; y < n; y++ {
		for x := 0; x < n; x++ {
			if q.Modules[y][x] {
				dark++
			}
			if x+1 < n && y+1 < n {
				c := q.Modules[y][x]
				if q.Modules[y][x+1] == c && q.Modules[y+1][x] == c && q.Modules[y+1][x+1] == c {
					score += 3
				}
			}
		}
	}
	total := n * n
	k := (abs(dark*20-total*10)+total-1)/total - 1
	if k > 0 {
		score += k * 10
	}
	return score
}

// SVGPath returns a path ("M x y h w v1 h-w z" per horizontal run of dark
// modules) in a coordinate system with a 4-module quiet zone, and the full
// side length including the quiet zone.
func (q *QR) SVGPath() (string, int) {
	var b strings.Builder
	for y := 0; y < q.Size; y++ {
		for x := 0; x < q.Size; {
			if !q.Modules[y][x] {
				x++
				continue
			}
			start := x
			for x < q.Size && q.Modules[y][x] {
				x++
			}
			w := strconv.Itoa(x - start)
			b.WriteString("M" + strconv.Itoa(start+4) + " " + strconv.Itoa(y+4) + "h" + w + "v1h-" + w + "z")
		}
	}
	return b.String(), q.Size + 8
}

// Rows returns the matrix as strings of '1' (dark) and '0' (light).
func (q *QR) Rows() []string {
	out := make([]string, q.Size)
	for y, row := range q.Modules {
		b := make([]byte, len(row))
		for x, d := range row {
			b[x] = '0'
			if d {
				b[x] = '1'
			}
		}
		out[y] = string(b)
	}
	return out
}
