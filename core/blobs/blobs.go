// Package blobs is the catalog of encrypted objects: one immutable row per
// object in the store, and Publish, the one way an object gets there.
// Publish never commits on a guess (architecture 18.8): the staging row is
// committed before the first byte is stored, any doubt leaves it staging
// for the sweep, and a retry is a new blob with a new id, key and salt.
// Only core/objectstore does I/O; a source is always an io.Reader.
package blobs

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/subtle"
	"database/sql"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs/blobsdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/librarykeys"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// Kind is what an object is; it is bound into the object's ciphertext.
type Kind string

// The kinds of blob.
const (
	Original  Kind = "original"
	Artwork   Kind = "artwork"
	Subtitle  Kind = "subtitle"
	Sidecar   Kind = "sidecar"
	Podcast   Kind = "podcast"
	Rendition Kind = "rendition"
)

func (k Kind) valid() bool {
	switch k {
	case Original, Artwork, Subtitle, Sidecar, Podcast, Rendition:
		return true
	}
	return false
}

// The states of a blob.
const (
	Staging   = "staging"
	Committed = "committed"
	Retired   = "retired"
)

// DefaultStagingTTL is how long a staging row lives without a renewal.
const DefaultStagingTTL = time.Hour

var (
	// ErrNotFound is an id with no row.
	ErrNotFound = errors.New("blobs: no such blob")
	// ErrState is a Commit or Retire that found no row in the state it
	// changes: unknown, of another library, already committed or retired.
	ErrState = errors.New("blobs: the blob is not in a state this change applies to")
	// ErrSize is a source whose length is not the size it was published with.
	ErrSize = errors.New("blobs: the source's length is not its stated size")
	// ErrDigest is a source whose SHA-384 is not the expected digest.
	ErrDigest = errors.New("blobs: the source's SHA-384 is not the expected digest")
	// errNotStaging ends a publish whose row left staging (the sweep
	// retired it) while it was still writing.
	errNotStaging = errors.New("blobs: the staging row expired during the publish")
)

// Blob is a catalog row. Times are unix milliseconds, 0 when unset.
type Blob struct {
	ID            string
	LibraryID     string
	Kind          Kind
	State         string
	PlainSize     int64
	PlainSHA384   []byte // nil while staging
	CipherSize    int64
	CipherSHA384  []byte // nil while staging
	KEKGeneration uint32
	WrappedDEK    []byte // the "MVWK v1" wrap under the library's KEK
	CreatedAt     int64
	ExpiresAt     int64 // 0 once committed
	DamagedAt     int64
}

// Key is the blob's object key in the store.
func Key(id string) string { return "b/" + id[:2] + "/" + id }

// Service publishes blobs and keeps their rows.
type Service struct {
	d     *sql.DB
	q     *blobsdb.Queries
	keys  *librarykeys.Keys
	store objectstore.Store
	log   *slog.Logger

	mu      sync.Mutex
	holders []*holder
}

// holder is a registered holder and whether a call of it is still
// running.
type holder struct {
	f    func(ctx context.Context, id string) bool
	busy atomic.Bool
}

// New returns the catalog over the database, the library keys and the
// object store, logging to log (nil: nowhere).
func New(d *sql.DB, keys *librarykeys.Keys, store objectstore.Store, log *slog.Logger) *Service {
	if log == nil {
		log = logging.Discard()
	}
	return &Service{d: d, q: blobsdb.New(d), keys: keys, store: store, log: log}
}

// PublishRequest is one object to publish.
type PublishRequest struct {
	LibraryID string
	Kind      Kind
	// Size is the plaintext's exact length.
	Size int64
	// ExpectedDigest, when not nil, is the SHA-384 the plaintext must have.
	ExpectedDigest []byte
	Reader         io.Reader
	// StagingTTL is how long the staging row outlives its last renewal;
	// 0 is DefaultStagingTTL. It is renewed every third of it while the
	// publish writes.
	StagingTTL time.Duration
}

