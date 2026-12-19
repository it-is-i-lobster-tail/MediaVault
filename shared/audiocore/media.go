package audiocore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// ContextReader stops reading once ctx ends.
type ContextReader struct {
	Ctx context.Context
	R   io.Reader
}

func (r ContextReader) Read(p []byte) (int, error) {
	if e := r.Ctx.Err(); e != nil {
		return 0, e
	}
	return r.R.Read(p)
}

// mediaRacyWindow bounds how recently a file may have changed and still have
// its verification cached (the "racy git" rule). A rewrite that keeps size and
// restores mtime is only visible as a new ctime; if the file changed within
// the filesystem's timestamp granularity of the verification, a later rewrite
// in the same tick could carry an identical ctime and hit the cache. Entries
// are therefore cached only for files whose newest timestamp is at least this
// much older than the start of verification; younger files are re-hashed on
// every open. Residual window: a filesystem that does not update ctime on
// write at all (some FUSE, network or bind mounts), or whose server clock runs
// ahead of this host by more than the window, can still defeat the stamp; the
// immutable-published-media contract remains the operator's obligation there.
var mediaRacyWindow = 10 * time.Second

// cacheable reports whether a verification that started at verifiedAt may be
// remembered for a file whose newest timestamp is changed.
func cacheable(changed, verifiedAt time.Time) bool {
	return !changed.IsZero() && verifiedAt.Sub(changed) >= mediaRacyWindow
}

// OpenVerified opens path confined to r and verifies size, mtime and SHA-256.
// It remembers verification only for the same device, inode, size and
// ctime/mtime tuple, and only for files that were not changing around the
// verification (see mediaRacyWindow). The cache is optional; correctness never
// depends on a hit.
func (a *App) OpenVerified(ctx context.Context, r *os.Root, path, digest string, size, mtime int64) (*os.File, error) {
	f, e := catalog.OpenRegular(r, path)
	if e != nil {
		return nil, e
	}
	st, e := f.Stat()
	if e != nil || st.Size() != size || st.ModTime().UnixNano() != mtime {
		f.Close()
		return nil, errors.New("media changed")
	}
	k, canCache := stamp(f)
	if canCache {
		a.mediaMu.Lock()
		ok := a.verifiedMedia[k] == digest
		a.mediaMu.Unlock()
		if ok {
			return f, nil
		}
	}
	verifiedAt := time.Now()
	h := sha256.New()
	n, e := io.Copy(h, ContextReader{ctx, f})
	st, e2 := f.Stat()
	if e != nil || e2 != nil || n != size || st.Size() != size || st.ModTime().UnixNano() != mtime || hex.EncodeToString(h.Sum(nil)) != digest {
		f.Close()
		return nil, errors.New("media changed")
	}
	if canCache {
		after, ok := stamp(f)
		if !ok || after != k {
			f.Close()
			return nil, errors.New("media changed during verification")
		}
		if cacheable(k.newest(), verifiedAt) {
			a.mediaMu.Lock()
			if len(a.verifiedMedia) >= 4096 || a.verifiedMedia == nil {
				a.verifiedMedia = map[fileStamp]string{}
			}
			a.verifiedMedia[k] = digest
			a.mediaMu.Unlock()
		}
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		f.Close()
		return nil, e
	}
	return f, nil
}

// OpenMedia opens a resolved file with confinement and verification.
func (a *App) OpenMedia(ctx context.Context, m MediaFile) (*os.File, error) {
	root, e := os.OpenRoot(m.Root)
	if e != nil {
		return nil, e
	}
	defer root.Close()
	return a.OpenVerified(ctx, root, m.RelPath, m.Digest, m.Size, m.MTimeNS)
}

// ResolveMedia dispatches to the enabled module resolving ref.Kind.
func (a *App) ResolveMedia(ctx context.Context, p Principal, ref MediaRef) (MediaFile, error) {
	for _, m := range a.modules {
		if r, ok := m.(MediaResolver); ok && enabled(m) {
			for _, k := range r.MediaKinds() {
				if k == ref.Kind {
					mf, e := r.ResolveMedia(ctx, p, ref)
					if e == nil && p.Download && !p.CanDownload(mf.LibraryID, mf.TitleID) {
						return MediaFile{}, Problem{403, "downloads_not_permitted"}
					}
					return mf, e
				}
			}
		}
	}
	return MediaFile{}, ErrNotFound
}

// NewMediaFile fills Path from Root and RelPath.
func NewMediaFile(root, rel string) MediaFile {
	return MediaFile{Root: root, RelPath: rel, Path: filepath.Join(root, filepath.FromSlash(rel))}
}

type chunkWriter struct {
	http.ResponseWriter
	ctx   context.Context
	stall *Metrics
}

