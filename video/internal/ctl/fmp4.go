package ctl

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
)

// A minimal reader of the fMP4 boxes `check playback` needs to verify a
// transcoded rendition the way a player sees it: the sample entry's codec and
// size from the init segment, and each fragment's presentation span and
// whether it starts on a sync sample. Times are computed as ISO BMFF defines
// them (tfdt plus the preceding sample durations plus the composition
// offset, less the edit list's media time), which is what AVFoundation does.

type mp4Box struct {
	typ  string
	body []byte
}

// mp4Boxes splits b into its top-level boxes; it stops at a malformed one.
func mp4Boxes(b []byte) []mp4Box {
	var out []mp4Box
	for len(b) >= 8 {
		sz := uint64(binary.BigEndian.Uint32(b))
		hdr := uint64(8)
		if sz == 1 && len(b) >= 16 {
			sz, hdr = binary.BigEndian.Uint64(b[8:]), 16
		}
		if sz == 0 {
			sz = uint64(len(b))
		}
		if sz < hdr || sz > uint64(len(b)) {
			break
		}
		out = append(out, mp4Box{string(b[4:8]), b[hdr:sz]})
		b = b[sz:]
	}
	return out
}

// mp4Find returns the body of the first box at path, or nil.
func mp4Find(b []byte, path ...string) []byte {
	for _, bx := range mp4Boxes(b) {
		if bx.typ != path[0] {
			continue
		}
		if len(path) == 1 {
			return bx.body
		}
		if r := mp4Find(bx.body, path[1:]...); r != nil {
			return r
		}
	}
	return nil
}

// mp4Track is what an init segment says about its (single) track.
type mp4Track struct {
	timescale     uint32
	sampleEntry   string // avc1, avc3, hvc1, mp4a...
	width, height int    // of a visual sample entry
	defDur        int64  // trex default_sample_duration
	defFlags      uint32 // trex default_sample_flags
	editStart     int64  // the edit list's first media time
}

func parseInit(init []byte) (mp4Track, error) {
	var t mp4Track
	mdhd := mp4Find(init, "moov", "trak", "mdia", "mdhd")
	switch {
	case len(mdhd) >= 24 && mdhd[0] == 1:
		t.timescale = binary.BigEndian.Uint32(mdhd[20:])
	case len(mdhd) >= 16:
		t.timescale = binary.BigEndian.Uint32(mdhd[12:])
	}
	if t.timescale == 0 {
		return t, fmt.Errorf("init segment has no media timescale")
	}
	if stsd := mp4Find(init, "moov", "trak", "mdia", "minf", "stbl", "stsd"); len(stsd) > 8 {
		if es := mp4Boxes(stsd[8:]); len(es) > 0 {
			t.sampleEntry = es[0].typ
			if b := es[0].body; len(b) >= 28 {
				t.width, t.height = int(binary.BigEndian.Uint16(b[24:])), int(binary.BigEndian.Uint16(b[26:]))
			}
		}
	}
	if trex := mp4Find(init, "moov", "mvex", "trex"); len(trex) >= 24 {
		t.defDur = int64(binary.BigEndian.Uint32(trex[12:]))
		t.defFlags = binary.BigEndian.Uint32(trex[20:])
	}
	if elst := mp4Find(init, "moov", "trak", "edts", "elst"); len(elst) >= 8 {
		p := elst[8:]
		for range binary.BigEndian.Uint32(elst[4:]) {
			var mt int64
			switch {
			case elst[0] == 1 && len(p) >= 20:
				mt, p = int64(binary.BigEndian.Uint64(p[8:])), p[20:]
			case elst[0] == 0 && len(p) >= 12:
				mt, p = int64(int32(binary.BigEndian.Uint32(p[4:]))), p[12:]
			default:
				mt = -2
			}
			if mt == -2 {
				break
			}
			if mt >= 0 { // -1 is an empty edit
				t.editStart = mt
				break
			}
		}
	}
	return t, nil
}

// mp4Fragment is what one media segment holds, in seconds.
type mp4Fragment struct {
	start, end float64 // presentation span
	firstStart float64 // presentation time of the first sample in decode order
	firstSync  bool    // the first sample is a sync sample
	frame      float64 // the first sample's duration
	samples    int
}

const sampleNonSync = 0x00010000

