package api

import (
	"context"
	"errors"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// Signed media routes: /api/v1/play/{play_session_id}/{token}/{resource}.
// They are not operations of the spec (a player follows playlist URIs and
// cannot add headers), so they are registered by hand with the route class
// ClassSigned: the gate neither asks for nor reads an Authorization header,
// and the URL's signature is the only credential. Every failure to resolve
// the URL is the same 404 body, so nothing can be learnt from probing.

// signedPattern is the one ServeMux pattern of the signed routes; GET also
// matches HEAD.
const signedPattern = "GET " + BaseURL + "/play/{play_session_id}/{token}/{resource...}"

const (
	cachePlaylist = "private, no-store"
	cacheMedia    = "private, max-age=3600"
	// signedWriteIdle bounds how long a signed response may make no
	// progress: a direct-play response may run for hours, but a client that
	// stops reading is dropped.
	signedWriteIdle = 60 * time.Second
	// directChunk is how much of a file one sendfile call of a direct-play
	// response sends. The watcher re-arms the idle deadline when the byte
	// count moves, which happens after each piece, or when the client has
	// acknowledged a piece's worth from the send queue, so a client must
	// take one piece per Idle: 256 KiB keeps that floor near 4 KB/s with
	// the default 60 s while each call is still large enough for sendfile.
	directChunk = 256 << 10
	// maxSegmentDigits bounds the segment number in a URL.
	maxSegmentDigits = 6
)

// signedNotFound writes the uniform 404: the same bytes for every cause,
// without a request id (which would differ per request).
func signedNotFound(w http.ResponseWriter) {
	httpapi.WriteProblem(w, "", errNotFound)
}

// signedRangeNotSatisfiable answers a range past the end of a segment
// (416, its Content-Range already set), as http.ServeContent does for
// direct play.
func signedRangeNotSatisfiable(w http.ResponseWriter) {
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
}

// DirectPlayOptions tunes direct-play responses; zero values are the
// defaults. Tests shorten them.
type DirectPlayOptions struct {
	// Idle is how long a response may send nothing before it is dropped
	// (default 60 s).
	Idle time.Duration
	// LiveCheck is how often a running response checks that its play
	// session has not ended, and stops if it has (default 60 s).
	LiveCheck time.Duration
}

func (o DirectPlayOptions) withDefaults() DirectPlayOptions {
	if o.Idle <= 0 {
		o.Idle = signedWriteIdle
	}
	if o.LiveCheck <= 0 {
		o.LiveCheck = time.Minute
	}
	return o
}

// signedFail answers an error from the playback service. Lookup failures
// are the uniform 404. Anything else can only happen after the signature
// was verified, so a precise answer (503 while the worker is busy or the
// server is still preparing, so the player retries) tells an outsider
// nothing.
func (s *Server) signedFail(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, playback.ErrNotFound):
		signedNotFound(w)
	case errors.Is(err, context.Canceled) && r.Context().Err() != nil:
		// The player went away.
	default:
		s.writeError(w, r, err)
	}
}

// serveSigned is the handler of signedPattern.
func (s *Server) serveSigned(w http.ResponseWriter, r *http.Request) {
	sess, err := s.d.Playback.ResolveSigned(r.Context(), r.PathValue("play_session_id"), r.PathValue("token"))
	if err != nil {
		if !errors.Is(err, playback.ErrNotFound) {
			s.log.ErrorContext(r.Context(), "api: resolve signed url", "request_id", httpapi.RequestID(r.Context()), "err", err)
		}
		signedNotFound(w)
		return
	}
	httpapi.SetUserID(r.Context(), sess.UserID)
	parts := strings.Split(r.PathValue("resource"), "/")
	if len(parts) == 1 && parts[0] == "file" {
		s.serveDirect(w, r, sess)
		return
	}
	s.serveMedia(w, r, sess, parts, playOnce)
}

// mediaCall wraps every playback call that produces a signed response's
// content, before anything is written: the play route calls once
// (playOnce); the download route holds the request while the answer is
// not ready yet (downloadHold). call gets the session to use, which a
// hold resolves again before each new attempt.
type mediaCall func(r *http.Request, sess playback.Session, call func(sess playback.Session) error) error

func playOnce(_ *http.Request, sess playback.Session, call func(sess playback.Session) error) error {
	return call(sess)
}

