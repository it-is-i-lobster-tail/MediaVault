package blobs

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs/blobsdb"
)

// SoundQuery picks blobs by library and kind. Only committed blobs that
// are not marked damaged, in vault libraries, are ever listed: the edge
// inventory (architecture 8, 18.3) is built from this and nothing else.
type SoundQuery struct {
	// Originals are libraries whose originals (podcast audio included)
	// are wanted; Derived those whose renditions and subtitles are.
	Originals, Derived []string
	// Artwork are libraries whose artwork is wanted; ArtworkKinds library
	// kinds every library of which has its artwork wanted.
	Artwork, ArtworkKinds []string
	// After is the last id of the previous page ("" for the first).
	After string
	Limit int
}

// Sound is one listed blob: its id, library and the ciphertext's size and
// SHA-384.
type Sound struct {
	ID           string
	LibraryID    string
	Kind         Kind
	LibraryKind  string
	CipherSize   int64
	CipherSHA384 []byte
}

// ListSound returns up to q.Limit blobs after q.After, in id order.
func (s *Service) ListSound(ctx context.Context, q SoundQuery) ([]Sound, error) {
	list := func(v []string) string {
		if v == nil {
			v = []string{}
		}
		b, _ := json.Marshal(v)
		return string(b)
	}
	rows, err := s.q.ListSound(ctx, blobsdb.ListSoundParams{
		After: q.After, Originals: list(q.Originals), Derived: list(q.Derived),
		Artwork: list(q.Artwork), ArtworkKinds: list(q.ArtworkKinds), Lim: int64(q.Limit),
	})
	if err != nil {
		return nil, fmt.Errorf("blobs: list: %w", err)
	}
	out := make([]Sound, len(rows))
	for i, r := range rows {
		out[i] = Sound{ID: r.ID, LibraryID: r.LibraryID, Kind: Kind(r.Kind), LibraryKind: r.LibraryKind, CipherSize: r.CipherSize, CipherSHA384: r.CipherSha384}
	}
	return out, nil
}
