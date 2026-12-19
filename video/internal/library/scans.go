package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"slices"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// CreateScan queues a scan of a library started by an admin. ErrNotFound
// for an unknown library; ErrConflict if one is already queued or running
// for it.
func (s *Store) CreateScan(ctx context.Context, libraryID string) (scan.Scan, error) {
	return s.CreateScanWith(ctx, libraryID, scan.TriggerManual)
}

// CreateScanWith is CreateScan recording what started the scan: one of
// scan.TriggerManual, scan.TriggerWatch or scan.TriggerSchedule ("" is manual).
func (s *Store) CreateScanWith(ctx context.Context, libraryID, trigger string) (scan.Scan, error) {
	if trigger == "" {
		trigger = scan.TriggerManual
	}
	if !slices.Contains([]string{scan.TriggerManual, scan.TriggerWatch, scan.TriggerSchedule}, trigger) {
		return scan.Scan{}, invalid("a scan trigger is manual, watch or schedule")
	}
	id := db.NewID()
	err := s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) error {
		if _, err := q.GetLibraryByID(ctx, libraryID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("library: get library: %w", err)
		}
		n, err := q.ActiveScanCount(ctx, libraryID)
		if err != nil {
			return fmt.Errorf("library: count active scans: %w", err)
		}
		if n > 0 {
			return fmt.Errorf("%w: a scan of this library is already queued or running", ErrConflict)
		}
		if err := q.InsertScan(ctx, librarydb.InsertScanParams{ID: id, LibraryID: libraryID, TriggeredBy: trigger, CreatedAt: s.nowMs()}); err != nil {
			return fmt.Errorf("library: insert scan: %w", err)
		}
		return nil
	})
	if err != nil {
		return scan.Scan{}, err
	}
	return s.GetScan(ctx, id)
}

// MarkScanRunning moves a queued scan to running. ErrConflict if it is not
// queued.
func (s *Store) MarkScanRunning(ctx context.Context, id string) error {
	var n int64
	err := s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) (err error) {
		n, err = q.MarkScanRunning(ctx, librarydb.MarkScanRunningParams{Now: sql.NullInt64{Int64: s.nowMs(), Valid: true}, ID: id})
		return err
	})
	if err != nil {
		return fmt.Errorf("library: mark scan running: %w", err)
	}
	if n == 0 {
		return s.scanStateErr(ctx, id)
	}
	return nil
}

// OnScanFinished registers fn, called synchronously after a scan's finish
// is recorded (done, failed or cancelled) with the finished scan; its
// counters say whether the library changed. fn must not block for long.
func (s *Store) OnScanFinished(fn func(scan.Scan)) {
	s.hookMu.Lock()
	s.scanHooks = append(s.scanHooks, fn)
	s.hookMu.Unlock()
}

func (s *Store) fireScanFinished(ctx context.Context, id string) {
	s.hookMu.RLock()
	hooks := append([]func(scan.Scan){}, s.scanHooks...)
	s.hookMu.RUnlock()
	if len(hooks) == 0 {
		return
	}
	sc, err := s.GetScan(ctx, id)
	if err != nil {
		return // the scan's library was deleted under it: nobody to tell
	}
	for _, h := range hooks {
		h(sc)
	}
}

