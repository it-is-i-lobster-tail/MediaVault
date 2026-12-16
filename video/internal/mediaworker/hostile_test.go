package mediaworker

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func pngWith(w, h uint32, idat bool) []byte {
	var b bytes.Buffer
	b.WriteString("\x89PNG\r\n\x1a\n")
	chunk := func(typ string, data []byte) {
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(typ)
		b.Write(data)
		c := crc32.NewIEEE()
		c.Write([]byte(typ))
		c.Write(data)
		_ = binary.Write(&b, binary.BigEndian, c.Sum32())
	}
	var ih bytes.Buffer
	_ = binary.Write(&ih, binary.BigEndian, w)
	_ = binary.Write(&ih, binary.BigEndian, h)
	ih.Write([]byte{8, 0, 0, 0, 0})
	chunk("IHDR", ih.Bytes())
	if idat {
		var z bytes.Buffer
		zw := zlib.NewWriter(&z)
		_, _ = zw.Write(make([]byte, 100))
		_ = zw.Close()
		chunk("IDAT", z.Bytes())
	}
	chunk("IEND", nil)
	return b.Bytes()
}

func bmpHeader(w, h int32) []byte {
	var b bytes.Buffer
	b.WriteString("BM")
	_ = binary.Write(&b, binary.LittleEndian, uint32(54+100))
	_ = binary.Write(&b, binary.LittleEndian, uint32(0))
	_ = binary.Write(&b, binary.LittleEndian, uint32(54))
	_ = binary.Write(&b, binary.LittleEndian, uint32(40))
	_ = binary.Write(&b, binary.LittleEndian, w)
	_ = binary.Write(&b, binary.LittleEndian, h)
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint16(24))
	b.Write(make([]byte, 24)) // compression..colors
	b.Write(make([]byte, 100))
	return b.Bytes()
}

// tripwire is a TCP listener that records any connection attempt.
func tripwire(t *testing.T) (url string, hits *atomic.Int32) {
	t.Helper()
	hits = new(atomic.Int32)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(canary))
	}))
	t.Cleanup(ts.Close)
	return ts.URL, hits
}

