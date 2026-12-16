package api

import (
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// page validates the cursor and limit parameters every list takes.
func page(cursor *string, limit *int32) (library.Page, error) {
	p, err := httpapi.ParsePage(cursor, limit)
	return library.Page{Limit: p.Limit, Cursor: p.Cursor}, err
}

// pageSlice returns one page of a list that is already in order (the
// stores return libraries, genres, studios, media roots and directories
// whole). key must be unique within the list.
func pageSlice[T any](list string, items []T, key func(T) string, p library.Page) ([]T, *string, error) {
	return httpapi.PageSlice(list, items, key, httpapi.Page{Limit: p.Limit, Cursor: p.Cursor})
}

// maxLimit is the largest page a list serves.
const maxLimit = httpapi.MaxLimit
