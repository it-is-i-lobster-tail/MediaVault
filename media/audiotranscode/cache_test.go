package audiotranscode

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func hexOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func put(t *testing.T, c *Cache, name string, size int) Entry {
	return putKind(t, c, name, size, "")
}
func putKind(t *testing.T, c *Cache, name string, size int, kind string) Entry {
	t.Helper()
	tmp := c.TempPath("opus")
	if e := os.WriteFile(tmp, []byte(strings.Repeat("x", size)), 0600); e != nil {
		t.Fatal(e)
	}
	ent, e := c.Publish(tmp, Entry{Kind: kind, Key: hexOf(name), Ext: "opus", MIME: "audio/ogg", Profile: "96", SourceDigest: hexOf("src-" + name), Encoder: "opus"})
	if e != nil {
		t.Fatal(e)
	}
	return ent
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time { c.t = c.t.Add(2 * time.Minute); return c.t }

func newCache(t *testing.T, dir string, max int64) *Cache {
	t.Helper()
	c, e := OpenCache(dir, max)
	if e != nil {
		t.Fatal(e)
	}
	clk := &clock{time.Unix(1_700_000_000, 0)}
	c.now = clk.now
	return c
}

func TestKeyFor(t *testing.T) {
	opus, _ := LookupEncoder("opus-mp4")
	aac, _ := LookupEncoder("aac")
	s := src("mov", "aac", 128, 44100, 2, 0)
	p := Plan(s, Spoken, &opus, nil)
	r64, _ := Find(p, "64")
	r32, _ := Find(p, "32")
	base := KeyFor(s.Digest, r64, "ffmpeg version 7")
	if base != KeyFor(s.Digest, r64, "ffmpeg version 7") || !strings.ContainsAny(base, "0123456789abcdef") || len(base) != 64 {
		t.Fatal("key not stable")
	}
	other := s
	other.Digest = strings.Repeat("b", 64)
	a64, _ := Find(Plan(s, Spoken, &aac, nil), "64")
	mono := s
	mono.Channels = 1
	m64, _ := Find(Plan(mono, Spoken, &opus, nil), "64")
	for name, k := range map[string]string{
		"source":   KeyFor(other.Digest, r64, "ffmpeg version 7"),
		"profile":  KeyFor(s.Digest, r32, "ffmpeg version 7"),
		"version":  KeyFor(s.Digest, r64, "ffmpeg version 8"),
		"encoder":  KeyFor(s.Digest, a64, "ffmpeg version 7"),
		"channels": KeyFor(s.Digest, m64, "ffmpeg version 7"),
	} {
		if k == base {
			t.Errorf("%s does not change the key", name)
		}
	}
}

func TestCacheLRUAndInUse(t *testing.T) {
	c := newCache(t, t.TempDir(), 1000)
	a := put(t, c, "a", 300)
	b := put(t, c, "b", 300)
	put(t, c, "c", 300)
	// Touch a: b is now least recently used.
	_, rel, ok := c.Acquire(a.Key)
	if !ok {
		t.Fatal("missing a")
	}
	rel()
	put(t, c, "d", 300) // evicts b
	if _, ok := c.Peek(b.Key); ok {
		t.Fatal("b should be evicted first")
	}
	if _, ok := c.Peek(a.Key); !ok {
		t.Fatal("recently used a evicted")
	}
	// Hold every entry: a publish that needs space must fail, not evict.
	var rels []func()
	for _, k := range []string{"a", "c", "d"} {
		_, r, ok := c.Acquire(hexOf(k))
		if !ok {
			t.Fatalf("missing %s", k)
		}
		rels = append(rels, r)
	}
	tmp := c.TempPath("opus")
	_ = os.WriteFile(tmp, make([]byte, 300), 0600)
	if _, e := c.Publish(tmp, Entry{Key: hexOf("e"), Ext: "opus", MIME: "m", Profile: "96", SourceDigest: hexOf("s"), Encoder: "opus"}); e != ErrCacheFull {
		t.Fatalf("publish over in-use entries: %v", e)
	}
	if _, e := os.Stat(tmp); !os.IsNotExist(e) {
		t.Fatal("failed publish left its temp file")
	}
	if c.Remove(hexOf("a")) {
		t.Fatal("removed an entry in use")
	}
	for _, r := range rels {
		r()
		r() // release is idempotent
	}
	if st := c.Stats(); st.Bytes != 900 || st.Entries != 3 || st.InUse != 0 || st.Evictions != 1 {
		t.Fatalf("stats %+v", st)
	}
	if e := c.Reserve(2000); e != ErrCacheFull {
		t.Fatal("reserve larger than cap")
	}
}

func TestCachePinnedLast(t *testing.T) {
	c := newCache(t, t.TempDir(), 1000)
	a := put(t, c, "a", 300)
	b := put(t, c, "b", 300)
	put(t, c, "c", 300)
	c.Pin(a.Key, true)
	put(t, c, "d", 300) // a is oldest but pinned: b goes
	if _, ok := c.Peek(b.Key); ok {
		t.Fatal("unpinned b should go before pinned a")
	}
	if _, ok := c.Peek(a.Key); !ok {
		t.Fatal("pinned a evicted early")
	}
	if e := c.Reserve(1000); e != nil { // only possible by evicting the pinned entry too
		t.Fatal(e)
	}
	if _, ok := c.Peek(a.Key); ok {
		t.Fatal("pinned entries are still evictable as a last resort")
	}
}

func TestCacheReconcile(t *testing.T) {
	dir := t.TempDir()
	c := newCache(t, dir, 1<<20)
	good := put(t, c, "good", 100)
	bad := put(t, c, "bad", 100)
	short := put(t, c, "short", 100)
	shard := func(k string) string { return filepath.Join(dir, "objects", k[:2]) }
	// Orphaned data, orphaned record, corrupt record, wrong size, stray files.
	orphanData := hexOf("orphan-data")
	_ = os.MkdirAll(shard(orphanData), 0700)
	_ = os.WriteFile(filepath.Join(shard(orphanData), orphanData+".opus"), []byte("x"), 0600)
	orphanMeta := hexOf("orphan-meta")
	_ = os.MkdirAll(shard(orphanMeta), 0700)
	b, _ := json.Marshal(Entry{V: 1, Key: orphanMeta, Ext: "opus", Size: 1, SHA256: hexOf("z"), SourceDigest: hexOf("y"), MIME: "m", Profile: "96", Encoder: "opus"})
	_ = os.WriteFile(filepath.Join(shard(orphanMeta), orphanMeta+".json"), b, 0600)
	_ = os.WriteFile(filepath.Join(shard(bad.Key), bad.Key+".json"), []byte("{not json"), 0600)
	_ = os.Chmod(filepath.Join(shard(short.Key), short.Key+".opus"), 0600)
	_ = os.Truncate(filepath.Join(shard(short.Key), short.Key+".opus"), 10)
	_ = os.WriteFile(filepath.Join(dir, "objects", "stray"), []byte("x"), 0600)
	_ = os.WriteFile(filepath.Join(shard(good.Key), "notes.txt"), []byte("x"), 0600)
	_ = os.WriteFile(filepath.Join(dir, "tmp", "partial.opus"), []byte("partial"), 0600)

	c2 := newCache(t, dir, 1<<20)
	if st := c2.Stats(); st.Entries != 1 || st.Bytes != 100 {
		t.Fatalf("after reconcile %+v", st)
	}
	if _, ok := c2.Peek(good.Key); !ok {
		t.Fatal("good entry lost")
	}
	if ents, _ := os.ReadDir(filepath.Join(dir, "tmp")); len(ents) != 0 {
		t.Fatal("partial output survived restart")
	}
	var files []string
	_ = filepath.Walk(filepath.Join(dir, "objects"), func(p string, info os.FileInfo, e error) error {
		if e == nil && !info.IsDir() {
			files = append(files, filepath.Base(p))
		}
		return nil
	})
	if len(files) != 2 {
		t.Fatalf("leftover files %v", files)
	}
	// A smaller cap on restart evicts down to it.
	c3 := newCache(t, dir, 50)
	if st := c3.Stats(); st.Entries != 0 || st.Bytes != 0 {
		t.Fatalf("cap not applied on open %+v", st)
	}
	// Losing the whole cache is safe.
	_ = os.RemoveAll(dir)
	if c4 := newCache(t, dir, 100); c4.Stats().Entries != 0 {
		t.Fatal("recreated cache not empty")
	}
}

func TestCacheLRUSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	c := newCache(t, dir, 1000)
	a := put(t, c, "a", 300)
	b := put(t, c, "b", 300)
	put(t, c, "c", 300)
	// Persisted last use: a's record mtime is newest.
	old := time.Unix(1_600_000_000, 0)
	for _, k := range []string{b.Key, hexOf("c")} {
		_ = os.Chtimes(filepath.Join(dir, "objects", k[:2], k+".json"), old, old)
	}
	_ = os.Chtimes(filepath.Join(dir, "objects", hexOf("c")[:2], hexOf("c")+".json"), old.Add(time.Hour), old.Add(time.Hour))
	c2 := newCache(t, dir, 1000)
	put(t, c2, "d", 300)
	if _, ok := c2.Peek(b.Key); ok {
		t.Fatal("least recently used b should go after restart")
	}
	if _, ok := c2.Peek(a.Key); !ok {
		t.Fatal("a lost")
	}
}

