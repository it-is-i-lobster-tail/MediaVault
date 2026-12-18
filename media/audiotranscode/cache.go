package audiotranscode

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Cache layout below the configured directory:
//
//	objects/<key[0:2]>/<key>.<ext>   published output (read-only)
//	objects/<key[0:2]>/<key>.json    sidecar index record, mtime = last use
//	tmp/                             encodes in progress; wiped at startup
//
// The cache is content addressed (key = KeyFor), safe to delete entirely
// and never part of a backup. An entry is visible only once both files are
// renamed into place; reconciliation removes any half.

// ErrCacheFull means the cap cannot be met without evicting entries in use.
var ErrCacheFull = errors.New("transcode cache full")

// Entry is one published cache object.
type Entry struct {
	Kind         string `json:"kind,omitempty"`
	V            int    `json:"v"`
	Key          string `json:"key"`
	Ext          string `json:"ext"`
	Size         int64  `json:"size"`
	SHA256       string `json:"sha256"`
	MIME         string `json:"mime"`
	Profile      string `json:"profile"`
	SourceDigest string `json:"source_digest"`
	Encoder      string `json:"encoder"`
	CreatedUnix  int64  `json:"created_unix"`

	lastUsed time.Time
	touched  time.Time
	inUse    int
	pins     int
	mtimeNS  int64
}

var validExt = map[string]bool{"opus": true, "m4a": true, "mp4": true, "caf": true, "flac": true}

// DecodeEntry strictly decodes and validates a sidecar record.
func DecodeEntry(b []byte) (Entry, error) {
	var e Entry
	if len(b) > 4096 {
		return e, errors.New("index record too large")
	}
	if err := audiocore.Decode(strings.NewReader(string(b)), &e, 4096); err != nil {
		return e, err
	}
	if _, known := ClassOf(e.Kind); e.Kind != "" && !known || e.V != 1 || !audiocore.HashPattern.MatchString(e.Key) || !audiocore.HashPattern.MatchString(e.SHA256) || !audiocore.HashPattern.MatchString(e.SourceDigest) ||
		!validExt[e.Ext] || e.Size <= 0 || e.Size > 1<<40 || len(e.MIME) > 64 || len(e.Profile) > 16 || len(e.Encoder) > 16 || e.CreatedUnix < 0 {
		return e, errors.New("invalid index record")
	}
	return e, nil
}

// Cache is the LRU-bounded transcode cache.
type Cache struct {
	dir      string
	max      int64
	mu       sync.Mutex
	entries  map[string]*Entry
	total    int64
	usage    map[string]int64
	policies Policies

	Evictions, Reconciled uint64
	now                   func() time.Time
}

// OpenCache creates the layout and reconciles it with the sidecar index:
// temp files, orphaned data, orphaned or invalid records and size mismatches
// are removed; entries over the cap are evicted.
func OpenCache(dir string, max int64) (*Cache, error) {
	c := &Cache{policies: Defaults(), usage: map[string]int64{}, dir: dir, max: max, entries: map[string]*Entry{}, now: time.Now}
	if e := os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	if e := os.RemoveAll(filepath.Join(dir, "tmp")); e != nil {
		return nil, e
	}
	for _, d := range []string{"tmp", "objects"} {
		if e := os.MkdirAll(filepath.Join(dir, d), 0700); e != nil {
			return nil, e
		}
	}
	if e := c.reconcile(); e != nil {
		return nil, e
	}
	c.mu.Lock()
	c.evictLocked(0)
	c.mu.Unlock()
	return c, nil
}

func (c *Cache) reconcile() error {
	objects := filepath.Join(c.dir, "objects")
	shards, e := os.ReadDir(objects)
	if e != nil {
		return e
	}
	for _, sh := range shards {
		p := filepath.Join(objects, sh.Name())
		if !sh.IsDir() || len(sh.Name()) != 2 {
			_ = os.RemoveAll(p)
			c.Reconciled++
			continue
		}
		files, e := os.ReadDir(p)
		if e != nil {
			return e
		}
		data := map[string]string{} // key -> ext
		records := map[string]bool{}
		for _, f := range files {
			name := f.Name()
			base, ext, _ := strings.Cut(name, ".")
			switch {
			case !f.Type().IsRegular() || !audiocore.HashPattern.MatchString(base) || base[:2] != sh.Name():
				_ = os.RemoveAll(filepath.Join(p, name))
				c.Reconciled++
			case ext == "json":
				records[base] = true
			case validExt[ext] && data[base] == "":
				data[base] = ext
			default:
				_ = os.Remove(filepath.Join(p, name))
				c.Reconciled++
			}
		}
		for key := range records {
			meta := filepath.Join(p, key+".json")
			b, e1 := os.ReadFile(meta)
			ent, e2 := DecodeEntry(b)
			ext := data[key]
			st, e3 := os.Stat(filepath.Join(p, key+"."+ext))
			mst, e4 := os.Stat(meta)
			if e1 != nil || e2 != nil || ent.Key != key || ext == "" || ent.Ext != ext || e3 != nil || st.Size() != ent.Size || e4 != nil {
				_ = os.Remove(meta)
				if ext != "" {
					_ = os.Remove(filepath.Join(p, key+"."+ext))
				}
				delete(data, key)
				c.Reconciled++
				continue
			}
			ent.lastUsed, ent.touched, ent.mtimeNS = mst.ModTime(), mst.ModTime(), st.ModTime().UnixNano()
			c.entries[key] = &ent
			c.total += ent.Size
			c.usage[ent.Kind] += ent.Size
			delete(data, key)
		}
		for key, ext := range data { // data without a record was never published
			_ = os.Remove(filepath.Join(p, key+"."+ext))
			c.Reconciled++
		}
	}
	return nil
}

