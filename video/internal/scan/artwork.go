package scan

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// artWidths are the three widths made per artwork kind: small, medium,
// large. The one place they are defined.
var artWidths = map[string][3]int{
	"poster":   {200, 400, 800},
	"backdrop": {640, 1280, 1920},
	"thumb":    {320, 640, 1280},
	"logo":     {200, 400, 800},
	"photo":    {120, 240, 480},
}

var artSizes = [3]string{"small", "medium", "large"}

// Source kinds of a generated image.
const (
	srcLocal    = "local"
	srcEmbedded = "embedded"
	srcFrame    = "frame"
)

// artPolicy says, per item kind and artwork kind, which non-local sources
// may stand in when no local image exists:
//   - movies: an embedded cover for the poster; a video frame for the
//     backdrop and thumb (never a fake poster from a frame);
//   - episodes and extras: a frame thumb;
//   - videos: the embedded cover (yt-dlp's --embed-thumbnail) or a frame for
//     the thumb, the embedded cover for the poster (after the local
//     thumbnail, which the classifier already offers as poster);
//   - containers (series, season, channel): local images only.
var artPolicy = map[string]map[string][]string{
	library.ItemMovie:   {"poster": {srcEmbedded}, "backdrop": {srcFrame}, "thumb": {srcFrame}, "logo": nil},
	library.ItemEpisode: {"thumb": {srcFrame}},
	library.ItemExtra:   {"thumb": {srcFrame}},
	library.ItemVideo:   {"thumb": {srcEmbedded, srcFrame}, "poster": {srcEmbedded}},
	library.ItemSeries:  {"poster": nil, "backdrop": nil, "thumb": nil, "logo": nil},
	library.ItemSeason:  {"poster": nil, "backdrop": nil, "thumb": nil},
	library.ItemChannel: {"poster": nil, "backdrop": nil, "thumb": nil, "logo": nil},
}

var artKindOrder = []string{"poster", "backdrop", "thumb", "logo"}

// artJob is one image to make.
type artJob struct {
	item     *Item
	kind     string
	source   string // worker source
	folder   *scanfw.Listing
	rel      string
	sig      string // stored in artwork.source
	existing *library.Artwork
}

// fileSig is the cheap source signature: path, size and mtime.
func fileSig(f *scanfw.File) string {
	return f.Rel + "#" + strconv.FormatInt(f.Size, 10) + ":" + strconv.FormatInt(f.Mtime, 10)
}

