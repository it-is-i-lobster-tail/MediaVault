package httpapi

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
)

// Page is one page request of a list: a limit and an opaque cursor.
type Page struct {
	Limit  int
	Cursor string
}

// Paging bounds every list's limit.
const (
	DefaultLimit = 50
	MaxLimit     = 200
)

// ErrBadCursor answers a cursor the list did not issue.
var ErrBadCursor = &Error{Status: http.StatusBadRequest, Code: CodeInvalidCursor, Detail: "cursor was not issued by this list"}

// ParsePage validates the cursor and limit parameters every list takes.
func ParsePage(cursor *string, limit *int32) (Page, error) {
	p := Page{Limit: DefaultLimit}
	if limit != nil {
		if *limit < 1 || *limit > MaxLimit {
			return p, BadRequest("limit must be between 1 and 200")
		}
		p.Limit = int(*limit)
	}
	if cursor != nil {
		if *cursor == "" || len(*cursor) > 1024 {
			return p, ErrBadCursor
		}
		p.Cursor = *cursor
	}
	return p, nil
}

// anchorCursor is the keyset of lists the stores return whole: the id of
// the last item of the previous page, in a namespace so a cursor of one
// list is not accepted by another.
type anchorCursor struct {
	List  string `json:"l"`
	After string `json:"a"`
}

// PageSlice returns one page of a list that is already in order. key must
// be unique within the list.
func PageSlice[T any](list string, items []T, key func(T) string, p Page) ([]T, *string, error) {
	start := 0
	if p.Cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(p.Cursor)
		var c anchorCursor
		if err != nil || json.Unmarshal(b, &c) != nil || c.List != list || c.After == "" {
			return nil, nil, ErrBadCursor
		}
		start = -1
		for i, it := range items {
			if key(it) == c.After {
				start = i + 1
				break
			}
		}
		if start < 0 {
			// The anchor is gone (deleted since the last page). Starting
			// over would repeat items; ending would hide them. The client
			// restarts the list.
			return nil, nil, ErrBadCursor
		}
	}
	end := min(start+p.Limit, len(items))
	out := items[start:end]
	if end >= len(items) {
		return out, nil, nil
	}
	b, _ := json.Marshal(anchorCursor{List: list, After: key(items[end-1])})
	next := base64.RawURLEncoding.EncodeToString(b)
	return out, &next, nil
}
