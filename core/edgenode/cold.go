package edgenode

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// Cold is the edge's cold store: placed blobs in the edge's own bucket,
// keyed <service>/<blob id>, within the policy's cold.max_bytes. Nothing
// is evicted: the inventory sync puts and deletes. The Store is built
// from the edge's own cold settings only, never the core's.
type Cold struct {
	store objectstore.Store

	mu  sync.Mutex
	acc accounts
	max int64 // 0 until the policy is set: nothing is put
}

// NewCold counts what store holds. Keys that are not the edge's are left
// alone and not counted: if the store was pointed at a bucket that is not
// the edge's own, deleting them could destroy someone else's objects.
func NewCold(ctx context.Context, store objectstore.Store) (*Cold, error) {
	c := &Cold{store: store, acc: newAccounts()}
	err := listAll(ctx, store, func(e objectstore.Entry) error {
		if r, ok := parseKey(e.Key, false); ok {
			c.acc.add(r, e.Size)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return c, nil
}

// SetPolicy applies the policy's cold limit. Shrinking it removes
// nothing; it refuses puts until the inventory sync has deleted enough.
func (c *Cold) SetPolicy(p edge.Policy) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.max = p.Cold.MaxBytes
}

// Put stores a blob of size bytes read from r, which must have the
// SHA-384 sha384. One that would exceed cold.max_bytes is ErrNoRoom
// before a byte is read; a mismatch is objectstore.ErrDigestMismatch and
// leaves no object. A blob already held is not written again.
func (c *Cold) Put(ctx context.Context, svc edge.Service, id string, r io.Reader, size int64, sha384 []byte) error {
	ref, err := newRef(svc, id)
	if err != nil {
		return err
	}
	if err := checkPut(size, sha384); err != nil {
		return err
	}
	c.mu.Lock()
	if _, ok := c.acc.sizes[ref]; ok {
		c.mu.Unlock()
		return nil
	}
	if c.acc.busy[ref] != nil {
		c.mu.Unlock()
		return ErrBusy
	}
	if !fits(c.acc.total(), size, c.max) {
		c.mu.Unlock()
		return ErrNoRoom
	}
	o := c.acc.begin(ref, size)
	c.mu.Unlock()

	err = c.store.Put(ctx, ref.key(false), r, size, sha384)

	c.mu.Lock()
	dropped := c.acc.end(ref, o, size)
	if err == nil && !dropped {
		c.acc.add(ref, size)
	}
	if err != nil || !dropped {
		c.mu.Unlock()
		return err
	}
	// Deleted while it was written: delete what was written, keeping the
	// key busy so no new put races the delete.
	c.acc.busy[ref] = o
	c.mu.Unlock()
	derr := c.store.Delete(context.WithoutCancel(ctx), ref.key(false))
	c.mu.Lock()
	delete(c.acc.busy, ref)
	c.mu.Unlock()
	return errors.Join(ErrRemoved, derr)
}

// Get reads n bytes of a blob from off (n == -1: to the end), as
// objectstore.Store.Get does.
func (c *Cold) Get(ctx context.Context, svc edge.Service, id string, off, n int64) (io.ReadCloser, error) {
	ref, err := newRef(svc, id)
	if err != nil {
		return nil, err
	}
	return c.store.Get(ctx, ref.key(false), off, n)
}

// Delete removes a blob, and drops a put of it in progress. A blob not
// held is not an error.
func (c *Cold) Delete(ctx context.Context, svc edge.Service, id string) error {
	ref, err := newRef(svc, id)
	if err != nil {
		return err
	}
	c.mu.Lock()
	if o := c.acc.busy[ref]; o != nil {
		o.dropped = true
		c.mu.Unlock()
		return nil
	}
	size, ok := c.acc.sizes[ref]
	c.acc.remove(ref)
	o := &op{}
	c.acc.busy[ref] = o
	c.mu.Unlock()

	err = c.store.Delete(ctx, ref.key(false))

	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.acc.busy, ref)
	if err != nil {
		if ok {
			// Still there as far as anyone knows: keep counting it.
			c.acc.add(ref, size)
		}
		return fmt.Errorf("edgenode: deleting a cold blob: %w", err)
	}
	return nil
}

// Bytes returns the bytes held per service.
func (c *Cold) Bytes() map[edge.Service]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.acc.bytes()
}

// held, has and fits are Hot's, for the inventory sync.
func (c *Cold) held() []ref {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]ref, 0, len(c.acc.sizes))
	for r := range c.acc.sizes {
		out = append(out, r)
	}
	return out
}

func (c *Cold) has(r ref) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.acc.sizes[r]
	return ok
}

func (c *Cold) fits(size int64) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return fits(c.acc.total(), size, c.max)
}