// parseFragment reads the samples of every moof of a media segment.
func (t mp4Track) parseFragment(seg []byte) (mp4Fragment, error) {
	f := mp4Fragment{}
	lo, hi := int64(math.MaxInt64), int64(math.MinInt64)
	first := true
	for _, moof := range mp4Boxes(seg) {
		if moof.typ != "moof" {
			continue
		}
		for _, traf := range mp4Boxes(moof.body) {
			if traf.typ != "traf" {
				continue
			}
			dd, df := t.defDur, t.defFlags
			if tfhd := mp4Find(traf.body, "tfhd"); len(tfhd) >= 8 {
				fl := binary.BigEndian.Uint32(tfhd) & 0xffffff
				p := 8
				for _, opt := range []struct {
					bit  uint32
					size int
				}{{0x01, 8}, {0x02, 4}, {0x08, 4}, {0x10, 4}, {0x20, 4}} {
					if fl&opt.bit == 0 {
						continue
					}
					if len(tfhd) < p+opt.size {
						return f, fmt.Errorf("short tfhd")
					}
					switch opt.bit {
					case 0x08:
						dd = int64(binary.BigEndian.Uint32(tfhd[p:]))
					case 0x20:
						df = binary.BigEndian.Uint32(tfhd[p:])
					}
					p += opt.size
				}
			}
			tfdt := mp4Find(traf.body, "tfdt")
			var dt int64
			switch {
			case len(tfdt) >= 12 && tfdt[0] == 1:
				dt = int64(binary.BigEndian.Uint64(tfdt[4:]))
			case len(tfdt) >= 8:
				dt = int64(binary.BigEndian.Uint32(tfdt[4:]))
			default:
				return f, fmt.Errorf("fragment without tfdt")
			}
			for _, trun := range mp4Boxes(traf.body) {
				b := trun.body
				if trun.typ != "trun" || len(b) < 8 {
					continue
				}
				fl := binary.BigEndian.Uint32(b) & 0xffffff
				n := int(binary.BigEndian.Uint32(b[4:]))
				p := 8
				if fl&0x01 != 0 {
					p += 4
				}
				firstFlags, hasFirst := uint32(0), false
				if fl&0x04 != 0 {
					if len(b) < p+4 {
						return f, fmt.Errorf("short trun")
					}
					firstFlags, hasFirst = binary.BigEndian.Uint32(b[p:]), true
					p += 4
				}
				per := 0
				for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} {
					if fl&bit != 0 {
						per += 4
					}
				}
				if n < 0 || len(b) < p+n*per {
					return f, fmt.Errorf("short trun")
				}
				for i := range n {
					dur, flags, cts := dd, df, int64(0)
					if i == 0 && hasFirst {
						flags = firstFlags
					}
					if fl&0x100 != 0 {
						dur = int64(binary.BigEndian.Uint32(b[p:]))
						p += 4
					}
					if fl&0x200 != 0 {
						p += 4
					}
					if fl&0x400 != 0 {
						flags = binary.BigEndian.Uint32(b[p:])
						p += 4
					}
					if fl&0x800 != 0 {
						if b[0] == 1 {
							cts = int64(int32(binary.BigEndian.Uint32(b[p:])))
						} else {
							cts = int64(binary.BigEndian.Uint32(b[p:]))
						}
						p += 4
					}
					pt := dt + cts - t.editStart
					if first {
						first = false
						f.firstStart = float64(pt) / float64(t.timescale)
						f.firstSync = flags&sampleNonSync == 0
						f.frame = float64(dur) / float64(t.timescale)
					}
					lo, hi = min(lo, pt), max(hi, pt+dur)
					dt += dur
					f.samples++
				}
			}
		}
	}
	if f.samples == 0 {
		return f, fmt.Errorf("segment holds no samples")
	}
	f.start, f.end = float64(lo)/float64(t.timescale), float64(hi)/float64(t.timescale)
	return f, nil
}

// hvcCCodecs is the RFC 6381 CODECS string (ISO/IEC 14496-15 Annex E) of
// the HEVC configuration in an init segment's hvc1 sample entry: what the
// stream really is, to compare with what the playlist's CODECS claims.
func hvcCCodecs(init []byte) (string, error) {
	stsd := mp4Find(init, "moov", "trak", "mdia", "minf", "stbl", "stsd")
	// stsd: version and flags, entry count, then the sample entry box,
	// whose visual sample entry fields take 78 bytes before its children.
	if len(stsd) < 8+8+78 || string(stsd[12:16]) != "hvc1" {
		return "", fmt.Errorf("no hvc1 sample entry")
	}
	c := mp4Find(stsd[8+8+78:], "hvcC")
	if len(c) < 13 {
		return "", fmt.Errorf("no hvcC in the hvc1 sample entry")
	}
	space, tier, profile := c[1]>>6, (c[1]>>5)&1, c[1]&0x1f
	compat := bits.Reverse32(binary.BigEndian.Uint32(c[2:6]))
	cons := c[6:12]
	for len(cons) > 0 && cons[len(cons)-1] == 0 {
		cons = cons[:len(cons)-1]
	}
	s := "hvc1."
	if space > 0 {
		s += string(rune('A' + space - 1))
	}
	s += fmt.Sprintf("%d.%X.", profile, compat)
	if tier == 1 {
		s += "H"
	} else {
		s += "L"
	}
	s += fmt.Sprint(int(c[12]))
	for _, b := range cons {
		s += fmt.Sprintf(".%X", b)
	}
	return s, nil
}
