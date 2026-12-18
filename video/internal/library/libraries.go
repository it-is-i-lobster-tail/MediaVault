package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"path"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// ListLibraries returns the libraries visible to a, by name, with folders
// and item counts.
func (s *Store) ListLibraries(ctx context.Context, a Access) ([]Library, error) {
	rows, err := s.q.ListVisibleLibraries(ctx, librarydb.ListVisibleLibrariesParams{AllLibraries: a.allInt(), UserID: a.UserID})
	if err != nil {
		return nil, fmt.Errorf("library: list libraries: %w", err)
	}
	libs := make([]Library, len(rows))
	for i, r := range rows {
		libs[i] = Library{ID: r.ID, Name: r.Name, Kind: r.Kind, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
	}
	if err := s.fillLibraries(ctx, libs); err != nil {
		return nil, err
	}
	return libs, nil
}

// GetLibrary returns one visible library or ErrNotFound.
func (s *Store) GetLibrary(ctx context.Context, a Access, id string) (Library, error) {
	r, err := s.q.GetVisibleLibrary(ctx, librarydb.GetVisibleLibraryParams{ID: id, AllLibraries: a.allInt(), UserID: a.UserID})
	if errors.Is(err, sql.ErrNoRows) {
		return Library{}, ErrNotFound
	}
	if err != nil {
		return Library{}, fmt.Errorf("library: get library: %w", err)
	}
	libs := []Library{{ID: r.ID, Name: r.Name, Kind: r.Kind, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}}
	if err := s.fillLibraries(ctx, libs); err != nil {
		return Library{}, err
	}
	return libs[0], nil
}

func (s *Store) fillLibraries(ctx context.Context, libs []Library) error {
	if len(libs) == 0 {
		return nil
	}
	ids := make([]string, len(libs))
	byID := make(map[string]*Library, len(libs))
	for i := range libs {
		ids[i] = libs[i].ID
		libs[i].Folders = []Folder{}
		libs[i].ItemCounts = map[string]int64{}
		byID[libs[i].ID] = &libs[i]
	}
	folders, err := s.q.ListFoldersByLibraries(ctx, idsJSON(ids))
	if err != nil {
		return fmt.Errorf("library: list folders: %w", err)
	}
	for _, f := range folders {
		l := byID[f.LibraryID]
		l.Folders = append(l.Folders, Folder{ID: f.ID, Root: f.Root, Path: f.Path})
	}
	counts, err := s.q.CountItemsByLibraries(ctx, idsJSON(ids))
	if err != nil {
		return fmt.Errorf("library: count items: %w", err)
	}
	for _, c := range counts {
		byID[c.LibraryID].ItemCounts[c.Kind] = c.N
	}
	return nil
}

// CreateLibrary creates a library with its folders. ErrInvalid for a bad
// name, kind or folder; ErrConflict for a duplicate name or a folder that
// overlaps one already in use.
func (s *Store) CreateLibrary(ctx context.Context, name, kind string, folders []Folder) (Library, error) {
	name = strings.TrimSpace(name)
	if err := validateName(name); err != nil {
		return Library{}, err
	}
	if kind != KindMovies && kind != KindShows && kind != KindYouTube {
		return Library{}, invalid("kind must be movies, shows or youtube")
	}
	clean, err := validateFolders(folders)
	if err != nil {
		return Library{}, err
	}
	id := db.NewID()
	now := s.nowMs()
	err = s.tx(ctx, func(q *librarydb.Queries, _ *sql.Tx) error {
		if err := checkName(ctx, q, name, id); err != nil {
			return err
		}
		if err := checkOverlap(ctx, q, id, clean); err != nil {
			return err
		}
		if err := q.InsertLibrary(ctx, librarydb.InsertLibraryParams{ID: id, Name: name, Kind: kind, CreatedAt: now, UpdatedAt: now}); err != nil {
			return fmt.Errorf("library: insert library: %w", err)
		}
		for _, f := range clean {
			if err := q.InsertFolder(ctx, librarydb.InsertFolderParams{ID: db.NewID(), LibraryID: id, Root: f.Root, Path: f.Path}); err != nil {
				return fmt.Errorf("library: insert folder: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return Library{}, err
	}
	s.fireLibrariesChanged()
	return s.GetLibrary(ctx, SystemAccess, id)
}

// UpdateLibrary renames a library and replaces its folders. Folders kept
// (same root and path) keep their files and items; files of removed folders
// go, and items left without files are pruned at once; the ids of artwork
// rows removed with them are returned so the caller can delete the files.
func (s *Store) UpdateLibrary(ctx context.Context, id, name string, folders []Folder) (Library, []string, error) {
	name = strings.TrimSpace(name)
	if err := validateName(name); err != nil {
		return Library{}, nil, err
	}
	clean, err := validateFolders(folders)
	if err != nil {
		return Library{}, nil, err
	}
	var artwork []string
	err = s.tx(ctx, func(q *librarydb.Queries, tx *sql.Tx) error {
		if _, err := q.GetLibraryByID(ctx, id); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return fmt.Errorf("library: get library: %w", err)
		}
		if err := checkName(ctx, q, name, id); err != nil {
			return err
		}
		if err := checkOverlap(ctx, q, id, clean); err != nil {
			return err
		}
		if _, err := q.UpdateLibrary(ctx, librarydb.UpdateLibraryParams{Name: name, UpdatedAt: s.nowMs(), ID: id}); err != nil {
			return fmt.Errorf("library: update library: %w", err)
		}
		existing, err := q.ListFolders(ctx, id)
		if err != nil {
			return fmt.Errorf("library: list folders: %w", err)
		}
		want := map[Folder]bool{}
		for _, f := range clean {
			want[f] = true
		}
		removed := false
		for _, e := range existing {
			k := Folder{Root: e.Root, Path: e.Path}
			if want[k] {
				delete(want, k)
				continue
			}
			if err := q.DeleteFolder(ctx, e.ID); err != nil {
				return fmt.Errorf("library: delete folder: %w", err)
			}
			removed = true
		}
		for _, f := range clean {
			if !want[f] {
				continue
			}
			if err := q.InsertFolder(ctx, librarydb.InsertFolderParams{ID: db.NewID(), LibraryID: id, Root: f.Root, Path: f.Path}); err != nil {
				return fmt.Errorf("library: insert folder: %w", err)
			}
		}
		if removed {
			w := &Writer{s: s, q: q, tx: tx}
			res, err := w.PruneItems(ctx, id)
			if err != nil {
				return err
			}
			artwork = res.ArtworkIDs
			if err := w.RecomputeLibrary(ctx, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Library{}, nil, err
	}
	s.fireLibrariesChanged()
	lib, err := s.GetLibrary(ctx, SystemAccess, id)
	return lib, artwork, err
}

// DeleteLibrary deletes a library and everything in it, then the people,
// genres and studios no other library uses. It returns the ids of the
// artwork rows that went (the library's item artwork and those people's
// photos), so the caller can remove the files.
func (s *Store) DeleteLibrary(ctx context.Context, id string) ([]string, error) {
	var artwork []string
	err := s.tx(ctx, func(_ *librarydb.Queries, tx *sql.Tx) error {
		var err error
		artwork, err = s.DeleteLibraryIn(ctx, tx, id)
		return err
	})
	if err == nil {
		s.fireLibrariesChanged()
	}
	return artwork, err
}

// DeleteLibraryIn is DeleteLibrary in a transaction the caller holds (the
// core API's delete, which also audits it and moves the access revision
// on). The caller calls LibrariesChanged once it has committed.
func (s *Store) DeleteLibraryIn(ctx context.Context, tx *sql.Tx, id string) ([]string, error) {
	q := s.q.WithTx(tx)
	artwork, err := q.ListLibraryArtworkIDs(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("library: list artwork: %w", err)
	}
	w := &Writer{s: s, q: q, tx: tx}
	// ON DELETE CASCADE takes the items with no statement of their
	// own, so their search documents are listed first.
	items, err := q.LibraryItemKinds(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("library: list items: %w", err)
	}
	kinds := make([]librarydb.ItemKindsByIDsRow, len(items))
	for i, it := range items {
		kinds[i] = librarydb.ItemKindsByIDsRow(it)
	}
	if err := w.unindexItems(ctx, kinds); err != nil {
		return nil, err
	}
	n, err := q.DeleteLibrary(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("library: delete library: %w", err)
	}
	if n == 0 {
		return nil, ErrNotFound
	}
	photos, err := w.collectGarbage(ctx)
	if err != nil {
		return nil, err
	}
	return append(artwork, photos...), nil
}

// LibrariesChanged runs the OnLibrariesChanged hooks, for a change the
// store did not commit itself (DeleteLibraryIn).
func (s *Store) LibrariesChanged() { s.fireLibrariesChanged() }

// OnLibrariesChanged registers fn, called synchronously after a library is
// created, updated (name or folders) or deleted, once the change is
// committed. The file watcher uses it to follow libraries without a
// restart. fn must not block for long.
func (s *Store) OnLibrariesChanged(fn func()) {
	s.hookMu.Lock()
	s.libHooks = append(s.libHooks, fn)
	s.hookMu.Unlock()
}

func (s *Store) fireLibrariesChanged() {
	s.hookMu.RLock()
	hooks := append([]func(){}, s.libHooks...)
	s.hookMu.RUnlock()
	for _, h := range hooks {
		h()
	}
}

func validateName(name string) error {
	if name == "" || len(name) > 200 {
		return invalid("name must be 1 to 200 characters")
	}
	return nil
}

func checkName(ctx context.Context, q *librarydb.Queries, name, id string) error {
	n, err := q.LibraryNameTaken(ctx, librarydb.LibraryNameTakenParams{Name: name, ID: id})
	if err != nil {
		return fmt.Errorf("library: check name: %w", err)
	}
	if n > 0 {
		return fmt.Errorf("%w: a library named %q exists", ErrConflict, name)
	}
	return nil
}

// validateFolders checks each folder's root and path and that no two given
// folders overlap. It returns the folders with paths cleaned.
func validateFolders(folders []Folder) ([]Folder, error) {
	if len(folders) == 0 {
		return nil, invalid("a library needs at least one folder")
	}
	out := make([]Folder, 0, len(folders))
	for _, f := range folders {
		if f.Root == "" || strings.ContainsAny(f.Root, `/\`) || f.Root == "." || f.Root == ".." {
			return nil, invalid("folder root must be a configured media root name")
		}
		p := f.Path
		if p == "" {
			p = "."
		}
		if strings.Contains(p, `\`) || strings.ContainsRune(p, 0) || path.IsAbs(p) || path.Clean(p) != p {
			return nil, invalid("folder path must be a clean relative path")
		}
		for _, seg := range strings.Split(p, "/") {
			if seg == ".." {
				return nil, invalid("folder path must not contain ..")
			}
		}
		nf := Folder{Root: f.Root, Path: p}
		for _, o := range out {
			if overlaps(o, nf) {
				return nil, invalid(fmt.Sprintf("folders %s:%s and %s:%s overlap", o.Root, o.Path, nf.Root, nf.Path))
			}
		}
		out = append(out, nf)
	}
	return out, nil
}

func checkOverlap(ctx context.Context, q *librarydb.Queries, libraryID string, folders []Folder) error {
	others, err := q.ListOtherFolders(ctx, libraryID)
	if err != nil {
		return fmt.Errorf("library: list folders: %w", err)
	}
	for _, o := range others {
		of := Folder{Root: o.Root, Path: o.Path}
		for _, f := range folders {
			if overlaps(of, f) {
				return fmt.Errorf("%w: folder %s:%s overlaps a folder of another library", ErrConflict, f.Root, f.Path)
			}
		}
	}
	return nil
}

// overlaps reports whether two clean folders share files: same root and one
// path equal to or inside the other.
func overlaps(a, b Folder) bool {
	if a.Root != b.Root {
		return false
	}
	if a.Path == "." || b.Path == "." || a.Path == b.Path {
		return true
	}
	return strings.HasPrefix(a.Path, b.Path+"/") || strings.HasPrefix(b.Path, a.Path+"/")
}

// Counts returns the totals for the admin status page.
func (s *Store) Counts(ctx context.Context) (Counts, error) {
	var c Counts
	var err error
	if c.Libraries, err = s.q.CountLibraries(ctx); err != nil {
		return Counts{}, fmt.Errorf("library: count libraries: %w", err)
	}
	kinds, err := s.q.CountItemsByKind(ctx)
	if err != nil {
		return Counts{}, fmt.Errorf("library: count items: %w", err)
	}
	c.ItemsByKind = map[string]int64{}
	for _, k := range kinds {
		c.ItemsByKind[k.Kind] = k.N
	}
	files, err := s.q.CountFiles(ctx)
	if err != nil {
		return Counts{}, fmt.Errorf("library: count files: %w", err)
	}
	c.Files = files.Files
	c.MissingFiles = toInt64(files.Missing)
	return c, nil
}

func toInt64(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		return int64(n)
	}
	return 0
}
