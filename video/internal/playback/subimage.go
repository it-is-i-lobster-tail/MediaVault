package playback

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Image subtitles (PGS, VobSub) go to the client as they are, for it to
// draw: the worker extracts an embedded track (or reads a sidecar pair)
// once, cuemarkd keeps the result in the subtitle cache next to the WebVTT
// conversions, keyed the same way by the source's size and mtime, and
// serves it as a file. They are offered in direct and HLS sessions alike,
// on the session's timeline (the part's file, starting at 0).

// imageKind is the worker's image format of a track with format f, or "".
func imageKind(f string) string {
	switch SubtitleFormat(f) {
	case "pgs":
		return worker.SubtitleImagePGS
	case "dvd":
		return worker.SubtitleImageVobSub
	}
	return ""
}

// imageDataExt is the extension of an image track's data file.
func imageDataExt(kind string) string {
	if kind == worker.SubtitleImageVobSub {
		return ".sub"
	}
	return ".sup"
}

// Image subtitle files of a session, as named in signed URLs.
const (
	ImageSup = "sup" // PGS
	ImageSub = "sub" // VobSub data
	ImageIdx = "idx" // VobSub index
)

// imageCacheNames are a track's cached files: data and (VobSub) index,
// under the prefix every version of the track shares.
func imageCacheNames(mediaFileID, key, kind string, size, mtime int64) (dir, prefix, data, index string) {
	dir = "subtitles/" + mediaFileID[:2]
	prefix = mediaFileID + "-" + key + "-"
	stem := fmt.Sprintf("%s%d-%d", prefix, size, mtime)
	data = stem + imageDataExt(kind)
	if kind == worker.SubtitleImageVobSub {
		index = stem + ".idx"
	}
	return dir, prefix, data, index
}

// SubtitleImage opens image subtitle file ext (ImageSup, ImageSub or
// ImageIdx) of track key of the session, extracting it first if it is not
// cached. The caller closes the file. A track that is not an image track
// of the session, or an ext of the other format, is ErrNotFound; while the
// extraction runs past the prepare wait the answer is ErrPreparing.
func (s *Service) SubtitleImage(ctx context.Context, sess Session, key, ext string) (*os.File, fs.FileInfo, error) {
	if err := sess.preparing(); err != nil {
		return nil, nil, err
	}
	var sp SubtitlePlan
	found := false
	for _, t := range sess.Plan.Subtitles {
		if t.Key == key {
			sp, found = t, true
			break
		}
	}
	kind := imageKind(sp.Format)
	if !found || kind == "" || !safeName(key) {
		return nil, nil, ErrNotFound
	}
	switch {
	case kind == worker.SubtitleImagePGS && ext == ImageSup:
	case kind == worker.SubtitleImageVobSub && (ext == ImageSub || ext == ImageIdx):
	default:
		return nil, nil, ErrNotFound
	}
	if s.dataDir == "" {
		return nil, nil, unsupported(ReasonMedia, "image subtitles need the data directory")
	}
	loc, err := s.location(ctx, sess)
	if err != nil {
		return nil, nil, err
	}
	if !db.ValidID(loc.ID) {
		return nil, nil, ErrNotFound
	}

	// What the cache is keyed by, and what the worker is asked for.
	req := worker.SubtitleImageRequest{Root: loc.Root, Path: rootPath(loc.FolderPath, loc.RelPath), Stream: sp.Stream}
	var size, mtime int64
	if sp.External {
		sl, err := s.lib.GetSubtitle(ctx, library.SystemAccess, sp.SubtitleID)
		if err != nil {
			return nil, nil, libErr(err)
		}
		if sl.ItemID != sess.ItemID {
			return nil, nil, ErrNotFound
		}
		f, st, err := s.openMedia(sl.Root, sl.FolderPath, sl.RelPath)
		if err != nil {
			return nil, nil, err
		}
		f.Close()
		size, mtime = st.Size(), st.ModTime().UnixMilli()
		req = worker.SubtitleImageRequest{Root: sl.Root, Path: rootPath(sl.FolderPath, sl.RelPath)}
	} else {
		if sp.Stream == nil {
			return nil, nil, ErrNotFound
		}
		if size, mtime, err = s.statMedia(loc); err != nil {
			return nil, nil, err
		}
		if err := s.failedSubtitle(subtitleFailureKey{loc.ID, size, mtime, *sp.Stream}); err != nil {
			return nil, nil, err
		}
	}
	dir, prefix, dataName, indexName := imageCacheNames(loc.ID, key, kind, size, mtime)
	want := dir + "/" + dataName
	if ext == ImageIdx {
		want = dir + "/" + indexName
	}
	if f, st, ok := s.openCached(want); ok {
		return f, st, nil
	}

	fl := s.imageFlights.start(s, dir+"/"+dataName, func(bg context.Context) (struct{}, error) {
		err := s.extractImage(bg, req, kind, dir, prefix, dataName, indexName)
		if err != nil && !sp.External && subtitleVerdict(err) {
			loc.Size, loc.Mtime = size, mtime
			s.rememberSubtitleFailures(loc, []int{*sp.Stream}, err)
		}
		return struct{}{}, err
	})
	_, err, done := fl.wait(ctx, s.prepareWait)
	if !done {
		return nil, nil, ErrPreparing
	}
	if err != nil {
		return nil, nil, err
	}
	f, st, ok := s.openCached(want)
	if !ok {
		return nil, nil, fmt.Errorf("playback: image subtitle %s of media file %s missing from the cache after extraction", key, loc.ID)
	}
	return f, st, nil
}