// serveMedia serves an HLS or subtitle resource of a resolved play
// session or download grant.
func (s *Server) serveMedia(w http.ResponseWriter, r *http.Request, sess playback.Session, parts []string, do mediaCall) {
	w = &deadlineWriter{ResponseWriter: w, rc: http.NewResponseController(w), perWrite: signedWriteIdle}
	ctx := r.Context()
	switch {
	case len(parts) == 2 && parts[0] == "hls" && parts[1] == "master.m3u8":
		var b []byte
		err := do(r, sess, func(sess playback.Session) (err error) {
			b, err = s.d.Playback.MasterPlaylist(ctx, sess)
			return err
		})
		s.writePlaylist(w, r, b, err)
	case len(parts) == 3 && parts[0] == "hls" && validRendition(parts[1]):
		s.serveRendition(w, r, sess, parts[1], parts[2], do)
	case len(parts) == 2 && parts[0] == "subs" && strings.HasSuffix(parts[1], ".vtt"):
		key := strings.TrimSuffix(parts[1], ".vtt")
		var b []byte
		err := do(r, sess, func(sess playback.Session) (err error) {
			b, err = s.d.Playback.SubtitleVTT(ctx, sess, key)
			return err
		})
		if err != nil {
			s.signedFail(w, r, err)
			return
		}
		s.writeBytes(w, r, "text/vtt; charset=utf-8", cacheMedia, b)
	case len(parts) == 2 && parts[0] == "subs":
		key, ext, ok := strings.Cut(parts[1], ".")
		if !ok || (ext != playback.ImageSup && ext != playback.ImageSub && ext != playback.ImageIdx) {
			signedNotFound(w)
			return
		}
		s.serveSubtitleImage(w, r, sess, key, ext, do)
	default:
		signedNotFound(w)
	}
}

// serveSubtitleImage sends an image subtitle file (PGS .sup, VobSub .sub
// or .idx) from the subtitle cache, with Range support.
func (s *Server) serveSubtitleImage(w http.ResponseWriter, r *http.Request, sess playback.Session, key, ext string, do mediaCall) {
	var (
		f  *os.File
		st os.FileInfo
	)
	err := do(r, sess, func(sess playback.Session) (err error) {
		f, st, err = s.d.Playback.SubtitleImage(r.Context(), sess, key, ext)
		return err
	})
	if err != nil {
		s.signedFail(w, r, err)
		return
	}
	defer f.Close()
	ctype := "application/octet-stream"
	if ext == playback.ImageIdx {
		ctype = "text/plain; charset=utf-8"
	}
	h := w.Header()
	h.Set("Content-Type", ctype)
	h.Set("Cache-Control", cacheMedia)
	h.Set("X-Content-Type-Options", "nosniff")
	http.ServeContent(w, r, "", st.ModTime(), f)
}

// validRendition accepts "v", "v<digits>", "a<digits>" and "s<key>" with a
// short alphabet; the service then checks the name against the session's
// plan.
func validRendition(name string) bool {
	if name == playback.VideoRendition {
		return true
	}
	if len(name) < 2 || len(name) > 64 || (name[0] != 'a' && name[0] != 's' && name[0] != 'v') {
		return false
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c == '-') {
			return false
		}
	}
	return true
}