// Publish encrypts the reader's bytes into a new object of the library
// and returns its row, still staging: the caller commits it with Commit
// in the transaction that points its own row at the blob. Any failure
// (source, size, digest, store, a store outcome not known) leaves the row
// staging for the sweep; a retry is a new Publish, which draws a new id,
// DEK and salt.
func (s *Service) Publish(ctx context.Context, req PublishRequest) (Blob, error) {
	if !req.Kind.valid() {
		return Blob{}, fmt.Errorf("blobs: unknown kind %q", req.Kind)
	}
	if req.Reader == nil {
		return Blob{}, errors.New("blobs: no source")
	}
	if req.ExpectedDigest != nil && len(req.ExpectedDigest) != sha512.Size384 {
		return Blob{}, errors.New("blobs: the expected digest is not a SHA-384")
	}
	cipherSize, err := vault.CiphertextSize(req.Size)
	if err != nil {
		return Blob{}, err
	}
	ttl := req.StagingTTL
	if ttl <= 0 {
		ttl = DefaultStagingTTL
	}
	rawLib, err := librarykeys.RawID(req.LibraryID)
	if err != nil {
		return Blob{}, err
	}
	kek, gen, err := s.keys.Current(ctx, req.LibraryID)
	if err != nil {
		return Blob{}, err
	}
	id := db.NewID()
	// NewWriter draws the DEK and the salt, wraps the DEK and writes the
	// preamble at once; the sink holds those 128 bytes until the row is in.
	out := &cipherSink{h: sha512.New384()}
	vw, kb, err := vault.NewWriter(out, kek, rawLib, gen, vault.Context{BlobID: id, Kind: string(req.Kind)})
	kek.Zero()
	if err != nil {
		return Blob{}, fmt.Errorf("blobs: start object: %w", err)
	}
	defer vw.Close() // zeroes the writer's DEK whatever happens

	now := time.Now()
	err = db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		return s.q.WithTx(tx).InsertStaging(ctx, blobsdb.InsertStagingParams{
			ID:            id,
			LibraryID:     req.LibraryID,
			Kind:          string(req.Kind),
			PlainSize:     req.Size,
			CipherSize:    cipherSize,
			KekGeneration: int64(gen),
			WrappedDek:    kb.WrappedDEK[:],
			CreatedAt:     now.UnixMilli(),
			ExpiresAt:     sql.NullInt64{Int64: now.Add(ttl).UnixMilli(), Valid: true},
		})
	})
	if err != nil {
		return Blob{}, fmt.Errorf("blobs: insert staging row: %w", err)
	}

	putCtx, cancel := context.WithCancelCause(ctx)
	var renewing sync.WaitGroup
	renewing.Go(func() { s.renew(putCtx, cancel, id, ttl) })
	defer func() { // no renewal outlives Publish
		cancel(nil)
		renewing.Wait()
	}()

	plainSum, cipherSum, err := s.put(putCtx, id, req, vw, out, cipherSize)
	if err != nil {
		if c := context.Cause(putCtx); errors.Is(c, errNotStaging) {
			err = errors.Join(c, err)
		}
		return Blob{}, err
	}
	cancel(nil)
	renewing.Wait()

	err = db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		n, err := s.q.WithTx(tx).SetSums(ctx, blobsdb.SetSumsParams{PlainSha384: plainSum, CipherSha384: cipherSum, ID: id})
		if err == nil && n != 1 {
			err = errNotStaging
		}
		return err
	})
	if err != nil {
		return Blob{}, fmt.Errorf("blobs: record digests: %w", err)
	}
	return s.Get(ctx, id)
}

// put streams source -> plaintext SHA-384 -> vault writer -> ciphertext
// SHA-384 -> store, then checks the stored size. The ciphertext's digest
// is known only at its end; the store checks a Put's digest once every
// byte is read (objectstore.Store), so the slice it was given is filled in
// before the pipe ends. A store that changed a byte then fails the Put.
func (s *Service) put(ctx context.Context, id string, req PublishRequest, vw *vault.Writer, out *cipherSink, cipherSize int64) (plainSum, cipherSum []byte, err error) {
	cipherSum = make([]byte, sha512.Size384)
	plainSum = make([]byte, sha512.Size384)
	pr, pw := io.Pipe()
	held := bytes.NewReader(out.held.Bytes())
	out.w = pw
	produced := make(chan error, 1)
	go func() {
		err := encrypt(req, vw, out, cipherSize, plainSum, cipherSum)
		if err != nil {
			pw.CloseWithError(err)
		} else {
			pw.Close()
		}
		produced <- err
	}()
	putErr := s.store.Put(ctx, Key(id), io.MultiReader(held, pr), cipherSize, cipherSum)
	pr.CloseWithError(errors.New("blobs: the store stopped reading"))
	if err := <-produced; err != nil {
		return nil, nil, err
	}
	if putErr != nil {
		return nil, nil, fmt.Errorf("blobs: store object: %w", putErr)
	}
	size, err := s.store.Head(ctx, Key(id))
	if err != nil {
		return nil, nil, fmt.Errorf("blobs: check stored object: %w", err)
	}
	if size != cipherSize {
		return nil, nil, fmt.Errorf("blobs: the store holds %d bytes, not %d", size, cipherSize)
	}
	return plainSum, cipherSum, nil
}

