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
	"net/http"
	"regexp"
	"sync"
	"syscall"
	"time"
)

// ReadyKey is the object Ready looks for. Check writes it and nothing
// deletes it, so its absence means the store lost objects (a wiped or
// replaced bucket or directory), not only that it is slow.
const ReadyKey = "health/ready"

const (
	readyTTL     = 2 * time.Second
	readyTimeout = 2 * time.Second
	// staleUploadAge is how old an unfinished multipart upload must be
	// before the blob sweep's daily pass aborts it: older than any upload
	// a process that just restarted beside this one could still be
	// sending.
	staleUploadAge = 24 * time.Hour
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
func (r *readiness) probe(ctx context.Context, kind string, head func(context.Context, string) (int64, error)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.at.IsZero() && time.Since(r.at) < readyTTL {
		return r.err
	}
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()
	_, err := head(ctx, ReadyKey)
	if err != nil {
		err = healthErr("ready", kind, err)
	}
	r.at, r.err = time.Now(), err
	return err
}

// Ready reports whether the directory still holds ReadyKey.
func (f *FS) Ready(ctx context.Context) error { return f.ready.probe(ctx, "fs", f.Head) }

// Ready reports whether the bucket answers and still holds ReadyKey.
func (s *S3) Ready(ctx context.Context) error { return s.ready.probe(ctx, "s3", s.Head) }

// AbortStaleUploads aborts this store's multipart uploads started more
// than a day ago, which a crash or a lost answer left unfinished, and
// returns how many. It never sets a bucket lifecycle rule, which would
// replace the operator's own. Its error is a *HealthError.
func (s *S3) AbortStaleUploads(ctx context.Context) (int, error) {
	n, err := s.c.AbortStaleUploads(ctx, s.bucket, s.prefix, s.c.now().Add(-staleUploadAge))
	if err != nil {
		return n, healthErr("stale upload sweep", "s3", err)
	}
	return n, nil
}

// Check is the start-up check: it puts a canary object under health/,
// reads it back, deletes it, then writes ReadyKey. A store that fails
// any step cannot hold MediaVault's objects. Its error is a
// *HealthError.
func Check(ctx context.Context, s Store) error {
	kind := kindOf(s)
	var rnd [16]byte
	_, _ = rand.Read(rnd[:])
	key := "health/canary-" + hex.EncodeToString(rnd[:])
	body := []byte("mediavault store check " + key + "\n")
	if err := s.Put(ctx, key, bytes.NewReader(body), int64(len(body)), nil); err != nil {
		return healthErr("canary put", kind, err)
	}
	rc, err := s.Get(ctx, key, 0, -1)
	if err != nil {
		return healthErr("canary get", kind, err)
	}
	got, err := io.ReadAll(io.LimitReader(rc, int64(len(body))+1))
	rc.Close()
	if err != nil {
		return healthErr("canary get", kind, err)
	}
	if !bytes.Equal(got, body) {
		return healthErr("canary get", kind, errCanaryDiffers)
	}
	if err := s.Delete(ctx, key); err != nil {
		return healthErr("canary delete", kind, err)
	}
	if _, err := s.Head(ctx, key); !errors.Is(err, ErrNotFound) {
		if err == nil {
			err = errCanaryKept
		}
		return healthErr("canary delete", kind, err)
	}
	ready := []byte("mediavault\n")
	if err := s.Put(ctx, ReadyKey, bytes.NewReader(ready), int64(len(ready)), nil); err != nil {
		return healthErr("ready put", kind, err)
	}
	return nil
}

var (
	errCanaryDiffers = errors.New("objectstore: the canary read back differs")
	errCanaryKept    = errors.New("objectstore: the canary is still there after its delete")
)

func kindOf(s Store) string {
	switch s.(type) {
	case *FS:
		return "fs"
	case *S3:
		return "s3"
	}
	return "store"
}

// HealthError is a failed Check or Ready. Its text is fixed: the step,
// the store's kind and the failure's class (an HTTP status and S3 code,
// a timeout, a connection or filesystem error number), never the
// request's path, the key, the endpoint or the bucket, which the cause's
// own text can hold. The cause is kept for errors.Is and errors.As only.
type HealthError struct {
	Step  string
	Kind  string
	Class string
	err   error
}

func healthErr(step, kind string, err error) *HealthError {
	return &HealthError{Step: step, Kind: kind, Class: class(err), err: err}
}

func (e *HealthError) Error() string {
	return "objectstore: " + e.Kind + " store check failed at " + e.Step + " (" + e.Class + ")"
}

func (e *HealthError) Unwrap() error { return e.err }

// s3Code is an S3 error code as AWS and Garage write them; a store that
// sends anything else gets only its status reported.
var s3Code = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]{0,63}$`)

// class names what kind of failure err is, in words that cannot carry a
// path or a name.
func class(err error) string {
	var e *Error
	var errno syscall.Errno
	switch {
	case errors.As(err, &e):
		if s3Code.MatchString(e.Code) && e.Code != http.StatusText(e.Status) {
			return fmt.Sprintf("HTTP %d %s", e.Status, e.Code)
		}
		return fmt.Sprintf("HTTP %d", e.Status)
	case errors.Is(err, errTimeout), errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, ErrNotFound):
		return "not found"
	case errors.Is(err, errCanaryDiffers):
		return "read back differs"
	case errors.Is(err, errCanaryKept):
		return "delete had no effect"
	case errors.As(err, &errno):
		return "errno " + errno.Error()
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return "network error"
	}
	return "error"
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
