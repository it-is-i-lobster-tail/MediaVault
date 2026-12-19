package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// ListItems lists visible items matching f, one page at a time.
func (s *Store) ListItems(ctx context.Context, a access.Set, f ItemFilter, p Page) (ItemsPage, error) {
	if f.Sort == sortByIndex {
		return ItemsPage{}, invalid("unknown sort")
	}
	f.seriesID, f.seasonNumber, f.allKinds = "", nil, false
	if f.ParentID != "" {
		if _, err := s.loadSummary(ctx, a, f.ParentID); err != nil {
			return ItemsPage{}, err
		}
	}
	return s.queryItems(ctx, a, f, p)
}

// ListChildren lists the direct children of a visible item in their natural
// order: seasons and episodes by number, a channel's videos newest first,
// anything else by title.
func (s *Store) ListChildren(ctx context.Context, a access.Set, parentID string, p Page) (ItemsPage, error) {
	parent, err := s.loadSummary(ctx, a, parentID)
	if err != nil {
		return ItemsPage{}, err
	}
	f := ItemFilter{ParentID: parentID, Sort: SortByTitle}
	switch parent.Kind {
	case ItemSeries, ItemSeason:
		f.Sort = sortByIndex
	case ItemChannel:
		f.Sort, f.Desc = SortByPremiered, true
	}
	return s.queryItems(ctx, a, f, p)
}

// ListEpisodes lists a visible series' episodes in order, optionally only
// those of one season.
func (s *Store) ListEpisodes(ctx context.Context, a access.Set, seriesID string, seasonNumber *int, p Page) (ItemsPage, error) {
	series, err := s.loadSummary(ctx, a, seriesID)
	if err != nil {
		return ItemsPage{}, err
	}
	if series.Kind != ItemSeries {
		return ItemsPage{}, ErrNotFound
	}
	f := ItemFilter{Kinds: []string{ItemEpisode}, Sort: sortByIndex, seriesID: seriesID, seasonNumber: seasonNumber}
	return s.queryItems(ctx, a, f, p)
}

// GetItem returns the detail of a visible item or ErrNotFound.
func (s *Store) GetItem(ctx context.Context, a access.Set, id string) (ItemDetail, error) {
	sum, err := s.loadSummary(ctx, a, id)
	if err != nil {
		return ItemDetail{}, err
	}
	d := ItemDetail{ItemSummary: sum}
	f, err := s.q.GetItemDetailFields(ctx, id)
	if err != nil {
		return ItemDetail{}, fmt.Errorf("library: get item: %w", err)
	}
	d.Overview, d.Tagline, d.Ended = f.Overview.String, f.Tagline.String, f.Ended.String
	d.ExternalIDs = map[string]string{}
	if err := json.Unmarshal([]byte(f.ExternalIds), &d.ExternalIDs); err != nil {
		return ItemDetail{}, fmt.Errorf("library: item %s external ids: %w", id, err)
	}

	genres, err := s.q.ListItemGenres(ctx, id)
	if err != nil {
		return ItemDetail{}, fmt.Errorf("library: item genres: %w", err)
	}
	d.Genres = make([]NamedRef, len(genres))
	for i, g := range genres {
		d.Genres[i] = NamedRef{ID: g.ID, Name: g.Name}
	}
	studios, err := s.q.ListItemStudios(ctx, id)
	if err != nil {
		return ItemDetail{}, fmt.Errorf("library: item studios: %w", err)
	}
	d.Studios = make([]NamedRef, len(studios))
	for i, st := range studios {
		d.Studios[i] = NamedRef{ID: st.ID, Name: st.Name}
	}
	credits, err := s.q.ListItemCredits(ctx, id)
	if err != nil {
		return ItemDetail{}, fmt.Errorf("library: item credits: %w", err)
	}
	d.People = make([]Credit, len(credits))
	for i, c := range credits {
		d.People[i] = Credit{
			PersonID: c.ID, Name: c.Name, Role: c.Role, Character: c.Character, Position: c.Position,
			Photo: photoRef(c.PhotoID, c.PhotoEtag, c.PhotoWidth, c.PhotoHeight),
		}
	}
	if d.Versions, err = s.versions(ctx, id); err != nil {
		return ItemDetail{}, err
	}

	all := Page{Limit: maxLimit}
	if d.Kind == ItemSeries {
		pg, err := s.queryItems(ctx, a, ItemFilter{ParentID: id, Kinds: []string{ItemSeason}, Sort: sortByIndex}, all)
		if err != nil {
			return ItemDetail{}, err
		}
		d.Seasons = pg.Items
	}
	d.Extras = []ItemSummary{}
	if d.Kind != ItemEpisode && d.Kind != ItemVideo && d.Kind != ItemExtra {
		pg, err := s.queryItems(ctx, a, ItemFilter{ParentID: id, Kinds: []string{ItemExtra}}, all)
		if err != nil {
			return ItemDetail{}, err
		}
		d.Extras = pg.Items
	}
	if d.Kind == ItemSeason || d.Kind == ItemEpisode {
		refs, err := s.q.GetItemRefs(ctx, id)
		if err != nil {
			return ItemDetail{}, fmt.Errorf("library: item refs: %w", err)
		}
		if refs.SeriesID.Valid {
			d.Series = &ItemRef{ID: refs.SeriesID.String, Title: refs.SeriesTitle.String}
		}
		if d.Kind == ItemEpisode && refs.ParentID.Valid && refs.ParentKind.String == ItemSeason {
			d.Season = &ItemRef{ID: refs.ParentID.String, Title: refs.ParentTitle.String}
		}
	}
	if d.Kind == ItemEpisode && d.SeriesID != "" {
		n, err := s.q.GetEpisodeNeighbours(ctx, librarydb.GetEpisodeNeighboursParams{SeriesID: nullStr(d.SeriesID), ID: id})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return ItemDetail{}, fmt.Errorf("library: episode neighbours: %w", err)
		}
		d.PreviousID, d.NextID = n.PrevID, n.NextID
	}
	return d, nil
}

