package music

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

type feedPage struct {
	Changes []struct{ Op, Kind, ID string }
	Next    string `json:"next_cursor"`
	More    bool   `json:"has_more"`
}

func (l *lib) page(who *audiocoretest.Caller, cur string) feedPage {
	var v feedPage
	l.get(who, "/v1/sync?cursor="+cur, 200, &v)
	if v.More {
		l.t.Fatal("unexpected extra page")
	}
	return v
}
func (p feedPage) check(t *testing.T, op, kind, id string) {
	t.Helper()
	n := 0
	for _, x := range p.Changes {
		if x.Kind == kind && x.ID == id {
			n++
			if op != x.Op {
				t.Errorf("unexpected %s for %s", x.Op, kind)
			}
		}
	}
	if op != "" && n != 1 {
		t.Errorf("got %d changes for %s, want one %s", n, kind, op)
	}
}
func (l *lib) shareAlbum(track string) {
	var album string
	if err := l.f.App.Read().QueryRow("SELECT album_id FROM music_tracks WHERE id=?", track).Scan(&album); err != nil {
		l.t.Fatal(err)
	}
	if _, err := l.f.App.Access.Share(context.Background(), access.Actor{UserID: accesstest.OwnerID}, access.ShareInput{Kind: access.KindTitle, ResourceID: album, GranteeID: "bob", Action: access.View}); err != nil {
		l.t.Fatal(err)
	}
}

func TestAlbumCreditScope(t *testing.T) {
	l := newLib(t)
	a := catalog.MusicTrack{Title: "Song", Artists: []string{"Singer"}, AlbumArtist: "Former", Album: "A", Genres: []string{"Jazz"}, MusicBrainz: &catalog.MusicBrainzIDs{Release: relA}}
	b := catalog.MusicTrack{Title: "Other", Artists: []string{"Private"}, Album: "B", Genres: []string{"Rock"}}
	l.add("A/a.mp3", "a", a)
	l.add("B/b.mp3", "b", b)
	l.mustPublish()
	track := l.trackID("A/a.mp3")
	l.shareAlbum(track)
	snap := l.page(l.bob, "")
	snap.check(t, "upsert", "music_track", track)
	snap.check(t, "upsert", "album", albumID("demo", "mb:"+relA))
	snap.check(t, "upsert", "artist", artistID("Former", ""))
	snap.check(t, "upsert", "artist", artistID("Singer", ""))
	snap.check(t, "upsert", "genre", genreID("Jazz"))
	b.Artists = []string{"Hidden"}
	b.Genres = []string{"Dance"}
	l.add("B/b.mp3", "b2", b)
	l.mustPublish()
	delta := l.page(l.bob, snap.Next)
	for _, v := range []feedPage{snap, delta} {
		for _, artist := range []string{"Private", "Hidden"} {
			v.check(t, "", "artist", artistID(artist, ""))
		}
		for _, genre := range []string{"Rock", "Dance"} {
			v.check(t, "", "genre", genreID(genre))
		}
	}
	if len(delta.Changes) != 0 || len(snap.Changes) != 5 {
		t.Fatal("sibling leaked")
	}
	a.AlbumArtist = "New"
	a.Genres = []string{"Soul"}
	l.add("A/a.mp3", "a2", a)
	l.mustPublish()
	delta = l.page(l.bob, delta.Next)
	delta.check(t, "delete", "artist", artistID("Former", ""))
	delta.check(t, "upsert", "artist", artistID("New", ""))
	delta.check(t, "delete", "genre", genreID("Jazz"))
	delta.check(t, "upsert", "genre", genreID("Soul"))
	whole := l.page(l.alice, "")
	b.Artists = a.Artists
	b.Genres = a.Genres
	l.add("B/b.mp3", "b3", b)
	l.add("A/a.mp3", "a3", a)
	l.mustPublish()
	whole = l.page(l.alice, whole.Next)
	whole.check(t, "upsert", "artist", artistID("Singer", ""))
	whole.check(t, "upsert", "genre", genreID("Soul"))
}

