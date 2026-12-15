package mediaworker

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// TestX5ContainerCropping: a Matroska file with PixelCrop set. ffmpeg's
// fftools (7.1 and later, -apply_cropping all by default) applies container
// cropping by inserting a crop filter into the graph, so a build without
// the crop filter fails every image and transcode of such a file. The
// image's configure gets crop from ffmpeg_select and lists it explicitly;
// the start-up check requires it. Run against the image's own ffmpeg by
// make images-gotest.
func TestX5ContainerCropping(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	src := e.genFile("plain.mkv", append(x3Lavfi("320x240", "25", "8"), "-c:v", "libx264", "-preset", "ultrafast",
		"-pix_fmt", "yuv420p", "-write_crc32", "0")...)
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	cropped, err := addMatroskaPixelCrop(data, 8, 8, 16, 16)
	if err != nil {
		t.Fatal(err)
	}
	file := e.write("crop.mkv", cropped)
	// The fixture is what it claims: the demuxer reads the crop.
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream_side_data=crop_top,crop_bottom,crop_left,crop_right",
		"-of", "csv=p=0", file).Output()
	if err != nil || strings.TrimSpace(string(out)) != "8,8,16,16" {
		t.Fatalf("fixture has no container cropping: %q %v", out, err)
	}

	if r := e.frame("crop.mkv", 160); r.Code != http.StatusOK {
		t.Fatalf("image of a cropped file: %d %s", r.Code, r.Body)
	}

	p := e.probeResult("crop.mkv")
	if len(p.Video) == 0 {
		t.Fatal("no video stream")
	}
	starts := uniformPlan(p.DurationMS, 4000)
	req := transcodeRequest("crop.mkv", starts, 320, 240, 400_000, false)
	f := e.fetchTranscode(testJobID(520), req, []int{0, 1})
	checkTranscodeOutput(t, f, starts, tcSource{width: 320, height: 240, maxFrameMS: 40}, sourceFrames(t, file))
}

// Matroska element IDs, with their marker bits as written.
const (
	mkvSegment       = 0x18538067
	mkvSeekHead      = 0x114D9B74
	mkvSeek          = 0x4DBB
	mkvSeekPosition  = 0x53AC
	mkvTracks        = 0x1654AE6B
	mkvTrackEntry    = 0xAE
	mkvVideo         = 0xE0
	mkvCues          = 0x1C53BB6B
	mkvCuePoint      = 0xBB
	mkvCueTrackPos   = 0xB7
	mkvCueClusterPos = 0xF1
	mkvCRC32         = 0xBF
)

type mkvElem struct {
	id                     uint64
	start, sizeAt, sizeLen int
	dataAt                 int
	size                   uint64
}

func (e mkvElem) end() int { return e.dataAt + int(e.size) }

func mkvVint(b []byte, keepMarker bool) (uint64, int, error) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0, errors.New("bad EBML number")
	}
	n := 1
	for m := byte(0x80); b[0]&m == 0; m >>= 1 {
		n++
	}
	if len(b) < n {
		return 0, 0, errors.New("short EBML number")
	}
	v := uint64(b[0])
	if !keepMarker {
		v &= uint64(0xFF >> n)
	}
	for _, c := range b[1:n] {
		v = v<<8 | uint64(c)
	}
	return v, n, nil
}

func mkvParse(b []byte, at int) (mkvElem, error) {
	id, n, err := mkvVint(b[at:], true)
	if err != nil {
		return mkvElem{}, err
	}
	sz, m, err := mkvVint(b[at+n:], false)
	if err != nil {
		return mkvElem{}, err
	}
	if sz == (uint64(1)<<(7*m))-1 {
		return mkvElem{}, fmt.Errorf("element %x at %d has an unknown size", id, at)
	}
	return mkvElem{id: id, start: at, sizeAt: at + n, sizeLen: m, dataAt: at + n + m, size: sz}, nil
}

func mkvChildren(b []byte, parent mkvElem, id uint64) ([]mkvElem, error) {
	var out []mkvElem
	for at := parent.dataAt; at < parent.end(); {
		e, err := mkvParse(b, at)
		if err != nil {
			return nil, err
		}
		if id == 0 || e.id == id {
			out = append(out, e)
		}
		at = e.end()
	}
	return out, nil
}

