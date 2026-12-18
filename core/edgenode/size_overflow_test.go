package edgenode

import (
	"bytes"
	"context"
	"errors"
	"math"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// A size no limit can hold must be refused, also next to bytes already
// held (the sum must not wrap).
func TestHotAndColdHugeSize(t *testing.T) {
	ctx := context.Background()
	ht := openHot(t, t.TempDir(), policy(1000, nil, edge.Video))
	ids := ht.fill(edge.Video, 10)
	if err := ht.h.SetPins(ctx, []string{ids}); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{math.MaxInt64, math.MaxInt64 - 5, 1 << 62} {
		b, d := blob(4)
		err := ht.h.Fill(ctx, edge.Video, newID(t), bytes.NewReader(b), size, d)
		if !errors.Is(err, ErrNoRoom) {
			t.Errorf("hot fill of size %d next to a pin: %v", size, err)
		}
	}
	if u := ht.h.Bytes()[edge.Video]; u != 10 {
		t.Errorf("bytes after refused fills: %d", u)
	}
	c, _, _ := newCold(t, 1000)
	b, d := blob(10)
	if err := c.Put(ctx, edge.Video, newID(t), bytes.NewReader(b), 10, d); err != nil {
		t.Fatal(err)
	}
	for _, size := range []int64{math.MaxInt64, math.MaxInt64 - 5} {
		err := c.Put(ctx, edge.Video, newID(t), bytes.NewReader(b), size, d)
		if !errors.Is(err, ErrNoRoom) {
			t.Errorf("cold put of size %d next to held bytes: %v", size, err)
		}
	}
}