func (w chunkWriter) Write(b []byte) (int, error) {
	if e := w.ctx.Err(); e != nil {
		return 0, e
	}
	deadline := time.Now().Add(15 * time.Second)
	if d, ok := w.ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = http.NewResponseController(w.ResponseWriter).SetWriteDeadline(deadline)
	n, e := w.ResponseWriter.Write(b)
	if e != nil {
		w.stall.StreamStalls.Add(1)
	}
	return n, e
}

type streamReader struct {
	ctx context.Context
	io.ReadSeeker
}

func (s streamReader) Read(p []byte) (int, error) {
	if e := s.ctx.Err(); e != nil {
		return 0, e
	}
	return s.ReadSeeker.Read(p)
}

// Stream describes the file a module wants served by ServeAudio.
type Stream struct {
	Root, Path    string // confinement root and relative path
	Digest, Codec string
	Size, MTimeNS int64
	Header        map[string]string // extra response headers
	// RootFailed and OpenFailed are returned when the root cannot be opened
	// or the file fails the confined, verified open.
	RootFailed, OpenFailed Problem
	// Release runs with the stream lock held after the stream ends.
	Release func()
}

// LockStreams serializes against stream admission and revocation. Modules use
// it to make their own per-stream bookkeeping (for example retention) atomic
// with admission; ServeAudio's resolve and Release run with it held.
func (a *App) LockStreams()   { a.streams.Lock() }
func (a *App) UnlockStreams() { a.streams.Unlock() }

// AdmitStream applies ServeAudio's admission to a response the caller writes
// itself (for example a live transcode): the device liveness check, the
// stream limits (64 total, 4 per device) and cancellation on revocation,
// grant change or certificate expiry. check runs with the stream lock held
// after the liveness check; it authorizes the item and may return a release
// func that runs with the stream lock held when done is called. The returned
// context ends on revocation; done must be called exactly once.
func (a *App) AdmitStream(w http.ResponseWriter, r *http.Request, p Principal, check func(ctx context.Context, p Principal) (release func(), err error)) (context.Context, func(), error) {
	ctx, cancel := context.WithDeadline(r.Context(), p.Expiry)
	a.streams.Lock()
	if e := Alive(ctx, a.db, p); e != nil {
		a.streams.Unlock()
		cancel()
		return nil, nil, e
	}
	sc, e := a.Access.For(ctx, p.AccountID, 0)
	if e != nil {
		a.streams.Unlock()
		cancel()
		return nil, nil, e
	}
	p.Scope = sc
	release, e := check(ctx, p)
	if e != nil {
		a.streams.Unlock()
		cancel()
		return nil, nil, e
	}
	if a.streamCount >= 64 || len(a.active[p.DeviceID]) >= 4 {
		if release != nil {
			release()
		}
		a.streams.Unlock()
		cancel()
		return nil, nil, Problem{429, "stream_limit"}
	}
	a.sid++
	sid := a.sid
	if a.active[p.DeviceID] == nil {
		a.active[p.DeviceID] = map[uint64]context.CancelFunc{}
	}
	ctl := http.NewResponseController(w)
	stop := func() { cancel(); _ = ctl.SetWriteDeadline(time.Now()) }
	a.active[p.DeviceID][sid] = stop
	a.listeners[sid] = listener{p.AccountID, sc.ValidUntil, stop}
	a.streamCount++
	a.streams.Unlock()
	done := func() {
		cancel()
		a.streams.Lock()
		defer a.streams.Unlock()
		delete(a.active[p.DeviceID], sid)
		delete(a.listeners, sid)
		a.streamCount--
		if len(a.active[p.DeviceID]) == 0 {
			delete(a.active, p.DeviceID)
		}
		if release != nil {
			release()
		}
	}
	return ctx, done, nil
}

// StreamWriter wraps w for a long audio response: every write fails once ctx
// ends and gets a 15 s (or ctx deadline) write deadline; failed writes count
// as stream stalls.
func (a *App) StreamWriter(ctx context.Context, w http.ResponseWriter) io.Writer {
	return chunkWriter{w, ctx, a.Metrics}
}

