package mediaworker

import (
	"encoding/json"
	"net/http/httptest"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// FuzzRequest feeds arbitrary bytes to the request decoder, the image
// validator and the path validator, and checks what a passing path
// guarantees.
func FuzzRequest(f *testing.F) {
	for _, s := range []string{
		`{"root":"films","path":"a/b.mkv"}`,
		`{"root":"films","path":"../etc/passwd","source":"frame","widths":[64],"frame_at_ms":5}`,
		`{"root":"","path":"\u0000"}`,
		`{"root":"films","path":"a//b","source":"file","widths":[16,3840,16,16]}`,
		`{"widths":[1e999]}`, `null`, `[]`, `{"path":"-i"}`, `{"path":"a/./b"} x`,
	} {
		f.Add([]byte(s))
	}
	s := &Server{}
	s.cfg.MaxRequestBytes = 4096
	f.Fuzz(func(t *testing.T, b []byte) {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("POST", "/v1/image", strings.NewReader(string(b)))
		var req worker.ImageRequest
		if err := s.decodeJSON(w, r, &req); err == nil {
			if verr := validateImageRequest(&req); verr == nil {
				if len(req.Widths) < 1 || len(req.Widths) > worker.MaxImageWidths || req.FrameAtMS < 0 {
					t.Fatalf("validator accepted %+v", req)
				}
				for _, x := range req.Widths {
					if x < worker.MinImageWidth || x > worker.MaxImageWidth {
						t.Fatalf("width %d accepted", x)
					}
				}
				outs, slot := planOutputs(req.Widths, 160, 90)
				if len(slot) != len(req.Widths) {
					t.Fatal("slots")
				}
				for _, o := range outs {
					if o.Width < 2 || o.Height < 2 || o.Width > 160 {
						t.Fatalf("output %+v", o)
					}
				}
				_ = formatSeconds(req.FrameAtMS)
			}
			checkPath(t, req.Path)
		}
		checkPath(t, string(b))
	})
}

func checkPath(t *testing.T, p string) {
	if err := validateRel(p); err != nil {
		return
	}
	if p == "" || len(p) > maxRelPathLen || strings.ContainsRune(p, 0) || p[0] == '/' || p[0] == '-' {
		t.Fatalf("accepted %q", p)
	}
	if !filepath.IsLocal(p) || path.Clean(p) != p {
		t.Fatalf("accepted non-local %q", p)
	}
	for _, el := range strings.Split(p, "/") {
		if el == "" || el == "." || el == ".." {
			t.Fatalf("accepted %q with element %q", p, el)
		}
	}
}

// FuzzFFprobeJSON feeds arbitrary bytes to the ffprobe parser and result
// builder.
func FuzzFFprobeJSON(f *testing.F) {
	f.Add([]byte(`{"streams":[{"index":0,"codec_type":"video","width":"1920","height":1080,"side_data_list":[{"side_data_type":"DOVI configuration record","dv_profile":8}]}],"format":{"format_name":"matroska,webm","duration":"1.5","tags":{"A":"b"}},"chapters":[{"start_time":"0","end_time":"1","tags":{"title":"x"}}]}`))
	f.Add([]byte(`{"streams":[{"codec_type":"audio","channels":"N/A","sample_rate":1e999}]}`))
	f.Add([]byte(`{"format":{"tags":{"x":"\udc00"}}}`))
	f.Add([]byte(`{}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		p, err := parseFFprobe(b)
		if err != nil {
			return
		}
		for _, src := range []string{worker.SourceFile, worker.SourceFrame, worker.SourceEmbedded} {
			if ps, err := pickStream(p, src); err == nil {
				if ps.width <= 0 || ps.height <= 0 || ps.width > 4*maxSourceSide || ps.height > 4*maxSourceSide {
					t.Fatalf("picked %+v", ps)
				}
				if int64(ps.width)*int64(ps.height) > 4*maxSourcePixels*4 {
					t.Fatalf("picked %+v", ps)
				}
			}
		}
		r := toResult(p, "x.mkv")
		out, err := json.Marshal(r)
		if err != nil || !utf8.Valid(out) {
			t.Fatalf("marshal: %v", err)
		}
		if len(r.Tags) > worker.MaxTags || len(r.Video) > maxStreamsPerKind || len(r.Audio) > maxStreamsPerKind || len(r.Subtitles) > maxStreamsPerKind || len(r.Chapters) > maxChapters {
			t.Fatal("caps exceeded")
		}
		for k, v := range r.Tags {
			if len(v) > worker.MaxTagValueLen || k != strings.ToLower(k) {
				t.Fatalf("tag %q", k)
			}
		}
		if r.DurationMS < 0 || r.Size < 0 || r.BitRate < 0 {
			t.Fatal("negative")
		}
		for _, v := range r.Video {
			if v.Rotation%90 != 0 || v.Rotation < 0 || v.Rotation >= 360 || v.Width < 0 || v.Height < 0 {
				t.Fatalf("video %+v", v)
			}
			switch v.HDR {
			case worker.HDRNone, worker.HDR10, worker.HDR10Plus, worker.HDRHLG, worker.HDRDolbyVision:
			default:
				t.Fatalf("hdr %q", v.HDR)
			}
		}
	})
}
