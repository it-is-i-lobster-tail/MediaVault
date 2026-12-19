package blobs

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs/blobsdb"
)

// SoundQuery picks one library's blobs by kind. Only committed blobs that
// are not marked damaged are ever listed: the edge inventory
// (architecture 8, 18.3) is built from this and nothing else.
type SoundQuery struct {
	LibraryID string
	// Originals are originals and podcast audio; Derived renditions and
	// subtitles; Artwork artwork. Sidecars are never listed.
	Originals, Derived, Artwork bool
	// After is the last id of the previous chunk ("" for the first).
	After string
	Limit int
}

// Sound is one listed blob: its id, kind and the ciphertext's size and
// SHA-384.
type Sound struct {
	ID           string
	Kind         Kind
	CipherSize   int64
	CipherSHA384 []byte
}

// Library is a library the catalog lists from: its id and kind.
type Library struct {
	ID, Kind string
}

func flag(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func jsonList(v []string) string {
	if v == nil {
		v = []string{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// ListSound returns up to q.Limit of the library's blobs after q.After,
// in id order.
func (s *Service) ListSound(ctx context.Context, q SoundQuery) ([]Sound, error) {
	rows, err := s.q.ListSound(ctx, blobsdb.ListSoundParams{
		LibraryID: q.LibraryID, After: q.After, Originals: flag(q.Originals), Derived: flag(q.Derived), Artwork: flag(q.Artwork), Lim: int64(q.Limit),
	})
	if err != nil {
		return nil, fmt.Errorf("blobs: list: %w", err)
	}
	out := make([]Sound, len(rows))
	for i, r := range rows {
		out[i] = Sound{ID: r.ID, Kind: Kind(r.Kind), CipherSize: r.CipherSize, CipherSHA384: r.CipherSha384}
	}
	return out, nil
}

// ListVaultLibraries returns the vault libraries among ids or of one of
// kinds, in id order. Native libraries are never returned: which of their
// blobs may leave the core is decided by their publications (hybrid
// H10.1), which do not exist yet.
func (s *Service) ListVaultLibraries(ctx context.Context, ids, kinds []string) ([]Library, error) {
	rows, err := s.q.ListVaultLibraries(ctx, blobsdb.ListVaultLibrariesParams{Ids: jsonList(ids), Kinds: jsonList(kinds)})
	if err != nil {
		return nil, fmt.Errorf("blobs: list libraries: %w", err)
	}
	out := make([]Library, len(rows))
	for i, r := range rows {
		out[i] = Library{ID: r.ID, Kind: r.Kind}
	}
	return out, nil
}
