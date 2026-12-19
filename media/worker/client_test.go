package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func srv(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return NewClient(s.URL+"/", s.Client())
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ErrorBody{Code: code, Message: msg})
}

func TestTypedErrors(t *testing.T) {
	cases := []struct {
		code       string
		status     int
		file, busy bool
	}{
		{CodeBadRequest, 400, false, false},
		{CodeNotFound, 404, true, false},
		{CodeUnsupported, 422, true, false},
		{CodeFailed, 422, true, false},
		{CodeTimeout, 504, true, false},
		{CodeBusy, 503, false, true},
		{CodeInternal, 500, false, false},
		{"something_new", 418, false, false},
	}
	for _, c := range cases {
		cl := srv(t, func(w http.ResponseWriter, r *http.Request) { writeErr(w, c.status, c.code, "msg "+c.code) })
		for name, call := range map[string]func() error{
			"probe":  func() error { _, err := cl.Probe(context.Background(), ProbeRequest{Root: "a", Path: "b"}); return err },
			"image":  func() error { _, err := cl.Image(context.Background(), ImageRequest{}); return err },
			"health": func() error { _, err := cl.Health(context.Background()); return err },
		} {
			err := call()
			var we *Error
			if !errors.As(err, &we) || we.Code != c.code || we.Status != c.status || we.Message != "msg "+c.code {
				t.Errorf("%s %s: err = %#v", c.code, name, err)
				continue
			}
			if IsFileError(err) != c.file || IsBusy(err) != c.busy {
				t.Errorf("%s %s: IsFileError=%v IsBusy=%v", c.code, name, IsFileError(err), IsBusy(err))
			}
			// The message is in the field only: it can quote a path.
			if !strings.Contains(err.Error(), c.code) || strings.Contains(err.Error(), "msg") {
				t.Errorf("Error() = %q", err.Error())
			}
		}
	}
	// Wrapped errors keep their classification.
	err := errors.Join(errors.New("x"), &Error{Status: 404, Code: CodeNotFound})
	if !IsFileError(err) {
		t.Error("IsFileError must see through wrapping")
	}
	if IsFileError(nil) || IsBusy(nil) || IsFileError(errors.New("x")) || IsBusy(errors.New("x")) {
		t.Error("non-worker errors classified")
	}
	// The client-side code is never a file verdict.
	if IsFileError(&Error{Code: CodeUnavailable}) {
		t.Error("unavailable is a file error")
	}
}

func TestNonJSONErrorBodies(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"html 502": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(502)
			_, _ = w.Write([]byte("<html><body>Bad Gateway</body></html>"))
		},
		"empty 500": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
		"json no code": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"message":"x"}`))
		},
		"json array": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500); _, _ = w.Write([]byte(`[]`)) },
		"redirect":   func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/elsewhere", http.StatusFound) },
		"huge error body": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(strings.Repeat("x", 10<<20)))
		},
		"huge json code": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"code":"` + strings.Repeat("x", 10<<20) + `"}`))
		},
		"404 plain": func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) },
	} {
		cl := srv(t, h)
		_, err := cl.Probe(context.Background(), ProbeRequest{Root: "a", Path: "b"})
		var we *Error
		if !errors.As(err, &we) {
			t.Errorf("%s: err = %v, want *Error", name, err)
			continue
		}
		want := CodeUnavailable
		if name == "redirect" {
			want = CodeProtocol // never followed: the worker must not send MediaVault elsewhere
		}
		if we.Code != want {
			t.Errorf("%s: code %q, want %q", name, we.Code, want)
		}
		if IsFileError(err) || IsBusy(err) {
			t.Errorf("%s: proxy-style failure must not be a file error", name)
		}
		if len(we.Message) > 300 {
			t.Errorf("%s: message %d bytes", name, len(we.Message))
		}
		if strings.Contains(we.Message, "Bad Gateway</body>") {
			t.Errorf("%s: raw body echoed into the error", name)
		}
	}
}

