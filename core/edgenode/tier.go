// Package edgenode is the edge node's half of the edge: `mediavault
// edge`, the same binary in its own mode, which reads only its own
// settings, enrols with the core and keeps its credential and ticket key
// in edge.json (node.go, state.go, link.go), and the stores it serves
// ciphertext from. The hot cache (hot.go) is a local directory
// evicted by bytes; the cold store (cold.go) is the edge's own bucket,
// filled only by placements. Both hold whole blobs addressed by service
// and blob id, write them only through a Store.Put that checks the
// expected SHA-384 before anything is visible, and count their bytes per
// service in memory, rebuilt from a listing at start: the store is the
// only index.
package edgenode

import (
	"context"
	"crypto/sha512"
	"errors"
	"fmt"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

var (
	// ErrInvalid is a service the edge holds no objects for, or a string
	// that is not a blob id.
	ErrInvalid = errors.New("edgenode: not a service and blob id the edge holds")
	// ErrNoRoom is an object that does not fit the byte limits, even after
	// everything evictable is evicted.
	ErrNoRoom = errors.New("edgenode: no room within the byte limits")
	// ErrBusy is a put or delete of an object another put or delete is
	// working on.
	ErrBusy = errors.New("edgenode: the object is being written or deleted")
	// ErrRemoved is a fill whose object was removed (or purged) while it
	// was being written: it is not kept.
	ErrRemoved = errors.New("edgenode: the object was removed while it was being written")
)

// held are the services whose objects the edge holds; web has none.
var held = []edge.Service{edge.Video, edge.Music, edge.Audiobooks, edge.Podcasts}

// ref names one object: a blob of a service.
type ref struct {
	svc edge.Service
	id  string
}

func newRef(svc edge.Service, id string) (ref, error) {
	for _, s := range held {
		if s == svc && edge.ValidUUID(id) {
			return ref{svc, id}, nil
		}
	}
	return ref{}, ErrInvalid
}

// key is the object's store key: <service>/<blob id>, or with shard
// <service>/<first two characters>/<blob id> so no directory of the hot
// cache holds more than a 256th of a service's files.
func (r ref) key(shard bool) string {
	if shard {
		return string(r.svc) + "/" + r.id[:2] + "/" + r.id
	}
	return string(r.svc) + "/" + r.id
}

// parseKey reads a key written by key; anything else is not the edge's.
func parseKey(k string, shard bool) (ref, bool) {
	parts := strings.Split(k, "/")
	if shard {
		if len(parts) != 3 || len(parts[2]) < 2 || parts[1] != parts[2][:2] {
			return ref{}, false
		}
		parts = []string{parts[0], parts[2]}
	}
	if len(parts) != 2 {
		return ref{}, false
	}
	r, err := newRef(edge.Service(parts[0]), parts[1])
	return r, err == nil
}

// checkPut refuses what a verified put cannot be: an unknown size (the
// limits are checked before a byte is written) or a missing digest.
func checkPut(size int64, sha384 []byte) error {
	if size < 0 {
		return errors.New("edgenode: an object's size must be known before it is written")
	}
	if len(sha384) != sha512.Size384 {
		return errors.New("edgenode: an object is written only against its SHA-384")
	}
	return nil
}

// fits reports whether size more bytes fit beside used under limit. It
// never adds size, so a size near the int64 maximum cannot wrap past the
// check.
func fits(used, size, limit int64) bool { return size <= limit-used }

// listAll calls f for every object of store, page by page.
func listAll(ctx context.Context, store objectstore.Store, f func(objectstore.Entry) error) error {
	after := ""
	for {
		page, next, err := store.List(ctx, "", after, 0)
		if err != nil {
			return fmt.Errorf("edgenode: listing the store: %w", err)
		}
		for _, e := range page {
			if err := f(e); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		after = next
	}
}

// accounts counts a tier's bytes. The caller holds its tier's lock.
type accounts struct {
	sizes    map[ref]int64
	held     map[edge.Service]int64
	reserved map[edge.Service]int64
	// busy are the objects a put or delete is working on, outside the
	// lock. A delete that meets a put marks it dropped instead of
	// waiting, and the put then deletes what it wrote.
	busy map[ref]*op
}

type op struct{ dropped bool }

func newAccounts() accounts {
	return accounts{
		sizes:    map[ref]int64{},
		held:     map[edge.Service]int64{},
		reserved: map[edge.Service]int64{},
		busy:     map[ref]*op{},
	}
}

func (a *accounts) add(r ref, n int64) {
	a.sizes[r] = n
	a.held[r.svc] += n
}

func (a *accounts) remove(r ref) {
	a.held[r.svc] -= a.sizes[r]
	delete(a.sizes, r)
}

// used is a service's bytes, held and reserved by puts in progress.
func (a *accounts) used(svc edge.Service) int64 { return a.held[svc] + a.reserved[svc] }

func (a *accounts) total() int64 {
	var t int64
	for _, s := range held {
		t += a.used(s)
	}
	return t
}

// begin starts a put of r, reserving size bytes until end. The caller
// has checked that r is neither held nor busy.
func (a *accounts) begin(r ref, size int64) *op {
	o := &op{}
	a.busy[r] = o
	a.reserved[r.svc] += size
	return o
}

// end finishes a put begun with size, releasing its reservation. It
// reports whether the put was dropped meanwhile; if not, the caller
// counts what it stored.
func (a *accounts) end(r ref, o *op, size int64) (dropped bool) {
	delete(a.busy, r)
	a.reserved[r.svc] -= size
	return o.dropped
}

// bytes returns the held bytes per service.
func (a *accounts) bytes() map[edge.Service]int64 {
	out := make(map[edge.Service]int64, len(held))
	for _, s := range held {
		out[s] = a.held[s]
	}
	return out
}
