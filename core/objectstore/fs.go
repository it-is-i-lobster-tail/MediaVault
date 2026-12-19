package objectstore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"
)

// tmpDir holds Puts in progress. Its name starts with '.', which no key
// segment may, so it is never listed and never collides with a key.
const tmpDir = ".tmp"

// FS is a Store in a directory: one file per key, every access through
// os.Root so no key or link can reach outside it. Directories are 0700 and
// files 0600 whatever the umask. One process owns a directory: opening it
// discards the Puts another left unfinished.
type FS struct {
	root  *os.Root
	ready *readiness
}

var _ Store = (*FS)(nil)

// NewFS opens dir as a store, creating it if needed. It sets dir to 0700
// even when it already exists: modes are set explicitly, whatever the
// umask or whoever made the directory, so dir should be the store's own.
func NewFS(dir string) (*FS, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("objectstore: creating the store directory: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("objectstore: %w", err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("objectstore: %w", err)
	}
	// A Put cut short by a crash leaves its temporary file; nothing else
	// would ever remove it.
	if err := root.RemoveAll(tmpDir); err != nil {
		root.Close()
		return nil, fmt.Errorf("objectstore: clearing unfinished writes: %w", err)
	}
	if err := mkdir(root, tmpDir); err != nil {
		root.Close()
		return nil, err
	}
	return &FS{root: root, ready: &readiness{}}, nil
}

// Close releases the directory.
func (f *FS) Close() error { return f.root.Close() }

func mkdir(root *os.Root, name string) error {
	err := root.Mkdir(name, 0o700)
	if errors.Is(err, fs.ErrExist) {
		return nil
	}
	if err == nil {
		err = root.Chmod(name, 0o700)
	}
	if err != nil {
		return fmt.Errorf("objectstore: creating a directory: %w", err)
	}
	return nil
}

// keyConflict is a Put of "a/b" while "a" is an object, or of "a" while
// "a/b" is (see Store).
func keyConflict(key string) error {
	return fmt.Errorf("%w: %s and another key cannot both be objects (one is the other's directory)", ErrInvalidKey, key)
}