func (s *Store) versions(ctx context.Context, itemID string) ([]Version, error) {
	files, err := s.q.ListItemMediaFiles(ctx, nullStr(itemID))
	if err != nil {
		return nil, fmt.Errorf("library: item files: %w", err)
	}
	subs, err := s.q.ListItemSubtitles(ctx, nullStr(itemID))
	if err != nil {
		return nil, fmt.Errorf("library: item subtitles: %w", err)
	}
	subsByFile := map[string][]Subtitle{}
	for _, sb := range subs {
		subsByFile[sb.MediaFileID] = append(subsByFile[sb.MediaFileID], Subtitle{
			ID: sb.ID, Format: sb.Format, Language: sb.Language.String, Title: sb.Title.String,
			Forced: sb.Forced == 1, SDH: sb.Sdh == 1, Default: sb.IsDefault == 1,
		})
	}
	versions := []Version{}
	for _, f := range files {
		if len(versions) == 0 || versions[len(versions)-1].Name != f.VersionName {
			versions = append(versions, Version{Name: f.VersionName, Parts: []MediaPart{}})
		}
		part := MediaPart{
			MediaFileID: f.ID, PartIndex: f.PartIndex, Container: f.Container.String,
			DurationMs: int64Ptr(f.DurationMs), BitRate: int64Ptr(f.BitRate), Size: f.Size,
			ProbeError: f.ProbeError.String, Missing: f.MissingSince.Valid,
			Subtitles: subsByFile[f.ID],
		}
		if part.Subtitles == nil {
			part.Subtitles = []Subtitle{}
		}
		if f.Probe.Valid {
			part.Probe = json.RawMessage(f.Probe.String)
		}
		v := &versions[len(versions)-1]
		v.Parts = append(v.Parts, part)
	}
	return versions, nil
}

func photoRef(id, etag sql.NullString, w, h sql.NullInt64) *ArtworkRef {
	if !id.Valid {
		return nil
	}
	return &ArtworkRef{ID: id.String, ETag: etag.String, Width: w.Int64, Height: h.Int64}
}

// GetMediaFile locates a present media file in a visible library, for
// direct play.
func (s *Store) GetMediaFile(ctx context.Context, a access.Set, id string) (FileLocation, error) {
	r, err := s.q.GetMediaFileLocation(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return FileLocation{}, ErrNotFound
	}
	if err != nil {
		return FileLocation{}, fmt.Errorf("library: get media file: %w", err)
	}
	if !a.Can(access.View, access.Ref{LibraryID: r.LibraryID, TitleID: r.TitleID}) {
		return FileLocation{}, ErrNotFound
	}
	return FileLocation{
		ID: r.ID, LibraryID: r.LibraryID, ItemID: r.ItemID, Root: r.Root, FolderPath: r.Path,
		RelPath: r.RelPath, Size: r.Size, Mtime: r.Mtime, Container: r.Container,
	}, nil
}

// GetSubtitle locates an external subtitle file in a visible library.
func (s *Store) GetSubtitle(ctx context.Context, a access.Set, id string) (FileLocation, error) {
	r, err := s.q.GetSubtitleLocation(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return FileLocation{}, ErrNotFound
	}
	if err != nil {
		return FileLocation{}, fmt.Errorf("library: get subtitle: %w", err)
	}
	if !a.Can(access.View, access.Ref{LibraryID: r.LibraryID, TitleID: r.TitleID}) {
		return FileLocation{}, ErrNotFound
	}
	return FileLocation{
		ID: r.ID, LibraryID: r.LibraryID, ItemID: r.ItemID, Root: r.Root, FolderPath: r.Path,
		RelPath: r.RelPath, Format: r.Format,
	}, nil
}

// GetArtwork returns an artwork row the caller may see: an item's if the
// item is visible, a person's photo for callers who see a credit.
func (s *Store) GetArtwork(ctx context.Context, a access.Set, id string) (Artwork, error) {
	if a.UserID == "" && !a.Unrestricted() {
		return Artwork{}, ErrNotFound
	}
	r, err := s.q.GetArtwork(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Artwork{}, ErrNotFound
	}
	if err != nil {
		return Artwork{}, fmt.Errorf("library: get artwork: %w", err)
	}
	if r.PersonID.Valid && !a.Unrestricted() {
		if _, err := s.GetPerson(ctx, a, r.PersonID.String); err != nil {
			return Artwork{}, err
		}
	} else if !a.Can(access.View, access.Ref{LibraryID: r.LibraryID, TitleID: r.TitleID}) {
		return Artwork{}, ErrNotFound
	}
	return artworkFromRow(librarydb.Artwork{ID: r.ID, ItemID: r.ItemID, PersonID: r.PersonID, Kind: r.Kind, Source: r.Source, Etag: r.Etag, Width: r.Width, Height: r.Height, UpdatedAt: r.UpdatedAt}), nil
}

// TitleLibrary resolves only shareable video titles.
func (s *Store) TitleLibrary(ctx context.Context, id string) (string, error) {
	return s.q.GetTitleLibrary(ctx, id)
}
