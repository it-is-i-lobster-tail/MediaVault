package podfeed

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

type Offline struct {
	Version    int               `json:"version"`
	Source     string            `json:"source"`
	Generation int64             `json:"generation"`
	Feed       string            `json:"feed"`
	Audio      map[string]string `json:"audio"`
}

type limitWriter struct {
	bytes.Buffer
	n int
}

func (w *limitWriter) Write(b []byte) (int, error) {
	if len(b) > w.n {
		return 0, errors.New("probe_output_limit")
	}
	w.n -= len(b)
	return w.Buffer.Write(b)
}

func probe(ctx context.Context, ffprobe string, f *os.File) (string, int64, error) {
	if !filepath.IsAbs(ffprobe) {
		return "", 0, errors.New("absolute_ffprobe_path_required")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, ffprobe, "-v", "error", "-protocol_whitelist", "file", "-format_whitelist", "mp3,mov,flac", "-probesize", "4194304", "-analyzeduration", "5000000", "-count_packets", "-show_entries", "stream=codec_name,codec_type,nb_read_packets:stream_disposition=attached_pic:format=format_name,duration", "-of", "json", "-i", "/proc/self/fd/3")
	c.ExtraFiles = []*os.File{f}
	c.Env = []string{"LANG=C", "LC_ALL=C"}
	output := &limitWriter{n: 64 << 10}
	c.Stdout = output
	stderr := &limitWriter{n: 4096}
	c.Stderr = stderr
	c.WaitDelay = time.Second
	if e := c.Run(); e != nil || stderr.Len() > 0 {
		return "", 0, errors.New("inspection_failed")
	}
	var p struct {
		Streams []struct {
			Codec       string `json:"codec_name"`
			Type        string `json:"codec_type"`
			Packets     string `json:"nb_read_packets"`
			Disposition struct {
				AttachedPic int `json:"attached_pic"`
			} `json:"disposition"`
		} `json:"streams"`
		Format struct {
			Name     string `json:"format_name"`
			Duration string `json:"duration"`
		} `json:"format"`
	}
	if e := json.Unmarshal(output.Bytes(), &p); e != nil {
		return "", 0, errors.New("invalid_probe")
	}
	// Embedded cover art is inert here, not catalogued. Reject video, extra
	// audio and data streams. Require at least one readable audio packet.
	var codec string
	for _, s := range p.Streams {
		if s.Type == "video" && s.Disposition.AttachedPic == 1 {
			continue
		}
		n, e := strconv.ParseInt(s.Packets, 10, 64)
		if s.Type != "audio" || codec != "" || e != nil || n < 1 {
			return "", 0, errors.New("unsupported_media")
		}
		codec = s.Codec
	}

	if !(codec == "flac" && p.Format.Name == "flac" || codec == "mp3" && p.Format.Name == "mp3" || codec == "aac" && strings.HasPrefix(p.Format.Name, "mov,mp4,")) {
		return "", 0, errors.New("unsupported_codec")
	}
	sec, e := strconv.ParseFloat(p.Format.Duration, 64)
	if e != nil || math.IsNaN(sec) || sec < .001 || sec > 30*86400 {
		return "", 0, errors.New("invalid_duration")
	}
	return codec, int64(math.Round(sec * 1000)), nil
}