func TestSuccessAndRequestShape(t *testing.T) {
	var got struct {
		method, path, ctype, accept string
		body                        string
	}
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.ctype, got.accept = r.Method, r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("Accept")
		b, _ := io.ReadAll(r.Body)
		got.body = string(b)
		switch r.URL.Path {
		case PathProbe:
			_, _ = w.Write([]byte(`{"container":"mkv","duration_ms":5,"video":[{"width":160}],"extra_unknown_field":1}`))
		case PathImage:
			_, _ = w.Write([]byte(`{"source_width":2,"source_height":3,"images":[{"width":2,"height":3,"jpeg":"/9j/"}]}`))
		case PathHealth:
			_, _ = w.Write([]byte(`{"ffmpeg_version":"6","roots":["a"]}`))
		}
	})
	p, err := cl.Probe(context.Background(), ProbeRequest{Root: "films", Path: "a b/\"c\".mkv"})
	if err != nil || p.Container != "mkv" || p.DurationMS != 5 || len(p.Video) != 1 {
		t.Fatalf("%+v %v", p, err)
	}
	if got.method != "POST" || got.path != PathProbe || got.ctype != "application/json" || got.accept != "application/json" {
		t.Errorf("request %+v", got)
	}
	if got.body != `{"root":"films","path":"a b/\"c\".mkv"}` {
		t.Errorf("body %s", got.body)
	}
	im, err := cl.Image(context.Background(), ImageRequest{Root: "r", Path: "p", Source: SourceFrame, FrameAtMS: 5, Widths: []int{16}})
	if err != nil || im.SourceWidth != 2 || len(im.Images) != 1 || len(im.Images[0].JPEG) != 3 {
		t.Fatalf("%+v %v", im, err)
	}
	var sent map[string]any
	if err := json.Unmarshal([]byte(got.body), &sent); err != nil || sent["source"] != "frame" || sent["frame_at_ms"] != float64(5) || len(sent) != 5 {
		t.Errorf("image body %s", got.body)
	}
	h, err := cl.Health(context.Background())
	if err != nil || h.FFmpegVersion != "6" || got.method != "GET" || got.ctype != "" || got.body != "" {
		t.Errorf("%+v %v %+v", h, err, got)
	}
	if strings.Contains(got.path, "//") {
		t.Errorf("path %q", got.path)
	}
}

func TestBadSuccessBodies(t *testing.T) {
	for name, body := range map[string]string{"empty": ``, "html": `<html>`, "truncated": `{"container":"mk`, "wrong type": `{"container":5}`, "array": `[]`, "trailing": `{"container":"mkv"} {`} {
		cl := srv(t, func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) })
		_, err := cl.Probe(context.Background(), ProbeRequest{})
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		if IsFileError(err) || IsBusy(err) {
			t.Errorf("%s: decode failure classified as a worker verdict", name)
		}
	}
}

func TestResponseCaps(t *testing.T) {
	big := func(n int) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"container":"`))
			chunk := []byte(strings.Repeat("a", 1<<20))
			for sent := 0; sent < n; sent += len(chunk) {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
			_, _ = w.Write([]byte(`"}`))
		}
	}
	cl := srv(t, big(9<<20))
	tooLarge := func(err error) bool {
		var we *Error
		return errors.As(err, &we) && strings.Contains(we.Message, "larger than")
	}
	if _, err := cl.Probe(context.Background(), ProbeRequest{}); !tooLarge(err) {
		t.Errorf("9 MiB probe response: %v", err)
	}
	cl = srv(t, big(2<<20))
	if p, err := cl.Probe(context.Background(), ProbeRequest{}); err != nil || len(p.Container) < 2<<20 {
		t.Errorf("2 MiB probe response: %v", err)
	}
	cl = srv(t, big(100<<20))
	if _, err := cl.Image(context.Background(), ImageRequest{}); !tooLarge(err) {
		t.Errorf("100 MiB image response: %v", err)
	}
	cl = srv(t, big(200<<10))
	if _, err := cl.Health(context.Background()); err == nil {
		t.Error("200 KiB health response accepted")
	}
	// An endless body must not hang or exhaust memory.
	cl = srv(t, func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat(" ", 1<<20))
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	done := make(chan error, 1)
	go func() { _, err := cl.Probe(context.Background(), ProbeRequest{}); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("endless body accepted")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("endless response body hung the client")
	}
}

