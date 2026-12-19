package access

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accessdb"
)

// maxCached bounds the cache of sets; when full it starts over, which
// costs one query per user.
const maxCached = 4096

// TitleResolver finds the library of a title a product owns, or returns
// ErrNotFound (or sql.ErrNoRows) when the id is not one of its titles.
type TitleResolver func(ctx context.Context, titleID string) (libraryID string, err error)

type titles struct {
	kinds   []string
	resolve TitleResolver
}

// Change is one committed change of access, for prompt cleanup and
// notification after the commit (ending play sessions, revoking download
// grants, telling clients); the per-request checks do not depend on it.
type Change struct {
	// Revision is the access revision the change committed.
	Revision  int64
	LibraryID string
	// UserIDs are the users whose access changed; Everyone is set when a
	// share to everyone changed, which affects every user.
	UserIDs  []string
	Everyone bool
}

// Service evaluates and changes access.
type Service struct {
	folder func(kind, root, path string) LibraryStep
	db     *sql.DB
	q      *accessdb.Queries
	keys   LibraryKeys
	now    func() time.Time

	mu       sync.Mutex
	cache    map[string]Set
	titles   []titles
	hooks    []func(context.Context, Change)
	deleters []deleter
}

// New returns a Service on d. keys makes every new library's key; now is
// the clock (time.Now if nil).
func New(d *sql.DB, keys LibraryKeys, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{db: d, q: accessdb.New(d), keys: keys, now: now, cache: map[string]Set{}}
}

func (s *Service) nowMS() int64 { return s.now().UnixMilli() }

// RegisterTitles tells the service how to find the library of a title of
// a product whose libraries are of the given kinds, so a share on one can
// be checked. Call it while wiring, before serving.
func (s *Service) RegisterTitles(kinds []string, r TitleResolver) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.titles = append(s.titles, titles{kinds: slices.Clone(kinds), resolve: r})
}

// OnChange registers fn to run after each committed change of access, in
// the order registered.
func (s *Service) OnChange(fn func(ctx context.Context, c Change)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hooks = append(s.hooks, fn)
}

func (s *Service) changed(ctx context.Context, c Change) {
	s.mu.Lock()
	hooks := slices.Clone(s.hooks)
	s.mu.Unlock()
	for _, h := range hooks {
		h(ctx, c)
	}
}

// Revision is the current access revision, for a caller that has none
// from the token check (a signed media URL carries no bearer token).
func (s *Service) Revision(ctx context.Context) (int64, error) {
	r, err := s.q.GetRevision(ctx)
	if err != nil {
		return 0, fmt.Errorf("access: read revision: %w", err)
	}
	return r, nil
}

// LibraryKind is a library's kind ("movies", "music", ...), or
// ErrNotFound. It is for admin tools that name a library without reading
// it (placing one on the edge); it checks no access.
func (s *Service) LibraryKind(ctx context.Context, libraryID string) (string, error) {
	lib, err := s.q.GetLibrary(ctx, libraryID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("access: read library: %w", err)
	}
	return lib.Kind, nil
}

// Bump moves the access revision on, in tx: every write that changes who
// may see what calls it in its own transaction, so no cached set outlives
// the change. It returns the new revision.
func Bump(ctx context.Context, tx *sql.Tx) (int64, error) {
	// Bound to the caller's transaction, whichever package began it.
	q := accessdb.New(nil).WithTx(tx)
	if err := q.BumpRevision(ctx); err != nil {
		return 0, fmt.Errorf("access: bump revision: %w", err)
	}
	r, err := q.GetRevision(ctx)
	if err != nil {
		return 0, fmt.Errorf("access: bump revision: %w", err)
	}
	return r, nil
}

// For returns userID's set. revision is the access revision the caller
// knows to be current (auth.Principal.AccessRevision; 0 reads it): a
// cached set at least that new, whose shares have not begun to expire,
// is served without a query. A disabled or unknown user's set is empty.
func (s *Service) For(ctx context.Context, userID string, revision int64) (Set, error) {
	if revision <= 0 {
		r, err := s.Revision(ctx)
		if err != nil {
			return Set{}, err
		}
		revision = r
	}
	now := s.nowMS()
	s.mu.Lock()
	c, ok := s.cache[userID]
	s.mu.Unlock()
	if ok && c.Revision >= revision && (c.ValidUntil == 0 || now < c.ValidUntil) {
		return c, nil
	}
	set, err := s.build(ctx, userID, now)
	if err != nil {
		return Set{}, err
	}
	s.mu.Lock()
	// A slower build of an older revision never replaces a newer one.
	if old, ok := s.cache[userID]; !ok || old.Revision <= set.Revision {
		if !ok && len(s.cache) >= maxCached {
			clear(s.cache)
		}
		s.cache[userID] = set
	}
	s.mu.Unlock()
	return set, nil
}

// build reads userID's set as of now.
func (s *Service) build(ctx context.Context, userID string, now int64) (Set, error) {
	rows, err := s.q.AccessRows(ctx, accessdb.AccessRowsParams{UserID: userID, Now: now})
	if err != nil {
		return Set{}, fmt.Errorf("access: read access: %w", err)
	}
	set := Set{UserID: userID}
	type title struct{ library, id string }
	var viewLibs, dlLibs []string
	var viewTitles, dlTitles []title
	for _, r := range rows {
		switch r.Src {
		case "revision":
			set.Revision = r.Revision
			continue
		}
		if r.ExpiresAt.Valid && (set.ValidUntil == 0 || r.ExpiresAt.Int64 < set.ValidUntil) {
			set.ValidUntil = r.ExpiresAt.Int64
		}
		download := r.ShareAction == Download.String()
		if Kind(r.ResourceKind) == KindLibrary {
			viewLibs = append(viewLibs, r.LibraryID)
			if download {
				dlLibs = append(dlLibs, r.LibraryID)
			}
			continue
		}
		t := title{r.LibraryID, r.ResourceID}
		viewTitles = append(viewTitles, t)
		if download {
			dlTitles = append(dlTitles, t)
		}
	}
	if set.Revision == 0 {
		return Set{}, errors.New("access: read access: no access_state row")
	}
	scope := func(libs []string, ts []title) Scope {
		slices.Sort(libs)
		libs = slices.Compact(libs)
		var ids []string
		for _, t := range ts {
			// A title of a library the scope holds whole adds nothing.
			if _, whole := slices.BinarySearch(libs, t.library); !whole {
				ids = append(ids, t.id)
			}
		}
		slices.Sort(ids)
		return Scope{Libraries: libs, Titles: slices.Compact(ids)}
	}
	set.View = scope(viewLibs, viewTitles)
	set.Download = scope(dlLibs, dlTitles)
	seen := slices.Clone(set.View.Libraries)
	for _, t := range viewTitles {
		seen = append(seen, t.library)
	}
	slices.Sort(seen)
	set.seen = slices.Compact(seen)
	return set, nil
}