// addMatroskaPixelCrop writes PixelCropTop/Bottom/Left/Right into the
// first video track of a Matroska file that ffmpeg wrote with
// -write_crc32 0, fixing every size and position the insertion moves
// (the parents' sizes, SeekHead positions, Cues cluster positions). Sizes
// keep their encoded widths. No tool in the test environment writes
// PixelCrop (mkvpropedit is not installed; ffmpeg has no option for it).
func addMatroskaPixelCrop(in []byte, top, bottom, left, right byte) ([]byte, error) {
	var seg mkvElem
	for at := 0; ; {
		e, err := mkvParse(in, at)
		if err != nil {
			return nil, err
		}
		if e.id == mkvSegment {
			seg = e
			break
		}
		at = e.end()
	}
	if crc, err := mkvChildren(in, seg, mkvCRC32); err != nil || len(crc) > 0 {
		return nil, fmt.Errorf("CRC32 elements present or unreadable segment (%v): write with -write_crc32 0", err)
	}
	tracks, err := mkvChildren(in, seg, mkvTracks)
	if err != nil || len(tracks) != 1 {
		return nil, fmt.Errorf("no single Tracks element (%v)", err)
	}
	entries, err := mkvChildren(in, tracks[0], mkvTrackEntry)
	if err != nil {
		return nil, err
	}
	var entry, video mkvElem
	for _, te := range entries {
		v, err := mkvChildren(in, te, mkvVideo)
		if err != nil {
			return nil, err
		}
		if len(v) > 0 {
			entry, video = te, v[0]
			break
		}
	}
	if video.id == 0 {
		return nil, errors.New("no video track")
	}
	add := []byte{0x54, 0xBB, 0x81, top, 0x54, 0xAA, 0x81, bottom, 0x54, 0xCC, 0x81, left, 0x54, 0xDD, 0x81, right}
	n := len(add)
	insertAt := video.end()
	out := slices.Concat(in[:insertAt], add, in[insertAt:])
	for _, e := range []mkvElem{video, entry, tracks[0], seg} {
		size := e.size + uint64(n)
		if size >= (uint64(1)<<(7*e.sizeLen))-1 {
			return nil, fmt.Errorf("element %x: size %d does not fit %d bytes", e.id, size, e.sizeLen)
		}
		for i := e.sizeLen - 1; i >= 0; i-- {
			out[e.sizeAt+i] = byte(size)
			size >>= 8
		}
		out[e.sizeAt] |= byte(0x80 >> (e.sizeLen - 1))
	}
	// Positions are relative to the segment's data; everything at or after
	// the insertion point moved by n.
	rel := uint64(insertAt - seg.dataAt)
	bump := func(p mkvElem) error {
		var v uint64
		for _, c := range in[p.dataAt:p.end()] {
			v = v<<8 | uint64(c)
		}
		if v < rel {
			return nil
		}
		v += uint64(n)
		if p.size < 8 && v>>(8*p.size) != 0 {
			return fmt.Errorf("position %d does not fit %d bytes", v, p.size)
		}
		at := p.dataAt
		if p.start >= insertAt {
			at += n
		}
		for i := int(p.size) - 1; i >= 0; i-- {
			out[at+i] = byte(v)
			v >>= 8
		}
		return nil
	}
	// walk visits the elements at path below parent and bumps each.
	var walk func(parent mkvElem, path ...uint64) error
	walk = func(parent mkvElem, path ...uint64) error {
		es, err := mkvChildren(in, parent, path[0])
		if err != nil {
			return err
		}
		for _, e := range es {
			if len(path) == 1 {
				if err := bump(e); err != nil {
					return err
				}
			} else if err := walk(e, path[1:]...); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(seg, mkvSeekHead, mkvSeek, mkvSeekPosition); err != nil {
		return nil, err
	}
	if err := walk(seg, mkvCues, mkvCuePoint, mkvCueTrackPos, mkvCueClusterPos); err != nil {
		return nil, err
	}
	return out, nil
}