func TestHostileFiles(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ProbeTimeout = 10 * time.Second; c.ImageTimeout = 10 * time.Second })
	url, hits := tripwire(t)
	host := strings.TrimPrefix(url, "http://")
	canaryPath := e.outside + "/secret.txt"

	// Real helper media.
	real := e.genMKV("real.mkv", "1")
	realData, _ := os.ReadFile(real)
	mp4 := e.genFile("real.mp4", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=1", "-c:v", "mpeg4")
	mp4Data, _ := os.ReadFile(mp4)
	e.genFile("cover.png", "-f", "lavfi", "-i", "testsrc2=size=160x90", "-frames:v", "1")
	pngData, _ := os.ReadFile(e.root + "/cover.png")
	gif := e.genFile("anim.gif", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=2")
	_ = gif
	e.genFile("anim.apng", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=25:duration=2", "-plays", "0", "-f", "apng")

	rnd := make([]byte, 100000)
	for i := range rnd {
		rnd[i] = byte(i*7919 + i>>3*31)
	}
	files := map[string][]byte{
		"hls-file.mkv":   []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nfile://" + canaryPath + "\n#EXTINF:10,\nfile:///etc/passwd\n#EXT-X-ENDLIST\n"),
		"hls-http.mkv":   []byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:10,\nhttp://" + host + "/seg.ts\n#EXT-X-ENDLIST\n"),
		"hls-key.m3u8":   []byte("#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXT-X-KEY:METHOD=AES-128,URI=\"http://" + host + "/key\"\n#EXTINF:10,\nseg.ts\n#EXT-X-ENDLIST\n"),
		"concat.mkv":     []byte("ffconcat version 1.0\nfile '" + canaryPath + "'\nfile 'http://" + host + "/x'\nfile '/etc/passwd'\n"),
		"sdp.mkv":        []byte("v=0\no=- 0 0 IN IP4 127.0.0.1\ns=x\nc=IN IP4 127.0.0.1\nt=0 0\nm=video 5004 RTP/AVP 96\na=rtpmap:96 H264/90000\n"),
		"sub.ass.mkv":    []byte("[Script Info]\nTitle: x\n[Events]\nDialogue: 0,0:00:00.00,0:00:01.00,Default,,0,0,0,,hi\n"),
		"sub.srt.mkv":    []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"),
		"image.mkv":      pngData,
		"truncated.mp4":  mp4Data[:len(mp4Data)/2],
		"truncated2.mp4": mp4Data[:100],
		"truncated3.mp4": mp4Data[:8],
		"empty.mkv":      nil,
		"random.mkv":     rnd,
		"zeros.mkv":      make([]byte, 1<<20),
		"svg.png":        []byte(`<svg xmlns="http://www.w3.org/2000/svg" xmlns:xlink="http://www.w3.org/1999/xlink" width="100" height="100"><image xlink:href="file://` + canaryPath + `" width="100" height="100"/><image xlink:href="http://` + host + `/x.png"/></svg>`),
		"svg-xml.mkv":    []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"/>`),
		"png100k.png":    pngWith(100000, 100000, false),
		"png100kd.png":   pngWith(100000, 100000, true),
		"png16k.png":     pngWith(16000, 16000, true),
		"png-zero.png":   pngWith(0, 0, true),
		"bmp100k.bmp":    bmpHeader(100000, 100000),
		"bmp-neg.bmp":    bmpHeader(-100000, -100000),
		"bmp-big.bmp":    bmpHeader(2147483647, 1),
		"hostile.xml":    []byte(`<?xml version="1.0"?><!DOCTYPE x [<!ENTITY a SYSTEM "file://` + canaryPath + `">]><x>&a;</x>`),
		"mkv-trunc.mkv":  realData[:len(realData)/3],
		"mkv-head.mkv":   realData[:64],
	}
	for n, d := range files {
		e.write(n, d)
	}
	// Absurd dimensions in the Matroska header of an otherwise real file.
	mk := e.genFile("tmp-big.mkv", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=10:duration=1", "-c:v", "mpeg4")
	big, _ := os.ReadFile(mk)
	os.Remove(mk)
	patched := bytes.Replace(big, []byte{0xB0, 0x82, 0x01, 0x40}, []byte{0xB0, 0x82, 0xC3, 0x50}, 1)
	patched = bytes.Replace(patched, []byte{0xBA, 0x82, 0x00, 0xB4}, []byte{0xBA, 0x82, 0xC3, 0x50}, 1)
	if bytes.Equal(patched, big) {
		t.Log("could not patch Matroska pixel dimensions; skipping that case")
	} else {
		e.write("absurd.mkv", patched)
	}

	okCodes := map[string]bool{worker.CodeNotFound: true, worker.CodeUnsupported: true, worker.CodeFailed: true, worker.CodeTimeout: true}
	check := func(what string, r resp, d time.Duration) {
		t.Helper()
		if d > 12*time.Second {
			t.Errorf("%s took %v", what, d)
		}
		assertNoLeak(t, what, r.Body)
		if bytes.Contains(r.Body, []byte(e.root)) || bytes.Contains(r.Body, []byte(e.outside)) || bytes.Contains(r.Body, []byte(e.scratch)) {
			t.Errorf("%s: response discloses a host path: %.300s", what, r.Body)
		}
		if r.Code == 200 {
			return
		}
		if !okCodes[r.errCode()] {
			t.Errorf("%s: %d code %q: %.200s", what, r.Code, r.errCode(), r.Body)
		}
	}
	for n := range files {
		start := time.Now()
		r := e.probe("films", n)
		check("probe "+n, r, time.Since(start))
		// Hostile playlists and sniffed non-media must be refused outright.
		switch n {
		case "hls-file.mkv", "hls-http.mkv", "hls-key.m3u8", "concat.mkv", "sdp.mkv", "sub.ass.mkv", "sub.srt.mkv", "image.mkv", "svg.png", "svg-xml.mkv", "hostile.xml", "empty.mkv", "random.mkv", "zeros.mkv", "truncated3.mp4":
			if r.Code != http.StatusUnprocessableEntity || r.errCode() != worker.CodeUnsupported {
				t.Errorf("probe %s: %d %s, want 422 unsupported", n, r.Code, r.errCode())
			}
		}
		for _, src := range []string{worker.SourceFile, worker.SourceFrame, worker.SourceEmbedded} {
			start = time.Now()
			r = e.image(worker.ImageRequest{Root: "films", Path: n, Source: src, Widths: []int{64, 32}})
			check("image/"+src+" "+n, r, time.Since(start))
		}
	}
	if h := hits.Load(); h != 0 {
		t.Errorf("SECURITY: worker connected to the network tripwire %d times", h)
	}
	e.assertScratchEmpty()

	// Dimension guards.
	for _, n := range []string{"png100k.png", "png100kd.png", "png16k.png", "png-zero.png", "bmp100k.bmp", "bmp-neg.bmp", "bmp-big.bmp"} {
		r := e.image(worker.ImageRequest{Root: "films", Path: n, Source: worker.SourceFile, Widths: []int{64}})
		if r.Code != 422 || r.errCode() != worker.CodeUnsupported {
			t.Errorf("image %s: %d %.200s, want 422 unsupported", n, r.Code, r.Body)
		}
	}
	if _, err := os.Stat(e.root + "/absurd.mkv"); err == nil {
		r := e.frame("absurd.mkv", 64)
		t.Logf("absurd.mkv frame: %d %.150s", r.Code, r.Body)
		if r.Code == 200 {
			var res worker.ImageResult
			_ = json.Unmarshal(r.Body, &res)
			if res.SourceWidth > maxSourceSide {
				t.Errorf("accepted source %dx%d", res.SourceWidth, res.SourceHeight)
			}
		}
	}

	// A PNG saved as .mkv is a picture, not a media container: probe and
	// frame must refuse it, but source=file serves it.
	if r := e.image(worker.ImageRequest{Root: "films", Path: "image.mkv", Source: worker.SourceFile, Widths: []int{32}}); r.Code != 200 {
		t.Errorf("image-as-mkv with source=file: %d %.200s", r.Code, r.Body)
	}
	if r := e.frame("image.mkv", 32); r.Code != 422 {
		t.Errorf("image-as-mkv with source=frame: %d", r.Code)
	}
	// A real MKV is not an image file.
	if r := e.image(worker.ImageRequest{Root: "films", Path: "real.mkv", Source: worker.SourceFile, Widths: []int{32}}); r.Code != 422 {
		t.Errorf("video as source=file: %d %.200s", r.Code, r.Body)
	}
	// Animated GIF as image source: one frame, quickly.
	start := time.Now()
	if r := e.image(worker.ImageRequest{Root: "films", Path: "anim.gif", Source: worker.SourceFile, Widths: []int{64}}); r.Code != 200 || time.Since(start) > 5*time.Second {
		t.Errorf("gif: %d %.200s in %v", r.Code, r.Body, time.Since(start))
	}
	// APNG: its demuxer is not allowlisted, so it is refused; a plain PNG
	// path is the supported one.
	if r := e.image(worker.ImageRequest{Root: "films", Path: "anim.apng", Source: worker.SourceFile, Widths: []int{64}}); r.Code == 200 {
		t.Log("apng accepted")
	} else {
		t.Logf("NOTE: animated PNG as source=file -> %d %s", r.Code, r.errCode())
	}
	if hits.Load() != 0 {
		t.Errorf("network tripwire hit")
	}
	e.assertScratchEmpty()
}

// TestNoOutboundConnections runs real jobs with a proxy environment pointing
// at a listener and checks that nothing connects.
func TestNoProxyUse(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	var conns atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			c.Close()
		}
	}()
	t.Setenv("HTTP_PROXY", "http://"+ln.Addr().String())
	t.Setenv("http_proxy", "http://"+ln.Addr().String())
	t.Setenv("ALL_PROXY", "http://"+ln.Addr().String())
	e := newEnv(t, nil)
	e.genMKV("a.mkv", "1")
	e.write("h.mkv", []byte("#EXTM3U\n#EXTINF:1,\nhttp://example.invalid/x.ts\n"))
	e.probe("films", "a.mkv")
	e.frame("a.mkv", 64)
	e.probe("films", "h.mkv")
	if conns.Load() != 0 {
		t.Errorf("%d connections to the proxy listener", conns.Load())
	}
}
