package audiocore

import (
	"strconv"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// VisibleSQL uses the first parameters for the scope. Repeat the predicate
// freely in one query, passing VisibleArgs once before any other arguments.
func (p Principal) VisibleSQL(library, title string) string {
	return p.VisibleAfter(0, library, title)
}

// VisibleAfter reserves the first n parameters for the query (for example
// an account join). Only fixed column expressions belong in the fragment.
func (p Principal) VisibleAfter(n int, library, title string) string {
	sc := p.Scope.View
	if p.Scope.Unrestricted() {
		return "1=1"
	}
	if sc.Empty() {
		return "1=0"
	}
	first := "?" + strconv.Itoa(n+1)
	if _, ok := sc.Single(); ok {
		return library + "=" + first
	}
	second := "?" + strconv.Itoa(n+2)
	return "(" + library + " IN (SELECT value FROM json_each(" + first + ")) OR coalesce(" + title + " IN (SELECT value FROM json_each(" + second + ")),false))"
}

// VisibleArgs binds the scope followed by the remaining query arguments.
func (p Principal) VisibleArgs(rest ...any) []any {
	sc := p.Scope.View
	if p.Scope.Unrestricted() || sc.Empty() {
		return rest
	}
	if id, ok := sc.Single(); ok {
		return append([]any{id}, rest...)
	}
	libs, titles := sc.Args()
	return append([]any{libs, titles}, rest...)
}

func (p Principal) CanDownload(lib, title string) bool {
	return p.Scope.Can(access.Download, access.Ref{LibraryID: lib, TitleID: title})
}

func (p Principal) SearchLibraries(lib string) []string {
	if lib == "" {
		return p.Scope.View.Libraries
	}
	if p.Scope.Can(access.View, access.Ref{LibraryID: lib}) {
		return []string{lib}
	}
	return nil
}

func (p Principal) CanView(lib, title string) bool {
	return p.Scope.Can(access.View, access.Ref{LibraryID: lib, TitleID: title})
}
