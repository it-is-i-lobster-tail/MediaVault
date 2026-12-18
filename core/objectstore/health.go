package objectstore

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// ReadyKey is the object Ready looks for. Check writes it and nothing
// deletes it, so its absence means the store lost objects (a wiped or
// replaced bucket or directory), not only that it is slow.
const ReadyKey = "health/ready"

const (
	readyTTL     = 2 * time.Second
	readyTimeout = 2 * time.Second
	// abortUploadsDays drops multipart uploads a crash left behind.
	abortUploadsDays = 1
)

// Backend is a Store that can say whether it serves: FS and S3.
type Backend interface {
	Store
	// Ready reports whether the store answers now: one Head of ReadyKey,
	// remembered for two seconds so a probe hit often costs one request.
	Ready(ctx context.Context) error
}

var (
	_ Backend = (*FS)(nil)
	_ Backend = (*S3)(nil)
)

// readiness caches the last answer of a readiness probe.
type readiness struct {
	mu  sync.Mutex
	at  time.Time
	err error
}

// probe answers from the cache or runs head. The lock is held across
// head so that probes arriving together send one request.
func (r *readiness) probe(ctx context.Context, head func(context.Context, string) (int64, error)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.at.IsZero() && time.Since(r.at) < readyTTL {
		return r.err
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	_, err := head(ctx, ReadyKey)
	if err != nil {
		err = fmt.Errorf("objectstore: not ready: %w", err)
	}
	r.at, r.err = time.Now(), err
	return err
}

// Ready reports whether the directory still holds ReadyKey.
func (f *FS) Ready(ctx context.Context) error { return f.ready.probe(ctx, f.Head) }

// Ready reports whether the bucket answers and still holds ReadyKey.
func (s *S3) Ready(ctx context.Context) error { return s.ready.probe(ctx, s.Head) }

// SetAbortIncompleteUploads sets the bucket's lifecycle rule that drops
// multipart uploads left unfinished for a day (see
// Client.SetAbortIncompleteUploads: it replaces any other rule).
func (s *S3) SetAbortIncompleteUploads(ctx context.Context) error {
	return s.c.SetAbortIncompleteUploads(ctx, s.bucket, abortUploadsDays)
}

// Check is the start-up check: it puts a canary object under health/,
// reads it back, deletes it, then writes ReadyKey. A store that fails
// any step cannot hold MediaVault's objects.
func Check(ctx context.Context, s Store) error {
	var rnd [16]byte
	_, _ = rand.Read(rnd[:])
	key := "health/canary-" + hex.EncodeToString(rnd[:])
	body := []byte("mediavault store check " + key + "\n")
	if err := s.Put(ctx, key, bytes.NewReader(body), int64(len(body)), nil); err != nil {
		return fmt.Errorf("put a canary object: %w", err)
	}
	rc, err := s.Get(ctx, key, 0, -1)
	if err != nil {
		return fmt.Errorf("read the canary object: %w", err)
	}
	got, err := io.ReadAll(io.LimitReader(rc, int64(len(body))+1))
	rc.Close()
	if err != nil {
		return fmt.Errorf("read the canary object: %w", err)
	}
	if !bytes.Equal(got, body) {
		return errors.New("the canary object read back differs from what was written")
	}
	if err := s.Delete(ctx, key); err != nil {
		return fmt.Errorf("delete the canary object: %w", err)
	}
	if _, err := s.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		return fmt.Errorf("the canary object is still there after its delete: %w", err)
	}
	ready := []byte("mediavault\n")
	if err := s.Put(ctx, ReadyKey, bytes.NewReader(ready), int64(len(ready)), nil); err != nil {
		return fmt.Errorf("put %s: %w", ReadyKey, err)
	}
	return nil
}

// Fault is the S3 setting a failed call points at.
type Fault int

// The faults FaultOf tells apart.
const (
	// FaultOther is a failure no one setting explains.
	FaultOther Fault = iota
	// FaultEndpoint is a store that could not be reached or did not
	// answer in time.
	FaultEndpoint
	FaultRegion
	FaultBucket
	// FaultAccessKey is an unknown access key, or one refused access.
	FaultAccessKey
	// FaultSecretKey is a signature the store computed differently.
	FaultSecretKey
	// FaultClock is a request time the store found too far from its own.
	FaultClock
)

// FaultOf says which setting a failed S3 call points at, and the
// store's answer code when there was one.
func FaultOf(err error) (Fault, string) {
	var e *Error
	if !errors.As(err, &e) {
		var oe *net.OpError
		if errors.As(err, &oe) || errors.Is(err, errTimeout) || Retryable(err) {
			return FaultEndpoint, ""
		}
		return FaultOther, ""
	}
	switch e.Code {
	case "InvalidAccessKeyId", "AccessDenied":
		return FaultAccessKey, e.Code
	case "SignatureDoesNotMatch":
		return FaultSecretKey, e.Code
	case "NoSuchBucket":
		return FaultBucket, e.Code
	case "AuthorizationHeaderMalformed", "InvalidRegion", "IllegalLocationConstraintException":
		return FaultRegion, e.Code
	case "RequestTimeTooSkewed":
		return FaultClock, e.Code
	}
	return FaultOther, e.Code
}

// ClockSkew is how far now is ahead of the store's clock (negative when
// behind), read from the Date of the store's error answer in err.
func ClockSkew(err error, now time.Time) (time.Duration, bool) {
	var e *Error
	if !errors.As(err, &e) || e.date.IsZero() {
		return 0, false
	}
	return now.Sub(e.date), true
}

// Cause says why an S3 call failed without what the request's own text
// holds (the bucket and key in its path) or the store's message: the
// connection error, a timeout, or the store's status and code.
func Cause(err error) string {
	var e *Error
	var oe *net.OpError
	switch {
	case errors.As(err, &e):
		return fmt.Sprintf("the store answered %d %s", e.Status, e.Code)
	case errors.Is(err, errTimeout):
		return errTimeout.Error()
	case errors.As(err, &oe):
		return oe.Error()
	}
	return "the store's answer was not understood"
}