// encrypt reads the source to its end and seals it. It fills the sums
// only when the source had its size and digest.
func encrypt(req PublishRequest, vw *vault.Writer, out *cipherSink, cipherSize int64, plainSum, cipherSum []byte) error {
	ph := sha512.New384()
	src := io.TeeReader(io.LimitReader(req.Reader, req.Size+1), ph)
	n, err := io.Copy(onlyWriter{vw}, src)
	if err != nil {
		return fmt.Errorf("blobs: encrypt source: %w", err)
	}
	if n != req.Size {
		return ErrSize
	}
	if err := vw.Close(); err != nil {
		return fmt.Errorf("blobs: encrypt source: %w", err)
	}
	sum := ph.Sum(nil)
	if req.ExpectedDigest != nil && subtle.ConstantTimeCompare(sum, req.ExpectedDigest) != 1 {
		return ErrDigest
	}
	if out.n != cipherSize {
		return fmt.Errorf("blobs: sealed %d bytes, not %d", out.n, cipherSize)
	}
	copy(plainSum, sum)
	copy(cipherSum, out.h.Sum(nil))
	return nil
}

// onlyWriter hides any ReadFrom, so io.Copy goes through Write.
type onlyWriter struct{ io.Writer }

// cipherSink counts and hashes the ciphertext. Until w is set it holds
// what it is given (the preamble NewWriter writes at once).
type cipherSink struct {
	held bytes.Buffer
	w    io.Writer
	h    hash.Hash
	n    int64
}

func (c *cipherSink) Write(p []byte) (int, error) {
	c.h.Write(p)
	c.n += int64(len(p))
	if c.w == nil {
		return c.held.Write(p)
	}
	return c.w.Write(p)
}

// renew moves the staging row's expiry forward every third of ttl until
// ctx ends. A row no longer staging (the sweep retired it) cancels the
// publish; a failed renewal is tried again at the next tick.
func (s *Service) renew(ctx context.Context, cancel context.CancelCauseFunc, id string, ttl time.Duration) {
	t := time.NewTicker(ttl / 3)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		var n int64
		err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
			var err error
			n, err = s.q.WithTx(tx).RenewStaging(ctx, blobsdb.RenewStagingParams{
				ExpiresAt: sql.NullInt64{Int64: time.Now().Add(ttl).UnixMilli(), Valid: true},
				ID:        id,
			})
			return err
		})
		if err == nil && n == 0 {
			cancel(errNotStaging)
			return
		}
	}
}

// Commit makes a published blob committed inside the caller's
// transaction, the one that points the caller's row at it. It changes a
// staging row of that library with its digests recorded, and nothing
// else: anything else is ErrState.
func (s *Service) Commit(ctx context.Context, tx *sql.Tx, id, libraryID string) error {
	n, err := s.q.WithTx(tx).Commit(ctx, blobsdb.CommitParams{ID: id, LibraryID: libraryID})
	if err != nil {
		return fmt.Errorf("blobs: commit: %w", err)
	}
	if n != 1 {
		return ErrState
	}
	return nil
}

// Retire marks a staging or committed blob retired; the sweep removes it
// once grace has passed and nothing holds it.
func (s *Service) Retire(ctx context.Context, tx *sql.Tx, id string, grace time.Duration) error {
	n, err := s.q.WithTx(tx).Retire(ctx, blobsdb.RetireParams{
		ExpiresAt: sql.NullInt64{Int64: time.Now().Add(grace).UnixMilli(), Valid: true},
		ID:        id,
	})
	if err != nil {
		return fmt.Errorf("blobs: retire: %w", err)
	}
	if n != 1 {
		return ErrState
	}
	return nil
}

// RetireLibrary retires every staging and committed blob of the library
// inside the caller's transaction, the one that deletes the library. A
// publish still writing ends at its next renewal; the sweep removes the
// objects once grace has passed and nothing holds them.
func (s *Service) RetireLibrary(ctx context.Context, tx *sql.Tx, libraryID string, grace time.Duration) error {
	_, err := s.q.WithTx(tx).RetireLibrary(ctx, blobsdb.RetireLibraryParams{
		ExpiresAt: sql.NullInt64{Int64: time.Now().Add(grace).UnixMilli(), Valid: true},
		LibraryID: libraryID,
	})
	if err != nil {
		return fmt.Errorf("blobs: retire library: %w", err)
	}
	return nil
}

