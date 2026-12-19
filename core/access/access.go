// Package access decides who may see and download what, for every
// product: a library's owner sees all of it, and anyone else only what a
// share gives them (a library or one title in it, to them or to everyone,
// as view or download, until it expires). It is the only package that
// reads or writes the shares table. It speaks only ids: products bind a
// user's Set into their own queries (Scope.Args, Scope.Single) or check a
// row with Set.Can, and tell it about their titles with RegisterTitles.
package access

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

// Action is what a share allows. Download implies View.
type Action uint8

// The actions, weakest first.
const (
	View Action = iota + 1
	Download
)

// String is the action's name in the database and the API.
func (a Action) String() string {
	switch a {
	case View:
		return "view"
	case Download:
		return "download"
	}
	return fmt.Sprintf("Action(%d)", uint8(a))
}

// ParseAction reads an action's name.
func ParseAction(s string) (Action, error) {
	switch s {
	case "view":
		return View, nil
	case "download":
		return Download, nil
	}
	return 0, fmt.Errorf("%w: unknown action", ErrInvalid)
}

// Kind is what a share is on.
type Kind string

// The shareable resources. A title is the top-level thing an app
// navigates to (a movie, series, channel, album, book or show); an
// episode or a track is never shared alone, since its parent would stay
// hidden.
const (
	KindLibrary Kind = "library"
	KindTitle   Kind = "title"
)

// Errors. The API layer maps them to problem responses with errors.Is.
var (
	// ErrNotFound: the library, title, share or user does not exist, or
	// the caller may not know it does.
	ErrNotFound = errors.New("access: not found")
	// ErrNotOwner: only the library's owner may do this (an admin may
	// revoke and transfer, never share another owner's library).
	ErrNotOwner = errors.New("access: not the owner")
	// ErrReshareNotAllowed: the caller sees the resource through a share
	// and may not pass it on.
	ErrReshareNotAllowed = errors.New("access: resharing is not allowed")
	// ErrForbidden: the caller is not an admin, or is disabled or gone.
	ErrForbidden = errors.New("access: forbidden")
	// ErrShareExists: the resource is already shared with that grantee.
	ErrShareExists = errors.New("access: share exists")
	// ErrConflict: the share changed since the revision the caller read.
	ErrConflict = errors.New("access: share changed")
	// ErrInvalid: the request is malformed or names something unacceptable.
	ErrInvalid = errors.New("access: invalid request")
	// ErrNameTaken: the owner has another library of the name (names are
	// unique per owner, so this says nothing of other users' libraries).
	ErrNameTaken = errors.New("access: library name taken")
	// ErrSourceModeNotAllowed: the library's kind cannot be native (only
	// music can).
	ErrSourceModeNotAllowed = errors.New("access: source mode not allowed for the kind")
	// ErrNativeAdminOnly: only an admin may create a native library.
	ErrNativeAdminOnly = errors.New("access: native libraries are created by admins")
	// ErrKeyObject comes with a library that was created: only storing its
	// key's object failed, which the start-up sync repairs. The caller
	// logs it and answers as for a success.
	ErrKeyObject = errors.New("access: library key object not stored")
	// ErrNativeDisabled: native libraries are switched off on this server.
	ErrNativeDisabled = errors.New("access: native libraries are disabled")
)

// Scope is a set of libraries and titles, each list sorted and without
// duplicates; a title in a library of the scope is not listed again.
type Scope struct {
	Libraries []string
	Titles    []string
}

// Args are the scope's two lists as JSON arrays, for a query that binds
// them as json_each parameters: the library branch and the title branch.
func (sc Scope) Args() (libsJSON, titlesJSON string) {
	return jsonList(sc.Libraries), jsonList(sc.Titles)
}

func jsonList(ids []string) string {
	if len(ids) == 0 {
		return "[]"
	}
	b, _ := json.Marshal(ids) // a []string always marshals
	return string(b)
}

// Single reports the scope's library when it is exactly one library and
// no titles (the common household case), for which a query can use a
// plain equality and read a browse index in order.
func (sc Scope) Single() (libraryID string, ok bool) {
	if len(sc.Libraries) == 1 && len(sc.Titles) == 0 {
		return sc.Libraries[0], true
	}
	return "", false
}

// Empty reports whether the scope holds nothing.
func (sc Scope) Empty() bool { return len(sc.Libraries) == 0 && len(sc.Titles) == 0 }

func (sc Scope) contains(r Ref) bool {
	if _, ok := slices.BinarySearch(sc.Libraries, r.LibraryID); ok && r.LibraryID != "" {
		return true
	}
	_, ok := slices.BinarySearch(sc.Titles, r.TitleID)
	return ok && r.TitleID != ""
}

// Ref is where a row lives: its library and, below a library, its title.
type Ref struct {
	LibraryID string
	TitleID   string
}

// Set is what one user may see and download, as of one access revision.
type Set struct {
	UserID string
	// Revision is the access revision the set was read at.
	Revision int64
	// ValidUntil is the earliest expiry of a share in the set (unix ms),
	// 0 when none expires: the set must not be used from then on.
	ValidUntil int64
	// View and Download; Download is within View.
	View, Download Scope
	// seen are the libraries View reaches at all, whole or through a
	// title, sorted: a title share makes its library known by name.
	seen   []string
	system bool
}

// System is the set of the server's own work (scans, metadata), which
// sees everything. Never use it for a user's request.
var System = Set{system: true}

// Unrestricted reports whether s is System, for which a query applies no
// access filter at all.
func (s Set) Unrestricted() bool { return s.system }

// SeesLibrary reports whether s reaches anything in the library, whole
// or through one of its titles.
func (s Set) SeesLibrary(libraryID string) bool {
	if s.system {
		return true
	}
	_, ok := slices.BinarySearch(s.seen, libraryID)
	return ok && libraryID != ""
}

// Can reports whether s allows a on the row at r.
func (s Set) Can(a Action, r Ref) bool {
	if s.system {
		return true
	}
	switch a {
	case View:
		return s.View.contains(r)
	case Download:
		return s.Download.contains(r)
	}
	return false
}