func TestDecodeEntry(t *testing.T) {
	good := Entry{V: 1, Key: hexOf("k"), Ext: "m4a", Size: 10, SHA256: hexOf("s"), MIME: "audio/mp4", Profile: "64", SourceDigest: hexOf("d"), Encoder: "aac", CreatedUnix: 1}
	b, _ := json.Marshal(good)
	if _, e := DecodeEntry(b); e != nil {
		t.Fatal(e)
	}
	for name, mut := range map[string]func(*Entry){
		"version": func(e *Entry) { e.V = 2 }, "key": func(e *Entry) { e.Key = "../x" }, "ext": func(e *Entry) { e.Ext = "sh" },
		"size": func(e *Entry) { e.Size = 0 }, "sha": func(e *Entry) { e.SHA256 = "x" }, "source": func(e *Entry) { e.SourceDigest = "" },
	} {
		x := good
		mut(&x)
		b, _ := json.Marshal(x)
		if _, e := DecodeEntry(b); e == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, e := DecodeEntry([]byte(`{"v":1,"extra":1}`)); e == nil {
		t.Error("unknown field accepted")
	}
}

func FuzzDecodeEntry(f *testing.F) {
	b, _ := json.Marshal(Entry{V: 1, Key: hexOf("k"), Ext: "opus", Size: 10, SHA256: hexOf("s"), MIME: "audio/ogg", Profile: "96", SourceDigest: hexOf("d"), Encoder: "opus"})
	f.Add(b)
	f.Add([]byte(`{}`))
	f.Add([]byte(`{"v":1,"key":"` + strings.Repeat("0", 64) + `"}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		e, err := DecodeEntry(b)
		if err != nil {
			return
		}
		if !validExt[e.Ext] || len(e.Key) != 64 || strings.ContainsAny(e.RelPath(), "\\") || strings.Contains(e.RelPath(), "..") || e.Size <= 0 {
			t.Fatalf("accepted unsafe entry %+v", e)
		}
	})
}

func TestCacheMediaPolicies(t *testing.T) {
	dir := t.TempDir()
	c := newCache(t, dir, 10<<20)
	p := Defaults()
	p.SharedMiB = 4
	p.Music.MaxMiB = 1
	p.Audiobook.FileMiB = 1
	c.Configure(p, 10<<20)
	pod := putKind(t, c, "pod", 500, "podcast")
	old := putKind(t, c, "old", 700000, "music")
	song := putKind(t, c, "song", 700000, "music")
	if _, ok := c.Peek(old.Key); ok || c.Usage()["music"] != song.Size || c.Usage()["podcast"] != pod.Size || c.Limit() != 4<<20 {
		t.Fatal(c.Usage())
	}
	if err := c.reserve("audiobook", 2<<20); err != ErrCacheFull {
		t.Fatal(err)
	}
	tmp := c.TempPath("opus")
	if err := os.WriteFile(tmp, make([]byte, (1<<20)+1), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Publish(tmp, Entry{Kind: "audiobook", Key: hexOf("huge"), SourceDigest: hexOf("source"), Ext: "opus"}); err != ErrCacheFull {
		t.Fatal(err)
	}
	c = newCache(t, dir, 10<<20)
	if c.Usage()["music"] != song.Size {
		t.Fatal("lost attribution")
	}
	_, release, ok := c.Acquire(song.Key)
	if !ok {
		t.Fatal("missing song")
	}
	c.Pin(pod.Key, true)
	if c.Clear("all") != 0 {
		t.Fatal("in-use or pinned file removed")
	}
	release()
	if c.Clear("music") != 1 {
		t.Fatal("song not cleared")
	}
	c.Pin(pod.Key, false)
	now := time.Now().Add(8 * 24 * time.Hour)
	c.now = func() time.Time { return now }
	c.Sweep()
	if c.Stats().Entries != 0 {
		t.Fatal("podcast did not expire")
	}
}
