package mediaworker

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Image subtitles cannot be authored with ffmpeg (it has no bitmap
// subtitle source), so the tests write tiny PGS and VobSub files by hand
// and let ffmpeg mux them into MKV.

// subTimesMS are the subtitle times of the fixtures, on the protocol
// timeline.
var subTimesMS = []int64{1000, 3500, 7250}

// testSup is a .sup with one minimal display set (a presentation
// composition segment and an end segment) at each time.
func testSup(timesMS []int64) []byte {
	var b bytes.Buffer
	seg := func(pts int64, typ byte, data []byte) {
		b.WriteString("PG")
		_ = binary.Write(&b, binary.BigEndian, uint32(pts))
		_ = binary.Write(&b, binary.BigEndian, uint32(0))
		b.WriteByte(typ)
		_ = binary.Write(&b, binary.BigEndian, uint16(len(data)))
		b.Write(data)
	}
	for i, ms := range timesMS {
		pts := ms * 90
		pcs := []byte{0x07, 0x80, 0x04, 0x38, 0x10, 0, byte(i), 0x80, 0, 0, 0}
		seg(pts, 0x16, pcs)
		seg(pts, 0x80, nil)
	}
	return b.Bytes()
}

// supTimes lists the PTS (ms) of each presentation composition segment.
func supTimes(t *testing.T, b []byte) []int64 {
	t.Helper()
	var out []int64
	for len(b) > 0 {
		if len(b) < 13 || string(b[:2]) != "PG" {
			t.Fatalf("bad .sup segment at %x", b[:min(len(b), 16)])
		}
		pts := int64(binary.BigEndian.Uint32(b[2:]))
		n := int(binary.BigEndian.Uint16(b[11:]))
		if b[10] == 0x16 {
			out = append(out, pts/90)
		}
		b = b[13+n:]
	}
	return out
}

// testSPU is a small, well-formed DVD subpicture unit.
func testSPU(n byte) []byte {
	pix := []byte{0x55, 0x55, 0x55, 0x55}
	ctrl := 4 + len(pix)
	seq1 := []byte{0x01, 0x03, 0x32, 0x10, 0x04, 0xff, 0xf0, 0x05, 0, 0, 3, 0, 0, 1, 0x06, 0, 4, 0, 6, 0xff}
	seq2Off := ctrl + 4 + len(seq1)
	var b bytes.Buffer
	body := new(bytes.Buffer)
	body.Write(pix)
	_ = binary.Write(body, binary.BigEndian, [2]uint16{0, uint16(seq2Off)})
	body.Write(seq1)
	_ = binary.Write(body, binary.BigEndian, [2]uint16{100 + uint16(n), uint16(seq2Off)})
	body.Write([]byte{0x02, 0xff})
	_ = binary.Write(&b, binary.BigEndian, [2]uint16{uint16(4 + body.Len()), uint16(ctrl)})
	b.Write(body.Bytes())
	return b.Bytes()
}

const testPalette = "000000, ffffff, 808080, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000, 000000"

// testVobSub writes a VobSub pair with the worker's own writer.
func testVobSub(t *testing.T, timesMS []int64) (sub, idx []byte) {
	t.Helper()
	var s, i bytes.Buffer
	i.WriteString("# VobSub index file, v7\nsize: 720x480\norg: 0, 0\npalette: " + testPalette + "\nid: en, index: 0\n")
	var ps []vobsubPacket
	for n, ms := range timesMS {
		ps = append(ps, vobsubPacket{ptsUS: ms * 1000, data: testSPU(byte(n))})
	}
	if err := writeVobSub(&s, &i, ps); err != nil {
		t.Fatal(err)
	}
	return s.Bytes(), i.Bytes()
}

// packetsOf lists a subtitle input's packets with ffprobe: time (ms) and
// data.
func packetsOf(t *testing.T, input string) ([]int64, [][]byte) {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "s:0", "-show_entries", "packet=pts_time,data",
		"-show_data", "-of", "json", input).Output()
	if err != nil {
		t.Fatalf("ffprobe %s: %v", input, err)
	}
	var l struct {
		Packets []struct {
			PTS  string `json:"pts_time"`
			Data string `json:"data"`
		} `json:"packets"`
	}
	if err := json.Unmarshal(out, &l); err != nil {
		t.Fatal(err)
	}
	var times []int64
	var data [][]byte
	for _, p := range l.Packets {
		f, _ := strconv.ParseFloat(p.PTS, 64)
		times = append(times, int64(f*1000+0.5))
		d, err := parseHexdump(p.Data)
		if err != nil {
			t.Fatal(err)
		}
		data = append(data, d)
	}
	return times, data
}

// muxWithVideo muxes subtitle input sub (with ffmpeg format format) and a
// short video into the root as rel, shifted so the file starts at 2 s
// (-copyts: without it ffmpeg would also move the subtitles to start at 0).
func (e *env) muxWithVideo(rel, format, sub string) {
	e.t.Helper()
	e.genFile(rel, "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=9",
		"-f", format, "-i", sub, "-map", "0", "-map", "1", "-c:v", "mpeg4", "-c:s", "copy",
		"-copyts", "-output_ts_offset", "2")
}

