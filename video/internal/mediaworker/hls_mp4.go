package mediaworker

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// splitSegmentFile checks one segment file written by the segment muxer and
// returns its initialisation part (every top-level box before the first
// moof: ftyp and moov) and the length of the rest, the media segment proper.
//
// The file is ffmpeg's own output, not the untrusted input, but it is
// served as is, so it is validated in full: every top-level box lies within
// the file, the init part holds ftyp first and a moov and no media data,
// and the media part is one or more moof boxes each followed by its mdat,
// nothing cut short. Only box headers are read; the init part is capped at
// worker.MaxHLSInitBytes, the media part at worker.MaxHLSSegmentBytes and
// the number of boxes at maxSegmentBoxes.
func splitSegmentFile(path string) (init []byte, mediaSize int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := fi.Size()
	var (
		off, initLen     int64 = 0, -1
		sawFtyp, sawMoov bool
		// moofOpen: a moof has been seen and its mdat not yet.
		moofOpen bool
		hdr      = make([]byte, 16)
	)
	for n := 0; off < size; n++ {
		if n >= maxSegmentBoxes {
			return nil, 0, errors.New("too many boxes in segment file")
		}
		if off+8 > size {
			return nil, 0, errors.New("segment file ends inside a box header")
		}
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			return nil, 0, fmt.Errorf("read box header: %w", err)
		}
		boxSize := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := string(hdr[4:8])
		hdrLen := int64(8)
		switch boxSize {
		case 0:
			return nil, 0, fmt.Errorf("box %q runs to the end of the file", typ)
		case 1:
			if off+16 > size {
				return nil, 0, errors.New("segment file ends inside a box header")
			}
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				return nil, 0, fmt.Errorf("read box header: %w", err)
			}
			u := binary.BigEndian.Uint64(hdr[8:16])
			if u > uint64(size) {
				return nil, 0, fmt.Errorf("box %q larger than the file", typ)
			}
			boxSize, hdrLen = int64(u), 16
		}
		if boxSize < hdrLen || boxSize > size-off {
			return nil, 0, fmt.Errorf("box %q has a bad size", typ)
		}
		if off == 0 && typ != "ftyp" {
			return nil, 0, fmt.Errorf("segment file starts with %q, not ftyp", typ)
		}
		if initLen < 0 {
			// The init part.
			switch typ {
			case "ftyp":
				sawFtyp = true
			case "moov":
				sawMoov = true
			case "mdat":
				return nil, 0, errors.New("media data before the first fragment")
			case "moof":
				initLen = off
			}
		}
		if initLen >= 0 {
			// The media part.
			switch typ {
			case "moof":
				if moofOpen {
					return nil, 0, errors.New("fragment without media data")
				}
				moofOpen = true
			case "mdat":
				if !moofOpen {
					return nil, 0, errors.New("media data without a fragment header")
				}
				moofOpen = false
			case "ftyp", "moov":
				return nil, 0, fmt.Errorf("box %q inside the media part", typ)
			}
		}
		off += boxSize
		if initLen < 0 && off > worker.MaxHLSInitBytes {
			return nil, 0, errors.New("init segment too large")
		}
	}
	switch {
	case initLen < 0 && sawFtyp && sawMoov:
		return nil, 0, errNoFragment
	case initLen < 0:
		return nil, 0, errors.New("no media fragment in segment file")
	case moofOpen:
		return nil, 0, errors.New("fragment without media data")
	case !sawFtyp || !sawMoov:
		return nil, 0, errors.New("segment file lacks ftyp or moov")
	case size-initLen > worker.MaxHLSSegmentBytes:
		return nil, 0, errors.New("media segment too large")
	}
	init = make([]byte, initLen)
	if _, err := io.ReadFull(io.NewSectionReader(f, 0, initLen), init); err != nil {
		return nil, 0, fmt.Errorf("read init: %w", err)
	}
	return init, size - initLen, nil
}

// errNoFragment is splitSegmentFile's answer for a well-formed file with
// an init part and no media: the segment muxer writes one for a span
// without packets (audio jobs ask it to, so that file numbers stay segment
// numbers).
var errNoFragment = errors.New("segment file holds no media fragment")

