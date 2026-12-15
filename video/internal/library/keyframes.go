package library

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// MaxKeyframes caps a stored keyframe index (worker.MaxKeyframes).
const MaxKeyframes = 400_000

// KeyframeIndex is the keyframe index of one video stream of a media file,
// valid while the file has the recorded Size and Mtime (unix ms).
type KeyframeIndex struct {
	Size, Mtime int64
	// TimesMS are keyframe presentation times, strictly increasing.
	TimesMS    []int64
	DurationMs int64
	// GOPBytes has one entry per TimesMS, the bytes from that keyframe to
	// the next; nil for an index stored before they were recorded (rebuild
	// it), empty for one measured without them.
	GOPBytes []int64
}

// Keyframes returns the stored keyframe index of a media file's video
// stream; ok is false when there is none (or it is unreadable, which the
// caller treats the same). The scan writes it after a probe; playback
// writes it for files without one.
func (s *Store) Keyframes(ctx context.Context, mediaFileID string, stream int) (KeyframeIndex, bool, error) {
	row, err := s.q.GetKeyframes(ctx, librarydb.GetKeyframesParams{MediaFileID: mediaFileID, Stream: int64(stream)})
	if errors.Is(err, sql.ErrNoRows) {
		return KeyframeIndex{}, false, nil
	}
	if err != nil {
		return KeyframeIndex{}, false, fmt.Errorf("library: read keyframes: %w", err)
	}
	times, err := decodeTimes(row.Times)
	if err != nil {
		return KeyframeIndex{}, false, nil
	}
	k := KeyframeIndex{Size: row.Size, Mtime: row.Mtime, TimesMS: times, DurationMs: row.DurationMs}
	// NULL: built before byte counts existed (nil, to be rebuilt); any
	// other value that does not fit: measured without them (empty).
	if row.GopBytes != nil {
		k.GOPBytes = []int64{}
		if g, err := decodeCounts(row.GopBytes); err == nil && len(g) == len(times) {
			k.GOPBytes = g
		}
	}
	return k, true, nil
}

// SetKeyframes stores the keyframe index of a media file's video stream,
// replacing any older one. The times must be strictly increasing and not
// negative. It is its own short transaction, so the caller never holds a
// write transaction across the worker call that produced the index.
func (s *Store) SetKeyframes(ctx context.Context, mediaFileID string, stream int, k KeyframeIndex) error {
	if len(k.TimesMS) == 0 || len(k.TimesMS) > MaxKeyframes {
		return invalid("a keyframe index holds 1 to 400000 times")
	}
	for i, t := range k.TimesMS {
		if t < 0 || (i > 0 && t <= k.TimesMS[i-1]) {
			return invalid("keyframe times must be strictly increasing and not negative")
		}
	}
	times := encodeTimes(k.TimesMS)
	gop := []byte{} // never NULL: NULL marks an index from before byte counts
	if len(k.GOPBytes) == len(k.TimesMS) {
		gop = encodeCounts(k.GOPBytes)
	}
	if err := s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) error {
		return q.UpsertKeyframes(ctx, librarydb.UpsertKeyframesParams{
			MediaFileID: mediaFileID, Stream: int64(stream), Size: k.Size, Mtime: k.Mtime,
			Times: times, DurationMs: max(k.DurationMs, 0), GopBytes: gop, Now: s.nowMs(),
		})
	}); err != nil {
		return fmt.Errorf("library: write keyframes: %w", err)
	}
	return nil
}

// encodeCounts writes non-negative counts as unsigned varints (negative
// ones as zero).
func encodeCounts(c []int64) []byte {
	out := make([]byte, 0, len(c)*3)
	for _, v := range c {
		out = binary.AppendUvarint(out, uint64(max(v, 0)))
	}
	return out
}

// decodeCounts reads encodeCounts' output; nil input is nil.
func decodeCounts(b []byte) ([]int64, error) {
	if b == nil {
		return nil, nil
	}
	var out []int64
	for len(b) > 0 {
		v, n := binary.Uvarint(b)
		if n <= 0 || v > 1<<62 {
			return nil, errors.New("library: corrupt keyframe bytes")
		}
		out = append(out, int64(v))
		b = b[n:]
	}
	return out, nil
}

// encodeTimes delta-encodes strictly increasing non-negative times as
// unsigned varints.
func encodeTimes(times []int64) []byte {
	out := make([]byte, 0, len(times)*2)
	prev := int64(0)
	for _, t := range times {
		out = binary.AppendUvarint(out, uint64(t-prev))
		prev = t
	}
	return out
}

func decodeTimes(b []byte) ([]int64, error) {
	var out []int64
	prev := int64(0)
	for len(b) > 0 {
		d, n := binary.Uvarint(b)
		if n <= 0 || d > 1<<40 {
			return nil, errors.New("malformed keyframe times")
		}
		b = b[n:]
		prev += int64(d)
		out = append(out, prev)
		if len(out) > MaxKeyframes {
			return nil, errors.New("too many keyframe times")
		}
	}
	if len(out) == 0 {
		return nil, errors.New("empty keyframe times")
	}
	return out, nil
}

// StaleKeyframeIndex is a present file whose current keyframe index has no
// byte counts.
type StaleKeyframeIndex struct {
	File   UnprobedFile
	Stream int
}

// KeyframesWithoutBytes lists a library's files whose keyframe index is
// current but holds no byte counts, so the scan can rebuild it.
func (s *Store) KeyframesWithoutBytes(ctx context.Context, libraryID string) ([]StaleKeyframeIndex, error) {
	rows, err := s.q.ListKeyframesWithoutBytes(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("library: list keyframe indexes without bytes: %w", err)
	}
	out := make([]StaleKeyframeIndex, len(rows))
	for i, r := range rows {
		out[i] = StaleKeyframeIndex{
			File:   UnprobedFile{ID: r.ID, FolderID: r.FolderID, RelPath: r.RelPath, ItemID: r.ItemID.String, Size: r.Size, Mtime: r.Mtime},
			Stream: int(r.Stream),
		}
	}
	return out, nil
}
