package blobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs/blobsdb"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/objectstore"
)

// Sweep timing (architecture 18.8).
const (
	// DefaultSweepEvery is how often expired staging and retired blobs go.
	DefaultSweepEvery = time.Minute
	// DefaultStrayEvery is how often the store is listed for strays.
	DefaultStrayEvery = 24 * time.Hour
	// StrayAge is how old an object under b/ without a row must be before
	// it goes. A publish writes its row before its first byte, so a young
	// one is at worst a put that outlived its expired row; the margin
	// keeps clock or listing quirks from ever costing a live object.
	StrayAge = 24 * time.Hour
)

// sweepPage bounds the rows or objects one step reads at once.
const sweepPage = 500

// SweepOptions are the sweep's clock, intervals and logger; zero values
// are the defaults.
type SweepOptions struct {
	Every      time.Duration // DefaultSweepEvery
	StrayEvery time.Duration // DefaultStrayEvery
	Now        func() time.Time
	Logger     *slog.Logger // nil: the Service's
}

// SweepCounts is what one pass of Sweep did.
type SweepCounts struct {
	Expired int // staging rows past expiry, retired
	Deleted int // retired blobs past their grace whose object and row went
	Held    int // retired blobs past their grace kept for a holder
	Failed  int // store deletes that failed; the row waits for the next pass
}

// StrayCounts is what one pass of SweepStrays did.
type StrayCounts struct {
	Blobs   int // objects under b/ without a row
	Keys    int // objects under k/ of libraries without a row
	Uploads int // stale multipart uploads aborted (S3)
	Failed  int // store deletes or the upload abort that failed
}

// staleAborter is the S3 store's abort of multipart uploads a crash left.
type staleAborter interface {
	AbortStaleUploads(ctx context.Context) (int, error)
}

// RunSweep runs Sweep at once and every Every, and SweepStrays at once and
// every StrayEvery, one after the other, until ctx ends. Each pass logs
// its counts in one line, never an id or a key.
func (s *Service) RunSweep(ctx context.Context, o SweepOptions) {
	if o.Every <= 0 {
		o.Every = DefaultSweepEvery
	}
	if o.StrayEvery <= 0 {
		o.StrayEvery = DefaultStrayEvery
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	log := o.Logger
	if log == nil {
		log = s.log
	}
	sweep := func() {
		c, err := s.Sweep(ctx, o.Now())
		if ctx.Err() != nil {
			return
		}
		lvl := slog.LevelDebug
		if c != (SweepCounts{}) {
			lvl = slog.LevelInfo
		}
		attrs := []any{"expired_staging", c.Expired, "deleted", c.Deleted, "held", c.Held, "failed", c.Failed}
		if err != nil {
			lvl = slog.LevelWarn
			attrs = append(attrs, "result", "stopped early; the next pass carries on")
		}
		log.Log(ctx, lvl, "blob sweep", attrs...)
	}
	strays := func() {
		c, err := s.SweepStrays(ctx, o.Now())
		if ctx.Err() != nil {
			return
		}
		attrs := []any{"stray_blobs", c.Blobs, "stray_keys", c.Keys, "stale_uploads", c.Uploads, "failed", c.Failed}
		if err != nil {
			log.Warn("blob stray sweep", append(attrs, "result", "stopped early; the next pass carries on")...)
			return
		}
		log.Info("blob stray sweep", attrs...)
	}
	sweep()
	strays()
	every, daily := time.NewTicker(o.Every), time.NewTicker(o.StrayEvery)
	defer every.Stop()
	defer daily.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-every.C:
			sweep()
		case <-daily.C:
			strays()
		}
	}
}

