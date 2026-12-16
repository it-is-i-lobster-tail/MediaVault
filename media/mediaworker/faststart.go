package mediaworker

import (
	"encoding/binary"
	"io"
)

// maxTopLevelAtoms bounds the walk so a file of tiny atoms cannot make it
// expensive.
const maxTopLevelAtoms = 64

// fastStart reports whether an MP4/MOV file's moov atom precedes its mdat
// atom, by walking top-level atom headers. ok is false when the layout
// could not be determined.
func fastStart(r io.ReaderAt, size int64) (moovFirst, ok bool) {
	var off int64
	var hdr [16]byte
	for i := 0; i < maxTopLevelAtoms && off+8 <= size; i++ {
		if _, err := r.ReadAt(hdr[:8], off); err != nil {
			return false, false
		}
		atomSize := int64(binary.BigEndian.Uint32(hdr[:4]))
		typ := string(hdr[4:8])
		switch atomSize {
		case 0: // extends to end of file
			atomSize = size - off
		case 1: // 64-bit size follows
			if _, err := r.ReadAt(hdr[8:16], off+8); err != nil {
				return false, false
			}
			s := binary.BigEndian.Uint64(hdr[8:16])
			if s > uint64(size) {
				return false, false
			}
			atomSize = int64(s)
			if atomSize < 16 {
				return false, false
			}
		}
		if atomSize < 8 {
			return false, false
		}
		switch typ {
		case "moov":
			return true, true
		case "mdat":
			return false, true
		}
		off += atomSize
	}
	return false, false
}