// ServeAudio is the shared ranged audio transport: single range only, strong
// ETag from the content digest, stream admission limits (64 total, 4 per
// device), cancellation on revocation/grant change/certificate expiry, and
// write-stall deadlines. resolve runs with the stream lock held after the
// device liveness check; it checks the grant and returns the file.
func (a *App) ServeAudio(w http.ResponseWriter, r *http.Request, p Principal, resolve func(ctx context.Context, p Principal) (Stream, error)) error {
	// Refused before admission: it costs no stream slot or file open.
	if _, _, e := httprange.ParseRange(r.Header); errors.Is(e, httprange.ErrMultiRange) {
		return Problem{416, "single_range_only"}
	}
	var s Stream
	ctx, done, e := a.AdmitStream(w, r, p, func(ctx context.Context, p Principal) (func(), error) {
		var e error
		s, e = resolve(ctx, p)
		return s.Release, e
	})
	if e != nil {
		return e
	}
	defer done()
	root, e := os.OpenRoot(s.Root)
	if e != nil {
		return s.RootFailed
	}
	defer root.Close()
	f, e := a.OpenVerified(ctx, root, s.Path, s.Digest, s.Size, s.MTimeNS)
	if e != nil {
		return s.OpenFailed
	}
	defer f.Close()
	if ctx.Err() != nil {
		return Problem{403, "stream_ended"}
	}
	for k, v := range s.Header {
		w.Header().Set(k, v)
	}
	// A module may name the media type (music has several containers).
	if s.Header["Content-Type"] == "" {
		if s.Codec == "flac" {
			w.Header().Set("Content-Type", "audio/flac")
		} else if s.Codec == "mp3" {
			w.Header().Set("Content-Type", "audio/mpeg")
		} else {
			w.Header().Set("Content-Type", "audio/mp4")
		}
	}
	deadline := time.Now().Add(15 * time.Second)
	if p.Expiry.Before(deadline) {
		deadline = p.Expiry
	}
	_ = http.NewResponseController(w).SetWriteDeadline(deadline)
	e = httprange.ServeRange(chunkWriter{w, ctx, a.Metrics}, r, s.Size, httprange.ETag(s.Digest), httprange.RangeOptions{}, func(br httprange.ByteRange) (io.ReadCloser, error) {
		if _, e := f.Seek(br.Start, io.SeekStart); e != nil {
			return nil, e
		}
		return io.NopCloser(streamReader{ctx, f}), nil
	})
	if e == nil {
		return nil
	}
	if errors.Is(e, httprange.ErrIncomplete) {
		if ctx.Err() != nil {
			// Revoked or gone: the stream's stop already set a past write
			// deadline, so the connection is broken.
			return nil
		}
		// A failed read of the file after a success status: the client
		// must see a broken response, not a short clean one.
		panic(http.ErrAbortHandler)
	}
	// Nothing was written: the problem carries none of the media's fields.
	w.Header().Del("ETag")
	for k := range s.Header {
		w.Header().Del(k)
	}
	switch {
	case errors.Is(e, httprange.ErrPreconditionFailed):
		return Problem{412, "media_revision_changed"}
	case errors.Is(e, httprange.ErrMultiRange):
		return Problem{416, "single_range_only"}
	case errors.Is(e, httprange.ErrRangeUnsatisfiable):
		return Problem{416, "range_not_satisfiable"}
	}
	return e
}

// OpenMediaDeferred opens a resolved file confined to its root and checks size
// and mtime, but returns before the SHA-256 verification so a caller can start
// work at once. verify hashes the file through ReadAt (the file offset is not
// moved) unless this file was already verified; callers must stop using data
// read from f, and discard anything derived from it, when verify fails.
func (a *App) OpenMediaDeferred(ctx context.Context, m MediaFile) (f *os.File, verify func(context.Context) error, err error) {
	root, e := os.OpenRoot(m.Root)
	if e != nil {
		return nil, nil, e
	}
	defer root.Close()
	f, e = catalog.OpenRegular(root, m.RelPath)
	if e != nil {
		return nil, nil, e
	}
	st, e := f.Stat()
	if e != nil || st.Size() != m.Size || st.ModTime().UnixNano() != m.MTimeNS {
		f.Close()
		return nil, nil, errors.New("media changed")
	}
	verify = func(ctx context.Context) error {
		k, canCache := stamp(f)
		if canCache {
			a.mediaMu.Lock()
			ok := a.verifiedMedia[k] == m.Digest
			a.mediaMu.Unlock()
			if ok {
				return nil
			}
		}
		verifiedAt := time.Now()
		h := sha256.New()
		n, e := io.Copy(h, ContextReader{ctx, io.NewSectionReader(f, 0, m.Size+1)})
		if e != nil || n != m.Size || hex.EncodeToString(h.Sum(nil)) != m.Digest {
			return errors.New("media changed")
		}
		if canCache {
			if after, ok := stamp(f); !ok || after != k {
				return errors.New("media changed during verification")
			}
			if cacheable(k.newest(), verifiedAt) {
				a.mediaMu.Lock()
				if len(a.verifiedMedia) >= 4096 || a.verifiedMedia == nil {
					a.verifiedMedia = map[fileStamp]string{}
				}
				a.verifiedMedia[k] = m.Digest
				a.mediaMu.Unlock()
			}
		}
		return nil
	}
	return f, verify, nil
}
