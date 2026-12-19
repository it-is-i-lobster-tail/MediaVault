package edgenode

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// touchEvery bounds how often a read rewrites a file's mtime, the only
// record of recency that survives a restart.
const touchEvery = time.Minute

// Hot is the edge's hot cache: blobs in a local directory, least
// recently used evicted first, within byte limits. Pinned blobs (hot
// placements) are never evicted. The directory is an objectstore.FS, so a
// fill is visible only once complete and verified, and a fill cut short
// by a crash is discarded when the cache opens.
type Hot struct {
	store *objectstore.FS
	// root reads and bumps mtimes; the FS adapter keeps none of its own.
	root    *os.Root
	ceiling int64
	now     func() time.Time

	mu      sync.Mutex
	acc     accounts
	entries map[ref]*hotEntry
	// lru holds each service's unpinned entries, most recent at the front.
	lru   map[edge.Service]*list.List
	loose map[edge.Service]int64 // bytes in lru
	tick  uint64
	pins  map[string]bool
	// global, limits and shares are set by the policy; until then they
	// are 0 and nothing is filled.
	global   int64
	limits   map[edge.Service]int64
	shares   map[edge.Service]int64
	purgeSeq int64
	// stray are blobs whose delete failed after the accounts dropped
	// them: still on disk, counted nowhere. A purge deletes them again
	// and succeeds only once none is left.
	stray map[ref]bool
}

type hotEntry struct {
	r       ref
	size    int64
	tick    uint64
	touched time.Time
	el      *list.Element // nil while pinned
}

// NewHot opens the hot cache in dir. ceiling is the local limit
// (MEDIAVAULT_EDGE_HOT_MAX_BYTES), which caps the policy's; purgeSeq is
// the last purge counter the edge applied, so a policy with another one
// purges. The blobs found are ordered by mtime.
//
// A directory holding anything the cache did not write is refused, and
// nothing in it is changed: the setting may point at someone's files.
// Fills cut short by a crash are the FS store's to discard.
func NewHot(ctx context.Context, dir string, ceiling, purgeSeq int64) (*Hot, error) {
	if ceiling < 0 {
		return nil, errors.New("edgenode: the hot cache's limit must not be negative")
	}
	var found []*hotEntry
	if root, err := os.OpenRoot(dir); err == nil {
		var foreign int
		found, foreign, err = scanHot(ctx, root)
		root.Close()
		if err != nil {
			return nil, err
		}
		if foreign > 0 {
			return nil, fmt.Errorf("edgenode: MEDIAVAULT_EDGE_HOT_DIR holds %d entries that are not the hot cache's; it must be a directory of its own", foreign)
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("edgenode: opening MEDIAVAULT_EDGE_HOT_DIR: %w", pathless(err))
	}
	store, err := objectstore.NewFS(dir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		store.Close()
		return nil, fmt.Errorf("edgenode: %w", err)
	}
	h := &Hot{
		store: store, root: root, ceiling: ceiling, now: time.Now,
		acc: newAccounts(), entries: map[ref]*hotEntry{},
		lru: map[edge.Service]*list.List{}, loose: map[edge.Service]int64{},
		pins: map[string]bool{}, limits: map[edge.Service]int64{}, shares: map[edge.Service]int64{},
		purgeSeq: purgeSeq, stray: map[ref]bool{},
	}
	for _, s := range held {
		h.lru[s] = list.New()
	}
	slices.SortStableFunc(found, func(a, b *hotEntry) int { return a.touched.Compare(b.touched) })
	for _, e := range found {
		h.insert(e)
	}
	return h, nil
}

// fsTmp is the FS store's directory of writes in progress.
const fsTmp = ".tmp"

// scanHot walks the hot directory without following links and returns
// the cache's blobs and how many other entries it met: anything but the
// FS store's own directory, service directories, two-character shard
// directories and regular files named by their keys. Links, dotfiles and
// names outside the store's key rule count as other entries.
func scanHot(ctx context.Context, root *os.Root) (found []*hotEntry, foreign int, err error) {
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		parts := strings.Split(p, "/")
		switch {
		case p == fsTmp && d.IsDir():
			return fs.SkipDir
		case d.IsDir() && len(parts) == 1 && slices.Contains(held, edge.Service(p)):
			return nil
		case d.IsDir() && len(parts) == 2 && isShard(parts[1]):
			return nil
		case d.Type().IsRegular() && len(parts) == 3:
			if r, ok := parseKey(p, true); ok {
				st, err := d.Info()
				if err != nil {
					return err
				}
				found = append(found, &hotEntry{r: r, size: st.Size(), touched: st.ModTime()})
				return nil
			}
		}
		foreign++
		if d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return nil, 0, fmt.Errorf("edgenode: reading MEDIAVAULT_EDGE_HOT_DIR: %w", pathless(err))
	}
	return found, foreign, nil
}