func (e *env) subtitleImage(req worker.SubtitleImageRequest) resp {
	b, _ := json.Marshal(req)
	return e.do("POST", worker.PathSubtitleImage, "application/json", b)
}

// split checks the framing of an answer and returns index and data.
func (r resp) split(t *testing.T, format string) (idx, data []byte) {
	t.Helper()
	if r.Code != 200 {
		t.Fatalf("status %d: %s", r.Code, r.Body)
	}
	if got := r.Header.Get(worker.HeaderSubtitleImageFormat); got != format {
		t.Fatalf("format %q, want %q", got, format)
	}
	n, err := strconv.Atoi(r.Header.Get(worker.HeaderIndexLength))
	if err != nil || n < 0 || n > len(r.Body) {
		t.Fatalf("index length %q", r.Header.Get(worker.HeaderIndexLength))
	}
	if cl := r.Header.Get("Content-Length"); cl != strconv.Itoa(len(r.Body)) {
		t.Fatalf("Content-Length %s for %d bytes", cl, len(r.Body))
	}
	return r.Body[:n], r.Body[n:]
}

func equalTimes(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if d := a[i] - b[i]; d < -1 || d > 1 {
			return false
		}
	}
	return true
}

func TestSubtitleImagePGSEmbedded(t *testing.T) {
	e := newEnv(t, nil)
	src := filepath.Join(t.TempDir(), "in.sup")
	if err := os.WriteFile(src, testSup(subTimesMS), 0o644); err != nil {
		t.Fatal(err)
	}
	e.muxWithVideo("pgs.mkv", "sup", src)
	stream := 1
	_, sup := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: "pgs.mkv", Stream: &stream}).split(t, worker.SubtitleImagePGS)
	// The file starts at 2 s; the track comes back on the zero-based
	// timeline, segment for segment.
	if got := supTimes(t, sup); !equalTimes(got, subTimesMS) {
		t.Fatalf("display sets at %v ms, want %v", got, subTimesMS)
	}
	if !bytes.Contains(sup, []byte{0x07, 0x80, 0x04, 0x38, 0x10, 0, 2, 0x80}) {
		t.Fatal("composition segment bytes changed")
	}
	e.assertScratchEmpty()
}

func TestSubtitleImageVobSubEmbedded(t *testing.T) {
	e := newEnv(t, nil)
	sub, idx := testVobSub(t, subTimesMS)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in.sub"), sub, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "in.idx"), idx, 0o644); err != nil {
		t.Fatal(err)
	}
	// The fixture itself must read back: the writer is what the test of
	// the extraction relies on.
	if times, _ := packetsOf(t, filepath.Join(dir, "in.idx")); !equalTimes(times, subTimesMS) {
		t.Fatalf("fixture reads back at %v", times)
	}
	e.muxWithVideo("vob.mkv", "vobsub", filepath.Join(dir, "in.idx"))
	stream := 1
	gotIdx, gotSub := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: "vob.mkv", Stream: &stream}).split(t, worker.SubtitleImageVobSub)
	if !strings.Contains(string(gotIdx), "palette: "+testPalette+"\n") || !strings.Contains(string(gotIdx), "size: 720x480\n") {
		t.Fatalf("index lost the palette or size:\n%s", gotIdx)
	}
	out := t.TempDir()
	if err := os.WriteFile(filepath.Join(out, "x.sub"), gotSub, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "x.idx"), gotIdx, 0o644); err != nil {
		t.Fatal(err)
	}
	times, data := packetsOf(t, filepath.Join(out, "x.idx"))
	if !equalTimes(times, subTimesMS) {
		t.Fatalf("subtitles at %v ms, want %v", times, subTimesMS)
	}
	for n := range data {
		if !bytes.Equal(data[n], testSPU(byte(n))) {
			t.Fatalf("subpicture %d changed: %x", n, data[n])
		}
	}
	e.assertScratchEmpty()
}