func TestTransportErrors(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	addr := l.Addr().String()
	l.Close()
	cl := NewClient("http://"+addr, nil)
	_, err = cl.Probe(context.Background(), ProbeRequest{Root: "a", Path: "b"})
	if err == nil {
		t.Fatal("no error")
	}
	if IsFileError(err) || IsBusy(err) {
		t.Errorf("connection refused classified as a worker verdict: %v", err)
	}
	var we *Error
	if errors.As(err, &we) {
		t.Errorf("transport error is a *Error: %v", err)
	}
	if _, err := NewClient("://bad", nil).Probe(context.Background(), ProbeRequest{}); err == nil || IsFileError(err) {
		t.Errorf("bad URL: %v", err)
	}
	// Server aborts mid-response.
	cl = srv(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000")
		_, _ = w.Write([]byte(`{"container"`))
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	})
	if _, err := cl.Probe(context.Background(), ProbeRequest{}); err == nil || IsFileError(err) {
		t.Errorf("aborted response: %v", err)
	}
}

func TestContextCancellation(t *testing.T) {
	var started atomic.Bool
	release := make(chan struct{})
	cl := srv(t, func(w http.ResponseWriter, r *http.Request) {
		started.Store(true)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	})
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { _, err := cl.Image(ctx, ImageRequest{}); errc <- err }()
	for !started.Load() {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want context.Canceled", err)
		}
		if IsFileError(err) || IsBusy(err) {
			t.Error("cancellation classified as a worker verdict")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not abort the call")
	}
	ctx, cancel2 := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel2()
	if _, err := cl.Probe(ctx, ProbeRequest{}); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want DeadlineExceeded", err)
	}
	var hits atomic.Int32
	cl2 := srv(t, func(w http.ResponseWriter, r *http.Request) { hits.Add(1) })
	ctx, cancel3 := context.WithCancel(context.Background())
	cancel3()
	if _, err := cl2.Health(ctx); !errors.Is(err, context.Canceled) || hits.Load() != 0 {
		t.Errorf("err=%v hits=%d", err, hits.Load())
	}
}

func TestNilHTTPClientAndConstants(t *testing.T) {
	if c := NewClient("http://x///", nil); c.hc == nil || c.hc.CheckRedirect == nil || c.base != "http://x" {
		t.Errorf("%+v", c)
	}
	if MinImageWidth > MaxImageWidth || MaxImageWidths < 1 || MaxTags < 1 || MaxTagValueLen < 1 {
		t.Error("limits")
	}
}

func TestProtocolJSONNames(t *testing.T) {
	// Field names are a wire contract: snake_case, stable.
	b, _ := json.Marshal(ProbeResult{})
	for _, k := range []string{"container", "format_long_name", "duration_ms", "size", "bit_rate", "video", "audio", "subtitles", "chapters", "tags", "has_cover"} {
		if !strings.Contains(string(b), `"`+k+`"`) {
			t.Errorf("ProbeResult lacks %q: %s", k, b)
		}
	}
	if strings.Contains(string(b), "fast_start") {
		t.Error("fast_start should be omitted when nil")
	}
	b, _ = json.Marshal(VideoStream{})
	for _, k := range []string{"display_aspect", "frame_rate", "bit_depth", "pix_fmt", "color_primaries", "color_transfer", "color_space", "hdr", "dv_profile", "dv_level", "dv_bl_compat_id", "rotation", "codec_tag"} {
		if !strings.Contains(string(b), `"`+k+`"`) {
			t.Errorf("VideoStream lacks %q", k)
		}
	}
}

// FuzzErrorBody feeds arbitrary response bodies to the client's error path.
func FuzzClientResponse(f *testing.F) {
	f.Add(200, []byte(`{"container":"mkv"}`))
	f.Add(500, []byte(`{"code":"busy","message":"x"}`))
	f.Add(502, []byte(`<html>`))
	f.Fuzz(func(t *testing.T, status int, body []byte) {
		if status < 200 || status > 599 || status == 204 || status == 304 || (status >= 300 && status < 400) || (status >= 100 && status < 200) {
			t.Skip()
		}
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = w.Write(body)
		}))
		defer s.Close()
		_, err := NewClient(s.URL, s.Client()).Probe(context.Background(), ProbeRequest{})
		if status/100 != 2 && err == nil {
			t.Fatal("non-2xx without error")
		}
		_ = IsFileError(err)
	})
}