// Get returns the blob's row.
func (s *Service) Get(ctx context.Context, id string) (Blob, error) {
	r, err := s.q.GetBlob(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Blob{}, ErrNotFound
	}
	if err != nil {
		return Blob{}, fmt.Errorf("blobs: read: %w", err)
	}
	if r.KekGeneration < 1 || r.KekGeneration > 1<<32-1 {
		return Blob{}, errors.New("blobs: generation out of range")
	}
	return Blob{
		ID:            r.ID,
		LibraryID:     r.LibraryID,
		Kind:          Kind(r.Kind),
		State:         r.State,
		PlainSize:     r.PlainSize,
		PlainSHA384:   r.PlainSha384,
		CipherSize:    r.CipherSize,
		CipherSHA384:  r.CipherSha384,
		KEKGeneration: uint32(r.KekGeneration),
		WrappedDEK:    r.WrappedDek,
		CreatedAt:     r.CreatedAt,
		ExpiresAt:     r.ExpiresAt.Int64,
		DamagedAt:     r.DamagedAt.Int64,
	}, nil
}

// MarkDamaged records that a chunk of the blob failed authentication on
// one of the core's own reads (architecture 18.3). The first time stays.
func (s *Service) MarkDamaged(ctx context.Context, id string) error {
	var n int64
	err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		var err error
		n, err = s.q.WithTx(tx).SetDamaged(ctx, blobsdb.SetDamagedParams{
			DamagedAt: sql.NullInt64{Int64: time.Now().UnixMilli(), Valid: true},
			ID:        id,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("blobs: mark damaged: %w", err)
	}
	if n != 1 {
		return ErrNotFound
	}
	s.log.WarnContext(ctx, "blob damaged", "blob", id)
	return nil
}

// Hold records that holder (a reader, a download, a replica transfer)
// reads the blob until the given time; holding again moves the time. Only
// a committed blob can be held: anything else is ErrState. A retired blob
// gains no hold, new or moved, so the holds the sweep reads before it
// deletes an object are final; holds taken before the retire still count.
func (s *Service) Hold(ctx context.Context, id, holder string, until time.Time) error {
	var n int64
	err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		var err error
		n, err = s.q.WithTx(tx).UpsertHold(ctx, blobsdb.UpsertHoldParams{BlobID: id, Holder: holder, Until: until.UnixMilli()})
		return err
	})
	if err != nil {
		return fmt.Errorf("blobs: hold: %w", err)
	}
	if n != 1 {
		return ErrState
	}
	return nil
}

// Release ends holder's hold; one that is gone is not an error.
func (s *Service) Release(ctx context.Context, id, holder string) error {
	err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		return s.q.WithTx(tx).DeleteHold(ctx, blobsdb.DeleteHoldParams{BlobID: id, Holder: holder})
	})
	if err != nil {
		return fmt.Errorf("blobs: release: %w", err)
	}
	return nil
}

// RegisterHold adds a holder the sweep asks about every retired blob it
// would delete (live play sessions, download grants): one that answers
// true keeps the blob until a later pass. It must not write to the
// database. Its context ends after holdTimeout; a holder that has not
// answered by then, or panics, counts as holding, and so does every blob
// asked about while that call still runs: a blob is never deleted on a
// holder's failure.
func (s *Service) RegisterHold(f func(ctx context.Context, id string) bool) {
	s.mu.Lock()
	s.holders = append(s.holders, &holder{f: f})
	s.mu.Unlock()
}

// Held reports whether anything holds the blob now, a hold row or a
// registered holder: the sweep leaves a held blob's object in place.
func (s *Service) Held(ctx context.Context, id string) (bool, error) {
	return s.held(ctx, id, time.Now())
}

func (s *Service) held(ctx context.Context, id string, now time.Time) (bool, error) {
	n, err := s.q.CountHolds(ctx, blobsdb.CountHoldsParams{BlobID: id, Until: now.UnixMilli()})
	if err != nil {
		return false, fmt.Errorf("blobs: read holds: %w", err)
	}
	if n > 0 {
		return true, nil
	}
	s.mu.Lock()
	holders := s.holders
	s.mu.Unlock()
	for _, h := range holders {
		if h.ask(ctx, id) {
			return true, nil
		}
	}
	return false, nil
}

// holdTimeout bounds one holder's answer.
var holdTimeout = 5 * time.Second

// ask runs the holder in its own goroutine, so one that ignores its
// context costs the pass holdTimeout once, not the pass itself. While an
// earlier call is still running every blob counts as held without a new
// call, which bounds a stuck holder to one goroutine.
func (h *holder) ask(ctx context.Context, id string) bool {
	if !h.busy.CompareAndSwap(false, true) {
		return true
	}
	ctx, cancel := context.WithTimeout(ctx, holdTimeout)
	defer cancel()
	answer := make(chan bool, 1)
	go func() {
		held := true
		defer func() {
			_ = recover() // a panicking holder holds
			h.busy.Store(false)
			answer <- held
		}()
		held = h.f(ctx, id)
	}()
	select {
	case held := <-answer:
		return held
	case <-ctx.Done():
		return true
	}
}

// String returns "[redacted]": a Service reaches the library keys.
func (*Service) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (*Service) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb.
func (*Service) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }
