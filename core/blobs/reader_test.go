package blobs

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// memStore is an in-memory store that counts GETs and HEADs and lets a
// test replace an object's bytes.
type memStore struct {
	mu    sync.Mutex
	objs  map[string][]byte
	gets  atomic.Int64
	heads atomic.Int64
}

func newMem() *memStore { return &memStore{objs: map[string][]byte{}} }

func (m *memStore) Put(_ context.Context, key string, r io.Reader, _ int64, _ []byte) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	m.set(key, b)
	return nil
}

func (m *memStore) set(key string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.objs[key] = b
}

func (m *memStore) bytes(key string) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	return bytes.Clone(m.objs[key])
}

func (m *memStore) Get(_ context.Context, key string, off, n int64) (io.ReadCloser, error) {
	m.gets.Add(1)
	b := m.bytes(key)
	if b == nil {
		return nil, objectstore.ErrNotFound
	}
	if off < 0 || off >= int64(len(b)) || n == 0 || n < -1 {
		return nil, objectstore.ErrInvalidRange
	}
	end := int64(len(b))
	if n != -1 {
		end = min(end, off+n)
	}
	return io.NopCloser(bytes.NewReader(b[off:end])), nil
}

func (m *memStore) Head(_ context.Context, key string) (int64, error) {
	m.heads.Add(1)
	b := m.bytes(key)
	if b == nil {
		return 0, objectstore.ErrNotFound
	}
	return int64(len(b)), nil
}

func (m *memStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.objs, key)
	return nil
}

func (m *memStore) List(context.Context, string, string, int) ([]objectstore.Entry, string, error) {
	return nil, "", errors.New("not listed")
}

// published publishes p through s and commits it.
func (f *fixture) published(t *testing.T, s *Service, lib string, p []byte) Blob {
	t.Helper()
	ctx := context.Background()
	b, err := s.Publish(ctx, req(lib, p))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return s.Commit(ctx, tx, b.ID, lib) }); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestReaderServeContentRanges(t *testing.T) {
	f := setup(t)
	lib := f.library(t)
	p := plain(t, 5*vault.ChunkSize+777)
	b := f.published(t, f.s, lib, p)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		br, err := f.s.Open(r.Context(), b.ID)
		if err != nil {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		defer br.Close()
		w.Header().Set("ETag", ETag(b.ID))
		http.ServeContent(w, r, "", time.Time{}, br)
	}))
	defer srv.Close()

	L := len(p)
	c := vault.ChunkSize
	for _, tc := range []struct {
		rng  string
		want [][2]int // [start, end) pieces
	}{
		{"", [][2]int{{0, L}}},
		{"bytes=0-0", [][2]int{{0, 1}}},
		{fmt.Sprintf("bytes=%d-%d", L-1, L-1), [][2]int{{L - 1, L}}},
		{"bytes=-500", [][2]int{{L - 500, L}}},
		{fmt.Sprintf("bytes=%d-%d", c-10, 3*c+9), [][2]int{{c - 10, 3*c + 10}}},
		{fmt.Sprintf("bytes=0-9,%d-%d", 4*c-5, 4*c+20), [][2]int{{0, 10}, {4*c - 5, 4*c + 21}}},
	} {
		rq, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
		if tc.rng != "" {
			rq.Header.Set("Range", tc.rng)
		}
		resp, err := http.DefaultClient.Do(rq)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.Header.Get("ETag") != ETag(b.ID) {
			t.Errorf("%q: ETag %q", tc.rng, resp.Header.Get("ETag"))
		}
		var got [][]byte
		mt, params, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		switch {
		case tc.rng == "" && resp.StatusCode == http.StatusOK:
			got = [][]byte{body}
		case resp.StatusCode != http.StatusPartialContent:
			t.Fatalf("%q: status %d", tc.rng, resp.StatusCode)
		case mt == "multipart/byteranges":
			mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
			for {
				part, err := mr.NextPart()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				pb, _ := io.ReadAll(part)
				got = append(got, pb)
			}
		default:
			got = [][]byte{body}
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%q: %d pieces, want %d", tc.rng, len(got), len(tc.want))
		}
		for i, w := range tc.want {
			if !bytes.Equal(got[i], p[w[0]:w[1]]) {
				t.Errorf("%q: piece %d differs (%d bytes)", tc.rng, i, len(got[i]))
			}
		}
	}
}