func (c *Cache) shard(key string) string { return filepath.Join(c.dir, "objects", key[:2]) }

// ObjectsDir is the confinement root for serving entries.
func (c *Cache) ObjectsDir() string { return filepath.Join(c.dir, "objects") }

// RelPath is an entry's path below ObjectsDir.
func (e *Entry) RelPath() string { return e.Key[:2] + "/" + e.Key + "." + e.Ext }

// MTimeNS is the published data file's modification time.
func (e *Entry) MTimeNS() int64 { return e.mtimeNS }

// TempPath returns a fresh path in tmp/ for an encode.
func (c *Cache) TempPath(ext string) string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return filepath.Join(c.dir, "tmp", hex.EncodeToString(b[:])+"."+ext)
}

// Peek returns a copy of an entry without marking it used.
func (c *Cache) Peek(key string) (Entry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return Entry{}, false
	}
	return *e, true
}

// Acquire marks an entry used and in use; release must be called when the
// caller stops reading it. In-use entries are never evicted.
func (c *Cache) Acquire(key string) (Entry, func(), bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return Entry{}, nil, false
	}
	e.inUse++
	now := c.now()
	e.lastUsed = now
	if now.Sub(e.touched) > time.Minute {
		e.touched = now
		_ = os.Chtimes(filepath.Join(c.shard(key), key+".json"), now, now)
	}
	var once sync.Once
	return *e, func() {
		once.Do(func() {
			c.mu.Lock()
			e.inUse--
			c.mu.Unlock()
		})
	}, true
}

// Pin prefers keeping an entry (a ready download not yet fetched): pinned
// entries are evicted only after every unpinned one.
func (c *Cache) Pin(key string, on bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		if on {
			e.pins++
		} else if e.pins > 0 {
			e.pins--
		}
		return true
	}
	return false
}

// Remove drops an entry unless it is in use (for example after a failed
// digest check on serve).
func (c *Cache) Remove(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || e.inUse > 0 {
		return false
	}
	c.dropLocked(e)
	return true
}

func (c *Cache) dropLocked(e *Entry) {
	_ = os.Remove(filepath.Join(c.shard(e.Key), e.Key+".json"))
	_ = os.Remove(filepath.Join(c.shard(e.Key), e.Key+"."+e.Ext))
	c.total -= e.Size
	c.usage[e.Kind] -= e.Size
	delete(c.entries, e.Key)
}

// evictLocked frees space until total+need fits the cap: least recently used
// unpinned entries first, then pinned ones, never entries in use. It returns
// whether the space was found.
func (c *Cache) evictLocked(need int64) bool {
	return c.trimLocked("", c.total+need-c.max)
}

func (c *Cache) trimLocked(kind string, excess int64) bool {
	if excess <= 0 {
		return true
	}
	order := make([]*Entry, 0, len(c.entries))
	for _, e := range c.entries {
		if e.inUse == 0 && (kind == "" || e.Kind == kind) {
			order = append(order, e)
		}
	}
	slices.SortFunc(order, func(a, b *Entry) int {
		if (a.pins > 0) != (b.pins > 0) {
			if a.pins > 0 {
				return 1
			}
			return -1
		}
		if c := a.lastUsed.Compare(b.lastUsed); c != 0 {
			return c
		}
		return strings.Compare(a.Key, b.Key)
	})
	for _, e := range order {
		if excess <= 0 {
			break
		}
		excess -= e.Size
		c.dropLocked(e)
		c.Evictions++
	}
	return excess <= 0
}

// Reserve evicts until need more bytes fit under the cap.
func (c *Cache) Reserve(need int64) error { return c.reserve("", need) }