func isShard(s string) bool {
	return len(s) == 2 && strings.Trim(s, "0123456789abcdef") == ""
}

// pathless drops the file name from a path error: names in the hot
// directory may be someone else's.
func pathless(err error) error {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	return err
}

// Close releases the directory.
func (h *Hot) Close() error {
	return errors.Join(h.store.Close(), h.root.Close())
}

// insert adds a new entry as the most recent.
func (h *Hot) insert(e *hotEntry) {
	h.tick++
	e.tick = h.tick
	h.entries[e.r] = e
	h.acc.add(e.r, e.size)
	h.link(e)
}

// link puts an unpinned entry at the front of its service's list.
func (h *Hot) link(e *hotEntry) {
	if h.pins[e.r.id] {
		return
	}
	if e.el == nil {
		e.el = h.lru[e.r.svc].PushFront(e)
		h.loose[e.r.svc] += e.size
		return
	}
	h.lru[e.r.svc].MoveToFront(e.el)
}

func (h *Hot) unlink(e *hotEntry) {
	if e.el != nil {
		h.lru[e.r.svc].Remove(e.el)
		h.loose[e.r.svc] -= e.size
		e.el = nil
	}
}

// drop deletes an entry and its file. The lock is held: deletes in a
// local directory are short, and a fill of the same blob cannot start in
// between.
func (h *Hot) drop(ctx context.Context, e *hotEntry) error {
	h.unlink(e)
	delete(h.entries, e.r)
	h.acc.remove(e.r)
	// A cancelled caller must not leave a file the accounts have dropped.
	if err := h.store.Delete(context.WithoutCancel(ctx), e.r.key(true)); err != nil {
		h.stray[e.r] = true
		return err
	}
	return nil
}

// SetPolicy applies the policy's limits and purge counter, evicting what
// no longer fits. A service not in serve mode holds nothing unpinned.
func (h *Hot) SetPolicy(ctx context.Context, p edge.Policy) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.global = min(p.Hot.MaxBytes, h.ceiling)
	var uncapped int64
	for _, s := range held {
		if sp := p.Service(s); sp.Mode == edge.ModeServe && sp.HotMaxBytes == 0 {
			uncapped++
		}
	}
	for _, s := range held {
		sp := p.Service(s)
		h.limits[s], h.shares[s] = 0, 0
		switch {
		case sp.Mode != edge.ModeServe:
		case sp.HotMaxBytes > 0:
			h.limits[s] = min(sp.HotMaxBytes, h.global)
			h.shares[s] = h.limits[s]
		default:
			// A service without its own limit may use the whole cache; its
			// fair share, which decides whose blobs a fill evicts first
			// (see victim), is the whole limit split evenly among the
			// services without one.
			h.limits[s] = h.global
			h.shares[s] = h.global / max(uncapped, 1)
		}
	}
	var errs []error
	// Any change of the counter purges, a lower one too: an admin's PUT
	// may set it back, and that must never silence a later purge.
	if p.PurgeSeq != h.purgeSeq {
		// A purge that did not finish stays due: the same policy
		// applied again purges again.
		if err := h.purge(ctx); err != nil {
			errs = append(errs, err)
		} else {
			h.purgeSeq = p.PurgeSeq
		}
	}
	errs = append(errs, h.enforce(ctx))
	return errors.Join(errs...)
}

// PurgeSeq is the last purge counter applied, for the edge's state file.
func (h *Hot) PurgeSeq() int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.purgeSeq
}