// MarkScanFinished records a scan's end: state is done, failed or
// cancelled; errMsg is shown to admins. ErrConflict if it already finished.
func (s *Store) MarkScanFinished(ctx context.Context, id, state string, c scan.Counters, errMsg string) error {
	if !slices.Contains([]string{scan.Done, scan.Failed, scan.Cancelled}, state) {
		return invalid("a finished scan is done, failed or cancelled")
	}
	var n int64
	err := s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) (err error) {
		n, err = q.MarkScanFinished(ctx, librarydb.MarkScanFinishedParams{
			State: state, Now: sql.NullInt64{Int64: s.nowMs(), Valid: true},
			FilesSeen: c.FilesSeen, FilesAdded: c.FilesAdded, FilesChanged: c.FilesChanged, FilesRemoved: c.FilesRemoved,
			ItemsAdded: c.ItemsAdded, ItemsRemoved: c.ItemsRemoved, Error: nullStr(errMsg), ID: id,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("library: mark scan finished: %w", err)
	}
	if n == 0 {
		return s.scanStateErr(ctx, id)
	}
	s.fireScanFinished(ctx, id)
	return nil
}

func (s *Store) scanStateErr(ctx context.Context, id string) error {
	if _, err := s.GetScan(ctx, id); err != nil {
		return err
	}
	return fmt.Errorf("%w: scan is not in a state that allows this", ErrConflict)
}

// FailInterruptedScans marks every queued or running scan failed. Call once
// at startup, before the scan runner starts.
func (s *Store) FailInterruptedScans(ctx context.Context) (int64, error) {
	var n int64
	err := s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) (err error) {
		n, err = q.FailInterruptedScans(ctx, sql.NullInt64{Int64: s.nowMs(), Valid: true})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("library: fail interrupted scans: %w", err)
	}
	return n, nil
}

var severities = []string{"info", "warning", "error"}

// AddScanEntries appends lines to a scan report in one transaction.
// ErrNotFound for an unknown scan.
func (s *Store) AddScanEntries(ctx context.Context, scanID string, entries []scan.Entry) error {
	for _, e := range entries {
		if !slices.Contains(severities, e.Severity) {
			return invalid("severity must be info, warning or error")
		}
	}
	if len(entries) == 0 {
		return nil
	}
	return s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) error {
		if _, err := q.GetScan(ctx, scanID); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("library: add scan entries: scan: %w", ErrNotFound)
		} else if err != nil {
			return fmt.Errorf("library: get scan: %w", err)
		}
		for _, e := range entries {
			err := q.InsertScanEntry(ctx, librarydb.InsertScanEntryParams{
				ScanID: scanID, Severity: e.Severity, Code: e.Code, RelPath: e.RelPath, Message: e.Message,
			})
			if err != nil {
				return dbErr("insert scan entry", err)
			}
		}
		return nil
	})
}

// GetScan returns a scan or ErrNotFound.
func (s *Store) GetScan(ctx context.Context, id string) (scan.Scan, error) {
	r, err := s.q.GetScan(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return scan.Scan{}, ErrNotFound
	}
	if err != nil {
		return scan.Scan{}, fmt.Errorf("library: get scan: %w", err)
	}
	return scanFromRow(r), nil
}

type scanCursor struct {
	Created int64  `json:"c"`
	ID      string `json:"i"`
	Shape   string `json:"h"` // shapeHash of the query that made it
}

// ListScans lists scans newest first, of one library or ("") all.
func (s *Store) ListScans(ctx context.Context, libraryID string, p Page) (ScansPage, error) {
	shape := shapeHash("scans", libraryID)
	var c scanCursor
	if p.Cursor != "" {
		if err := decodeCursor(p.Cursor, &c); err != nil {
			return ScansPage{}, err
		}
		if c.ID == "" {
			return ScansPage{}, invalid("malformed cursor")
		}
		if c.Shape != shape {
			return ScansPage{}, invalid("cursor does not match the query")
		}
	}
	limit := p.limit()
	rows, err := s.q.ListScans(ctx, librarydb.ListScansParams{LibraryID: libraryID, AfterID: c.ID, AfterCreated: c.Created, Lim: int64(limit + 1)})
	if err != nil {
		return ScansPage{}, fmt.Errorf("library: list scans: %w", err)
	}
	out := ScansPage{Scans: []scan.Scan{}}
	for i, r := range rows {
		if i == limit {
			last := out.Scans[limit-1]
			out.NextCursor = encodeCursor(scanCursor{Created: last.CreatedAt, ID: last.ID, Shape: shape})
			break
		}
		out.Scans = append(out.Scans, scanFromRow(r))
	}
	return out, nil
}

