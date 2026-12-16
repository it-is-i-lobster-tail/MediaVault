package mediaworker

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

// The init segment of a transcoding or encoding job is written by the MP4
// muxer of whichever run happens to finish a file first, and it must be the
// same bytes for every run of the job (and of a re-created job, after an
// eviction or a worker restart): a player, and Apple's downloader above
// all, keeps the first init it saw and splices every later segment onto
// it. Two boxes of it depend on the packets the muxer saw before it wrote
// the init (delay_moov) rather than on the stream:
//
//   - The edit list. The muxer writes an empty edit (a presentation delay)
//     when the first packet's decoding time plus its composition offset is
//     after zero. Runs of these jobs put every segment's first picture at
//     its fragment's decode time (negative composition offsets), and their
//     timeline starts at zero, so the right edit list is always one edit at
//     media time zero and normal rate, and that is what a run normally
//     writes. But libx265 with B-frames gives the only packet of a
//     one-frame run (and could give the first of a very short run) an
//     uninitialised decoding time (seen: -7621194574973185842), from which
//     the muxer makes an empty edit of absurd length that would delay the
//     whole presentation by years.
//   - An empty sdtp box, which the muxer writes only when the first
//     fragment held a disposable picture (see dropEmptySdtp).
//
// canonicalTranscodeInit rewrites both into the one form that is right for
// these jobs, so the init is decided by the stream and the plan, never by
// the encoder's timing.

// initDescend lists, for each box on the way from the top of an init
// segment to the boxes canonicalTranscodeInit rewrites, the children it
// looks into.
var initDescend = map[string]map[string]bool{
	"":     {"moov": true},
	"moov": {"trak": true},
	"trak": {"mdia": true, "edts": true},
	"mdia": {"minf": true},
	"minf": {"stbl": true},
}

// canonicalElst is the one edit list a transcoding job's track has: one
// edit (segment_duration 0, the whole fragmented track) at media time 0
// with media rate 1.0.
var canonicalElst = func() []byte {
	b := make([]byte, 0, 28)
	b = binary.BigEndian.AppendUint32(b, 28)
	b = append(b, "elst"...)
	b = binary.BigEndian.AppendUint32(b, 0) // version 0, flags 0
	b = binary.BigEndian.AppendUint32(b, 1) // entry count
	b = binary.BigEndian.AppendUint32(b, 0) // segment_duration
	b = binary.BigEndian.AppendUint32(b, 0) // media_time
	b = binary.BigEndian.AppendUint32(b, 0x00010000)
	return b
}()

// errInitShape: an init segment of a transcoding job that cannot be put
// into the canonical form. It is the worker's own muxing that went wrong,
// never a verdict on the file.
var errInitShape = errors.New("unexpected init segment")

// canonicalTranscodeInit returns init with its edit list in the canonical
// form and empty sdtp boxes dropped (init itself is not changed). An edit
// list that is not one edit at media time 0 and rate 1, after any empty
// edits, is refused: dropping such an edit would move the pictures.
func canonicalTranscodeInit(init []byte) ([]byte, error) {
	out, _, err := canonicalBoxes(init, "")
	return out, err
}

// canonicalBoxes rewrites the boxes of b, the body of a box of type
// parent ("" for the top level), and reports whether anything changed.
func canonicalBoxes(b []byte, parent string) ([]byte, bool, error) {
	var out []byte
	changed := false
	for i := 0; i < len(b); {
		if i+8 > len(b) {
			return nil, false, fmt.Errorf("%w: truncated box header in %q", errInitShape, parent)
		}
		n := int(binary.BigEndian.Uint32(b[i:]))
		if n < 8 || i+n > len(b) {
			// 0 (to the end) and 1 (64-bit size) are not written in an
			// init by the muxer; anything else is broken.
			return nil, false, fmt.Errorf("%w: bad box size in %q", errInitShape, parent)
		}
		typ, box := string(b[i+4:i+8]), b[i:i+n]
		switch {
		case parent == "stbl" && typ == "sdtp" && n == 12:
			// Version, flags and no entries.
			changed, box = true, nil
		case parent == "edts" && typ == "elst":
			if err := checkElst(box[8:]); err != nil {
				return nil, false, err
			}
			if !bytes.Equal(box, canonicalElst) {
				changed, box = true, canonicalElst
			}
		case initDescend[parent][typ]:
			body, ch, err := canonicalBoxes(box[8:], typ)
			if err != nil {
				return nil, false, err
			}
			if ch {
				changed = true
				box = binary.BigEndian.AppendUint32(nil, uint32(8+len(body)))
				box = append(append(box, typ...), body...)
			}
		}
		out = append(out, box...)
		i += n
	}
	if !changed {
		return b, false, nil
	}
	return out, true, nil
}

// checkElst accepts an elst body whose edits are any number of empty edits
// (media_time -1) followed by exactly one edit of the whole track
// (segment_duration 0, as a fragmented file's empty moov writes it) at
// media time 0 and rate 1.
func checkElst(body []byte) error {
	if len(body) < 8 {
		return fmt.Errorf("%w: short elst", errInitShape)
	}
	version, count := body[0], binary.BigEndian.Uint32(body[4:])
	size := 12
	if version == 1 {
		size = 20
	} else if version != 0 {
		return fmt.Errorf("%w: elst version %d", errInitShape, version)
	}
	if count == 0 || count > 16 || len(body) != 8+int(count)*size {
		return fmt.Errorf("%w: elst of %d entries in %d bytes", errInitShape, count, len(body))
	}
	p := body[8:]
	for k := range int(count) {
		var dur uint64
		var mt int64
		if version == 1 {
			dur, mt = binary.BigEndian.Uint64(p), int64(binary.BigEndian.Uint64(p[8:]))
		} else {
			dur, mt = uint64(binary.BigEndian.Uint32(p)), int64(int32(binary.BigEndian.Uint32(p[4:])))
		}
		rate := binary.BigEndian.Uint32(p[size-4:])
		p = p[size:]
		last := k == int(count)-1
		switch {
		case !last && mt == -1:
			// An empty edit: a delay this timeline never has.
		case last && mt == 0 && dur == 0 && rate == 0x00010000:
		default:
			return fmt.Errorf("%w: edit %d (duration %d, media time %d, rate %#x)", errInitShape, k, dur, mt, rate)
		}
	}
	return nil
}