func inspectMedia(ctx context.Context, root *os.Root, name, ffprobe string, ep *Episode) error {
	f, e := OpenRegular(root, name)
	if e != nil {
		return errors.New("invalid_media_file")
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || st.Size() < 1 || st.Size() > MaxAudio {
		return errors.New("invalid_media_size")
	}
	h := sha256.New()
	n, e := io.Copy(h, io.LimitReader(f, MaxAudio+1))
	if e != nil || n != st.Size() || n > MaxAudio {
		return errors.New("media_changed")
	}
	d := hex.EncodeToString(h.Sum(nil))
	if ep.Digest != "" && (ep.Digest != d || ep.Bytes != n) {
		return errors.New("media_digest_mismatch")
	}
	if _, e = f.Seek(0, io.SeekStart); e != nil {
		return e
	}
	codec, ms, e := probe(ctx, ffprobe, f)
	if e != nil {
		return e
	}
	end, e := f.Stat()
	if e != nil || end.Size() != n || !end.ModTime().Equal(st.ModTime()) {
		return errors.New("media_changed")
	}
	ep.Status, ep.File, ep.Digest, ep.Codec, ep.DurationMS, ep.Bytes = "available", name, d, codec, ms, n
	return nil
}
func atomicJSON(dir, name string, v any) (err error) {
	tmp, e := os.CreateTemp(dir, ".pending-")
	if e != nil {
		return e
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	if e = tmp.Chmod(0640); e != nil {
		return e
	}
	if e = json.NewEncoder(tmp).Encode(v); e != nil {
		return e
	}
	if e = tmp.Sync(); e != nil {
		return e
	}
	if e = tmp.Close(); e != nil {
		return e
	}
	if e = os.Rename(tmp.Name(), filepath.Join(dir, name)); e != nil {
		return e
	}
	return syncDir(dir)
}
func syncDir(name string) error {
	d, e := os.Open(name)
	if e != nil {
		return e
	}
	defer d.Close()
	return d.Sync()
}
func openOffline(root *os.Root, id string) (Batch, error) {
	var cfg Offline
	f, e := OpenRegular(root, id+"/offline.json")
	if e != nil {
		return Batch{}, e
	}
	e = strictJSON(f, MaxReport, &cfg)
	f.Close()
	if e != nil {
		return Batch{}, e
	}
	if cfg.Version != 1 || !SafeID(cfg.Source) || cfg.Generation < 1 || !SafeRelative(cfg.Feed) || len(cfg.Audio) > MaxEntries {
		return Batch{}, errors.New("invalid_offline_manifest")
	}
	f, e = OpenRegular(root, id+"/"+cfg.Feed)
	if e != nil {
		return Batch{}, e
	}
	feed, e := Parse(f)
	f.Close()
	if e != nil {
		return Batch{}, e
	}
	b := Batch{Version: 1, ID: id, Source: cfg.Source, Generation: cfg.Generation, Title: feed.Title, Publisher: feed.Publisher}
	for _, i := range feed.Items {
		ep := i.Episode
		if n, ok := cfg.Audio[i.BundleKey]; ok {
			if !SafeRelative(n) {
				return Batch{}, errors.New("invalid_offline_path")
			}
			ep.Status, ep.File = "available", id+"/"+n
			delete(cfg.Audio, i.BundleKey)
		}
		b.Episodes = append(b.Episodes, ep)
	}
	if len(cfg.Audio) != 0 {
		return Batch{}, errors.New("unknown_offline_episode")
	}
	return b, nil
}

// checkArtwork re-verifies a staged cover: exact size and digest, and that the
// bytes really are the declared JPEG or PNG.
func checkArtwork(root *os.Root, a *Artwork) error {
	f, e := OpenRegular(root, a.File)
	if e != nil {
		return errors.New("invalid_artwork_file")
	}
	defer f.Close()
	b, e := readLimit(f, MaxArtwork)
	if e != nil {
		return errors.New("invalid_artwork_size")
	}
	d := sha256.Sum256(b)
	if hex.EncodeToString(d[:]) != a.Digest || int64(len(b)) != a.Bytes {
		return errors.New("artwork_digest_mismatch")
	}
	if http.DetectContentType(b) != a.Type {
		return errors.New("artwork_type_mismatch")
	}
	return nil
}
func clearMedia(ep *Episode) {
	ep.Status = "unsupported"
	ep.File = ""
	ep.Digest = ""
	ep.Codec = ""
	ep.Bytes = 0
	ep.DurationMS = 0
}

// PruneReports removes a committed online report only after the collector's
// immutable staging batch is gone. Unacknowledged and offline reports are kept.
func PruneReports(staging, reports, requests string) error {
	if requests == "" {
		return nil
	}
	stage, e := rootWithDirectory(staging)
	if e != nil {
		return errors.New("staging_unavailable")
	}
	defer stage.Close()
	out, e := rootWithDirectory(reports)
	if e != nil {
		return errors.New("reports_unavailable")
	}
	defer out.Close()
	acks, e := rootWithDirectory(requests)
	if e != nil {
		return errors.New("requests_unavailable")
	}
	defer acks.Close()
	dirs, e := boundedDir(reports, 4096)
	if e != nil {
		return errors.New("report_directory_limit")
	}
	changed := false
	for _, v := range dirs {
		n := strings.TrimSuffix(v.Name(), ".json")
		if !strings.HasSuffix(v.Name(), ".json") || !strings.HasPrefix(n, "online-") || !SafeID(n) || !v.Type().IsRegular() {
			continue
		}
		if _, e = stage.Lstat(n); !errors.Is(e, os.ErrNotExist) {
			continue
		}
		var a Ack
		if readFile(acks, "acks/"+n+".json", 4096, &a) != nil || a.ID != n || !SafeID(a.Source) || !strings.HasPrefix(n, "online-"+hashText(a.Source)[:24]+"-") {
			continue
		}
		f, e := OpenRegular(out, v.Name())
		if e != nil {
			continue
		}
		b, e := ReadBatch(f)
		f.Close()
		if e != nil || b.ID != n || b.Source != a.Source || n != shortID(b.Source, b.Generation) {
			continue
		}
		if e = out.Remove(v.Name()); e != nil {
			return errors.New("report_cleanup_failed")
		}
		changed = true
	}
	if changed {
		return syncDir(reports)
	}
	return nil
}

func boundedDir(name string, limit int) ([]os.DirEntry, error) {
	f, e := os.Open(name)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	dirs, e := f.ReadDir(limit + 1)
	if e != nil && !errors.Is(e, io.EOF) {
		return nil, e
	}
	if len(dirs) > limit {
		return nil, errors.New("directory_entry_limit")
	}
	return dirs, nil
}

func Inspect(ctx context.Context, staging, reports, ffprobe string) error {
	if !filepath.IsAbs(staging) || !filepath.IsAbs(reports) || !filepath.IsAbs(ffprobe) || staging == reports {
		return errors.New("absolute_distinct_worker_paths_required")
	}
	if s, e := os.Stat(ffprobe); e != nil || !s.Mode().IsRegular() || s.Mode().Perm()&0111 == 0 {
		return errors.New("ffprobe_unavailable")
	}
	root, e := os.OpenRoot(staging)
	if e != nil {
		return errors.New("staging_unavailable")
	}
	defer root.Close()
	entries, e := boundedDir(staging, 4096)
	if e != nil {
		return e
	}
	if len(entries) > 4096 {
		return errors.New("stage_entry_limit")
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var result error
	for _, ent := range entries {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		id := ent.Name()
		if !ent.IsDir() || !SafeID(id) {
			continue
		}
		name := id + ".json"
		if st, e := os.Lstat(filepath.Join(reports, name)); e == nil {
			if !st.Mode().IsRegular() {
				return errors.New("invalid_existing_report")
			}
			continue
		} else if !errors.Is(e, os.ErrNotExist) {
			return e
		}
		var b Batch
		f, e := OpenRegular(root, id+"/batch.json")
		if e == nil {
			b, e = readBatch(f, true)
			f.Close()
		} else if errors.Is(e, os.ErrNotExist) {
			b, e = openOffline(root, id)
		}
		if e != nil || b.ID != id {
			result = errors.Join(result, fmt.Errorf("%s: invalid_stage_batch", id))
			continue
		}
		corrupt := false
		for i := range b.Episodes {
			ep := &b.Episodes[i]
			if ep.Status != "available" {
				continue
			}
			e := inspectMedia(ctx, root, ep.File, ffprobe, ep)
			if e == nil {
				continue
			}
			// An online batch with a bad or missing digest is corrupt. Never convert
			// corrupt staging into a committed receipt.
			if ep.Digest != "" && e.Error() != "unsupported_media" && e.Error() != "unsupported_codec" && e.Error() != "inspection_failed" && e.Error() != "invalid_duration" {
				corrupt = true
				break
			}
			clearMedia(ep)
		}
		if !corrupt && b.Artwork != nil {
			switch e := checkArtwork(root, b.Artwork); {
			case e == nil:
			case e.Error() == "artwork_digest_mismatch":
				corrupt = true
			default:
				b.Artwork = nil // unusable cover; the episodes still import
			}
		}
		for i := range b.Episodes {
			if a := b.Episodes[i].Artwork; !corrupt && a != nil {
				switch e := checkArtwork(root, a); {
				case e == nil:
				case e.Error() == "artwork_digest_mismatch":
					corrupt = true
				default:
					b.Episodes[i].Artwork = nil // unusable image; the episode keeps its previous one
				}
			}
		}
		if corrupt || b.validate(false) != nil {
			result = errors.Join(result, fmt.Errorf("%s: batch_inspection_rejected", id))
			continue
		}
		if e = atomicJSON(reports, name, b); e != nil {
			return errors.New("report_publish_failed")
		}
	}
	return result
}