func (s *Server) serveRendition(w http.ResponseWriter, r *http.Request, sess playback.Session, rendition, file string, do mediaCall) {
	ctx := r.Context()
	switch {
	case file == "media.m3u8":
		var b []byte
		err := do(r, sess, func(sess playback.Session) (err error) {
			b, err = s.d.Playback.MediaPlaylist(ctx, sess, rendition)
			return err
		})
		s.writePlaylist(w, r, b, err)
	case file == "init.mp4" && rendition[0] != 's':
		var b []byte
		err := do(r, sess, func(sess playback.Session) (err error) {
			b, err = s.d.Playback.Init(ctx, sess, rendition)
			return err
		})
		if err != nil {
			s.signedFail(w, r, err)
			return
		}
		s.writeBytes(w, r, mediaType(rendition), cacheMedia, b)
	case strings.HasSuffix(file, ".m4s") && rendition[0] != 's':
		n, ok := segmentNumber(strings.TrimSuffix(file, ".m4s"))
		if !ok {
			signedNotFound(w)
			return
		}
		var (
			body io.ReadCloser
			size int64
		)
		err := do(r, sess, func(sess playback.Session) (err error) {
			body, size, err = s.d.Playback.Segment(ctx, sess, rendition, n)
			return err
		})
		if err != nil {
			s.signedFail(w, r, err)
			return
		}
		defer body.Close()
		h := w.Header()
		h.Set("Content-Type", mediaType(rendition))
		h.Set("Cache-Control", cacheMedia)
		status, start, length := http.StatusOK, int64(0), size
		if etag := worker.ETagOf(body); etag != "" && size >= 0 {
			h.Set("ETag", etag)
			h.Set("Accept-Ranges", "bytes")
			var ok bool
			if start, length, ok = segmentRange(r, etag, size); !ok {
				h.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
				signedRangeNotSatisfiable(w)
				return
			}
			if length != size {
				status = http.StatusPartialContent
				h.Set("Content-Range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(start+length-1, 10)+"/"+strconv.FormatInt(size, 10))
			}
		}
		if length >= 0 {
			h.Set("Content-Length", strconv.FormatInt(length, 10))
		}
		w.WriteHeader(status)
		if r.Method == http.MethodHead {
			return
		}
		if start > 0 {
			// The worker sends the whole segment; the bytes before the
			// range are skipped here.
			_, err = io.CopyN(io.Discard, body, start)
		}
		if err == nil {
			if length >= 0 {
				_, err = io.CopyN(w, body, length)
			} else {
				_, err = io.Copy(w, body)
			}
		}
		if err != nil && ctx.Err() == nil {
			s.log.WarnContext(ctx, "api: send segment", "request_id", httpapi.RequestID(ctx), "err", err)
		}
	default:
		signedNotFound(w)
	}
}

// segmentRange is the part of a tagged segment (a download job's, whose
// worker sends a strong ETag) a request asks for: the whole segment unless
// it carries both a single byte range and an If-Range naming exactly this
// segment's tag. A Range without If-Range is answered with the whole
// segment (a server may ignore Range): an encoded segment is made again
// after an eviction or a worker restart, and x265 does not repeat itself
// byte for byte, so a resumed fetch must prove it holds the same encode
// before it gets a part of it, and anything else starts over with a 200.
// ok is false for a range that starts past the end (416).
func segmentRange(r *http.Request, etag string, size int64) (start, length int64, ok bool) {
	rng, ir := r.Header.Get("Range"), r.Header.Get("If-Range")
	if rng == "" || ir != etag {
		return 0, size, true
	}
	spec, found := strings.CutPrefix(rng, "bytes=")
	if !found || strings.Contains(spec, ",") {
		return 0, size, true
	}
	first, last, found := strings.Cut(strings.TrimSpace(spec), "-")
	if !found {
		return 0, size, true
	}
	parse := func(v string) (int64, bool) {
		if v == "" || len(v) > 19 {
			return 0, false
		}
		n, err := strconv.ParseInt(v, 10, 64)
		return n, err == nil && n >= 0
	}
	switch {
	case first == "":
		// The last n bytes.
		n, good := parse(last)
		if !good {
			return 0, size, true
		}
		if n == 0 {
			return 0, 0, false
		}
		n = min(n, size)
		return size - n, n, true
	default:
		a, good := parse(first)
		if !good {
			return 0, size, true
		}
		if a >= size {
			return 0, 0, false
		}
		b := size - 1
		if last != "" {
			e, good := parse(last)
			if !good || e < a {
				return 0, size, true
			}
			b = min(e, size-1)
		}
		return a, b - a + 1, true
	}
}

// mediaType is the content type of a rendition's init and segments: video
// for "v" and "v<n>", audio for "a<stream>".
func mediaType(rendition string) string {
	if rendition[0] == 'v' {
		return "video/mp4"
	}
	return "audio/mp4"
}

// segmentNumber parses a segment number written without sign or leading
// zeros.
func segmentNumber(s string) (int, bool) {
	if s == "" || len(s) > maxSegmentDigits || (len(s) > 1 && s[0] == '0') {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

func (s *Server) writePlaylist(w http.ResponseWriter, r *http.Request, b []byte, err error) {
	if err != nil {
		s.signedFail(w, r, err)
		return
	}
	s.writeBytes(w, r, "application/vnd.apple.mpegurl", cachePlaylist, b)
}

func (s *Server) writeBytes(w http.ResponseWriter, r *http.Request, contentType, cache string, b []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Cache-Control", cache)
	h.Set("Content-Length", strconv.Itoa(len(b)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(b)
	}
}

// serveDirect streams the media file with Range, If-Range and HEAD. The
// file goes out with sendfile (ServeContent copies it into the writer's
// ReadFrom). Instead of a deadline per write, a watcher re-arms the write
// deadline while bytes keep flowing, drops a client that stops reading,
// and stops the response once the play session ends (re-checked every
// LiveCheck), so a long download cannot outlive its session.
func (s *Server) serveDirect(w http.ResponseWriter, r *http.Request, sess playback.Session) {
	f, err := s.d.Playback.OpenDirect(r.Context(), sess)
	if err != nil {
		s.signedFail(w, r, err)
		return
	}
	defer f.Close()
	opts := s.d.DirectPlay.withDefaults()
	dw := &deadlineWriter{ResponseWriter: w, rc: http.NewResponseController(w)}
	stop := s.watchDirect(r.Context(), dw, sendQueueOf(r.Context()), sess.ID, opts)
	defer stop()
	h := dw.Header()
	h.Set("Content-Type", f.ContentType)
	h.Set("Cache-Control", cacheMedia)
	http.ServeContent(dw, r, "", f.ModTime, f.File)
}

// watchDirect runs the watcher of a direct-play response until stop is
// called; stop returns once the watcher has exited, so it never touches
// the connection after the handler returns. queue, when not nil, reads the
// connection's unacknowledged send queue (see ConnContext): while sendfile
// waits for buffer space it only shrinks as the client takes data, so the
// sum of its decreases counts what the client took between whole pieces
// (an undercount across a refill, never an overcount).
func (s *Server) watchDirect(ctx context.Context, dw *deadlineWriter, queue func() (int, bool), playSessionID string, o DirectPlayOptions) (stop func()) {
	_ = dw.rc.SetWriteDeadline(time.Now().Add(o.Idle))
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		tick := time.NewTicker(max(o.Idle/4, time.Millisecond))
		defer tick.Stop()
		live := time.NewTicker(o.LiveCheck)
		defer live.Stop()
		last := dw.written.Load()
		lastQ, haveQ := 0, false
		if queue != nil {
			lastQ, haveQ = queue()
		}
		var taken int // acknowledged from the queue since the last re-arm
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				progress := false
				if n := dw.written.Load(); n != last {
					last, progress = n, true
				}
				if haveQ {
					if q, ok := queue(); ok {
						if q < lastQ {
							taken += lastQ - q
						}
						lastQ = q
					}
					if taken >= directChunk {
						progress = true
					}
				}
				if progress {
					taken = 0
					_ = dw.rc.SetWriteDeadline(time.Now().Add(o.Idle))
				}
			case <-live.C:
				ok, err := s.d.Playback.Live(ctx, playSessionID)
				if err != nil {
					// A database hiccup does not cut a viewer off; the
					// next check decides.
					if ctx.Err() == nil {
						s.log.WarnContext(ctx, "api: check play session of a direct-play response", "err", err)
					}
					continue
				}
				if !ok {
					// A deadline in the past fails the write in progress
					// and every later one: the response ends.
					dw.aborted.Store(true)
					_ = dw.rc.SetWriteDeadline(time.Now())
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		wg.Wait()
		// Leave the connection as the server expects it for the next
		// request on it.
		if !dw.aborted.Load() {
			_ = dw.rc.SetWriteDeadline(time.Time{})
		}
	}
}

// deadlineWriter counts the bytes of a signed response and, with perWrite
// set, moves the connection's write deadline forward before every write,
// so a long response is bounded per write rather than in total. Without
// perWrite the deadline is left to a watcher (watchDirect).
type deadlineWriter struct {
	http.ResponseWriter
	rc       *http.ResponseController
	perWrite time.Duration
	written  atomic.Int64
	aborted  atomic.Bool
}

func (d *deadlineWriter) arm() {
	if d.perWrite > 0 {
		_ = d.rc.SetWriteDeadline(time.Now().Add(d.perWrite))
	}
}

func (d *deadlineWriter) Write(b []byte) (int, error) {
	d.arm()
	n, err := d.ResponseWriter.Write(b)
	d.written.Add(int64(n))
	return n, err
}

func (d *deadlineWriter) WriteHeader(code int) {
	d.arm()
	d.ResponseWriter.WriteHeader(code)
}

// ReadFrom forwards to the underlying writer's ReadFrom so a file goes out
// with sendfile. A file (or a length-limited file, which is what
// http.ServeContent passes) is sent in directChunk pieces, each a fresh
// io.LimitedReader over the *os.File so the connection still recognises
// it, and the count moves after each piece.
func (d *deadlineWriter) ReadFrom(src io.Reader) (int64, error) {
	rf, ok := d.ResponseWriter.(io.ReaderFrom)
	if !ok {
		return io.Copy(writerOnly{d}, src)
	}
	var (
		f      *os.File
		remain int64 = -1 // -1: to the end of the file
		lr, _        = src.(*io.LimitedReader)
	)
	switch v := src.(type) {
	case *os.File:
		f = v
	case *io.LimitedReader:
		f, _ = v.R.(*os.File)
		remain = v.N
	}
	if f == nil {
		d.arm()
		n, err := rf.ReadFrom(src)
		d.written.Add(n)
		return n, err
	}
	var total int64
	for remain != 0 {
		want := int64(directChunk)
		if remain > 0 {
			want = min(want, remain)
		}
		d.arm()
		n, err := rf.ReadFrom(&io.LimitedReader{R: f, N: want})
		total += n
		d.written.Add(n)
		if remain > 0 {
			remain -= n
			if lr != nil {
				lr.N = remain
			}
		}
		if err != nil {
			return total, err
		}
		if n < want {
			break // end of file
		}
	}
	return total, nil
}

// Unwrap lets http.ResponseController reach the connection.
func (d *deadlineWriter) Unwrap() http.ResponseWriter { return d.ResponseWriter }

// writerOnly hides every method but Write, so io.Copy does not call
// ReadFrom back on the writer it wraps.
type writerOnly struct{ io.Writer }
