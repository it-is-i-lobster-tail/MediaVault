package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// Writer performs scanner writes inside one transaction. Get one from
// Store.Write. The function given to Write must do no file or network I/O:
// SQLite has one writer and the transaction blocks every other write.
//
// Every setter compares with the stored rows first and writes nothing when
// nothing changed, so a rescan of an unchanged library leaves the library
// tables as they were. Changes reports how many rows were actually written.
type Writer struct {
	s       *Store
	q       *librarydb.Queries
	tx      *sql.Tx
	changes int64
}

// Write runs fn in one short write transaction, committing if fn returns nil.
//
// **Inside fn use only the Writer, never a Store method.** Store methods run
// on another connection, outside the transaction: on a file database a read
// does not see the transaction's own rows and a write waits for the writer
// gate the transaction holds (db.Tx) until its context ends; on the
// single-connection memory database any Store call blocks until its context
// ends. The Writer carries
// the reads a scan needs while writing (KnownFiles, ItemKeys, FileProbes,
// UnprobedFiles, LibraryArtwork, ItemArtwork, PersonArtwork).
func (s *Store) Write(ctx context.Context, fn func(w *Writer) error) error {
	return s.tx(ctx, func(q *librarydb.Queries, tx *sql.Tx) error {
		return fn(&Writer{s: s, q: q, tx: tx})
	})
}

// Changes is the number of rows this Writer inserted, updated or deleted so
// far. Setters called with what is already stored add nothing; derived
// columns refreshed by RecomputeLibrary and RecomputeItems are not counted.
func (w *Writer) Changes() int64 { return w.changes }

func (w *Writer) changed(n int64) { w.changes += n }

// KnownFile is a media_files row as the scanner needs it for diffing.
type KnownFile struct {
	ID           string
	RelPath      string
	FileKey      string
	Size         int64
	Mtime        int64
	ItemID       string
	ProbedAt     *int64
	MissingSince *int64
	ProbeError   string // the last probe's error, "" when it succeeded or never ran
	// ProbeErrorCode is the machine code of ProbeError (a worker error
	// code), "" when unknown.
	ProbeErrorCode string
}

// KnownFiles lists the media files recorded for a library folder.
func (s *Store) KnownFiles(ctx context.Context, folderID string) ([]KnownFile, error) {
	return knownFiles(ctx, s.q, folderID)
}

// KnownFiles is Store.KnownFiles inside the transaction.
func (w *Writer) KnownFiles(ctx context.Context, folderID string) ([]KnownFile, error) {
	return knownFiles(ctx, w.q, folderID)
}

func knownFiles(ctx context.Context, q *librarydb.Queries, folderID string) ([]KnownFile, error) {
	rows, err := q.ListKnownFiles(ctx, folderID)
	if err != nil {
		return nil, fmt.Errorf("library: list known files: %w", err)
	}
	out := make([]KnownFile, len(rows))
	for i, r := range rows {
		out[i] = KnownFile{
			ID: r.ID, RelPath: r.RelPath, FileKey: r.FileKey, Size: r.Size, Mtime: r.Mtime,
			ItemID: r.ItemID.String, ProbedAt: int64Ptr(r.ProbedAt), MissingSince: int64Ptr(r.MissingSince),
			ProbeError: r.ProbeError.String, ProbeErrorCode: r.ProbeErrorCode.String,
		}
	}
	return out, nil
}

// MediaFileInput identifies a file found by a scan.
type MediaFileInput struct {
	LibraryID string
	FolderID  string
	RelPath   string
	FileKey   string
	Size      int64
	Mtime     int64
}