// extractImage asks the worker for an image track and stores it: the index
// first, then the data, each written to a temporary name and renamed, so a
// cached data file means the pair is complete. Older versions of the track
// are removed.
func (s *Service) extractImage(ctx context.Context, req worker.SubtitleImageRequest, kind, dir, prefix, dataName, indexName string) error {
	res, err := s.w.SubtitleImage(ctx, req)
	if err != nil {
		return workerErr(err)
	}
	defer res.Data.Close()
	if res.Format != kind {
		return unsupported(ReasonMedia, "the subtitle file is not what its name says")
	}
	r, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return fmt.Errorf("playback: open data dir: %w", err)
	}
	defer r.Close()
	if err := r.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("playback: subtitle cache: %w", err)
	}
	for _, d := range []string{"subtitles", dir} {
		if err := r.Chmod(d, 0o700); err != nil {
			return fmt.Errorf("playback: subtitle cache: %w", err)
		}
	}
	if indexName != "" {
		if err := writeCacheFile(r, dir, indexName, strings.NewReader(string(res.Index)), int64(len(res.Index))); err != nil {
			return err
		}
	}
	if err := writeCacheFile(r, dir, dataName, res.Data, res.DataSize); err != nil {
		return err
	}
	if entries, err := fs.ReadDir(r.FS(), dir); err == nil {
		for _, e := range entries {
			if n := e.Name(); strings.HasPrefix(n, prefix) && n != dataName && n != indexName && e.Type().IsRegular() {
				_ = r.Remove(dir + "/" + n)
			}
		}
	}
	return nil
}

// writeCacheFile copies exactly size bytes of src into dir/name (0600) by
// way of a temporary file.
func writeCacheFile(r *os.Root, dir, name string, src io.Reader, size int64) error {
	tmp := dir + "/." + name + "." + db.NewID() + ".tmp"
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("playback: subtitle cache: create: %w", err)
	}
	n, werr := io.Copy(f, src)
	if werr == nil && n != size {
		werr = io.ErrUnexpectedEOF
	}
	if werr != nil {
		werr = fmt.Errorf("%w: %w", ErrWorkerUnavailable, werr)
	}
	if err := errors.Join(werr, f.Chmod(0o600), f.Close()); err != nil {
		_ = r.Remove(tmp)
		return fmt.Errorf("playback: subtitle cache: write %s: %w", name, err)
	}
	if err := r.Rename(tmp, dir+"/"+name); err != nil {
		_ = r.Remove(tmp)
		return fmt.Errorf("playback: subtitle cache: rename: %w", err)
	}
	return nil
}

// openCached opens a regular file of the data directory.
func (s *Service) openCached(rel string) (*os.File, fs.FileInfo, bool) {
	r, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return nil, nil, false
	}
	defer r.Close()
	f, st, err := openRegular(r, rel)
	if err != nil {
		return nil, nil, false
	}
	return f, st, true
}