// purge drops every unpinned object, fills in progress included, and
// deletes the strays of earlier failed deletes.
func (h *Hot) purge(ctx context.Context) error {
	var errs []error
	for r := range h.stray {
		if h.entries[r] != nil || h.acc.busy[r] != nil {
			delete(h.stray, r) // filled again since: its entry or fill decides
			continue
		}
		if err := h.store.Delete(context.WithoutCancel(ctx), r.key(true)); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(h.stray, r)
	}
	for _, s := range held {
		for el := h.lru[s].Back(); el != nil; el = h.lru[s].Back() {
			errs = append(errs, h.drop(ctx, el.Value.(*hotEntry)))
		}
	}
	for r, o := range h.acc.busy {
		if !h.pins[r.id] {
			o.dropped = true
		}
	}
	return errors.Join(errs...)
}

// SetPins replaces the set of pinned blob ids (the hot placements).
// Unpinned objects count as just used; then the limits are enforced.
func (h *Hot) SetPins(ctx context.Context, ids []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pins = make(map[string]bool, len(ids))
	for _, id := range ids {
		h.pins[id] = true
	}
	for _, e := range h.entries {
		if h.pins[e.r.id] {
			h.unlink(e)
		} else if e.el == nil {
			h.link(e)
		}
	}
	return h.enforce(ctx)
}

// oldest is a service's least recently used unpinned entry.
func (h *Hot) oldest(s edge.Service) *hotEntry {
	if el := h.lru[s].Back(); el != nil {
		return el.Value.(*hotEntry)
	}
	return nil
}

// victim picks what to evict to make room for extra more bytes of svc
// ("" for none): svc's own oldest entry while svc is over its share, else
// the oldest entry among services over their share, else the oldest
// entry of any service.
func (h *Hot) victim(svc edge.Service, extra int64) *hotEntry {
	over := func(s edge.Service) bool {
		n := int64(0)
		if s == svc {
			n = extra
		}
		return !fits(h.acc.used(s), n, h.shares[s])
	}
	if svc != "" && over(svc) {
		if e := h.oldest(svc); e != nil {
			return e
		}
	}
	pick := func(cond func(edge.Service) bool) *hotEntry {
		var best *hotEntry
		for _, s := range held {
			if e := h.oldest(s); e != nil && cond(s) && (best == nil || e.tick < best.tick) {
				best = e
			}
		}
		return best
	}
	if e := pick(over); e != nil {
		return e
	}
	return pick(func(edge.Service) bool { return true })
}

// enforce evicts until every service and the whole cache are within
// their limits, or only pinned objects are left.
func (h *Hot) enforce(ctx context.Context) error {
	var errs []error
	for _, s := range held {
		for h.acc.used(s) > h.limits[s] {
			e := h.oldest(s)
			if e == nil {
				break
			}
			errs = append(errs, h.drop(ctx, e))
		}
	}
	for h.acc.total() > h.global {
		e := h.victim("", 0)
		if e == nil {
			break
		}
		errs = append(errs, h.drop(ctx, e))
	}
	return errors.Join(errs...)
}

// Fill stores a blob of size bytes read from r, which must have the
// SHA-384 sha384, evicting what it needs room from. An object already
// held is only marked used. The object is visible only once complete and
// verified; a mismatch is objectstore.ErrDigestMismatch and leaves
// nothing. A fill whose evictions fail stores nothing; once the object
// is stored, an error can only be a failed eviction.
func (h *Hot) Fill(ctx context.Context, svc edge.Service, id string, r io.Reader, size int64, sha384 []byte) error {
	ref, err := newRef(svc, id)
	if err != nil {
		return err
	}
	if err := checkPut(size, sha384); err != nil {
		return err
	}
	h.mu.Lock()
	if e := h.entries[ref]; e != nil {
		h.used(e)
		h.mu.Unlock()
		return nil
	}
	if h.acc.busy[ref] != nil {
		h.mu.Unlock()
		return ErrBusy
	}
	// Room is checked against what could be evicted before anything is.
	if !h.room(svc, size) {
		h.mu.Unlock()
		return ErrNoRoom
	}
	var errs []error
	for !fits(h.acc.used(svc), size, h.limits[svc]) {
		errs = append(errs, h.drop(ctx, h.oldest(svc)))
	}
	for !fits(h.acc.total(), size, h.global) {
		errs = append(errs, h.drop(ctx, h.victim(svc, size)))
	}
	if err := errors.Join(errs...); err != nil {
		h.mu.Unlock()
		return err
	}
	o := h.acc.begin(ref, size)
	h.mu.Unlock()

	err = h.store.Put(ctx, ref.key(true), r, size, sha384)

	h.mu.Lock()
	defer h.mu.Unlock()
	dropped := h.acc.end(ref, o, size)
	if err == nil && dropped {
		derr := h.store.Delete(context.WithoutCancel(ctx), ref.key(true))
		if derr != nil {
			h.stray[ref] = true
		}
		err = errors.Join(ErrRemoved, derr)
	}
	if err != nil {
		return err
	}
	h.insert(&hotEntry{r: ref, size: size, touched: h.now()})
	// The policy may have shrunk while the fill ran.
	return h.enforce(ctx)
}

