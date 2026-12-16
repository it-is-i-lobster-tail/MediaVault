package audiotranscode

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// Box is one ISO BMFF box header.
type Box struct {
	Type   string
	Offset int64
	Size   int64
	Header int64
}

// TopLevelBoxes lists the top-level boxes of an MP4 file.
func TopLevelBoxes(r io.ReaderAt, size int64) ([]Box, error) {
	var out []Box
	var h [16]byte
	for off := int64(0); off < size; {
		if _, e := r.ReadAt(h[:8], off); e != nil {
			return nil, e
		}
		b := Box{Type: string(h[4:8]), Offset: off, Size: int64(binary.BigEndian.Uint32(h[:4])), Header: 8}
		switch b.Size {
		case 1:
			if _, e := r.ReadAt(h[8:16], off+8); e != nil {
				return nil, e
			}
			b.Size, b.Header = int64(binary.BigEndian.Uint64(h[8:16])), 16
		case 0:
			b.Size = size - off
		}
		if b.Size < b.Header || off+b.Size > size || len(out) > 4096 {
			return nil, errors.New("malformed mp4 box")
		}
		out = append(out, b)
		off += b.Size
	}
	return out, nil
}

// CheckFaststart requires moov before mdat (progressive playback needs the
// index first).
func CheckFaststart(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return e
	}
	boxes, e := TopLevelBoxes(f, st.Size())
	if e != nil {
		return e
	}
	for _, b := range boxes {
		switch b.Type {
		case "moov":
			return nil
		case "mdat":
			return errors.New("mdat before moov")
		}
	}
	return errors.New("no moov")
}