type entryCursor struct {
	ID    int64  `json:"i"`
	Shape string `json:"h"` // shapeHash of the query that made it
}

// ListScanEntries lists a scan's report in order, optionally one severity.
// ErrNotFound for an unknown scan.
func (s *Store) ListScanEntries(ctx context.Context, scanID, severity string, p Page) (ScanEntriesPage, error) {
	if severity != "" && !slices.Contains(severities, severity) {
		return ScanEntriesPage{}, invalid("severity must be info, warning or error")
	}
	if _, err := s.GetScan(ctx, scanID); err != nil {
		return ScanEntriesPage{}, err
	}
	shape := shapeHash("entries", scanID, severity)
	var c entryCursor
	if p.Cursor != "" {
		if err := decodeCursor(p.Cursor, &c); err != nil {
			return ScanEntriesPage{}, err
		}
		if c.Shape != shape {
			return ScanEntriesPage{}, invalid("cursor does not match the query")
		}
	}
	limit := p.limit()
	rows, err := s.q.ListScanEntries(ctx, librarydb.ListScanEntriesParams{ScanID: scanID, Severity: severity, AfterID: c.ID, Lim: int64(limit + 1)})
	if err != nil {
		return ScanEntriesPage{}, fmt.Errorf("library: list scan entries: %w", err)
	}
	out := ScanEntriesPage{Entries: []scan.Entry{}}
	for i, r := range rows {
		if i == limit {
			out.NextCursor = encodeCursor(entryCursor{ID: out.Entries[limit-1].ID, Shape: shape})
			break
		}
		out.Entries = append(out.Entries, scan.Entry{ID: r.ID, Severity: r.Severity, Code: r.Code, RelPath: r.RelPath, Message: r.Message})
	}
	return out, nil
}

func scanFromRow(r librarydb.Scan) scan.Scan {
	return scan.Scan{
		ID: r.ID, LibraryID: r.LibraryID, State: r.State,
		StartedAt: int64Ptr(r.StartedAt), FinishedAt: int64Ptr(r.FinishedAt),
		Counters: scan.Counters{
			FilesSeen: r.FilesSeen, FilesAdded: r.FilesAdded, FilesChanged: r.FilesChanged,
			FilesRemoved: r.FilesRemoved, ItemsAdded: r.ItemsAdded, ItemsRemoved: r.ItemsRemoved,
		},
		Error: r.Error.String, CreatedAt: r.CreatedAt, Trigger: r.TriggeredBy,
	}
}

// LastScanTimes returns, by library id, when the newest scan that counts as
// having run was created (unix ms): one that is done, queued or running.
// Failed and cancelled scans are left out. A library never scanned has no
// entry. The scan schedule reads it, so the rule "skipped if a scan ran
// within the period" holds across restarts.
func (s *Store) LastScanTimes(ctx context.Context) (map[string]int64, error) {
	rows, err := s.q.LastScanTimes(ctx)
	if err != nil {
		return nil, fmt.Errorf("library: last scan times: %w", err)
	}
	out := make(map[string]int64, len(rows))
	for _, r := range rows {
		out[r.LibraryID] = r.CreatedAt
	}
	return out, nil
}

// ScanLibrary is a library as the scan framework reads it, its storage
// mode included; the framework refuses a mode it does not know.
func (s *Store) ScanLibrary(ctx context.Context, id string) (scan.Library, error) {
	l, err := s.GetLibrary(ctx, access.System, id)
	if err != nil {
		return scan.Library{}, err
	}
	mode, err := s.q.LibrarySourceMode(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return scan.Library{}, ErrNotFound
	}
	if err != nil {
		return scan.Library{}, fmt.Errorf("library: get source mode: %w", err)
	}
	out := scan.Library{ID: l.ID, Kind: l.Kind, Mode: mode}
	for _, f := range l.Folders {
		out.Folders = append(out.Folders, scan.Folder{ID: f.ID, Root: f.Root, Path: f.Path})
	}
	return out, nil
}