func (c *Cache) reserve(kind string, need int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if need > c.max || !c.fitKindLocked(kind, need) || !c.evictLocked(need) {
		return ErrCacheFull
	}
	return nil
}

// Free evicts at least n bytes if possible (after a disk-full failure).
func (c *Cache) Free(n int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target := max(c.total-n, 0)
	keep := c.max
	c.max = target
	c.evictLocked(0)
	c.max = keep
}

// Stats is the cache summary for the operator console.
type Stats struct {
	Bytes       int64  `json:"bytes"`
	Cap         int64  `json:"cap"`
	Entries     int    `json:"entries"`
	InUse       int    `json:"in_use"`
	Pinned      int    `json:"pinned"`
	PinnedBytes int64  `json:"pinned_bytes"`
	Evictions   uint64 `json:"evictions"`
	Reconciled  uint64 `json:"reconciled"`
	FreeBytes   uint64 `json:"filesystem_free_bytes"`
}

func (c *Cache) Stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Stats{Bytes: c.total, Cap: c.max, Entries: len(c.entries), Evictions: c.Evictions, Reconciled: c.Reconciled}
	if c.dir != "" {
		s.FreeBytes = audiocore.FreeBytes(c.dir)
	}
	for _, e := range c.entries {
		if e.inUse > 0 {
			s.InUse++
		}
		if e.pins > 0 {
			s.Pinned++
			s.PinnedBytes += e.Size
		}
	}
	return s
}

// Publish hashes and fsyncs a finished temp file, makes room under the cap
// and atomically installs it with its sidecar record. The temp file is
// removed on any failure.
func (c *Cache) Publish(tmp string, meta Entry) (Entry, error) {
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	f, e := os.OpenFile(tmp, os.O_RDWR, 0)
	if e != nil {
		return Entry{}, e
	}
	h := sha256.New()
	n, e := io.Copy(h, f)
	if e == nil {
		e = f.Sync()
	}
	if e2 := f.Close(); e == nil {
		e = e2
	}
	if e != nil {
		return Entry{}, e
	}
	if n == 0 {
		return Entry{}, errors.New("empty output")
	}
	if e = os.Chmod(tmp, 0400); e != nil {
		return Entry{}, e
	}
	meta.V, meta.Size, meta.SHA256 = 1, n, hex.EncodeToString(h.Sum(nil))
	if meta.CreatedUnix == 0 {
		meta.CreatedUnix = c.now().Unix()
	}
	b, e := json.Marshal(meta)
	if e != nil {
		return Entry{}, e
	}
	if _, e = DecodeEntry(b); e != nil {
		return Entry{}, e
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, exists := c.entries[meta.Key]; exists {
		return *old, nil // a concurrent identical publish won
	}
	if n > c.max || !c.fitKindLocked(meta.Kind, n) || !c.evictLocked(n) {
		return Entry{}, ErrCacheFull
	}
	shard := c.shard(meta.Key)
	if e = os.MkdirAll(shard, 0700); e != nil {
		return Entry{}, e
	}
	metaTmp := tmp + ".json"
	if e = writeSync(metaTmp, b); e != nil {
		_ = os.Remove(metaTmp)
		return Entry{}, e
	}
	data := filepath.Join(shard, meta.Key+"."+meta.Ext)
	if e = os.Rename(tmp, data); e != nil {
		_ = os.Remove(metaTmp)
		return Entry{}, e
	}
	if e = os.Rename(metaTmp, filepath.Join(shard, meta.Key+".json")); e != nil {
		_ = os.Remove(metaTmp)
		_ = os.Remove(data)
		return Entry{}, e
	}
	syncDir(shard)
	st, e := os.Stat(data)
	if e != nil {
		return Entry{}, e
	}
	ok = true
	now := c.now()
	meta.lastUsed, meta.touched, meta.mtimeNS = now, now, st.ModTime().UnixNano()
	c.entries[meta.Key] = &meta
	c.total += n
	c.usage[meta.Kind] += n
	return meta, nil
}

func writeSync(path string, b []byte) error {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	if e == nil {
		e = f.Sync()
	}
	if e2 := f.Close(); e == nil {
		e = e2
	}
	return e
}

func syncDir(dir string) {
	if d, e := os.Open(dir); e == nil {
		_ = d.Sync()
		d.Close()
	}
}

// KeyFor derives the content address of a representation: the source
// digest, profile, encoder row and its exact arguments, and the encoder
// binary version. Any change to one of them is a different entry.
func KeyFor(sourceDigest string, rep Representation, version string) string {
	h := sha256.New()
	for _, s := range []string{"mediavault-audio-transcode-v1", sourceDigest, rep.Profile, fingerprint(rep), version} {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}