// room reports whether size more bytes of svc fit once everything
// evictable is evicted. The caller holds h.mu.
func (h *Hot) room(svc edge.Service, size int64) bool {
	return fits(h.acc.used(svc)-h.loose[svc], size, h.limits[svc]) && fits(h.acc.total()-h.looseTotal(), size, h.global)
}

func (h *Hot) looseTotal() int64 {
	var t int64
	for _, s := range held {
		t += h.loose[s]
	}
	return t
}

// used marks an entry as just used; it reports whether its file's mtime
// is due for a bump.
func (h *Hot) used(e *hotEntry) bool {
	h.tick++
	e.tick = h.tick
	if e.el != nil {
		h.lru[e.r.svc].MoveToFront(e.el)
	}
	if now := h.now(); now.Sub(e.touched) >= touchEvery {
		e.touched = now
		return true
	}
	return false
}

// Open reads n bytes of a held blob from off (n == -1: to the end), as
// objectstore.Store.Get does, and marks it used. A blob not held is
// objectstore.ErrNotFound.
func (h *Hot) Open(ctx context.Context, svc edge.Service, id string, off, n int64) (io.ReadCloser, error) {
	ref, err := newRef(svc, id)
	if err != nil {
		return nil, err
	}
	h.mu.Lock()
	e := h.entries[ref]
	if e == nil {
		h.mu.Unlock()
		return nil, fmt.Errorf("edgenode: %w", objectstore.ErrNotFound)
	}
	bump, at := h.used(e), e.touched
	h.mu.Unlock()
	if bump {
		// Best effort: a missed bump only makes the blob look older after
		// a restart.
		_ = h.root.Chtimes(ref.key(true), at, at)
	}
	rc, err := h.store.Get(ctx, ref.key(true), off, n)
	if errors.Is(err, objectstore.ErrNotFound) {
		// Gone from under the cache (evicted meanwhile, or removed by
		// hand): forget it.
		h.mu.Lock()
		if h.entries[ref] == e {
			h.unlink(e)
			delete(h.entries, ref)
			h.acc.remove(ref)
		}
		h.mu.Unlock()
	}
	return rc, err
}

// Remove deletes a blob, pinned or not, and drops a fill of it in
// progress. A blob not held is not an error.
func (h *Hot) Remove(ctx context.Context, svc edge.Service, id string) error {
	ref, err := newRef(svc, id)
	if err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if o := h.acc.busy[ref]; o != nil {
		o.dropped = true
	}
	if e := h.entries[ref]; e != nil {
		return h.drop(ctx, e)
	}
	return nil
}

// Bytes returns the bytes held per service.
func (h *Hot) Bytes() map[edge.Service]int64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.acc.bytes()
}

// held lists the blobs the cache holds; fits says whether a fill of size
// bytes of r could be stored. Both are for the inventory sync, which
// decides before it fetches a byte.
func (h *Hot) held() []ref {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ref, 0, len(h.entries))
	for r := range h.entries {
		out = append(out, r)
	}
	return out
}

func (h *Hot) has(r ref) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.entries[r] != nil
}

func (h *Hot) fits(r ref, size int64) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.room(r.svc, size)
}
