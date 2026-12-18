// Package library is the store and domain logic for libraries, items,
// people/genres/studios, artwork rows, user data, search, home and scan
// bookkeeping.
//
// The read side takes an Access and filters in SQL: an item in a library the
// caller cannot see is ErrNotFound. The write side (Store admin methods and
// Writer) takes no Access; its callers are admin handlers and the scanner.
package library

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// Access says which libraries a caller may browse: all of them, or those with
// a user_library_access row for UserID. UserID also selects whose user data
// is joined into results; it may be empty for system callers.
type Access struct {
	UserID       string
	AllLibraries bool
}

// SystemAccess sees every library and carries no user data. For the scanner
// and admin views, never for a request on behalf of a user.
var SystemAccess = Access{AllLibraries: true}

func (a Access) allInt() int64 {
	if a.AllLibraries {
		return 1
	}
	return 0
}

// Store is the library store. Safe for concurrent use.
type Store struct {
	db  *sql.DB
	q   *librarydb.Queries
	now func() time.Time
	// search is the running in-memory search index (StartSearch), nil
	// before it starts and after it closes.
	search atomic.Pointer[SearchIndex]

	hookMu    sync.RWMutex
	scanHooks []func(scan.Scan)
	libHooks  []func()
}

// New returns a Store on d. now may be nil (time.Now).
func New(d *sql.DB, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	return &Store{db: d, q: librarydb.New(d), now: now}
}

func (s *Store) nowMs() int64 { return s.now().UnixMilli() }

// tx runs fn in a short write transaction.
func (s *Store) tx(ctx context.Context, fn func(q *librarydb.Queries, tx *sql.Tx) error) error {
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error { return fn(s.q.WithTx(tx), tx) })
}

// Page selects one page of a list: an opaque cursor from a previous result
// (empty for the first page) and a limit (0 = default 50, capped at 200).
type Page struct {
	Cursor string
	Limit  int
}

const (
	defaultLimit = 50
	maxLimit     = 200
)

func (p Page) limit() int {
	switch {
	case p.Limit <= 0:
		return defaultLimit
	case p.Limit > maxLimit:
		return maxLimit
	}
	return p.Limit
}

// encodeCursor and decodeCursor turn a keyset into the opaque cursor string.
func encodeCursor(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("library: encode cursor: %v", err)) // only plain structs are encoded
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(c string, v any) error {
	b, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil || len(b) > 1024 {
		return invalid("malformed cursor")
	}
	if err := json.Unmarshal(b, v); err != nil {
		return invalid("malformed cursor")
	}
	return nil
}

func nullStr(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }

func nullInt(p *int) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: int64(*p), Valid: true}
}

func nullFloat(p *float64) sql.NullFloat64 {
	if p == nil {
		return sql.NullFloat64{}
	}
	return sql.NullFloat64{Float64: *p, Valid: true}
}

func intPtr(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}

func int64Ptr(n sql.NullInt64) *int64 {
	if !n.Valid {
		return nil
	}
	v := n.Int64
	return &v
}

func floatPtr(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	v := n.Float64
	return &v
}

func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func idsJSON(ids []string) string {
	if ids == nil {
		ids = []string{}
	}
	b, _ := json.Marshal(ids)
	return string(b)
}
