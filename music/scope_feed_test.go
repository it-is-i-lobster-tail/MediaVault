package music

import (
	"context"
	"encoding/json"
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
