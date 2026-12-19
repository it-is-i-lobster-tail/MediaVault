package access

import (
	"reflect"
	"testing"
)

// TestShareReadsCarryNames: every share read gives the grantee's name, and
// the shared-with list the library's name and kind and its owner's name,
// read at request time so a rename shows; a share to everyone names no one.
// A title's grantee learns the library's name and owner and nothing more.
func TestShareReadsCarryNames(t *testing.T) {
	f := newFixture(t)
	f.videoTitles()
	owner, u, w := f.user("Owner"), f.user("Una"), f.user("Wes")
	own := Actor{UserID: owner}
	lib := f.library(owner, "movies")
	m := f.movie(lib)
	toU := f.share(own, ShareInput{Kind: KindLibrary, ResourceID: lib, GranteeID: u, Action: View})
	toAll := f.share(own, ShareInput{Kind: KindLibrary, ResourceID: lib, Action: View})
	title := f.share(own, ShareInput{Kind: KindTitle, ResourceID: m, GranteeID: w, Action: View})
	if toU.GranteeName != "Una" || toAll.GranteeName != "" || title.GranteeName != "Wes" {
		t.Fatalf("create: %q %q %q", toU.GranteeName, toAll.GranteeName, title.GranteeName)
	}

	f.exec(`UPDATE users SET display_name = ? WHERE id = ?`, "Una Renamed", u)
	f.exec(`UPDATE users SET display_name = ? WHERE id = ?`, "Owner Renamed", owner)
	name := "Films"
	if _, err := f.s.UpdateLibrary(f.ctx, own, lib, LibraryPatch{Name: &name}); err != nil {
		t.Fatal(err)
	}

	admin := Actor{UserID: f.user("Admin"), IsAdmin: true}
	for _, a := range []Actor{own, admin} {
		got, err := f.s.GetShare(f.ctx, a, toU.ID)
		if err != nil || got.GranteeName != "Una Renamed" {
			t.Errorf("get as %+v: %q %v", a, got.GranteeName, err)
		}
		list, err := f.s.ListShares(f.ctx, a, ShareFilter{LibraryID: lib})
		if err != nil || len(list) != 3 {
			t.Fatalf("list as %+v: %d %v", a, len(list), err)
		}
		names := map[string]string{}
		for _, sh := range list {
			names[sh.ID] = sh.GranteeName
		}
		want := map[string]string{toU.ID: "Una Renamed", toAll.ID: "", title.ID: "Wes"}
		if !reflect.DeepEqual(names, want) {
			t.Errorf("list as %+v: %v", a, names)
		}
	}
	dl := Download
	patched, err := f.s.UpdateShare(f.ctx, own, toU.ID, toU.Revision, SharePatch{Action: &dl})
	if err != nil || patched.GranteeName != "Una Renamed" {
		t.Errorf("patch: %q %v", patched.GranteeName, err)
	}
	if _, err := f.s.GetShare(f.ctx, Actor{UserID: w}, toU.ID); err == nil {
		t.Error("a title's grantee reads another share of the library")
	}

	entries, err := f.s.SharedWith(f.ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	var mine *SharedEntry
	for i := range entries {
		if entries[i].ShareID == title.ID {
			mine = &entries[i]
		}
	}
	// The title grantee also sees the share to everyone; the title's entry
	// is the one in question.
	if mine == nil {
		t.Fatalf("title share missing: %+v", entries)
	}
	want := SharedEntry{
		ShareID: title.ID, Kind: KindTitle, ResourceID: m, LibraryID: lib, LibraryName: "Films",
		LibraryKind: "movies", OwnerID: owner, OwnerName: "Owner Renamed", Action: View,
	}
	if *mine != want {
		t.Errorf("title entry:\n got %+v\nwant %+v", *mine, want)
	}
}