// Sweep is the minute pass. A staging row past its expiry is first made
// retired by a conditional update, so a publish committing at the same
// moment either commits first (and the row is left alone) or finds the
// row retired and fails. Then each retired blob past its grace that
// nothing holds loses its object, and only after that its row: a failed
// store delete leaves the row for the next pass. A committed blob is
// never touched, whatever its age or damage. No store call runs inside a
// transaction.
func (s *Service) Sweep(ctx context.Context, now time.Time) (SweepCounts, error) {
	var c SweepCounts
	at := now.UnixMilli()
	err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
		n, err := s.q.WithTx(tx).RetireExpiredStaging(ctx, at)
		c.Expired = int(n)
		return err
	})
	if err != nil {
		return c, fmt.Errorf("blobs: retire expired staging rows: %w", err)
	}
	afterAt, afterID := int64(math.MinInt64), ""
	for {
		rows, err := s.q.ExpiredRetired(ctx, blobsdb.ExpiredRetiredParams{Now: at, AfterAt: afterAt, AfterID: afterID, Lim: sweepPage})
		if err != nil {
			return c, fmt.Errorf("blobs: read retired blobs: %w", err)
		}
		var gone []string
		for _, r := range rows {
			held, err := s.held(ctx, r.ID, now)
			if err != nil {
				return c, err
			}
			if held {
				c.Held++
				continue
			}
			if err := s.store.Delete(ctx, Key(r.ID)); err != nil {
				if ctx.Err() != nil {
					return c, ctx.Err()
				}
				c.Failed++
				continue
			}
			gone = append(gone, r.ID)
		}
		if len(gone) > 0 {
			err := db.Tx(ctx, s.d, func(tx *sql.Tx) error {
				q := s.q.WithTx(tx)
				for _, id := range gone {
					n, err := q.DeleteRetired(ctx, blobsdb.DeleteRetiredParams{ID: id, Now: at})
					if err != nil {
						return err
					}
					c.Deleted += int(n)
				}
				return nil
			})
			if err != nil {
				return c, fmt.Errorf("blobs: delete retired rows: %w", err)
			}
		}
		if len(rows) < sweepPage {
			return c, nil
		}
		last := rows[len(rows)-1]
		afterAt, afterID = last.ExpiresAt, last.ID
	}
}

// SweepStrays is the daily pass: objects under b/ older than StrayAge
// with no row, and objects under k/<library>/ whose library has no row
// (deleting them is the library's crypto-shred), are deleted, and on S3
// multipart uploads older than a day are aborted. Nothing else under k/,
// and nothing under u/ (upload parts, swept by uploads), is listed or
// touched. An object whose time the store did not give counts as young.
func (s *Service) SweepStrays(ctx context.Context, now time.Time) (StrayCounts, error) {
	var c StrayCounts
	cutoff := now.Add(-StrayAge)
	err := s.eachPage(ctx, "b/", func(page []objectstore.Entry) error {
		var old []objectstore.Entry
		var ids []string
		for _, e := range page {
			if e.Modified.IsZero() || e.Modified.After(cutoff) {
				continue
			}
			old = append(old, e)
			ids = append(ids, e.Key[strings.LastIndexByte(e.Key, '/')+1:])
		}
		if len(old) == 0 {
			return nil
		}
		known, err := s.known(ctx, s.q.KnownBlobs, ids)
		if err != nil {
			return err
		}
		for i, e := range old {
			if known[ids[i]] && Key(ids[i]) == e.Key {
				continue
			}
			s.deleteStray(ctx, e.Key, &c.Blobs, &c.Failed)
		}
		return nil
	})
	if err != nil {
		return c, err
	}
	err = s.eachPage(ctx, "k/", func(page []objectstore.Entry) error {
		libs := make([]string, len(page))
		for i, e := range page {
			if lib, _, ok := strings.Cut(strings.TrimPrefix(e.Key, "k/"), "/"); ok {
				libs[i] = lib
			}
		}
		// The order is load-bearing: the page is listed before the rows
		// are read, and a library's k/ object is written only after its
		// row commits, so every listed object of a library that exists
		// finds its row here. Reading the rows first would let a library
		// created in between lose its key.
		known, err := s.known(ctx, s.q.KnownLibraries, libs)
		if err != nil {
			return err
		}
		for i, e := range page {
			if libs[i] == "" || known[libs[i]] {
				continue
			}
			s.deleteStray(ctx, e.Key, &c.Keys, &c.Failed)
		}
		return nil
	})
	if err != nil {
		return c, err
	}
	if a, ok := s.store.(staleAborter); ok {
		n, err := a.AbortStaleUploads(ctx)
		c.Uploads = n
		if err != nil {
			c.Failed++
		}
	}
	return c, ctx.Err()
}

func (s *Service) deleteStray(ctx context.Context, key string, deleted, failed *int) {
	if err := s.store.Delete(ctx, key); err != nil {
		*failed++
		return
	}
	*deleted++
}

// eachPage lists prefix page by page. A listing that fails ends the pass
// without its text, which can name the store's directory.
func (s *Service) eachPage(ctx context.Context, prefix string, f func([]objectstore.Entry) error) error {
	after := ""
	for {
		page, next, err := s.store.List(ctx, prefix, after, sweepPage)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("blobs: list %s objects failed", prefix)
		}
		if err := f(page); err != nil {
			return err
		}
		if next == "" {
			return nil
		}
		after = next
	}
}

// known returns which of ids have a row, by one read.
func (s *Service) known(ctx context.Context, query func(context.Context, string) ([]string, error), ids []string) (map[string]bool, error) {
	j, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := query(ctx, string(j))
	if err != nil {
		return nil, fmt.Errorf("blobs: read rows of listed objects: %w", err)
	}
	out := make(map[string]bool, len(rows))
	for _, id := range rows {
		out[id] = true
	}
	return out, nil
}