// UpsertMediaFile records a file by (folder, rel_path) and returns its id.
// A known file is un-marked missing; if its size or mtime changed, its
// probed_at is cleared so it is probed again. The folder must belong to
// LibraryID (ErrNotFound for an unknown folder, ErrInvalid for another
// library's).
func (w *Writer) UpsertMediaFile(ctx context.Context, in MediaFileInput) (string, error) {
	f, err := w.q.GetFolder(ctx, in.FolderID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("library: upsert media file: folder: %w", ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("library: upsert media file: %w", err)
	}
	if f.LibraryID != in.LibraryID {
		return "", invalid("the folder belongs to another library")
	}
	cur, err := w.q.GetMediaFileByPath(ctx, librarydb.GetMediaFileByPathParams{FolderID: in.FolderID, RelPath: in.RelPath})
	if err == nil && cur.FileKey == in.FileKey && cur.Size == in.Size && cur.Mtime == in.Mtime && !cur.MissingSince.Valid {
		return cur.ID, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("library: upsert media file %q: %w", in.RelPath, err)
	}
	id, err := w.q.UpsertMediaFile(ctx, librarydb.UpsertMediaFileParams{
		ID: db.NewID(), LibraryID: in.LibraryID, FolderID: in.FolderID, RelPath: in.RelPath,
		FileKey: in.FileKey, Size: in.Size, Mtime: in.Mtime, Now: w.s.nowMs(),
	})
	if err != nil {
		return "", dbErr(fmt.Sprintf("upsert media file %q", in.RelPath), err)
	}
	w.changed(1)
	return id, nil
}

// fileLibrary returns the library of a media file, or ErrNotFound.
func (w *Writer) fileLibrary(ctx context.Context, id string) (string, error) {
	lib, err := w.q.GetMediaFileLibrary(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("library: media file: %w", ErrNotFound)
	}
	if err != nil {
		return "", fmt.Errorf("library: get media file: %w", err)
	}
	return lib, nil
}

// MoveMediaFile follows a rename: the file keeps its id, item and probe.
// The target folder must be in the file's library; a path already taken is
// ErrConflict.
func (w *Writer) MoveMediaFile(ctx context.Context, id, folderID, relPath string) error {
	lib, err := w.fileLibrary(ctx, id)
	if err != nil {
		return err
	}
	f, err := w.q.GetFolder(ctx, folderID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("library: move media file: folder: %w", ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("library: move media file: %w", err)
	}
	if f.LibraryID != lib {
		return invalid("a media file cannot move to another library's folder")
	}
	n, err := w.q.MoveMediaFile(ctx, librarydb.MoveMediaFileParams{FolderID: folderID, RelPath: relPath, ID: id})
	if err != nil {
		return dbErr("move media file", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	w.changed(n)
	return nil
}

// ProbeData is what the scanner keeps from a worker probe.
type ProbeData struct {
	Container  string
	DurationMs *int64
	BitRate    *int64
	Probe      json.RawMessage // the worker.ProbeResult, stored verbatim
}

// MaxProbeBytes caps the stored probe JSON of one media file.
const MaxProbeBytes = 1 << 20

// SetProbeResult stores a successful probe and clears any probe error.
// Probe must be valid JSON of at most MaxProbeBytes (or empty).
func (w *Writer) SetProbeResult(ctx context.Context, mediaFileID string, p ProbeData) error {
	if len(p.Probe) > MaxProbeBytes {
		return invalid(fmt.Sprintf("probe result is %d bytes, over the %d byte limit", len(p.Probe), MaxProbeBytes))
	}
	if len(p.Probe) > 0 && !json.Valid(p.Probe) {
		return invalid("probe result is not valid JSON")
	}
	n, err := w.q.SetProbeResult(ctx, librarydb.SetProbeResultParams{
		Container:  nullStr(p.Container),
		DurationMs: nullInt64(p.DurationMs),
		BitRate:    nullInt64(p.BitRate),
		Probe:      sql.NullString{String: string(p.Probe), Valid: len(p.Probe) > 0},
		Now:        sql.NullInt64{Int64: w.s.nowMs(), Valid: true},
		ID:         mediaFileID,
	})
	if err != nil {
		return fmt.Errorf("library: set probe result: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	w.changed(n)
	return nil
}

// SetProbeError records a failed probe without an error code; see
// SetProbeFailure.
func (w *Writer) SetProbeError(ctx context.Context, mediaFileID, msg string) error {
	return w.SetProbeFailure(ctx, mediaFileID, "", msg)
}

// SetProbeFailure records a failed probe with its machine code. probed_at is
// set, so the file is not probed again until it changes, unless code is
// transient ("timeout", "busy", "unavailable"): UnprobedFiles lists those on
// every scan.
func (w *Writer) SetProbeFailure(ctx context.Context, mediaFileID, code, msg string) error {
	n, err := w.q.SetProbeError(ctx, librarydb.SetProbeErrorParams{ProbeError: nullStr(msg), ProbeErrorCode: nullStr(code),
		Now: sql.NullInt64{Int64: w.s.nowMs(), Valid: true}, ID: mediaFileID})
	if err != nil {
		return fmt.Errorf("library: set probe error: %w", err)
	}
	if n == 0 {
		return ErrNotFound
	}
	w.changed(n)
	return nil
}

// MarkFilesMissing sets missing_since on files a scan could not find (files
// already missing keep their original time).
func (w *Writer) MarkFilesMissing(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	n, err := w.q.MarkFilesMissing(ctx, librarydb.MarkFilesMissingParams{Now: sql.NullInt64{Int64: w.s.nowMs(), Valid: true}, Ids: idsJSON(ids)})
	if err != nil {
		return 0, fmt.Errorf("library: mark files missing: %w", err)
	}
	w.changed(n)
	return n, nil
}

// DeleteFilesMissingBefore deletes files of a library that have been
// missing since before t (typically the start of the previous scan).
func (w *Writer) DeleteFilesMissingBefore(ctx context.Context, libraryID string, t int64) (int64, error) {
	n, err := w.q.DeleteFilesMissingBefore(ctx, librarydb.DeleteFilesMissingBeforeParams{LibraryID: libraryID, Before: sql.NullInt64{Int64: t, Valid: true}})
	if err != nil {
		return 0, fmt.Errorf("library: delete missing files: %w", err)
	}
	w.changed(n)
	return n, nil
}

// DeleteMediaFiles deletes the given media files (their subtitles go with
// them) and returns how many were deleted.
func (w *Writer) DeleteMediaFiles(ctx context.Context, ids []string) (int64, error) {
	var total int64
	const chunk = 500
	for len(ids) > 0 {
		n := min(chunk, len(ids))
		d, err := w.q.DeleteMediaFilesByIDs(ctx, idsJSON(ids[:n]))
		if err != nil {
			return total, fmt.Errorf("library: delete media files: %w", err)
		}
		total += d
		ids = ids[n:]
	}
	w.changed(total)
	return total, nil
}

// AttachMediaFile makes a file a version (versionName) and part (partIndex,
// 0 = not multi-part) of an item; itemID "" detaches it. The item must be in
// the file's library.
func (w *Writer) AttachMediaFile(ctx context.Context, mediaFileID, itemID, versionName string, partIndex int) error {
	lib, err := w.fileLibrary(ctx, mediaFileID)
	if err != nil {
		return err
	}
	if itemID != "" {
		it, err := w.q.GetItemLibraryKind(ctx, itemID)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("library: attach media file: item: %w", ErrNotFound)
		}
		if err != nil {
			return fmt.Errorf("library: attach media file: %w", err)
		}
		if it.LibraryID != lib {
			return invalid("a media file cannot belong to an item of another library")
		}
	}
	n, err := w.q.AttachMediaFile(ctx, librarydb.AttachMediaFileParams{
		ItemID: nullStr(itemID), VersionName: versionName, PartIndex: int64(partIndex), ID: mediaFileID,
	})
	if err != nil {
		return dbErr("attach media file", err)
	}
	w.changed(n)
	return nil
}

// ItemInput carries every metadata column of an item. Empty strings and nil
// pointers are stored as NULL; an update overwrites all fields.
type ItemInput struct {
	LibraryID       string
	Kind            string
	ScanKey         string
	ParentID        string
	SeriesID        string
	Title           string
	SortTitle       string // default SortTitle(Title); folded like it either way
	OriginalTitle   string
	Overview        string
	Tagline         string
	Year            *int
	Premiered       string
	Ended           string
	OfficialRating  string
	CommunityRating *float64
	SeasonNumber    *int
	IndexNumber     *int
	IndexNumberEnd  *int
	ExtraKind       string
	ExternalIDs     map[string]string
}

// parentKinds lists, per item kind, the kinds its parent may have. A kind
// without an entry has no parent.
var parentKinds = map[string][]string{
	ItemSeason:  {ItemSeries},
	ItemEpisode: {ItemSeason, ItemSeries},
	ItemExtra:   {ItemMovie, ItemSeries, ItemSeason},
	ItemVideo:   {ItemChannel},
}

// seriesKinds are the kinds that may carry a series_id.
var seriesKinds = []string{ItemSeason, ItemEpisode, ItemExtra}

// checkRefs validates ParentID and SeriesID: they must be items of the same
// library and of a kind that fits (ErrNotFound for an unknown item,
// ErrInvalid otherwise).
func (w *Writer) checkRefs(ctx context.Context, in ItemInput) error {
	ref := func(id, what string) (librarydb.GetItemLibraryKindRow, error) {
		r, err := w.q.GetItemLibraryKind(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return r, fmt.Errorf("library: upsert item: %s: %w", what, ErrNotFound)
		}
		if err != nil {
			return r, fmt.Errorf("library: upsert item: %s: %w", what, err)
		}
		if r.LibraryID != in.LibraryID {
			return r, invalid(fmt.Sprintf("the %s is in another library", what))
		}
		return r, nil
	}
	if in.ParentID != "" {
		p, err := ref(in.ParentID, "parent")
		if err != nil {
			return err
		}
		if !slices.Contains(parentKinds[in.Kind], p.Kind) {
			return invalid(fmt.Sprintf("a %s cannot have a %s as its parent", in.Kind, p.Kind))
		}
	}
	if in.SeriesID != "" {
		if !slices.Contains(seriesKinds, in.Kind) {
			return invalid(fmt.Sprintf("a %s has no series", in.Kind))
		}
		sr, err := ref(in.SeriesID, "series")
		if err != nil {
			return err
		}
		if sr.Kind != ItemSeries {
			return invalid("series_id must name a series")
		}
	}
	return nil
}

// UpsertItem finds the item by (library, kind, scan_key) and updates its
// metadata, or creates it. The id and added_at are stable across rescans.
// When every field equals the stored row nothing is written (updated_at
// stays). The search index is updated in the same transaction when a
// searchable field changed.
func (w *Writer) UpsertItem(ctx context.Context, in ItemInput) (id string, created bool, err error) {
	if !slices.Contains(itemKinds, in.Kind) {
		return "", false, invalid("unknown item kind")
	}
	if in.LibraryID == "" || in.ScanKey == "" || strings.TrimSpace(in.Title) == "" {
		return "", false, invalid("item needs a library, scan key and title")
	}
	if err := w.checkRefs(ctx, in); err != nil {
		return "", false, err
	}
	sortTitle := foldKey(in.SortTitle)
	if in.SortTitle == "" {
		sortTitle = SortTitle(in.Title)
	}
	ext := in.ExternalIDs
	if ext == nil {
		ext = map[string]string{}
	}
	extJSON, err := json.Marshal(ext) // map keys are sorted: the encoding is stable
	if err != nil {
		return "", false, fmt.Errorf("library: encode external ids: %w", err)
	}
	now := w.s.nowMs()
	want := librarydb.UpdateItemParams{
		ParentID: nullStr(in.ParentID), SeriesID: nullStr(in.SeriesID),
		Title: in.Title, SortTitle: sortTitle, OriginalTitle: nullStr(in.OriginalTitle),
		Overview: nullStr(in.Overview), Tagline: nullStr(in.Tagline), Year: nullInt(in.Year),
		Premiered: nullStr(in.Premiered), Ended: nullStr(in.Ended), OfficialRating: nullStr(in.OfficialRating),
		CommunityRating: nullFloat(in.CommunityRating), SeasonNumber: nullInt(in.SeasonNumber),
		IndexNumber: nullInt(in.IndexNumber), IndexNumberEnd: nullInt(in.IndexNumberEnd),
		ExtraKind: nullStr(in.ExtraKind), ExternalIds: string(extJSON), UpdatedAt: now,
	}
	cur, err := w.q.GetItemByScanKey(ctx, librarydb.GetItemByScanKeyParams{LibraryID: in.LibraryID, Kind: in.Kind, ScanKey: in.ScanKey})
	reindex := true
	switch {
	case errors.Is(err, sql.ErrNoRows):
		id, created = db.NewID(), true
		err = w.q.InsertItem(ctx, librarydb.InsertItemParams{
			ID: id, LibraryID: in.LibraryID, Kind: in.Kind, ParentID: want.ParentID, SeriesID: want.SeriesID,
			ScanKey: in.ScanKey, Title: want.Title, SortTitle: want.SortTitle, OriginalTitle: want.OriginalTitle,
			Overview: want.Overview, Tagline: want.Tagline, Year: want.Year,
			Premiered: want.Premiered, Ended: want.Ended, OfficialRating: want.OfficialRating,
			CommunityRating: want.CommunityRating, SeasonNumber: want.SeasonNumber,
			IndexNumber: want.IndexNumber, IndexNumberEnd: want.IndexNumberEnd,
			ExtraKind: want.ExtraKind, ExternalIds: want.ExternalIds, AddedAt: now,
		})
	case err == nil:
		id = cur.ID
		if sameItem(cur, want) {
			return id, false, nil
		}
		reindex = cur.Title != want.Title || cur.OriginalTitle != want.OriginalTitle || cur.Overview != want.Overview
		want.ID = id
		err = w.q.UpdateItem(ctx, want)
	}
	if err != nil {
		return "", false, dbErr(fmt.Sprintf("upsert item %q", in.ScanKey), err)
	}
	w.changed(1)
	if reindex {
		if err := w.indexItem(ctx, id); err != nil {
			return "", false, err
		}
	}
	return id, created, nil
}

// sameItem reports whether the stored row already holds every field of want.
func sameItem(cur librarydb.GetItemByScanKeyRow, want librarydb.UpdateItemParams) bool {
	return cur.ParentID == want.ParentID && cur.SeriesID == want.SeriesID && cur.Title == want.Title &&
		cur.SortTitle == want.SortTitle && cur.OriginalTitle == want.OriginalTitle && cur.Overview == want.Overview &&
		cur.Tagline == want.Tagline && cur.Year == want.Year && cur.Premiered == want.Premiered &&
		cur.Ended == want.Ended && cur.OfficialRating == want.OfficialRating &&
		cur.CommunityRating == want.CommunityRating && cur.SeasonNumber == want.SeasonNumber &&
		cur.IndexNumber == want.IndexNumber && cur.IndexNumberEnd == want.IndexNumberEnd &&
		cur.ExtraKind == want.ExtraKind && cur.ExternalIds == want.ExternalIds
}

// searchableKinds are the item kinds kept in search_index.
var searchableKinds = []string{ItemMovie, ItemSeries, ItemEpisode, ItemVideo, ItemChannel}

// indexItem rewrites an item's search_index row.
func (w *Writer) indexItem(ctx context.Context, id string) error {
	if err := w.unindex(ctx, id); err != nil {
		return err
	}
	it, err := w.q.GetItemForSearch(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("library: index item: %w", ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("library: read item for search: %w", err)
	}
	if !slices.Contains(searchableKinds, it.Kind) {
		return nil
	}
	names, err := w.q.ItemPeopleNames(ctx, id)
	if err != nil {
		return fmt.Errorf("library: read item people: %w", err)
	}
	return w.index(ctx, searchRow{
		Title: it.Title, OriginalTitle: it.OriginalTitle.String, Overview: it.Overview.String,
		People: names, RefID: id, RefKind: it.Kind, LibraryID: it.LibraryID,
	})
}

// index adds a search_index row and its search_refs entry.
func (w *Writer) index(ctx context.Context, row searchRow) error {
	doc, err := w.q.NextSearchDoc(ctx)
	if err != nil {
		return fmt.Errorf("library: allocate search row: %w", err)
	}
	if w.s.pg {
		_, err = w.tx.ExecContext(ctx, db.InsertSearchRowPostgres, doc, row.Title, row.OriginalTitle, row.Overview,
			row.People, row.RefID, row.RefKind, row.LibraryID,
			db.SearchTerms(row.Title+" "+row.OriginalTitle), db.SearchTerms(row.People), db.SearchTerms(row.Overview))
	} else {
		_, err = w.tx.ExecContext(ctx, insertSearchRowSQL, doc, row.Title, row.OriginalTitle, row.Overview,
			row.People, row.RefID, row.RefKind, row.LibraryID)
	}
	if err != nil {
		return fmt.Errorf("library: insert search row: %w", err)
	}
	if err := w.q.InsertSearchRef(ctx, librarydb.InsertSearchRefParams{RefID: row.RefID, DocID: doc}); err != nil {
		return fmt.Errorf("library: insert search ref: %w", err)
	}
	return nil
}

// searchRow is one search_index row.
type searchRow struct {
	Title, OriginalTitle, Overview, People string
	RefID, RefKind, LibraryID              string
}

// The statements that address search_index by rowid are hand-written:
// sqlc does not know the FTS5 table's rowid. Their text is constant. On
// Postgres the table has a rowid column, so only the insert differs
// (db.InsertSearchRowPostgres).
const (
	insertSearchRowSQL = `INSERT INTO search_index (rowid, title, original_title, overview, people, ref_id, ref_kind, library_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	deleteSearchRowSQL        = `DELETE FROM search_index WHERE rowid = ?`
	deleteOrphanSearchRowsSQL = `DELETE FROM search_index WHERE rowid IN (
    SELECT r.doc_id FROM search_refs r
    WHERE r.ref_id NOT IN (SELECT id FROM items) AND r.ref_id NOT IN (SELECT id FROM people))`
)

// unindex removes the search_index row of an item or person, if any.
func (w *Writer) unindex(ctx context.Context, refID string) error {
	doc, err := w.q.GetSearchDoc(ctx, refID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("library: find search row: %w", err)
	}
	if _, err := w.tx.ExecContext(ctx, deleteSearchRowSQL, doc); err != nil {
		return fmt.Errorf("library: delete search row: %w", err)
	}
	if err := w.q.DeleteSearchRef(ctx, refID); err != nil {
		return fmt.Errorf("library: delete search ref: %w", err)
	}
	return nil
}

// dropOrphanSearchRows removes search rows whose item or person is gone,
// including descendants removed by ON DELETE CASCADE.
func dropOrphanSearchRows(ctx context.Context, q *librarydb.Queries, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, deleteOrphanSearchRowsSQL); err != nil {
		return fmt.Errorf("library: delete orphan search rows: %w", err)
	}
	if err := q.DeleteOrphanSearchRefs(ctx); err != nil {
		return fmt.Errorf("library: delete orphan search refs: %w", err)
	}
	return nil
}

// CreditInput is one credit for SetItemPeople.
type CreditInput struct {
	Name      string
	Role      string // actor | director | writer | producer | creator | guest
	Character string
	Position  int
}

var creditRoles = []string{"actor", "director", "writer", "producer", "creator", "guest"}

// SetItemPeople replaces an item's credits, finding or creating each person
// by name key (Unicode case and Latin diacritics ignored). It returns the
// person id of each credit, in input order ("" for skipped blank names).
// A credit repeated with the same person, role and character keeps its
// first position. Nothing is written when the credits are unchanged.
func (w *Writer) SetItemPeople(ctx context.Context, itemID string, credits []CreditInput) ([]string, error) {
	type key struct{ person, role, character string }
	ids := make([]string, len(credits))
	var want []librarydb.ListItemCreditRowsRow
	seen := map[key]bool{}
	for i, c := range credits {
		name := strings.TrimSpace(c.Name)
		if name == "" {
			continue
		}
		if !slices.Contains(creditRoles, c.Role) {
			return nil, invalid("unknown credit role")
		}
		pid, err := w.findOrCreatePerson(ctx, name)
		if err != nil {
			return nil, err
		}
		ids[i] = pid
		k := key{pid, c.Role, strings.TrimSpace(c.Character)}
		if seen[k] {
			continue
		}
		seen[k] = true
		want = append(want, librarydb.ListItemCreditRowsRow{PersonID: pid, Role: k.role, Character: k.character, Position: int64(c.Position)})
	}
	cur, err := w.q.ListItemCreditRows(ctx, itemID)
	if err != nil {
		return nil, fmt.Errorf("library: read credits: %w", err)
	}
	slices.SortFunc(want, func(a, b librarydb.ListItemCreditRowsRow) int {
		return strings.Compare(a.PersonID+"\x00"+a.Role+"\x00"+a.Character, b.PersonID+"\x00"+b.Role+"\x00"+b.Character)
	})
	if slices.Equal(cur, want) {
		return ids, nil
	}
	if err := w.q.DeleteItemPeople(ctx, itemID); err != nil {
		return nil, fmt.Errorf("library: clear credits: %w", err)
	}
	for _, c := range want {
		err := w.q.InsertItemPerson(ctx, librarydb.InsertItemPersonParams{
			ItemID: itemID, PersonID: c.PersonID, Role: c.Role, Character: c.Character, Position: c.Position,
		})
		if err != nil {
			return nil, dbErr("insert credit", err)
		}
	}
	w.changed(int64(len(cur) + len(want)))
	if err := w.indexItem(ctx, itemID); err != nil {
		return nil, err
	}
	return ids, nil
}

func (w *Writer) findOrCreatePerson(ctx context.Context, name string) (string, error) {
	key := nameKey(name)
	id, err := w.q.FindPerson(ctx, key)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("library: find person: %w", err)
	}
	id = db.NewID()
	if err := w.q.InsertPerson(ctx, librarydb.InsertPersonParams{ID: id, Name: name, NameKey: key, SortName: personSortName(name)}); err != nil {
		return "", dbErr("insert person", err)
	}
	w.changed(1)
	if err := w.index(ctx, searchRow{Title: name, RefID: id, RefKind: "person"}); err != nil {
		return "", err
	}
	return id, nil
}

// personSortName sorts people by name as written (folded like titles);
// "last, first" heuristics get names from other cultures wrong.
func personSortName(name string) string { return nameKey(name) }

// SetItemGenres replaces an item's genres, finding or creating each by name
// key. Nothing is written when the set is unchanged.
func (w *Writer) SetItemGenres(ctx context.Context, itemID string, names []string) error {
	return w.setNamed(ctx, itemID, names, namedTable{
		what: "genre",
		find: w.q.FindGenre,
		insert: func(ctx context.Context, id, name, key string) error {
			return w.q.InsertGenre(ctx, librarydb.InsertGenreParams{ID: id, Name: name, NameKey: key})
		},
		list:  w.q.ListItemGenreIDs,
		clear: w.q.DeleteItemGenres,
		link: func(ctx context.Context, itemID, id string) error {
			return w.q.InsertItemGenre(ctx, librarydb.InsertItemGenreParams{ItemID: itemID, GenreID: id})
		},
	})
}

// SetItemStudios replaces an item's studios, finding or creating each by
// name key. Nothing is written when the set is unchanged.
func (w *Writer) SetItemStudios(ctx context.Context, itemID string, names []string) error {
	return w.setNamed(ctx, itemID, names, namedTable{
		what: "studio",
		find: w.q.FindStudio,
		insert: func(ctx context.Context, id, name, key string) error {
			return w.q.InsertStudio(ctx, librarydb.InsertStudioParams{ID: id, Name: name, NameKey: key})
		},
		list:  w.q.ListItemStudioIDs,
		clear: w.q.DeleteItemStudios,
		link: func(ctx context.Context, itemID, id string) error {
			return w.q.InsertItemStudio(ctx, librarydb.InsertItemStudioParams{ItemID: itemID, StudioID: id})
		},
	})
}

// namedTable is the genre or studio flavour of setNamed.
type namedTable struct {
	what   string
	find   func(ctx context.Context, key string) (string, error)
	insert func(ctx context.Context, id, name, key string) error
	list   func(ctx context.Context, itemID string) ([]string, error)
	clear  func(ctx context.Context, itemID string) error
	link   func(ctx context.Context, itemID, id string) error
}

func (w *Writer) setNamed(ctx context.Context, itemID string, names []string, t namedTable) error {
	var want []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		key := nameKey(n)
		id, err := t.find(ctx, key)
		if errors.Is(err, sql.ErrNoRows) {
			id = db.NewID()
			if err = t.insert(ctx, id, n, key); err == nil {
				w.changed(1)
			}
		}
		if err != nil {
			return dbErr("find or create "+t.what, err)
		}
		if !slices.Contains(want, id) {
			want = append(want, id)
		}
	}
	cur, err := t.list(ctx, itemID)
	if err != nil {
		return fmt.Errorf("library: read %ss: %w", t.what, err)
	}
	slices.Sort(want)
	if slices.Equal(cur, want) {
		return nil
	}
	if err := t.clear(ctx, itemID); err != nil {
		return fmt.Errorf("library: clear %ss: %w", t.what, err)
	}
	for _, id := range want {
		if err := t.link(ctx, itemID, id); err != nil {
			return dbErr("insert item "+t.what, err)
		}
	}
	w.changed(int64(len(cur) + len(want)))
	return nil
}

// SubtitleInput is an external subtitle file found next to a media file.
type SubtitleInput struct {
	RelPath  string // relative to the library folder
	Format   string
	Language string
	Title    string
	Forced   bool
	SDH      bool
	Default  bool
}

// SetSubtitles replaces the external subtitles of a media file. A subtitle
// whose path is already recorded keeps its id (and is updated only if a
// field changed); a path listed twice is ErrInvalid.
func (w *Writer) SetSubtitles(ctx context.Context, mediaFileID string, subs []SubtitleInput) error {
	cur, err := w.q.ListSubtitleRows(ctx, mediaFileID)
	if err != nil {
		return fmt.Errorf("library: read subtitles: %w", err)
	}
	byPath := make(map[string]librarydb.ListSubtitleRowsRow, len(cur))
	for _, r := range cur {
		byPath[r.RelPath] = r
	}
	keep := map[string]bool{}
	for _, sub := range subs {
		if keep[sub.RelPath] {
			return invalid(fmt.Sprintf("subtitle %q listed twice", sub.RelPath))
		}
		keep[sub.RelPath] = true
	}
	for _, r := range cur {
		if !keep[r.RelPath] {
			if err := w.q.DeleteSubtitle(ctx, r.ID); err != nil {
				return fmt.Errorf("library: delete subtitle: %w", err)
			}
			w.changed(1)
		}
	}
	for _, sub := range subs {
		lang, title := nullStr(sub.Language), nullStr(sub.Title)
		forced, sdh, def := boolInt(sub.Forced), boolInt(sub.SDH), boolInt(sub.Default)
		if r, ok := byPath[sub.RelPath]; ok {
			if r.Format == sub.Format && r.Language == lang && r.Title == title && r.Forced == forced && r.Sdh == sdh && r.IsDefault == def {
				continue
			}
			err := w.q.UpdateSubtitle(ctx, librarydb.UpdateSubtitleParams{
				Format: sub.Format, Language: lang, Title: title, Forced: forced, Sdh: sdh, IsDefault: def, ID: r.ID,
			})
			if err != nil {
				return fmt.Errorf("library: update subtitle %q: %w", sub.RelPath, err)
			}
			w.changed(1)
			continue
		}
		err := w.q.InsertSubtitle(ctx, librarydb.InsertSubtitleParams{
			ID: db.NewID(), MediaFileID: mediaFileID, RelPath: sub.RelPath, Format: sub.Format,
			Language: lang, Title: title, Forced: forced, Sdh: sdh, IsDefault: def,
		})
		if err != nil {
			return dbErr(fmt.Sprintf("insert subtitle %q", sub.RelPath), err)
		}
		w.changed(1)
	}
	return nil
}

// ArtworkInput describes an image made by the worker.
type ArtworkInput struct {
	Source string // 'local:<rel path>' | 'embedded' | 'frame'
	ETag   string // hex SHA-256 of the source bytes
	Width  int64
	Height int64
}

func (in ArtworkInput) same(r librarydb.Artwork) bool {
	return r.Source == in.Source && r.Etag == in.ETag && r.Width == in.Width && r.Height == in.Height
}

var itemArtworkKinds = []string{"poster", "backdrop", "thumb", "logo"}

// ItemArtwork lists an item's artwork rows, so the scanner can compare
// sources and etags before asking the worker for new images.
func (w *Writer) ItemArtwork(ctx context.Context, itemID string) ([]Artwork, error) {
	rows, err := w.q.ListArtworkForItem(ctx, nullStr(itemID))
	if err != nil {
		return nil, fmt.Errorf("library: list artwork: %w", err)
	}
	out := make([]Artwork, len(rows))
	for i, r := range rows {
		out[i] = artworkFromRow(r)
	}
	return out, nil
}

// PersonArtwork returns a person's photo row, or ErrNotFound.
func (w *Writer) PersonArtwork(ctx context.Context, personID string) (Artwork, error) {
	r, err := w.q.GetPersonArtwork(ctx, nullStr(personID))
	if errors.Is(err, sql.ErrNoRows) {
		return Artwork{}, ErrNotFound
	}
	if err != nil {
		return Artwork{}, fmt.Errorf("library: get person artwork: %w", err)
	}
	return artworkFromRow(r), nil
}

// UpsertItemArtwork records an item's image of a kind and returns the
// artwork id, which is stable across updates (the files are named by it).
// An identical row is left as it is.
func (w *Writer) UpsertItemArtwork(ctx context.Context, itemID, kind string, in ArtworkInput) (string, error) {
	if !slices.Contains(itemArtworkKinds, kind) {
		return "", invalid("unknown artwork kind")
	}
	cur, err := w.q.GetItemArtworkByKind(ctx, librarydb.GetItemArtworkByKindParams{ItemID: nullStr(itemID), Kind: kind})
	if err == nil && in.same(cur) {
		return cur.ID, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("library: get artwork: %w", err)
	}
	id, err := w.q.UpsertItemArtwork(ctx, librarydb.UpsertItemArtworkParams{
		ID: db.NewID(), ItemID: nullStr(itemID), Kind: kind, Source: in.Source, Etag: in.ETag,
		Width: in.Width, Height: in.Height, Now: w.s.nowMs(),
	})
	if err != nil {
		return "", dbErr("upsert artwork", err)
	}
	w.changed(1)
	return id, nil
}

// DeleteItemArtwork removes an item's image of a kind and returns the
// removed artwork id ("" if there was none).
func (w *Writer) DeleteItemArtwork(ctx context.Context, itemID, kind string) (string, error) {
	ids, err := w.q.DeleteItemArtwork(ctx, librarydb.DeleteItemArtworkParams{ItemID: nullStr(itemID), Kind: kind})
	if err != nil {
		return "", fmt.Errorf("library: delete artwork: %w", err)
	}
	if len(ids) == 0 {
		return "", nil
	}
	w.changed(int64(len(ids)))
	return ids[0], nil
}

// UpsertPersonArtwork records a person's photo and returns the artwork id.
// An identical row is left as it is.
func (w *Writer) UpsertPersonArtwork(ctx context.Context, personID string, in ArtworkInput) (string, error) {
	cur, err := w.q.GetPersonArtwork(ctx, nullStr(personID))
	if err == nil && in.same(cur) {
		return cur.ID, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("library: get person artwork: %w", err)
	}
	id, err := w.q.UpsertPersonArtwork(ctx, librarydb.UpsertPersonArtworkParams{
		ID: db.NewID(), PersonID: nullStr(personID), Source: in.Source, Etag: in.ETag,
		Width: in.Width, Height: in.Height, Now: w.s.nowMs(),
	})
	if err != nil {
		return "", dbErr("upsert person artwork", err)
	}
	w.changed(1)
	return id, nil
}

// PruneResult reports what PruneItems removed.
type PruneResult struct {
	ItemsRemoved int64    // every removed item, children included
	ItemIDs      []string // the ids of those items
	ArtworkIDs   []string // rows that went with the items and people; delete their files
}

// PruneItems deletes items of a library that no longer have any media file
// below them: playable leaves without files first, then empty seasons, then
// empty series and channels. Children of a removed item go with it and are
// counted. Then people, genres and studios left without any credit or item
// are deleted (their photos are in ArtworkIDs). Search rows of everything
// removed go too.
func (w *Writer) PruneItems(ctx context.Context, libraryID string) (PruneResult, error) {
	var res PruneResult
	leaves, err := w.q.OrphanLeafIDs(ctx, libraryID)
	if err != nil {
		return res, fmt.Errorf("library: find orphan items: %w", err)
	}
	if err := w.deleteItems(ctx, leaves, &res); err != nil {
		return res, err
	}
	for _, kind := range []string{ItemSeason, ItemSeries, ItemChannel} {
		ids, err := w.q.EmptyContainerIDs(ctx, librarydb.EmptyContainerIDsParams{LibraryID: libraryID, Kind: kind})
		if err != nil {
			return res, fmt.Errorf("library: find empty containers: %w", err)
		}
		if err := w.deleteItems(ctx, ids, &res); err != nil {
			return res, err
		}
	}
	art, removed, err := w.collectGarbage(ctx)
	if err != nil {
		return res, err
	}
	res.ArtworkIDs = append(res.ArtworkIDs, art...)
	if res.ItemsRemoved > 0 || removed {
		if err := dropOrphanSearchRows(ctx, w.q, w.tx); err != nil {
			return res, err
		}
	}
	return res, nil
}

// deleteItems deletes ids and everything below them, counting every row
// before ON DELETE CASCADE could hide it.
func (w *Writer) deleteItems(ctx context.Context, ids []string, res *PruneResult) error {
	if len(ids) == 0 {
		return nil
	}
	all, err := w.q.ItemsWithDescendants(ctx, idsJSON(ids))
	if err != nil {
		return fmt.Errorf("library: list items to remove: %w", err)
	}
	j := idsJSON(all)
	art, err := w.q.ArtworkIDsForItems(ctx, j)
	if err != nil {
		return fmt.Errorf("library: list artwork of removed items: %w", err)
	}
	res.ArtworkIDs = append(res.ArtworkIDs, art...)
	if _, err := w.q.DeleteItemsByIDs(ctx, j); err != nil {
		return fmt.Errorf("library: delete items: %w", err)
	}
	// The statement's own count misses rows its cascade removed first; every
	// listed row existed and is gone now.
	n := int64(len(all))
	res.ItemsRemoved += n
	res.ItemIDs = append(res.ItemIDs, all...)
	w.changed(n)
	return nil
}

// collectGarbage deletes people without credits and genres and studios
// without items. It returns the ids of the people's photo rows and whether
// anything was deleted. The caller drops the orphaned search rows.
func (w *Writer) collectGarbage(ctx context.Context) ([]string, bool, error) {
	art, err := w.q.OrphanPersonArtworkIDs(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("library: list orphan photos: %w", err)
	}
	var total int64
	for _, del := range []struct {
		what string
		fn   func(context.Context) (int64, error)
	}{{"people", w.q.DeleteOrphanPeople}, {"genres", w.q.DeleteOrphanGenres}, {"studios", w.q.DeleteOrphanStudios}} {
		n, err := del.fn(ctx)
		if err != nil {
			return nil, false, fmt.Errorf("library: delete orphan %s: %w", del.what, err)
		}
		total += n
	}
	w.changed(total)
	return art, total > 0, nil
}

// RecomputeLibrary refreshes runtime_ms of every leaf (from its default
// version: the unnamed one, else the first by name; parts summed) and
// child_count of every container in a library.
func (w *Writer) RecomputeLibrary(ctx context.Context, libraryID string) error {
	if err := w.q.RecomputeLeafRuntimes(ctx, libraryID); err != nil {
		return fmt.Errorf("library: recompute runtimes: %w", err)
	}
	if err := w.q.RecomputeChildCounts(ctx, libraryID); err != nil {
		return fmt.Errorf("library: recompute child counts: %w", err)
	}
	return nil
}

// RecomputeItems is RecomputeLibrary for the given items only; containers
// directly above given items (parent and series) are included.
func (w *Writer) RecomputeItems(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	j := idsJSON(ids)
	if err := w.q.RecomputeLeafRuntimesFor(ctx, j); err != nil {
		return fmt.Errorf("library: recompute runtimes: %w", err)
	}
	if err := w.q.RecomputeChildCountsFor(ctx, j); err != nil {
		return fmt.Errorf("library: recompute child counts: %w", err)
	}
	return nil
}

func nullInt64(p *int64) sql.NullInt64 {
	if p == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *p, Valid: true}
}

func artworkFromRow(r librarydb.Artwork) Artwork {
	return Artwork{
		ID: r.ID, ItemID: r.ItemID.String, PersonID: r.PersonID.String, Kind: r.Kind, Source: r.Source,
		ETag: r.Etag, Width: r.Width, Height: r.Height, UpdatedAt: r.UpdatedAt,
	}
}