func TestSubtitleImageFiles(t *testing.T) {
	e := newEnv(t, nil)
	sup := testSup(subTimesMS)
	sub, idx := testVobSub(t, subTimesMS)
	e.write("a.sup", sup)
	e.write("b.sub", sub)
	e.write("b.idx", idx)
	e.write("c.sub", sub) // no .idx
	e.write("d.sup", []byte("not pgs at all"))
	e.write("e.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n"))

	_, got := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: "a.sup"}).split(t, worker.SubtitleImagePGS)
	if !bytes.Equal(got, sup) {
		t.Fatal(".sup not returned as it is")
	}
	gotIdx, gotSub := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: "b.sub"}).split(t, worker.SubtitleImageVobSub)
	if !bytes.Equal(gotSub, sub) || !bytes.Equal(gotIdx, idx) {
		t.Fatal(".sub/.idx not returned as they are")
	}
	for _, rel := range []string{"c.sub", "d.sup", "e.srt"} {
		if r := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: rel}); r.Code != 422 || r.errCode() != worker.CodeUnsupported {
			t.Errorf("%s: %d %s", rel, r.Code, r.Body)
		}
	}
	// A text stream and a missing stream are refused.
	e.genFile("text.mkv", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=2",
		"-i", filepath.Join(e.root, "e.srt"), "-map", "0", "-map", "1", "-c:v", "mpeg4", "-c:s", "srt")
	one, nine := 1, 9
	if r := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: "text.mkv", Stream: &one}); r.errCode() != worker.CodeUnsupported {
		t.Errorf("text stream: %d %s", r.Code, r.Body)
	}
	if r := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: "text.mkv", Stream: &nine}); r.errCode() != worker.CodeNotFound {
		t.Errorf("missing stream: %d %s", r.Code, r.Body)
	}
	if r := e.subtitleImage(worker.SubtitleImageRequest{Root: "films", Path: "../outside/x.sup"}); r.Code < 400 {
		t.Errorf("escape: %d", r.Code)
	}
	e.assertScratchEmpty()
}

func TestVobSubWriterSectors(t *testing.T) {
	// A unit longer than one sector is split; every sector is 2048 bytes
	// and the index points at the first sector of each unit.
	big := bytes.Repeat([]byte{0xAB}, 5000)
	small := testSPU(0)
	var sub, idx bytes.Buffer
	if err := writeVobSub(&sub, &idx, []vobsubPacket{{ptsUS: 0, data: big}, {ptsUS: 61_234_000, data: small}}); err != nil {
		t.Fatal(err)
	}
	if sub.Len()%vobsubSector != 0 || sub.Len() != 4*vobsubSector {
		t.Fatalf(".sub is %d bytes", sub.Len())
	}
	want := "timestamp: 00:00:00:000, filepos: 000000000\ntimestamp: 00:01:01:234, filepos: " + fmt.Sprintf("%09x", 3*vobsubSector) + "\n"
	if idx.String() != want {
		t.Fatalf("index\n%s\nwant\n%s", idx.String(), want)
	}
	for off := 0; off < sub.Len(); off += vobsubSector {
		if !bytes.Equal(sub.Bytes()[off:off+4], []byte{0, 0, 1, 0xBA}) {
			t.Fatalf("no pack header at %d", off)
		}
	}
	for _, n := range []int{0, maxVobSubPacket + 1} {
		if err := writeVobSub(&sub, &idx, []vobsubPacket{{data: make([]byte, n)}}); err == nil {
			t.Errorf("unit of %d bytes accepted", n)
		}
	}
	// Every size around a sector boundary fits exactly (no 1 to 5 byte
	// gap that a padding packet cannot fill).
	for n := 2000; n < 2100; n++ {
		var s, i bytes.Buffer
		if err := writeVobSub(&s, &i, []vobsubPacket{{data: make([]byte, n)}}); err != nil || s.Len()%vobsubSector != 0 {
			t.Fatalf("unit of %d bytes: %v, %d bytes", n, err, s.Len())
		}
	}
}

func TestVobSubIndexHeader(t *testing.T) {
	extra := "size: 720x576\r\norg: 0, 0\ntime offset: 5000\npalette: " + testPalette + "\nid: xx, index: 3\ntimestamp: 00:00:01:000, filepos: 0\nbogus line\x01\n"
	h, err := vobsubIndexHeader([]byte(extra), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := "# VobSub index file, v7 (cuemarkd)\nsize: 720x576\norg: 0, 0\npalette: " + testPalette + "\nlangidx: 0\nid: --, index: 0\n"
	if string(h) != want {
		t.Fatalf("got\n%s\nwant\n%s", h, want)
	}
	// Size from the stream when the private data has none.
	h, err = vobsubIndexHeader([]byte("palette: "+testPalette), 720, 480)
	if err != nil || !strings.Contains(string(h), "size: 720x480\n") {
		t.Fatalf("%v %s", err, h)
	}
	for _, bad := range []string{"", "size: 720x480", "palette: 000000, ffffff", "palette: " + strings.Replace(testPalette, "808080", "80808g", 1)} {
		if _, err := vobsubIndexHeader([]byte(bad), 720, 480); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestParseHexdump(t *testing.T) {
	d := "\n00000000: 0026 0008 5555 5555 0000 0020 0103 3210  .&..UUUU... ..2.\n00000010: 04ff                                     ..\n"
	b, err := parseHexdump(d)
	if err != nil || len(b) != 18 || b[0] != 0 || b[1] != 0x26 || b[17] != 0xff {
		t.Fatalf("%v %x", err, b)
	}
	for _, bad := range []string{"0000000: 00", "00000010: 0026\n", "00000000: zz", "00000000: "} {
		if _, err := parseHexdump(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}