func TestTrackChangesTitle(t *testing.T) {
	for _, mode := range []string{"rescan", "link", "between"} {
		t.Run(mode, func(t *testing.T) {
			l := newLib(t)
			a := catalog.MusicTrack{Title: "Song", Artists: []string{"Singer"}, Album: "A", Genres: []string{"Jazz"}}
			b := a
			b.Album = "B"
			l.add("A/base.mp3", "base", a)
			if mode == "between" {
				l.add("song.mp3", "one", b)
			} else {
				l.add("song.mp3", "one", a)
			}
			l.mustPublish()
			l.shareAlbum(l.trackID("A/base.mp3"))
			track := l.trackID("song.mp3")
			if mode == "between" {
				snap := l.page(l.bob, "")
				snap.check(t, "", "music_track", track)
				l.add("song.mp3", "two", a)
				l.mustPublish()
				l.add("song.mp3", "three", b)
				l.mustPublish()
				l.page(l.bob, snap.Next).check(t, "delete", "music_track", track)
				return
			}
			if w := l.do(l.bob, "PUT", "/v1/me/favourites/music_track/"+track, "", nil); w.Code != 204 {
				t.Fatal(w.Code)
			}
			var pl Playlist
			w := l.do(l.bob, "POST", "/v1/me/playlists", `{"name":"Keep","track_ids":["`+track+`"]}`, nil)
			if w.Code != 201 || json.Unmarshal(w.Body.Bytes(), &pl) != nil {
				t.Fatal("playlist")
			}
			if mode == "link" {
				l.f.Share(t, "admin", "demo")
				l.remove("song.mp3")
				l.add("new.mp3", "two", b)
				l.mustPublish()
			}
			snap := l.page(l.bob, "")
			snap.check(t, "upsert", "favourite", "music_track:"+track)
			if mode == "link" {
				fresh := l.trackID("new.mp3")
				if w := l.f.Req(l.h, "POST", "/v1/admin/libraries/demo/links", `{"track_id":"`+fresh+`","replaces_track_id":"`+track+`"}`, nil); w.Code != 200 {
					t.Fatal(w.Code)
				}
			} else {
				l.add("song.mp3", "two", b)
				l.mustPublish()
			}
			v := l.page(l.bob, snap.Next)
			v.check(t, "delete", "music_track", track)
			v.check(t, "delete", "favourite", "music_track:"+track)
			v.check(t, "upsert", "playlist", pl.ID)
		})
	}
}

func TestBoundedCreditRows(t *testing.T) {
	l := newLib(t)
	for i := range 50 {
		l.add(fmt.Sprintf("%d/song.mp3", i), fmt.Sprint(i), catalog.MusicTrack{Title: "Song", Artists: []string{"Singer"}, Album: fmt.Sprint(i), Genres: []string{"Jazz"}})
	}
	l.mustPublish()
	const path = "0/song.mp3"
	l.shareAlbum(l.trackID(path))
	snap := l.page(l.bob, "")
	var head int64
	d := l.f.App.Read()
	if err := d.QueryRow("SELECT max(seq) FROM music_changes").Scan(&head); err != nil {
		t.Fatal(err)
	}
	tr := l.files[path]
	tr.Title = "Edited"
	l.add(path, "new", tr)
	l.mustPublish()
	var total, genres, artists int
	if err := d.QueryRow("SELECT count(*),count(*) FILTER (WHERE kind='genre'),count(*) FILTER (WHERE kind='artist') FROM music_changes WHERE seq>?", head).Scan(&total, &genres, &artists); err != nil {
		t.Fatal(err)
	}
	t.Logf("rows %d, genre %d, artist %d", total, genres, artists)
	if total != 5 || genres != 2 || artists != 2 {
		t.Error("single retag reached unrelated albums")
	}
	delta := l.page(l.bob, snap.Next)
	delta.check(t, "upsert", "genre", genreID("Jazz"))
	delta.check(t, "upsert", "artist", artistID("Singer", ""))
}