// artwork makes the images of every planned item whose best source changed.
func (j *job) artwork(ctx context.Context) error {
	st := j.store()
	keys, err := st.ItemKeys(ctx, j.Library.ID)
	if err != nil {
		return err
	}
	live := map[string]bool{}
	for _, k := range keys {
		live[k.ID] = true
	}
	rows, err := st.LibraryArtwork(ctx, j.Library.ID)
	if err != nil {
		return err
	}
	have := map[string]*library.Artwork{}
	for i := range rows {
		have[rows[i].ItemID+"\x00"+rows[i].Kind] = &rows[i]
	}

	var jobs []*artJob
	var drop [][2]string // item id, kind
	var needProbe []*artJob
	walkItems(j.items, func(it, _ *Item) {
		if it.id == "" || !live[it.id] {
			return
		}
		pol := artPolicy[it.Kind]
		for _, kind := range artKindOrder {
			fallbacks, ok := pol[kind]
			if !ok {
				continue
			}
			ex := have[it.id+"\x00"+kind]
			var aj *artJob
			for _, c := range it.Art {
				if c.Kind == kind && j.Folder(c.FolderID) != nil {
					aj = &artJob{item: it, kind: kind, source: worker.SourceFile, folder: j.Folder(c.FolderID), rel: c.File.Rel, sig: srcLocal + ":" + fileSig(c.File)}
					break
				}
			}
			if aj == nil && len(fallbacks) > 0 {
				pf := primaryFile(it)
				if pf != nil && pf.mediaID != "" && j.Folder(pf.FolderID) != nil {
					sig := fileSig(pf.File)
					if ex != nil && slices.ContainsFunc(fallbacks, func(fb string) bool { return ex.Source == fb+":"+sig }) {
						continue // already made from this very file version
					}
					// Embedded cover or frame: the probe decides, below.
					needProbe = append(needProbe, &artJob{item: it, kind: kind, folder: j.Folder(pf.FolderID),
						rel: pf.File.Rel, sig: sig, source: strings.Join(fallbacks, ","), existing: ex})
					continue
				}
			}
			if aj == nil {
				if ex != nil {
					drop = append(drop, [2]string{it.id, kind})
				}
				continue
			}
			if ex != nil && ex.Source == aj.sig {
				continue
			}
			aj.existing = ex
			jobs = append(jobs, aj)
		}
	})

	// Choose between embedded cover and frame where the probe decides.
	if len(needProbe) > 0 {
		var ids []string
		for _, aj := range needProbe {
			if pf := primaryFile(aj.item); pf != nil {
				ids = append(ids, pf.mediaID)
			}
		}
		probes, err := st.FileProbes(ctx, ids)
		if err != nil {
			return err
		}
		for _, aj := range needProbe {
			pf := primaryFile(aj.item)
			raw, ok := probes[pf.mediaID]
			if !ok {
				continue // never probed successfully: nothing to take a picture of
			}
			var pr worker.ProbeResult
			if json.Unmarshal(raw, &pr) != nil {
				continue
			}
			chosen := ""
			for _, fb := range strings.Split(aj.source, ",") {
				if fb == srcEmbedded && pr.HasCover || fb == srcFrame && len(pr.Video) > 0 {
					chosen = fb
					break
				}
			}
			if chosen == "" {
				if aj.existing != nil {
					drop = append(drop, [2]string{aj.item.id, aj.kind})
				}
				continue
			}
			aj.sig = chosen + ":" + aj.sig
			if chosen == srcEmbedded {
				aj.source = worker.SourceEmbedded
			} else {
				aj.source = worker.SourceFrame
			}
			jobs = append(jobs, aj)
		}
	}

	if len(drop) > 0 {
		var gone []string
		err := st.Write(ctx, func(w *library.Writer) error {
			for _, d := range drop {
				id, err := w.DeleteItemArtwork(ctx, d[0], d[1])
				if err != nil {
					return err
				}
				if id != "" {
					gone = append(gone, id)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		j.removeArtworkFiles(gone)
	}
	if len(jobs) == 0 {
		return nil
	}

	data, err := os.OpenRoot(j.deps.DataDir)
	if err != nil {
		return fmt.Errorf("open data dir: %w", err)
	}
	defer data.Close()

	actx, cancel := context.WithCancel(ctx)
	defer cancel()
	ch := make(chan *artJob)
	var fatal error
	var once sync.Once
	var wg sync.WaitGroup
	for range min(j.deps.Concurrency, len(jobs)) {
		j.Go(&wg, func() {
			for aj := range ch {
				hook("image", aj.folder.ReportPath(aj.rel))
				if err := j.makeArt(actx, data, aj); err != nil {
					once.Do(func() { fatal = err; cancel() })
					return
				}
			}
		})
	}
feed:
	for _, aj := range jobs {
		select {
		case ch <- aj:
		case <-actx.Done():
			break feed
		}
	}
	close(ch)
	wg.Wait()
	if fatal != nil {
		return fatal
	}
	return ctx.Err()
}

// makeArt renders one image kind of one item and records it. File errors
// go into the report; only a fatal error is returned.
func (j *job) makeArt(ctx context.Context, data *os.Root, aj *artJob) error {
	w := artWidths[aj.kind]
	root, p := aj.folder.Source.WorkerInput(aj.rel)
	req := worker.ImageRequest{Root: root, Path: p, Source: aj.source, Widths: w[:]}
	var res *worker.ImageResult
	err := j.callWorker(ctx, func(ctx context.Context) error {
		j.Images.Add(1)
		var err error
		res, err = j.deps.Worker.Image(ctx, req)
		return err
	})
	if err != nil {
		if worker.IsFileError(err) {
			j.Report.Warn(CodeArtworkFailed, j.RootRel(aj.folder.ID, aj.rel), "no %s image from this %s: %s", aj.kind, aj.source, workerMessage(err))
			return nil
		}
		return err
	}
	if msg := validateImages(res.Images, len(w)); msg != "" {
		j.Report.Warn(CodeArtworkFailed, j.RootRel(aj.folder.ID, aj.rel), "no %s image from this %s: the media worker's answer is unusable: %s", aj.kind, aj.source, msg)
		return nil
	}
	large := res.Images[len(res.Images)-1]
	sum := sha256.Sum256(large.JPEG)

	// Write under temporary names first, then record the row, then move the
	// files into place: a reader never finds a row without its files, and
	// a replaced image keeps its id.
	if err := mkdirPrivate(data, "artwork/tmp"); err != nil {
		return fmt.Errorf("artwork: create temp dir: %w", err)
	}
	var tmp [3]string
	for i, im := range res.Images {
		tmp[i] = "artwork/tmp/" + randomName() + ".jpg"
		if err := writePrivate(data, tmp[i], im.JPEG); err != nil {
			cleanup(data, tmp[:i+1])
			return fmt.Errorf("artwork: write: %w", err)
		}
	}
	var id string
	err = j.store().Write(ctx, func(wr *library.Writer) error {
		var err error
		id, err = wr.UpsertItemArtwork(ctx, aj.item.id, aj.kind, library.ArtworkInput{
			Source: aj.sig, ETag: hex.EncodeToString(sum[:]), Width: int64(large.Width), Height: int64(large.Height),
		})
		return err
	})
	if err != nil {
		cleanup(data, tmp[:])
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// The item may have been pruned meanwhile; not worth failing a scan.
		j.Log.Warn("scan: record artwork", "error", err)
		return nil
	}
	for i, size := range artSizes {
		rel, _ := ArtworkRelPath(id, size)
		if err := mkdirPrivate(data, path.Dir(rel)); err != nil {
			return fmt.Errorf("artwork: create dir: %w", err)
		}
		if err := data.Rename(tmp[i], rel); err != nil {
			return fmt.Errorf("artwork: move into place: %w", err)
		}
	}
	return nil
}

// Limits on the images the worker returns.
const (
	maxImageBytes = 8 << 20
	maxImageDim   = 8192
)

// validateImages checks a worker's image answer before anything is written:
// the right number of images, each a plausible JPEG (SOI at the start, EOI
// at the end) within the size cap with sane dimensions, and the large one's
// frame header agreeing with the dimensions reported. It returns why the
// answer is unusable, "" when it is fine. It does not decode pixels.
func validateImages(ims []worker.Image, want int) string {
	if len(ims) != want {
		return fmt.Sprintf("%d images, want %d", len(ims), want)
	}
	for i, im := range ims {
		switch {
		case len(im.JPEG) > maxImageBytes:
			return fmt.Sprintf("image %d is %d bytes, over the %d byte limit", i+1, len(im.JPEG), maxImageBytes)
		case len(im.JPEG) < 4 || im.JPEG[0] != 0xFF || im.JPEG[1] != 0xD8 || im.JPEG[len(im.JPEG)-2] != 0xFF || im.JPEG[len(im.JPEG)-1] != 0xD9:
			return fmt.Sprintf("image %d is not a JPEG", i+1)
		case im.Width < 1 || im.Height < 1 || im.Width > maxImageDim || im.Height > maxImageDim:
			return fmt.Sprintf("image %d has dimensions %dx%d", i+1, im.Width, im.Height)
		}
	}
	large := ims[len(ims)-1]
	w, h, ok := jpegSize(large.JPEG)
	if !ok {
		return "the large image has no JPEG frame header"
	}
	if w != large.Width || h != large.Height {
		return fmt.Sprintf("the large image is %dx%d, reported as %dx%d", w, h, large.Width, large.Height)
	}
	return ""
}

// jpegSize reads the dimensions from a JPEG's first frame header (SOFn) by
// walking the marker segments up to it.
func jpegSize(b []byte) (w, h int, ok bool) {
	i := 2 // after SOI
	for i+4 <= len(b) {
		if b[i] != 0xFF {
			return 0, 0, false
		}
		m := b[i+1]
		if m == 0xFF { // fill byte
			i++
			continue
		}
		i += 2
		if m == 0x01 || m >= 0xD0 && m <= 0xD8 {
			continue // standalone markers
		}
		if m == 0xD9 || m == 0xDA {
			return 0, 0, false // end of image or scan data before any frame
		}
		l := int(b[i])<<8 | int(b[i+1])
		if l < 2 || i+l > len(b) {
			return 0, 0, false
		}
		if m >= 0xC0 && m <= 0xCF && m != 0xC4 && m != 0xC8 && m != 0xCC {
			if l < 7 {
				return 0, 0, false
			}
			h = int(b[i+3])<<8 | int(b[i+4])
			w = int(b[i+5])<<8 | int(b[i+6])
			return w, h, true
		}
		i += l
	}
	return 0, 0, false
}

// Artwork is written with explicit modes, whatever the umask: directories
// 0700, files 0600.
const (
	artDirMode  = 0o700
	artFileMode = 0o600
)

// mkdirPrivate creates dir and its parents under data and sets each to
// artDirMode.
func mkdirPrivate(data *os.Root, dir string) error {
	if err := data.MkdirAll(dir, artDirMode); err != nil {
		return err
	}
	for d := dir; d != "." && d != "/" && d != ""; d = path.Dir(d) {
		if err := data.Chmod(d, artDirMode); err != nil {
			return err
		}
	}
	return nil
}

// writePrivate writes a new file with mode artFileMode.
func writePrivate(data *os.Root, name string, b []byte) error {
	f, err := data.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, artFileMode)
	if err != nil {
		return err
	}
	if err := f.Chmod(artFileMode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func cleanup(data *os.Root, names []string) {
	for _, n := range names {
		if n != "" {
			_ = data.Remove(n)
		}
	}
}

func randomName() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// removeArtworkFiles deletes the image files of removed artwork rows.
func (j *job) removeArtworkFiles(ids []string) {
	if len(ids) == 0 || j.deps.DataDir == "" {
		return
	}
	data, err := os.OpenRoot(j.deps.DataDir)
	if err != nil {
		j.Log.Warn("scan: open data dir to remove artwork", "error", logging.Pathless(err))
		return
	}
	defer data.Close()
	for _, id := range ids {
		for _, size := range artSizes {
			if rel, ok := ArtworkRelPath(id, size); ok {
				if err := data.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
					j.Log.Warn("scan: remove artwork file", "error", logging.Pathless(err))
				}
			}
		}
	}
}