// maxSegmentBoxes bounds the top-level boxes of one segment file (ftyp,
// moov, then a moof and an mdat per fragment), so that walking them stays
// cheap even for a segment of audio cut into very many fragments.
const maxSegmentBoxes = 1 << 20

// mp4Box returns an ISO BMFF box of type typ around the concatenated
// bodies.
func mp4Box(typ string, bodies ...[]byte) []byte {
	n := 8
	for _, b := range bodies {
		n += len(b)
	}
	out := make([]byte, 8, n)
	binary.BigEndian.PutUint32(out, uint32(n))
	copy(out[4:], typ)
	for _, b := range bodies {
		out = append(out, b...)
	}
	return out
}

// mp4FullBox is mp4Box with a version and flags word first.
func mp4FullBox(typ string, version byte, flags uint32, body ...[]byte) []byte {
	vf := binary.BigEndian.AppendUint32(nil, uint32(version)<<24|flags&0xffffff)
	return mp4Box(typ, append([][]byte{vf}, body...)...)
}

// emptyFragment is a media segment without samples: a moof whose one track
// fragment starts at decode time tfdt (in the track's timescale) and an
// empty mdat. It is what a copying audio job serves for a planned segment
// that holds no audio, so that the player's timeline still has the
// segment at its planned time.
func emptyFragment(seq, trackID uint32, tfdt uint64) []byte {
	u32 := func(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
	const (
		// tfhd flags: default-base-is-moof, as the muxer's own fragments.
		tfhdBaseIsMoof = 0x020000
		// trun flags: data-offset-present.
		trunDataOffset = 0x000001
		// The moof built below is 88 bytes; the data offset points past
		// the mdat header that follows it.
		moofSize   = 88
		dataOffset = moofSize + 8
	)
	moof := mp4Box("moof",
		mp4FullBox("mfhd", 0, 0, u32(seq)),
		mp4Box("traf",
			mp4FullBox("tfhd", 0, tfhdBaseIsMoof, u32(trackID)),
			mp4FullBox("tfdt", 1, 0, binary.BigEndian.AppendUint64(nil, tfdt)),
			mp4FullBox("trun", 0, trunDataOffset, u32(0), u32(dataOffset)),
		),
	)
	if len(moof) != moofSize {
		panic("emptyFragment: moof size changed")
	}
	return append(moof, mp4Box("mdat")...)
}

// initTrack reads the track ID and media timescale of the first track of
// an init segment written by the MP4 muxer.
func initTrack(init []byte) (trackID, timescale uint32, ok bool) {
	moov := mp4Child(init, "moov")
	trak := mp4Child(moov, "trak")
	tkhd := mp4Child(trak, "tkhd")
	mdhd := mp4Child(mp4Child(trak, "mdia"), "mdhd")
	field := func(b []byte) (uint32, bool) {
		// version 0: creation and modification times of 4 bytes each,
		// version 1: of 8; the wanted field follows them.
		off := 12
		if len(b) > 0 && b[0] == 1 {
			off = 20
		}
		if len(b) < off+4 {
			return 0, false
		}
		return binary.BigEndian.Uint32(b[off:]), true
	}
	id, ok1 := field(tkhd)
	ts, ok2 := field(mdhd)
	return id, ts, ok1 && ok2 && id != 0 && ts != 0
}

// mp4Child returns the body of the first box of type typ directly inside
// b, or nil.
func mp4Child(b []byte, typ string) []byte {
	for len(b) >= 8 {
		size := uint64(binary.BigEndian.Uint32(b))
		hdr := uint64(8)
		if size == 1 {
			if len(b) < 16 {
				return nil
			}
			size, hdr = binary.BigEndian.Uint64(b[8:]), 16
		}
		if size < hdr || size > uint64(len(b)) {
			return nil
		}
		if string(b[4:8]) == typ {
			return b[hdr:size]
		}
		b = b[size:]
	}
	return nil
}

// maxMoofBytes bounds the first fragment header fragmentStartUS reads: a
// segment of a transcoding job is one fragment (one GOP), whose moof holds
// 16 bytes or so per frame.
const maxMoofBytes = 4 << 20

// fragmentStartUS returns the presentation time, in microseconds, of the
// first sample of the media segment in the segment file at path whose init
// part is init: the first fragment's tfdt plus the first sample's
// composition offset, in the track's timescale. With negative composition
// offsets the offset is 0 and this is the tfdt, but it is read rather
// than assumed. The file was checked by splitSegmentFile.
func fragmentStartUS(path string, init []byte) (int64, error) {
	_, timescale, ok := initTrack(init)
	if !ok {
		return 0, errors.New("init segment has no track timescale")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	hdr := make([]byte, 8)
	if _, err := f.ReadAt(hdr, int64(len(init))); err != nil {
		return 0, fmt.Errorf("read moof header: %w", err)
	}
	size := int64(binary.BigEndian.Uint32(hdr))
	if string(hdr[4:]) != "moof" || size < 8 || size > maxMoofBytes {
		return 0, errors.New("media segment does not start with a moof of a sane size")
	}
	moof := make([]byte, size-8)
	if _, err := f.ReadAt(moof, int64(len(init))+8); err != nil {
		return 0, fmt.Errorf("read moof: %w", err)
	}
	traf := mp4Child(moof, "traf")
	tfdt := mp4Child(traf, "tfdt")
	var dt uint64
	switch {
	case len(tfdt) >= 12 && tfdt[0] == 1:
		dt = binary.BigEndian.Uint64(tfdt[4:])
	case len(tfdt) >= 8 && tfdt[0] == 0:
		dt = uint64(binary.BigEndian.Uint32(tfdt[4:]))
	default:
		return 0, errors.New("fragment without tfdt")
	}
	cts, err := firstCompositionOffset(mp4Child(traf, "trun"))
	if err != nil {
		return 0, err
	}
	if dt > 1<<62 {
		return 0, errors.New("fragment time out of range")
	}
	return rescaleMicros(int64(dt)+cts, 1, int64(timescale)), nil
}

// firstCompositionOffset reads the first sample's composition offset from
// a trun body (0 when the box carries none).
func firstCompositionOffset(trun []byte) (int64, error) {
	if len(trun) < 8 {
		return 0, errors.New("fragment without trun")
	}
	flags := binary.BigEndian.Uint32(trun) & 0xffffff
	if binary.BigEndian.Uint32(trun[4:]) == 0 {
		return 0, errors.New("fragment without samples")
	}
	const (
		dataOffset       = 0x000001
		firstSampleFlags = 0x000004
		sampleDuration   = 0x000100
		sampleSize       = 0x000200
		sampleFlags      = 0x000400
		sampleCTS        = 0x000800
	)
	if flags&sampleCTS == 0 {
		return 0, nil
	}
	p := 8
	for _, f := range []uint32{dataOffset, firstSampleFlags, sampleDuration, sampleSize, sampleFlags} {
		if flags&f != 0 {
			p += 4
		}
	}
	if len(trun) < p+4 {
		return 0, errors.New("trun too short")
	}
	v := binary.BigEndian.Uint32(trun[p:])
	if trun[0] == 1 {
		return int64(int32(v)), nil
	}
	return int64(v), nil
}

// fragmentsEndUS returns where the samples of the media segment in the
// segment file at path end, in microseconds: the last fragment's tfdt plus
// the durations of its samples, in the track's timescale (the trex default
// where a sample and its tfhd give none). init is the file's init part. The
// file was checked by splitSegmentFile; only moof boxes are read, at most
// maxMoofBytes each.
func fragmentsEndUS(path string, init []byte) (int64, error) {
	_, timescale, ok := initTrack(init)
	if !ok {
		return 0, errors.New("init segment has no track timescale")
	}
	var trexDur uint32
	if trex := mp4Child(mp4Child(init, "moov"), "mvex"); trex != nil {
		if b := mp4Child(trex, "trex"); len(b) >= 16 {
			trexDur = binary.BigEndian.Uint32(b[12:])
		}
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	var end uint64
	seen := false
	hdr := make([]byte, 16)
	for off := int64(len(init)); off+8 <= fi.Size(); {
		if _, err := f.ReadAt(hdr[:8], off); err != nil {
			return 0, fmt.Errorf("read box header: %w", err)
		}
		size, hlen := int64(binary.BigEndian.Uint32(hdr)), int64(8)
		if size == 1 {
			if _, err := f.ReadAt(hdr[8:16], off+8); err != nil {
				return 0, fmt.Errorf("read box header: %w", err)
			}
			size, hlen = int64(binary.BigEndian.Uint64(hdr[8:16])), 16
		}
		if size < hlen || off+size > fi.Size() {
			return 0, errors.New("bad box size in media segment")
		}
		if string(hdr[4:8]) == "moof" {
			if size > maxMoofBytes {
				return 0, errors.New("moof too large")
			}
			moof := make([]byte, size-hlen)
			if _, err := f.ReadAt(moof, off+hlen); err != nil {
				return 0, fmt.Errorf("read moof: %w", err)
			}
			e, err := moofEnd(moof, trexDur)
			if err != nil {
				return 0, err
			}
			end, seen = e, true
		}
		off += size
	}
	if !seen {
		return 0, errors.New("media segment without a fragment")
	}
	if end > 1<<62 {
		return 0, errors.New("fragment time out of range")
	}
	return rescaleMicros(int64(end), 1, int64(timescale)), nil
}

// moofEnd is the decode time at which a fragment's samples end, in its
// track's timescale.
func moofEnd(moof []byte, trexDur uint32) (uint64, error) {
	traf := mp4Child(moof, "traf")
	tfdt := mp4Child(traf, "tfdt")
	var dt uint64
	switch {
	case len(tfdt) >= 12 && tfdt[0] == 1:
		dt = binary.BigEndian.Uint64(tfdt[4:])
	case len(tfdt) >= 8 && tfdt[0] == 0:
		dt = uint64(binary.BigEndian.Uint32(tfdt[4:]))
	default:
		return 0, errors.New("fragment without tfdt")
	}
	defDur := trexDur
	if tfhd := mp4Child(traf, "tfhd"); len(tfhd) >= 8 {
		fl := binary.BigEndian.Uint32(tfhd) & 0xffffff
		p := 8
		if fl&0x01 != 0 {
			p += 8
		}
		if fl&0x02 != 0 {
			p += 4
		}
		if fl&0x08 != 0 && len(tfhd) >= p+4 {
			defDur = binary.BigEndian.Uint32(tfhd[p:])
		}
	}
	const (
		dataOffset       = 0x000001
		firstSampleFlags = 0x000004
		sampleDuration   = 0x000100
		sampleSize       = 0x000200
		sampleFlags      = 0x000400
		sampleCTS        = 0x000800
	)
	for b := traf; len(b) >= 8; {
		size := int(binary.BigEndian.Uint32(b))
		if size < 8 || size > len(b) {
			return 0, errors.New("bad box in traf")
		}
		if string(b[4:8]) == "trun" {
			t := b[8:size]
			if len(t) < 8 {
				return 0, errors.New("trun too short")
			}
			fl := binary.BigEndian.Uint32(t) & 0xffffff
			n := int(binary.BigEndian.Uint32(t[4:]))
			p := 8
			for _, f := range []uint32{dataOffset, firstSampleFlags} {
				if fl&f != 0 {
					p += 4
				}
			}
			per := 0
			for _, f := range []uint32{sampleDuration, sampleSize, sampleFlags, sampleCTS} {
				if fl&f != 0 {
					per += 4
				}
			}
			if n < 0 || len(t) < p+n*per {
				return 0, errors.New("trun too short")
			}
			for range n {
				d := defDur
				if fl&sampleDuration != 0 {
					d = binary.BigEndian.Uint32(t[p:])
				}
				dt += uint64(d)
				p += per
			}
		}
		b = b[size:]
	}
	return dt, nil
}
