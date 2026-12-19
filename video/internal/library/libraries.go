package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// ListLibraries returns the libraries visible to a, by name (then id:
// names are unique only per owner), with folders and item counts.
func (s *Store) ListLibraries(ctx context.Context, a access.Set) ([]Library, error) {
	return s.listLibraries(ctx, a, a.Unrestricted())
}

// AdminLibraries bypasses the caller's access set because the admin console
// lists every library, including those the administrator cannot browse.
func (s *Store) AdminLibraries(ctx context.Context) ([]Library, error) {
	return s.listLibraries(ctx, access.Set{}, true)
}

// listLibraries ignores the access filter when all is set because the admin
// console and server maintenance need the full library list.
func (s *Store) listLibraries(ctx context.Context, a access.Set, all bool) ([]Library, error) {
	rows, err := s.q.ListVisibleLibraries(ctx, librarydb.ListVisibleLibrariesParams{System: boolInt(all), Libs: idsJSON(a.View.Libraries)})
	if err != nil {
		return nil, fmt.Errorf("library: list libraries: %w", err)
	}
	libs := make([]Library, len(rows))
	for i, r := range rows {
		libs[i] = Library{ID: r.ID, CanDownload: a.Can(access.Download, access.Ref{LibraryID: r.ID}), Name: r.Name, Kind: r.Kind, OwnerID: r.OwnerID, OwnerName: r.OwnerName, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
	}
	if err := s.fillLibraries(ctx, libs); err != nil {
		return nil, err
	}
	return libs, nil
}

// GetLibrary returns one visible library or ErrNotFound.
func (s *Store) GetLibrary(ctx context.Context, a access.Set, id string) (Library, error) {
	if !a.Can(access.View, access.Ref{LibraryID: id}) {
		return Library{}, ErrNotFound
	}
	l, err := s.AdminLibrary(ctx, id)
	l.CanDownload = a.Can(access.Download, access.Ref{LibraryID: id})
	return l, err
}

// AdminLibrary reads metadata without an access check so the admin console
// can inspect any library it lists. Browse callers check access in GetLibrary.
func (s *Store) AdminLibrary(ctx context.Context, id string) (Library, error) {
	r, err := s.q.GetLibraryWithOwner(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Library{}, ErrNotFound
	}
	if err != nil {
		return Library{}, fmt.Errorf("library: get library: %w", err)
	}
	libs := []Library{{ID: r.ID, Name: r.Name, Kind: r.Kind, OwnerID: r.OwnerID, OwnerName: r.OwnerName, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}}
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

// CreateLibraryIn attaches a new library's folders in the transaction
// that creates it, which the caller holds: core/access's create, which
// inserts the library row, audits it and moves the access revision on.
// ErrInvalid for a bad folder, ErrConflict for one that overlaps a folder
// in use. The caller calls LibrariesChanged once it has committed.
func (s *Store) CreateLibraryIn(ctx context.Context, tx *sql.Tx, id string, folders []Folder) error {
	clean, err := validateFolders(folders)
	if err != nil {
		return err
	}
	q := s.q.WithTx(tx)
	if err := checkOverlap(ctx, q, id, clean); err != nil {
		return err
	}
	for _, f := range clean {
		if err := q.InsertFolder(ctx, librarydb.InsertFolderParams{ID: db.NewID(), LibraryID: id, Root: f.Root, Path: f.Path}); err != nil {
			return fmt.Errorf("library: insert folder: %w", err)
		}
	}
	return nil
}

// ReplaceFoldersIn replaces a library's folders in a transaction the
// caller holds (core/access's update, so a rename and a folder change land
// together). Folders kept (same root and path) keep their files and items;
// files of removed folders go, and items left without files are pruned at
// once; the ids of artwork rows removed with them are returned so the
// caller can delete the files. The caller calls LibrariesChanged once it
// has committed.
func (s *Store) ReplaceFoldersIn(ctx context.Context, tx *sql.Tx, id string, folders []Folder) ([]string, error) {
	clean, err := validateFolders(folders)
	if err != nil {
		return nil, err
	}
	q := s.q.WithTx(tx)
	if _, err := q.GetLibraryByID(ctx, id); errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}
	if err := checkOverlap(ctx, q, id, clean); err != nil {
		return nil, err
	}
	existing, err := q.ListFolders(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("library: list folders: %w", err)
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
			return nil, fmt.Errorf("library: delete folder: %w", err)
		}
		removed = true
	}
	for _, f := range clean {
		if !want[f] {
			continue
		}
		if err := q.InsertFolder(ctx, librarydb.InsertFolderParams{ID: db.NewID(), LibraryID: id, Root: f.Root, Path: f.Path}); err != nil {
			return nil, fmt.Errorf("library: insert folder: %w", err)
		}
	}
	if !removed {
		return nil, nil
	}
	w := &Writer{s: s, q: q, tx: tx}
	res, err := w.PruneItems(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := w.RecomputeLibrary(ctx, id); err != nil {
		return nil, err
	}
	return res.ArtworkIDs, nil
}

// DeleteLibraryIn deletes a library and everything in it, then the
// people, genres and studios no other library uses, in a transaction the
// caller holds: core/access's delete, which also audits it and moves the
// access revision on. It returns the ids of the artwork rows that went
// (the library's item artwork and those people's photos), so the caller
// can remove the files; the caller calls LibrariesChanged once it has
// committed.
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
// store did not commit itself (CreateLibraryIn, ReplaceFoldersIn,
// DeleteLibraryIn).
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
