package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

// readFromRecorder is a ResponseWriter whose ReadFrom records what it was
// handed, as the server's connection would take it for sendfile.
type readFromRecorder struct {
	*httptest.ResponseRecorder
	sources []io.Reader
}

func (r *readFromRecorder) ReadFrom(src io.Reader) (int64, error) {
	r.sources = append(r.sources, src)
	return io.Copy(r.ResponseRecorder, src)
}

// TestDirectPlayReachesSendfile: http.ServeContent through the access-log
// recorder and the direct-play writer still hands the connection's
// ReadFrom a reader over the *os.File (what sendfile needs), in pieces,
// covering exactly the requested bytes.
func TestDirectPlayReachesSendfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "film.mp4")
	size := 3*directChunk + 12345
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(i * 7)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
	for name, rng := range map[string]struct {
		header     string
		start, end int
		status     int
	}{
		"whole file": {"", 0, size, http.StatusOK},
		"range":      {"bytes=1000-" + strconv.Itoa(directChunk+5000), 1000, directChunk + 5001, http.StatusPartialContent},
	} {
		t.Run(name, func(t *testing.T) {
			f, err := os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			base := &readFromRecorder{ResponseRecorder: httptest.NewRecorder()}
			rec := httpapi.NewRecorder(base)
			dw := &deadlineWriter{ResponseWriter: rec, rc: http.NewResponseController(rec)}
			req := httptest.NewRequest("GET", "/x", nil)
			if rng.header != "" {
				req.Header.Set("Range", rng.header)
			}
			http.ServeContent(dw, req, "", time.Unix(1, 0), f)
			if base.Code != rng.status || rec.Status() != rng.status {
				t.Fatalf("status %d (recorded %d), want %d", base.Code, rec.Status(), rng.status)
			}
			if len(base.sources) < 2 {
				t.Fatalf("%d ReadFrom calls, want the file in directChunk pieces", len(base.sources))
			}
			for i, src := range base.sources {
				lr, ok := src.(*io.LimitedReader)
				if !ok {
					t.Fatalf("ReadFrom %d got %T, want *io.LimitedReader", i, src)
				}
				if _, ok := lr.R.(*os.File); !ok {
					t.Fatalf("ReadFrom %d reads from %T, want *os.File", i, lr.R)
				}
			}
			want := content[rng.start:rng.end]
			if got := base.Body.Bytes(); string(got) != string(want) {
				t.Fatalf("body is %d bytes, want %d (the requested range)", len(got), len(want))
			}
			if dw.written.Load() != int64(len(want)) || rec.Bytes() != int64(len(want)) {
				t.Fatalf("counted %d / %d bytes, want %d", dw.written.Load(), rec.Bytes(), len(want))
			}
		})
	}
}