// object returns key's file information when key names a regular file
// reached only through real directories. A symbolic link anywhere on the
// way, even one pointing inside the root, is not an object: List skips
// links, so Get, Head and Delete do too.
func (f *FS) object(key string) (fs.FileInfo, error) {
	for i := 0; i < len(key); i++ {
		if key[i] != '/' {
			continue
		}
		st, err := f.root.Lstat(key[:i])
		if notFound(err) || (err == nil && !st.IsDir()) {
			return nil, fmt.Errorf("objectstore: %s: %w", key, ErrNotFound)
		}
		if err != nil {
			return nil, fmt.Errorf("objectstore: %w", err)
		}
	}
	st, err := f.root.Lstat(key)
	if notFound(err) || (err == nil && !st.Mode().IsRegular()) {
		return nil, fmt.Errorf("objectstore: %s: %w", key, ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("objectstore: %w", err)
	}
	return st, nil
}

func notFound(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// Put writes to a temporary file inside the root, syncs it and renames it
// over key, so a reader sees the old object or the whole new one, and a
// failed Put leaves nothing.
func (f *FS) Put(ctx context.Context, key string, r io.Reader, size int64, sha384 []byte) (err error) {
	if !validKey(key) {
		return ErrInvalidKey
	}
	if size < -1 {
		return errors.New("objectstore: size must be -1 (unknown) or at least 0")
	}
	// FS never loses a write it made, so it hashes only to check the
	// caller's digest.
	var dig *digester
	if sha384 != nil {
		if r, dig, err = newDigester(r, sha384); err != nil {
			return err
		}
	}
	tmp := tmpDir + "/" + rand.Text()
	file, err := f.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	defer func() {
		if err != nil {
			file.Close()
			f.root.Remove(tmp)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	src := &ctxReader{ctx: ctx, r: r}
	if size >= 0 {
		n, err := io.Copy(file, io.LimitReader(src, size))
		if err != nil {
			return fmt.Errorf("objectstore: writing %s: %w", key, err)
		}
		if n < size {
			return fmt.Errorf("objectstore: reader ended after %d of %d bytes: %w", n, size, io.ErrUnexpectedEOF)
		}
		if _, _, err := readPart(src, nil, 0, true); err != nil {
			return err
		}
	} else if _, err := io.Copy(file, src); err != nil {
		return fmt.Errorf("objectstore: writing %s: %w", key, err)
	}
	if dig != nil {
		if err := dig.check(); err != nil {
			return err
		}
	}
	if err := file.Sync(); err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	dir := path.Dir(key)
	if dir != "." {
		segs := strings.Split(dir, "/")
		for i := range segs {
			p := strings.Join(segs[:i+1], "/")
			if err := mkdir(f.root, p); err != nil {
				return err
			}
			if st, err := f.root.Lstat(p); err != nil || !st.IsDir() {
				return keyConflict(key)
			}
		}
	}
	if st, err := f.root.Lstat(key); err == nil && st.IsDir() {
		return keyConflict(key)
	}
	if err := f.root.Rename(tmp, key); err != nil {
		return fmt.Errorf("objectstore: storing %s: %w", key, err)
	}
	// The rename is durable only once its directory is synced.
	d, err := f.root.Open(dir)
	if err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	return nil
}

// ctxReader ends a copy when its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Get opens key and returns the asked range of it.
func (f *FS) Get(ctx context.Context, key string, off, n int64) (io.ReadCloser, error) {
	if !validKey(key) {
		return nil, ErrInvalidKey
	}
	if err := checkRange(off, n); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	file, st, err := f.open(key)
	if err != nil {
		return nil, err
	}
	size := st.Size()
	if (off != 0 || n != -1) && off >= size {
		file.Close()
		return nil, ErrInvalidRange
	}
	length := size - off
	if n > 0 && n < length {
		length = n
	}
	if _, err := file.Seek(off, io.SeekStart); err != nil {
		file.Close()
		return nil, fmt.Errorf("objectstore: %w", err)
	}
	return &fileRange{Reader: io.LimitReader(file, length), f: file}, nil
}

// open opens key's file, checking it is the object that object()
// accepts. A concurrent Put renames a new file over the key at any time,
// so the check and the open may see different files; it tries again
// until both agree.
func (f *FS) open(key string) (*os.File, fs.FileInfo, error) {
	for range 8 {
		want, err := f.object(key)
		if err != nil {
			return nil, nil, err
		}
		file, err := f.root.Open(key)
		if notFound(err) {
			return nil, nil, fmt.Errorf("objectstore: %s: %w", key, ErrNotFound)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("objectstore: %w", err)
		}
		st, err := file.Stat()
		if err != nil {
			file.Close()
			return nil, nil, fmt.Errorf("objectstore: %w", err)
		}
		if os.SameFile(want, st) {
			return file, st, nil
		}
		file.Close()
	}
	return nil, nil, fmt.Errorf("objectstore: %s keeps changing", key)
}

type fileRange struct {
	io.Reader
	f *os.File
}

func (r *fileRange) Close() error { return r.f.Close() }

// Head returns key's size.
func (f *FS) Head(ctx context.Context, key string) (int64, error) {
	if !validKey(key) {
		return 0, ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	st, err := f.object(key)
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

// Delete removes key's file. The directories above it stay: they are few
// (keys share short prefixes) and removing one could race a Put into it.
func (f *FS) Delete(ctx context.Context, key string) error {
	if !validKey(key) {
		return ErrInvalidKey
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := f.object(key); errors.Is(err, ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if err := f.root.Remove(key); err != nil && !notFound(err) {
		return fmt.Errorf("objectstore: %w", err)
	}
	return nil
}

// List walks the tree in key order, entering only the directories that
// can hold keys under prefix and after after.
func (f *FS) List(ctx context.Context, prefix, after string, limit int) ([]Entry, string, error) {
	limit, err := checkList(prefix, after, limit)
	if err != nil {
		return nil, "", err
	}
	w := lister{f: f, ctx: ctx, prefix: prefix, after: after, limit: limit}
	if err := w.walk(""); err != nil {
		return nil, "", err
	}
	next := ""
	if w.more {
		next = w.out[len(w.out)-1].Key
	}
	return w.out, next, nil
}

type lister struct {
	f             *FS
	ctx           context.Context
	prefix, after string
	limit         int
	out           []Entry
	more          bool
}

// walk lists the directory dir ("" or a path ending in '/').
func (w *lister) walk(dir string) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	name := strings.TrimSuffix(dir, "/")
	if name == "" {
		name = "."
	}
	d, err := w.f.root.Open(name)
	if notFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	ents, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return fmt.Errorf("objectstore: %w", err)
	}
	type item struct {
		key string // a directory's ends in '/'
		ent fs.DirEntry
	}
	var items []item
	for _, e := range ents {
		n := e.Name()
		if strings.Contains(n, "/") || !validKey(n) {
			continue
		}
		switch {
		case e.IsDir():
			items = append(items, item{dir + n + "/", e})
		case e.Type().IsRegular():
			items = append(items, item{dir + n, e})
		}
	}
	// A directory sorts as its name plus '/', which is where its keys sort
	// among its siblings ("a-b" < "a/c" because '-' < '/').
	slices.SortFunc(items, func(a, b item) int { return strings.Compare(a.key, b.key) })
	for _, it := range items {
		if it.ent.IsDir() {
			if !strings.HasPrefix(it.key, w.prefix) && !strings.HasPrefix(w.prefix, it.key) {
				continue
			}
			if w.after != "" && it.key < w.after && !strings.HasPrefix(w.after, it.key) {
				continue
			}
			if err := w.walk(it.key); err != nil || w.more {
				return err
			}
			continue
		}
		if !strings.HasPrefix(it.key, w.prefix) || it.key <= w.after {
			continue
		}
		if len(w.out) == w.limit {
			w.more = true
			return nil
		}
		info, err := it.ent.Info()
		if notFound(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("objectstore: %w", err)
		}
		w.out = append(w.out, Entry{Key: it.key, Size: info.Size(), Modified: info.ModTime()})
	}
	return nil
}
