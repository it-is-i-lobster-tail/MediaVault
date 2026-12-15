package library

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// ItemKey is an item's identity as the scanner sees it.
type ItemKey struct {
	ID       string
	Kind     string
	ScanKey  string
	ParentID string
}

// ItemKeys lists the identity of every item in a library, so the scanner can
// match planned items to existing ones and follow renamed folders.
func (s *Store) ItemKeys(ctx context.Context, libraryID string) ([]ItemKey, error) {
	return itemKeys(ctx, s.q, libraryID)
}

// ItemKeys is Store.ItemKeys inside the transaction.
func (w *Writer) ItemKeys(ctx context.Context, libraryID string) ([]ItemKey, error) {
	return itemKeys(ctx, w.q, libraryID)
}

func itemKeys(ctx context.Context, q *librarydb.Queries, libraryID string) ([]ItemKey, error) {
	rows, err := q.ListItemKeys(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("library: list item keys: %w", err)
	}
	out := make([]ItemKey, len(rows))
	for i, r := range rows {
		out[i] = ItemKey{ID: r.ID, Kind: r.Kind, ScanKey: r.ScanKey, ParentID: r.ParentID.String}
	}
	return out, nil
}

// SetItemScanKey gives an existing item a new scan key. The scanner uses it
// when a folder was renamed, so the item (and its user data) survives.
// ErrConflict if another item of the library and kind has that key.
func (w *Writer) SetItemScanKey(ctx context.Context, itemID, scanKey string) error {
	if scanKey == "" {
		return invalid("scan key must not be empty")
	}
	n, err := w.q.SetItemScanKey(ctx, librarydb.SetItemScanKeyParams{ScanKey: scanKey, Now: w.s.nowMs(), ID: itemID})
	if err != nil {
		return dbErr("set scan key", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	w.changed(n)
	return nil
}

// UnprobedFile is a present, attached media file that has no probe yet.
type UnprobedFile struct {
	ID       string
	FolderID string
	RelPath  string
	ItemID   string
	// Size and Mtime (unix ms) are the file as the scan last saw it.
	Size, Mtime int64
}

// UnprobedFiles lists a library's files that need a probe: new or changed
// since the last probe, or last failed for a transient reason (timeout,
// worker busy or unavailable); present on disk and attached to an item.
func (s *Store) UnprobedFiles(ctx context.Context, libraryID string) ([]UnprobedFile, error) {
	return unprobedFiles(ctx, s.q, libraryID)
}

// UnprobedFiles is Store.UnprobedFiles inside the transaction.
func (w *Writer) UnprobedFiles(ctx context.Context, libraryID string) ([]UnprobedFile, error) {
	return unprobedFiles(ctx, w.q, libraryID)
}

func unprobedFiles(ctx context.Context, q *librarydb.Queries, libraryID string) ([]UnprobedFile, error) {
	rows, err := q.ListUnprobedFiles(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("library: list unprobed files: %w", err)
	}
	out := make([]UnprobedFile, len(rows))
	for i, r := range rows {
		out[i] = UnprobedFile{ID: r.ID, FolderID: r.FolderID, RelPath: r.RelPath, ItemID: r.ItemID.String, Size: r.Size, Mtime: r.Mtime}
	}
	return out, nil
}

// FileProbes returns the stored probe JSON of the given media files, by id.
// Files without a probe are absent from the map.
func (s *Store) FileProbes(ctx context.Context, ids []string) (map[string]json.RawMessage, error) {
	return fileProbes(ctx, s.q, ids)
}

// FileProbes is Store.FileProbes inside the transaction.
func (w *Writer) FileProbes(ctx context.Context, ids []string) (map[string]json.RawMessage, error) {
	return fileProbes(ctx, w.q, ids)
}

func fileProbes(ctx context.Context, q *librarydb.Queries, ids []string) (map[string]json.RawMessage, error) {
	out := make(map[string]json.RawMessage, len(ids))
	const chunk = 500
	for len(ids) > 0 {
		n := min(chunk, len(ids))
		rows, err := q.ListFileProbes(ctx, idsJSON(ids[:n]))
		if err != nil {
			return nil, fmt.Errorf("library: list file probes: %w", err)
		}
		for _, r := range rows {
			out[r.ID] = json.RawMessage(r.Probe.String)
		}
		ids = ids[n:]
	}
	return out, nil
}

// LibraryArtwork lists the artwork rows of every item in a library, so the
// scanner can skip images whose source has not changed.
func (s *Store) LibraryArtwork(ctx context.Context, libraryID string) ([]Artwork, error) {
	return libraryArtwork(ctx, s.q, libraryID)
}

// LibraryArtwork is Store.LibraryArtwork inside the transaction.
func (w *Writer) LibraryArtwork(ctx context.Context, libraryID string) ([]Artwork, error) {
	return libraryArtwork(ctx, w.q, libraryID)
}

func libraryArtwork(ctx context.Context, q *librarydb.Queries, libraryID string) ([]Artwork, error) {
	rows, err := q.ListLibraryItemArtwork(ctx, libraryID)
	if err != nil {
		return nil, fmt.Errorf("library: list library artwork: %w", err)
	}
	out := make([]Artwork, len(rows))
	for i, r := range rows {
		out[i] = artworkFromRow(r)
	}
	return out, nil
}
