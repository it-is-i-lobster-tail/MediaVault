package api

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
)

// GetHome returns the first screen in one store call.
func (s *Server) GetHome(ctx context.Context, _ apigen.GetHomeRequestObject) (apigen.GetHomeResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	h, err := s.d.Library.Home(ctx, set)
	if err != nil {
		return nil, err
	}
	return apigen.GetHome200JSONResponse(toHome(h)), nil
}

// ListLibraries lists the libraries the caller can browse.
func (s *Server) ListLibraries(ctx context.Context, req apigen.ListLibrariesRequestObject) (apigen.ListLibrariesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	libs, err := s.d.Library.ListLibraries(ctx, set)
	if err != nil {
		return nil, err
	}
	items, next, err := pageSlice("libraries", libs, func(l library.Library) string { return l.ID }, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.ListLibraries200JSONResponse{Items: make([]apigen.Library, len(items)), NextCursor: next}
	for i, l := range items {
		out.Items[i] = toLibrary(l)
	}
	return out, nil
}

// GetLibrary returns one visible library.
func (s *Server) GetLibrary(ctx context.Context, req apigen.GetLibraryRequestObject) (apigen.GetLibraryResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	l, err := s.d.Library.GetLibrary(ctx, set, req.LibraryID)
	if err != nil {
		return nil, err
	}
	return apigen.GetLibrary200JSONResponse(toLibrary(l)), nil
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// itemFilter maps listItems parameters. The store treats an empty filter
// as "top-level kinds"; validation of enums happens here because the
// generated binder does not check them.
func itemFilter(q apigen.ListItemsParams) (library.ItemFilter, error) {
	f := library.ItemFilter{
		LibraryID: deref(q.LibraryID), ParentID: deref(q.ParentID), GenreID: deref(q.GenreID),
		StudioID: deref(q.StudioID), PersonID: deref(q.PersonID),
		Year: optInt(q.Year), YearFrom: optInt(q.MinYear), YearTo: optInt(q.MaxYear),
		Played: q.Played, Favourite: q.Favourite, Sort: library.SortByTitle,
	}
	if q.Kind != nil {
		if len(*q.Kind) > 7 {
			return f, badRequest("too many kind values")
		}
		for _, k := range *q.Kind {
			if !k.Valid() {
				return f, badRequest("unknown kind")
			}
			f.Kinds = append(f.Kinds, string(k))
		}
	}
	if q.Sort != nil {
		if !q.Sort.Valid() {
			return f, badRequest("unknown sort")
		}
		f.Sort = string(*q.Sort)
	}
	switch {
	case q.Order == nil:
		f.Desc = f.Sort == library.SortByAdded
	case !q.Order.Valid():
		return f, badRequest("order must be asc or desc")
	default:
		f.Desc = *q.Order == apigen.Desc
	}
	return f, nil
}

// ListItems browses and filters items.
func (s *Server) ListItems(ctx context.Context, req apigen.ListItemsRequestObject) (apigen.ListItemsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	f, err := itemFilter(req.Params)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Library.ListItems(ctx, set, f, pg)
	if err != nil {
		return nil, err
	}
	return apigen.ListItems200JSONResponse(toItemPage(res)), nil
}

// GetItem returns everything about one item.
func (s *Server) GetItem(ctx context.Context, req apigen.GetItemRequestObject) (apigen.GetItemResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	d, err := s.d.Library.GetItem(ctx, set, req.ItemID)
	if err != nil {
		return nil, err
	}
	return apigen.GetItem200JSONResponse(toDetail(d)), nil
}

// ListItemChildren lists a container's direct children.
func (s *Server) ListItemChildren(ctx context.Context, req apigen.ListItemChildrenRequestObject) (apigen.ListItemChildrenResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Library.ListChildren(ctx, set, req.ItemID, pg)
	if err != nil {
		return nil, err
	}
	return apigen.ListItemChildren200JSONResponse(toItemPage(res)), nil
}

// ListSeriesEpisodes lists a series' episodes in order.
func (s *Server) ListSeriesEpisodes(ctx context.Context, req apigen.ListSeriesEpisodesRequestObject) (apigen.ListSeriesEpisodesResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Library.ListEpisodes(ctx, set, req.ItemID, optInt(req.Params.SeasonNumber), pg)
	if err != nil {
		return nil, err
	}
	return apigen.ListSeriesEpisodes200JSONResponse(toItemPage(res)), nil
}

// setPlayed applies markPlayed or markUnplayed, made at at (nil: now). A
// change older than the last applied one changes nothing and sends no
// event.
func (s *Server) setPlayed(ctx context.Context, id string, played bool, body *apigen.PlayedRequest) (apigen.UserData, error) {
	p, err := principal(ctx)
	if err != nil {
		return apigen.UserData{}, err
	}
	var at *int64
	if body != nil {
		at = body.At
	}
	if at != nil && *at < 0 {
		return apigen.UserData{}, badRequest("at must not be negative")
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return apigen.UserData{}, err
	}
	ud, changed, err := s.d.Library.SetPlayedAt(ctx, set, id, played, at)
	if err != nil {
		return apigen.UserData{}, err
	}
	if changed {
		s.publishUserData(p.UserID, id, ud)
	}
	return toUserData(ud), nil
}

func (s *Server) setFavourite(ctx context.Context, id string, fav bool) (apigen.UserData, error) {
	p, err := principal(ctx)
	if err != nil {
		return apigen.UserData{}, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return apigen.UserData{}, err
	}
	ud, err := s.d.Library.SetFavourite(ctx, set, id, fav)
	if err != nil {
		return apigen.UserData{}, err
	}
	s.publishUserData(p.UserID, id, ud)
	return toUserData(ud), nil
}

// MarkPlayed marks an item (or everything below a container) played.
func (s *Server) MarkPlayed(ctx context.Context, req apigen.MarkPlayedRequestObject) (apigen.MarkPlayedResponseObject, error) {
	ud, err := s.setPlayed(ctx, req.ItemID, true, req.Body)
	if err != nil {
		return nil, err
	}
	return apigen.MarkPlayed200JSONResponse(ud), nil
}

// MarkUnplayed marks an item (or everything below a container) unplayed.
func (s *Server) MarkUnplayed(ctx context.Context, req apigen.MarkUnplayedRequestObject) (apigen.MarkUnplayedResponseObject, error) {
	ud, err := s.setPlayed(ctx, req.ItemID, false, req.Body)
	if err != nil {
		return nil, err
	}
	return apigen.MarkUnplayed200JSONResponse(ud), nil
}

// AddFavourite adds an item to the caller's favourites.
func (s *Server) AddFavourite(ctx context.Context, req apigen.AddFavouriteRequestObject) (apigen.AddFavouriteResponseObject, error) {
	ud, err := s.setFavourite(ctx, req.ItemID, true)
	if err != nil {
		return nil, err
	}
	return apigen.AddFavourite200JSONResponse(ud), nil
}

// RemoveFavourite removes an item from the caller's favourites.
func (s *Server) RemoveFavourite(ctx context.Context, req apigen.RemoveFavouriteRequestObject) (apigen.RemoveFavouriteResponseObject, error) {
	ud, err := s.setFavourite(ctx, req.ItemID, false)
	if err != nil {
		return nil, err
	}
	return apigen.RemoveFavourite200JSONResponse(ud), nil
}

// ListPeople lists people credited on visible items.
func (s *Server) ListPeople(ctx context.Context, req apigen.ListPeopleRequestObject) (apigen.ListPeopleResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	q := deref(req.Params.Q)
	if len(q) > 200 {
		return nil, badRequest("q is longer than 200 bytes")
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Library.ListPeople(ctx, set, deref(req.Params.LibraryID), q, pg)
	if err != nil {
		return nil, err
	}
	return apigen.ListPeople200JSONResponse{Items: toPeople(res.People), NextCursor: optStr(res.NextCursor)}, nil
}

// GetPerson returns one person.
func (s *Server) GetPerson(ctx context.Context, req apigen.GetPersonRequestObject) (apigen.GetPersonResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	per, err := s.d.Library.GetPerson(ctx, set, req.PersonID)
	if err != nil {
		return nil, err
	}
	return apigen.GetPerson200JSONResponse(toPerson(per)), nil
}

// ListGenres lists genres of visible items.
func (s *Server) ListGenres(ctx context.Context, req apigen.ListGenresRequestObject) (apigen.ListGenresResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	all, err := s.d.Library.ListGenres(ctx, set, deref(req.Params.LibraryID))
	if err != nil {
		return nil, err
	}
	items, next, err := pageSlice("genres", all, func(n library.NamedCount) string { return n.ID }, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.ListGenres200JSONResponse{Items: make([]apigen.Genre, len(items)), NextCursor: next}
	for i, n := range items {
		out.Items[i] = apigen.Genre{ID: n.ID, Name: n.Name, ItemCount: int32(n.ItemCount)}
	}
	return out, nil
}

// ListStudios lists studios of visible items.
func (s *Server) ListStudios(ctx context.Context, req apigen.ListStudiosRequestObject) (apigen.ListStudiosResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	all, err := s.d.Library.ListStudios(ctx, set, deref(req.Params.LibraryID))
	if err != nil {
		return nil, err
	}
	items, next, err := pageSlice("studios", all, func(n library.NamedCount) string { return n.ID }, pg)
	if err != nil {
		return nil, err
	}
	out := apigen.ListStudios200JSONResponse{Items: make([]apigen.Studio, len(items)), NextCursor: next}
	for i, n := range items {
		out.Items[i] = apigen.Studio{ID: n.ID, Name: n.Name, ItemCount: int32(n.ItemCount)}
	}
	return out, nil
}

// Search finds items and people.
func (s *Server) Search(ctx context.Context, req apigen.SearchRequestObject) (apigen.SearchResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	q := req.Params.Q
	if n := utf8.RuneCountInString(q); n < 1 || n > 200 || strings.TrimSpace(q) == "" {
		return nil, badRequest("q must be 1-200 characters")
	}
	limit := 20
	if req.Params.Limit != nil {
		if *req.Params.Limit < 1 || *req.Params.Limit > 50 {
			return nil, badRequest("limit must be between 1 and 50")
		}
		limit = int(*req.Params.Limit)
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Library.Search(ctx, set, q, deref(req.Params.LibraryID), limit)
	if err != nil {
		return nil, err
	}
	return apigen.Search200JSONResponse{Items: toSummaries(res.Items), People: toPeople(res.People)}, nil
}

const artworkCacheControl = "private, max-age=31536000, immutable"

var sizeSuffix = map[apigen.ArtworkSize]string{"small": "s", "medium": "m", "large": "l"}

// GetArtwork serves one size of an image from the data directory.
func (s *Server) GetArtwork(ctx context.Context, req apigen.GetArtworkRequestObject) (apigen.GetArtworkResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	suffix, ok := sizeSuffix[req.Size]
	if !ok {
		return nil, errNotFound
	}
	set, err := s.d.Access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return nil, err
	}
	art, err := s.d.Library.GetArtwork(ctx, set, req.ArtworkID)
	if err != nil {
		return nil, err
	}
	rel, ok := scan.ArtworkRelPath(art.ID, string(req.Size))
	if !ok {
		return nil, errNotFound
	}
	etag := httprange.ETag(art.ETag + "-" + suffix)
	if inm := req.Params.IfNoneMatch; inm != nil && httprange.NoneMatch(http.Header{"If-None-Match": {*inm}}, etag) {
		return apigen.GetArtwork304Response{Headers: apigen.GetArtwork304ResponseHeaders{CacheControl: artworkCacheControl, ETag: etag}}, nil
	}
	root, err := os.OpenRoot(s.d.DataDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNotFound
	}
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		if err == nil {
			err = errNotFound
		}
		return nil, err
	}
	return apigen.GetArtwork200ImageJpegResponse{
		Body: f, ContentLength: st.Size(),
		Headers: apigen.GetArtwork200ResponseHeaders{CacheControl: artworkCacheControl, ETag: etag},
	}, nil
}
