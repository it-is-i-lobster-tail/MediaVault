package mediaworker

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// VobSub writing. ffmpeg demuxes VobSub but cannot write it, so an
// embedded dvd_subtitle track is re-wrapped here: each packet (one DVD
// subpicture unit, already complete in MKV and MP4) goes into 2048-byte
// MPEG-2 program stream sectors as private stream 1, substream 0x20, the
// first sector's PES carrying the PTS, and the .idx lists each unit's time
// and the offset of its first sector. The bytes of the units are not
// looked at.

const (
	vobsubSector = 2048
	// maxVobSubPacket caps one subpicture unit: its own 16-bit size field
	// cannot say more.
	maxVobSubPacket = 0xffff
	// maxVobSubPackets caps the units of one track (a film has a few
	// thousand).
	maxVobSubPackets = 200_000
	// maxVobSubHeaderLine caps one line of the codec private data.
	maxVobSubHeaderLine = 512
)

// vobsubPacket is one subpicture unit with its time on the protocol
// timeline.
type vobsubPacket struct {
	ptsUS int64
	data  []byte
}

// vobsubHeaderKeys are the .idx header lines kept from the codec private
// data. "time offset" is not among them: the times written are already
// on the protocol timeline. "id" and "timestamp" lines are the worker's.
var vobsubHeaderKeys = map[string]bool{
	"size": true, "org": true, "scale": true, "alpha": true, "smooth": true, "fadein/out": true,
	"align": true, "forced subs": true, "palette": true, "custom colors": true,
}

// vobsubIndexHeader makes the header of a .idx from a dvd_subtitle track's
// codec private data (text in the .idx syntax in MKV, and as ffmpeg's MP4
// demuxer rewrites the binary palette). Unknown or malformed lines are
// dropped; a palette is required, and the frame size falls back to the
// stream's.
func vobsubIndexHeader(extradata []byte, width, height int) ([]byte, error) {
	var b bytes.Buffer
	b.WriteString("# VobSub index file, v7 (MediaVault)\n")
	haveSize, havePalette := false, false
	for _, line := range strings.Split(string(extradata), "\n") {
		line = strings.TrimRight(line, "\r\x00")
		if len(line) > maxVobSubHeaderLine || !printableASCII(line) {
			continue
		}
		key, val, ok := strings.Cut(line, ":")
		key = strings.ToLower(strings.TrimSpace(key))
		if !ok || !vobsubHeaderKeys[key] {
			continue
		}
		val = strings.TrimSpace(val)
		switch key {
		case "palette":
			if !validPalette(val) || havePalette {
				continue
			}
			havePalette = true
		case "size":
			if haveSize {
				continue
			}
			haveSize = true
		}
		fmt.Fprintf(&b, "%s: %s\n", key, val)
	}
	if !havePalette {
		return nil, errors.New("no palette in the codec private data")
	}
	if !haveSize {
		if width <= 0 || height <= 0 || width > 8192 || height > 8192 {
			return nil, errors.New("no frame size")
		}
		fmt.Fprintf(&b, "size: %dx%d\n", width, height)
	}
	b.WriteString("langidx: 0\nid: --, index: 0\n")
	return b.Bytes(), nil
}

// validPalette accepts sixteen comma-separated six-digit hex colours.
func validPalette(v string) bool {
	parts := strings.Split(v, ",")
	if len(parts) != 16 {
		return false
	}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if len(p) != 6 {
			return false
		}
		if _, err := hex.DecodeString(p); err != nil {
			return false
		}
	}
	return true
}

func printableASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// writeVobSub writes the .sub of packets (in time order) to sub and the
// timestamp lines of the .idx to idx.
func writeVobSub(sub, idx *bytes.Buffer, packets []vobsubPacket) error {
	for _, p := range packets {
		if len(p.data) == 0 || len(p.data) > maxVobSubPacket {
			return fmt.Errorf("subpicture unit of %d bytes", len(p.data))
		}
		ms := p.ptsUS / 1000
		fmt.Fprintf(idx, "timestamp: %02d:%02d:%02d:%03d, filepos: %09x\n",
			ms/3_600_000, ms/60_000%60, ms/1000%60, ms%1000, sub.Len())
		pts := p.ptsUS * 9 / 100 // 90 kHz
		rest := p.data
		for first := true; first || len(rest) > 0; first = false {
			writeVobSubSector(sub, &rest, first, pts)
		}
	}
	return nil
}

// Sizes inside one sector: the pack header, then a PES header up to the
// substream byte (with or without a PTS), then the payload, then padding.
const (
	packHeaderLen   = 14
	pesPTSHeaderLen = 6 + 3 + 5 + 1
	pesHeaderLen    = 6 + 3 + 1
	paddingHeader   = 6
)

// vobsubPack is an MPEG-2 pack header with a zero SCR and a nominal mux
// rate; readers seek by the .idx and take times from the PES.
var vobsubPack = []byte{0, 0, 1, 0xBA, 0x44, 0, 4, 0, 4, 1, 0x01, 0x89, 0xC3, 0xF8}

// writeVobSubSector writes one 2048-byte sector holding the next part of
// *rest and advances it.
func writeVobSubSector(sub *bytes.Buffer, rest *[]byte, first bool, pts int64) {
	hdr := pesHeaderLen
	if first {
		hdr = pesPTSHeaderLen
	}
	room := vobsubSector - packHeaderLen - hdr
	n := min(len(*rest), room)
	// What is left is either nothing or room for a padding packet.
	if left := room - n; left > 0 && left < paddingHeader {
		n -= paddingHeader - left
	}
	payload := (*rest)[:n]
	*rest = (*rest)[n:]

	sub.Write(vobsubPack)
	sub.Write([]byte{0, 0, 1, 0xBD})
	_ = binary.Write(sub, binary.BigEndian, uint16(hdr-6+n))
	if first {
		sub.Write([]byte{0x81, 0x80, 5})
		sub.Write(pesPTS(pts))
	} else {
		sub.Write([]byte{0x81, 0x00, 0})
	}
	sub.WriteByte(0x20) // substream: subtitle track 0
	sub.Write(payload)
	if left := room - n; left > 0 {
		sub.Write([]byte{0, 0, 1, 0xBE})
		_ = binary.Write(sub, binary.BigEndian, uint16(left-paddingHeader))
		sub.Write(bytes.Repeat([]byte{0xff}, left-paddingHeader))
	}
}

// pesPTS encodes a 33-bit PTS in the five-byte PES form.
func pesPTS(p int64) []byte {
	p &= 1<<33 - 1
	return []byte{
		byte(0x20 | (p>>30&7)<<1 | 1),
		byte(p >> 22),
		byte((p>>15&0x7f)<<1 | 1),
		byte(p >> 7),
		byte((p&0x7f)<<1 | 1),
	}
}

// parseHexdump decodes ffprobe's -show_data dump: lines of an eight-digit
// offset, a colon, eight groups of four hex digits and the ASCII column.
func parseHexdump(s string) ([]byte, error) {
	var out []byte
	for _, line := range strings.Split(s, "\n") {
		if line == "" {
			continue
		}
		if len(line) < 10 || line[8] != ':' || line[9] != ' ' {
			return nil, errors.New("malformed hex dump line")
		}
		off, err := strconv.ParseUint(line[:8], 16, 32)
		if err != nil || off != uint64(len(out)) {
			return nil, errors.New("hex dump offsets out of order")
		}
		h := line[10:]
		if len(h) > 39 {
			h = h[:39]
		}
		h = strings.ReplaceAll(h, " ", "")
		b, err := hex.DecodeString(h)
		if err != nil || len(b) == 0 || len(b) > 16 {
			return nil, errors.New("malformed hex dump data")
		}
		out = append(out, b...)
	}
	return out, nil
}
