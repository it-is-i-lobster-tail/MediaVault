package edgenode

import (
	"context"
	"io"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// tiers are the edge's two stores: the hot cache and the cold store.
type tiers struct {
	hot   *Hot
	cold  *Cold
	store objectstore.Store
}

// openTiers opens both; the hot cache resumes from the purge counter in
// edge.json.
func openTiers(ctx context.Context, s Settings, store objectstore.Store, purgeSeq int64) (tiers, error) {
	t := tiers{store: store}
	var err error
	if t.cold, err = NewCold(ctx, store); err != nil {
		t.close()
		return tiers{}, err
	}
	if t.hot, err = NewHot(ctx, s.HotDir, s.HotMaxBytes, purgeSeq); err != nil {
		t.close()
		return tiers{}, err
	}
	return t, nil
}

func (t tiers) close() {
	if t.hot != nil {
		t.hot.Close()
	}
	if c, ok := t.store.(io.Closer); ok {
		c.Close()
	}
}
