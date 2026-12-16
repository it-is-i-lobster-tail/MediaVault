package mediaworker

import (
	"bytes"
	"encoding/binary"
)

// canonicalFLACInit clears the fields of the FLAC STREAMINFO in an fMP4
// init segment's dfLa box that the encoder only knows after the fact: the
// minimum and maximum frame sizes, the total sample count and the MD5 of
// the audio. The segment muxer writes them into the files after a run's
// first (and they depend on where a run started), so without this every
// run would have a different init segment. FLAC defines zero as "unknown"
// for all four, and decoders do not need them to play a stream. The block
// sizes, sample rate, channel count and bit depth are kept.
//
// init is changed in place. It reports whether a dfLa box was found.
func canonicalFLACInit(init []byte) bool {
	const (
		header     = 8 + 4 + 4 // box size and type, full-box version and flags, metadata block header
		streamInfo = 34
	)
	found := false
	for off := 0; ; {
		i := bytes.Index(init[off:], []byte("dfLa"))
		if i < 0 {
			return found
		}
		at := off + i - 4 // the box starts at its size field
		off += i + 4
		if at < 0 || at+header+streamInfo > len(init) {
			continue
		}
		size := int(binary.BigEndian.Uint32(init[at:]))
		block := init[at+12:]
		// The first metadata block must be STREAMINFO (type 0) of length 34.
		if size < header+streamInfo || at+size > len(init) || block[0]&0x7f != 0 ||
			int(block[1])<<16|int(block[2])<<8|int(block[3]) != streamInfo {
			continue
		}
		si := block[4 : 4+streamInfo]
		clear(si[4:10])  // minimum and maximum frame size
		si[13] &= 0xf0   // high bits of the 36-bit total sample count
		clear(si[14:18]) // the rest of the total sample count
		clear(si[18:34]) // MD5 of the unencoded audio
		found = true
	}
}