func TestSharedArtistSortChange(t *testing.T) {
	l := newLib(t)
	for _, name := range []string{"A", "B"} {
		l.add(name+".mp3", name, catalog.MusicTrack{Title: "Song", Artists: []string{"Singer"}, Album: name, AlbumArtist: "Group"})
	}
	l.mustPublish()
	// Album credits are written in album ID order. Change only the last
	// album's sort tag, leaving the first album and both track rows alone.
	var first, last string
	if err := l.f.App.Read().QueryRow("SELECT min(id),max(id) FROM music_albums").Scan(&first, &last); err != nil {
		t.Fatal(err)
	}
	var track, path string
	if err := l.f.App.Read().QueryRow("SELECT id FROM music_tracks WHERE album_id=?", first).Scan(&track); err != nil {
		t.Fatal(err)
	}
	if err := l.f.App.Read().QueryRow("SELECT path FROM music_tracks WHERE album_id=?", last).Scan(&path); err != nil {
		t.Fatal(err)
	}
	l.shareAlbum(track)
	snap := l.page(l.bob, "")
	tr := l.files[path]
	tr.AlbumArtistSort = "Changed"
	l.files[path] = tr
	l.mustPublish()
	delta := l.page(l.bob, snap.Next)
	delta.check(t, "upsert", "artist", artistID("Group", ""))
	if len(delta.Changes) != 1 {
		t.Error("expected only the shared artist")
	}
}

func TestFavouriteArtistCredits(t *testing.T) {
	for _, mode := range []string{"rescan", "link"} {
		t.Run(mode, func(t *testing.T) {
			l := newLib(t)
			a := catalog.MusicTrack{Title: "Song", Album: "A", AlbumArtist: "Group", Artists: []string{"Singer"}}
			b := a
			b.Album = "B"
			l.add("a.mp3", "first", a)
			l.add("b.mp3", "second", b)
			l.mustPublish()
			old := l.trackID("a.mp3")
			l.shareAlbum(old)
			id := artistID("Singer", "")
			fav := "artist:" + id
			l.f.Share(t, "admin", "demo")
			for _, who := range []*audiocoretest.Caller{l.alice, l.bob} {
				if w := l.do(who, "PUT", "/v1/me/favourites/artist/"+id, "", nil); w.Code != 204 {
					t.Fatal(w.Code)
				}
			}
			if mode == "link" {
				l.remove("a.mp3")
				l.add("new.mp3", "replacement", a)
				l.mustPublish()
			}
			whole := l.page(l.alice, "")
			title := l.page(l.bob, "")
			nonholder := l.page(l.f.Admin, "")
			title.check(t, "upsert", "favourite", fav)
			var head int64
			if err := l.f.App.Read().QueryRow("SELECT max(seq) FROM music_changes").Scan(&head); err != nil {
				t.Fatal(err)
			}
			want := "delete"
			if mode == "rescan" {
				a.Artists = []string{"Other"}
				l.add("a.mp3", "changed", a)
				l.add("b.mp3", "changed too", b)
				l.mustPublish()
			} else {
				want = "upsert"
				fresh := l.trackID("new.mp3")
				if w := l.f.Req(l.h, "POST", "/v1/admin/libraries/demo/links", `{"track_id":"`+fresh+`","replaces_track_id":"`+old+`"}`, nil); w.Code != 200 {
					t.Fatal(w.Code)
				}
			}
			delta := l.page(l.bob, title.Next)
			delta.check(t, want, "artist", id)
			delta.check(t, want, "favourite", fav)
			l.page(l.alice, whole.Next).check(t, "upsert", "favourite", fav)
			l.page(l.f.Admin, nonholder.Next).check(t, "", "favourite", fav)
			var holders, others int
			if err := l.f.App.Read().QueryRow(`SELECT count(DISTINCT account_id),count(*) FILTER (WHERE account_id NOT IN ('alice','bob')) FROM music_changes WHERE seq>? AND kind='favourite' AND item_id=?`, head, fav).Scan(&holders, &others); err != nil {
				t.Fatal(err)
			}
			if holders != 2 || others != 0 {
				t.Fatal("incorrect favourite recipients")
			}
		})
	}
}

func TestFavouriteAcrossSnapshotAndReplay(t *testing.T) {
	l := newLib(t)
	l.add("song.mp3", "song", catalog.MusicTrack{Title: "Song", Artists: []string{"Singer"}, Album: "Album"})
	l.mustPublish()
	var first feedPage
	l.get(l.alice, "/v1/sync?limit=1", 200, &first)
	if !first.More {
		t.Fatal("expected an unfinished snapshot")
	}
	id := artistID("Singer", "")
	if w := l.do(l.alice, "PUT", "/v1/me/favourites/artist/"+id, "", nil); w.Code != 204 {
		t.Fatal(w.Code)
	}
	l.page(l.alice, first.Next).check(t, "upsert", "favourite", "artist:"+id)
}
