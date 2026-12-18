package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// storeCheckTimeout bounds the start-up check, retries included.
const storeCheckTimeout = time.Minute

// OpenStore builds the object store the settings name: FS makes its
// directory (0700) if needed; S3 does no I/O until used.
func OpenStore(c config.Store) (objectstore.Backend, error) {
	switch c.Kind {
	case config.StoreFS:
		s, err := objectstore.NewFS(c.Dir)
		if err != nil {
			return nil, &config.Error{Var: "MEDIAVAULT_STORE_DIR", Msg: err.Error()}
		}
		return s, nil
	case config.StoreS3:
		cl, err := objectstore.New(objectstore.Config{Endpoint: c.Endpoint, Region: c.Region, AccessKey: c.AccessKey, SecretKey: c.SecretKey})
		if err != nil {
			return nil, &config.Error{Var: "MEDIAVAULT_S3_ENDPOINT", Msg: err.Error()}
		}
		s, err := objectstore.NewS3(cl, c.Bucket, "")
		if err != nil {
			return nil, &config.Error{Var: "MEDIAVAULT_S3_BUCKET", Msg: err.Error()}
		}
		return s, nil
	}
	return nil, &config.Error{Var: "MEDIAVAULT_STORE", Msg: "required: fs or s3"}
}

// CheckStore is the start-up check (objectstore.Check). It logs one line
// with the kind and the result; a failure is one *config.Error naming the
// setting at fault. Neither says where the store is: no endpoint, bucket
// or key. On S3 it then aborts the store's multipart uploads older than
// a day; a failure there is one warning and start-up goes on.
func CheckStore(ctx context.Context, c config.Store, s objectstore.Backend, log *slog.Logger) error {
	ctx, cancel := context.WithTimeout(ctx, storeCheckTimeout)
	defer cancel()
	err := objectstore.Check(ctx, s)
	if err == nil {
		log.Info("object store ready", "kind", c.Kind, "result", "ok")
		if s3, ok := s.(*objectstore.S3); ok {
			if n, err := s3.AbortStaleUploads(ctx); err != nil {
				var he *objectstore.HealthError
				class := "error"
				if errors.As(err, &he) {
					class = he.Class
				}
				log.Warn("could not abort stale multipart uploads; the next start tries again", "kind", c.Kind, "class", class)
			} else if n > 0 {
				log.Info("aborted stale multipart uploads", "kind", c.Kind, "count", n)
			}
		}
		return nil
	}
	if c.Kind == config.StoreFS {
		cerr := &config.Error{Var: "MEDIAVAULT_STORE_DIR", Msg: "the store check failed: " + err.Error()}
		log.Error("object store check failed", "kind", c.Kind, "result", "failed", "problem", cerr.Error())
		return cerr
	}
	cerr, skew, skewed := s3Problem(err)
	attrs := []any{"kind", c.Kind, "result", "failed", "problem", cerr.Error()}
	if skewed {
		attrs = append(attrs, "clock_skew", skew.Round(time.Second).String())
	}
	log.Error("object store check failed", attrs...)
	return cerr
}

// s3Problem names the setting an S3 failure points at. Its text is built
// from the answer's status and code only, never the store's message,
// which can quote the bucket or the request.
func s3Problem(err error) (cerr *config.Error, skew time.Duration, skewed bool) {
	what := "the store check failed"
	fault, code := objectstore.FaultOf(err)
	switch fault {
	case objectstore.FaultAccessKey:
		return &config.Error{Var: "MEDIAVAULT_S3_ACCESS_KEY_FILE", Msg: fmt.Sprintf("%s: the store refused the access key (%s); check the key and that it may use the bucket", what, code)}, 0, false
	case objectstore.FaultSecretKey:
		return &config.Error{Var: "MEDIAVAULT_S3_SECRET_KEY_FILE", Msg: fmt.Sprintf("%s: the store computed another signature (%s): the secret key does not belong to the access key", what, code)}, 0, false
	case objectstore.FaultBucket:
		return &config.Error{Var: "MEDIAVAULT_S3_BUCKET", Msg: fmt.Sprintf("%s: the store has no such bucket (%s)", what, code)}, 0, false
	case objectstore.FaultRegion:
		return &config.Error{Var: "MEDIAVAULT_S3_REGION", Msg: fmt.Sprintf("%s: the store refused the region (%s); it must be the store's own", what, code)}, 0, false
	case objectstore.FaultClock:
		msg := fmt.Sprintf("%s: the store refused this server's clock (%s); SigV4 allows 15 minutes", what, code)
		skew, skewed = objectstore.ClockSkew(err, time.Now())
		if skewed {
			way := "ahead of"
			if skew < 0 {
				way = "behind"
			}
			msg += fmt.Sprintf(": this server's clock is %s %s the store's", skew.Abs().Round(time.Second), way)
		}
		return &config.Error{Var: "MEDIAVAULT_S3_ENDPOINT", Msg: msg}, skew, skewed
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return &config.Error{Var: "MEDIAVAULT_S3_ENDPOINT", Msg: what + ": the store did not answer in time"}, 0, false
	}
	return &config.Error{Var: "MEDIAVAULT_S3_ENDPOINT", Msg: what + ": " + err.Error()}, 0, false
}