// readAllOf opens the blob and reads it to the end; it returns what was
// released and the first error.
func readAllOf(s *Service, id string) ([]byte, error) {
	r, err := s.Open(context.Background(), id)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func TestReaderCorruptionFailsDamaged(t *testing.T) {
	const chunks = 4
	sealed := int64(vault.ChunkSize + vault.TagSize)
	chunkAt := func(i int64) int64 { return vault.PreambleSize + i*sealed }
	for name, tc := range map[string]struct {
		change  func(obj, other []byte) []byte
		maxGood int // plaintext bytes before the bad chunk
	}{
		"flipped byte": {func(obj, _ []byte) []byte { obj[chunkAt(2)+100] ^= 1; return obj }, 2 * vault.ChunkSize},
		"swapped chunks": {func(obj, _ []byte) []byte {
			a := bytes.Clone(obj[chunkAt(1):chunkAt(2)])
			copy(obj[chunkAt(1):], obj[chunkAt(2):chunkAt(3)])
			copy(obj[chunkAt(2):], a)
			return obj
		}, vault.ChunkSize},
		"truncated":     {func(obj, _ []byte) []byte { return obj[:len(obj)-10] }, 0},
		"another blob":  {func(_, other []byte) []byte { return other }, 0},
		"flipped first": {func(obj, _ []byte) []byte { obj[chunkAt(0)] ^= 0x80; return obj }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			mem := newMem()
			s := f.with(mem)
			lib := f.library(t)
			p := plain(t, chunks*vault.ChunkSize)
			b := f.published(t, s, lib, p)
			o := f.published(t, s, lib, plain(t, len(p)))
			mem.set(Key(b.ID), tc.change(mem.bytes(Key(b.ID)), mem.bytes(Key(o.ID))))

			got, err := readAllOf(s, b.ID)
			if !errors.Is(err, ErrDamaged) {
				t.Fatalf("read error %v, want ErrDamaged", err)
			}
			if len(got) > tc.maxGood || !bytes.Equal(got, p[:len(got)]) {
				t.Fatalf("released %d bytes, at most %d authenticated ones allowed", len(got), tc.maxGood)
			}
			row, err := s.Get(context.Background(), b.ID)
			if err != nil || row.DamagedAt == 0 {
				t.Fatalf("damaged_at not set: %+v %v", row, err)
			}
			gets, heads := mem.gets.Load(), mem.heads.Load()
			if _, err := s.Open(context.Background(), b.ID); !errors.Is(err, ErrDamaged) {
				t.Fatalf("second open: %v", err)
			}
			if _, _, err := s.OpenCipher(context.Background(), b.ID, 0, -1); !errors.Is(err, ErrDamaged) {
				t.Fatalf("cipher open of a damaged blob: %v", err)
			}
			if mem.gets.Load() != gets || mem.heads.Load() != heads {
				t.Fatal("opening a damaged blob read the store")
			}
		})
	}
}

func TestReaderReadyAt(t *testing.T) {
	f := setup(t)
	mem := newMem()
	s := f.with(mem)
	lib := f.library(t)
	p := plain(t, 3*vault.ChunkSize)
	b := f.published(t, s, lib, p)
	obj := mem.bytes(Key(b.ID))
	obj[vault.PreambleSize+2*(vault.ChunkSize+vault.TagSize)+7] ^= 1 // chunk 2
	mem.set(Key(b.ID), obj)

	r, err := s.Open(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err := r.ReadyAt(vault.ChunkSize + 5); err != nil {
		t.Fatalf("a sound chunk: %v", err)
	}
	if _, err := r.Seek(vault.ChunkSize+5, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 10)
	if _, err := io.ReadFull(r, buf); err != nil || !bytes.Equal(buf, p[vault.ChunkSize+5:vault.ChunkSize+15]) {
		t.Fatalf("read after ReadyAt: %v", err)
	}
	if err := r.ReadyAt(2*vault.ChunkSize + 1); !errors.Is(err, ErrDamaged) {
		t.Fatalf("a damaged chunk: %v", err)
	}
	if _, err := r.Read(buf); !errors.Is(err, ErrDamaged) {
		t.Fatalf("the error is not sticky: %v", err)
	}
}

// TestReaderGetCount: a sequential read issues one GET per 4 MiB of
// plaintext. 64 MiB here (1/16 of 1 GiB): 16 GETs for 1024 chunks, plus
// the header's own.
func TestReaderGetCount(t *testing.T) {
	if testing.Short() {
		t.Skip("64 MiB")
	}
	f := setup(t)
	mem := newMem()
	s := f.with(mem)
	lib := f.library(t)
	p := plain(t, 64<<20)
	b := f.published(t, s, lib, p)
	mem.gets.Store(0)
	r, err := s.Open(context.Background(), b.ID)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	out.Grow(len(p))
	if _, err := io.Copy(&out, struct{ io.Reader }{r}); err != nil {
		t.Fatal(err)
	}
	r.Close()
	if !bytes.Equal(out.Bytes(), p) {
		t.Fatal("plaintext differs")
	}
	if n := mem.gets.Load(); n != 17 {
		t.Fatalf("%d GETs, want 17 (header and 16 spans)", n)
	}
}

func TestReaderStates(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	lib := f.library(t)
	p := plain(t, vault.ChunkSize+3)

	if _, err := f.s.Open(ctx, db.NewID()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing row: %v", err)
	}

	st, err := f.s.Publish(ctx, req(lib, p))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Open(ctx, st.ID); !errors.Is(err, ErrState) {
		t.Fatalf("staging blob: %v", err)
	}
	if _, _, err := f.s.OpenCipher(ctx, st.ID, 0, -1); !errors.Is(err, ErrState) {
		t.Fatalf("staging blob, ciphertext: %v", err)
	}

	b := f.published(t, f.s, lib, p)
	if err := db.Tx(ctx, f.d, func(tx *sql.Tx) error { return f.s.Retire(ctx, tx, b.ID, time.Hour) }); err != nil {
		t.Fatal(err)
	}
	got, err := readAllOf(f.s, b.ID)
	if err != nil || !bytes.Equal(got, p) {
		t.Fatalf("retired, not swept: %v", err)
	}
	body, size, err := f.s.OpenCipher(ctx, b.ID, 10, 100)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(body)
	body.Close()
	if size != b.CipherSize || !bytes.Equal(raw, f.object(t, b.ID)[10:110]) {
		t.Fatal("OpenCipher is not the stored object's range")
	}

	e := f.published(t, f.s, lib, nil)
	if got, err := readAllOf(f.s, e.ID); err != nil || len(got) != 0 {
		t.Fatalf("empty blob: %d bytes, %v", len(got), err)
	}

	r, err := f.s.Open(ctx, b.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Read(make([]byte, 1)); err == nil || err == io.EOF {
		t.Fatalf("read after Close: %v", err)
	}
	if ETag(b.ID) != `"`+b.ID+`"` || !strings.HasPrefix(ETag(b.ID), `"`) {
		t.Fatal("ETag is not a strong tag")
	}
}
