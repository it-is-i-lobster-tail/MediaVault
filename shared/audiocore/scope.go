package audiocore

import (
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// VisibleSQL builds a predicate for fixed column names in a product query.
// The only literals admitted are server-generated identifiers. Validate the
// alphabet before embedding them, even when they came from the database.
func (p Principal) VisibleSQL(library, title string) string {
	sc := p.Scope.View
	if p.Scope.Unrestricted() {
		return "1=1"
	}
	for _, ids := range [][]string{sc.Libraries, sc.Titles} {
		for _, id := range ids {
			if !LabelPattern.MatchString(id) {
				return "1=0"
			}
		}
	}
	if id, ok := sc.Single(); ok {
		return library + "='" + id + "'"
	}
	libs, titles := sc.Args()
	return "(" + library + " IN (SELECT value FROM json_each('" + libs + "')) OR " + title + " IN (SELECT value FROM json_each('" + titles + "')))"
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
