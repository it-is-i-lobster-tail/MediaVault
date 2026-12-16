package library_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// TestKeyframesStore: an index is stored per (file, stream), replaced by a
// newer one, refused when malformed, and goes with its media file.
func TestKeyframesStore(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	id := f.MatrixFileIDs[0]
	if _, ok, err := f.Store.Keyframes(ctx, id, 0); ok || err != nil {
		t.Fatalf("index before any was stored: %v %v", ok, err)
	}
	idx := library.KeyframeIndex{Size: 1000, Mtime: 1, TimesMS: []int64{0, 2002, 4004}, DurationMs: 6000}
	if err := f.Store.SetKeyframes(ctx, id, 0, idx); err != nil {
		t.Fatal(err)
	}
	got, ok, err := f.Store.Keyframes(ctx, id, 0)
	if !ok || err != nil || got.Size != 1000 || got.Mtime != 1 || len(got.TimesMS) != 3 || got.TimesMS[2] != 4004 || got.DurationMs != 6000 {
		t.Fatalf("stored index %+v %v %v", got, ok, err)
	}
	if _, ok, _ := f.Store.Keyframes(ctx, id, 1); ok {
		t.Fatal("index of another stream")
	}
	// Measured without bytes: empty, not nil (nil means built before
	// bytes were recorded, which a scan rebuilds).
	if got.GOPBytes == nil || len(got.GOPBytes) != 0 {
		t.Fatalf("bytes of an index stored without them: %#v", got.GOPBytes)
	}
	if _, err := f.DB.Exec(`UPDATE media_keyframes SET gop_bytes = NULL WHERE media_file_id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := f.Store.Keyframes(ctx, id, 0); got.GOPBytes != nil {
		t.Fatalf("bytes of an index from before migration 4: %#v", got.GOPBytes)
	}
	idx.GOPBytes = []int64{300_000, 0, 1 << 40}
	if err := f.Store.SetKeyframes(ctx, id, 0, idx); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := f.Store.Keyframes(ctx, id, 0); fmt.Sprint(got.GOPBytes) != fmt.Sprint(idx.GOPBytes) {
		t.Fatalf("stored bytes %v", got.GOPBytes)
	}
	idx.GOPBytes = nil
	idx.Mtime, idx.TimesMS = 2, []int64{0, 1000}
	if err := f.Store.SetKeyframes(ctx, id, 0, idx); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := f.Store.Keyframes(ctx, id, 0); got.Mtime != 2 || len(got.TimesMS) != 2 {
		t.Fatalf("replaced index %+v", got)
	}
	for name, times := range map[string][]int64{"empty": nil, "negative": {-1, 0}, "unordered": {0, 2, 1}, "repeated": {0, 1, 1}} {
		if err := f.Store.SetKeyframes(ctx, id, 0, library.KeyframeIndex{TimesMS: times}); !errors.Is(err, library.ErrInvalid) {
			t.Errorf("%s times: %v", name, err)
		}
	}
	if _, err := f.DB.Exec(`DELETE FROM media_files WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := f.Store.Keyframes(ctx, id, 0); ok {
		t.Fatal("index outlived its media file")
	}
}
