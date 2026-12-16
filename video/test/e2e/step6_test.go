package e2e

import (
	"net/http"
	"testing"
)

type udJSON struct {
	Played    bool  `json:"played"`
	PlayCount int   `json:"play_count"`
	Favourite bool  `json:"favourite"`
	Position  int64 `json:"position_ms"`
}

func (st *stack) itemAs(profile, id string) aItem {
	st.t.Helper()
	r := st.apiAs(profile, "GET", "/api/v1/items/"+id, nil)
	if r.status != 200 {
		st.t.Fatalf("GET item %s as %s: %d %s", id, profile, r.status, r.body)
	}
	var it aItem
	if err := r.json(&it); err != nil {
		st.t.Fatal(err)
	}
	return it
}

func stepUserData(t *testing.T, st *stack) {
	w := st.world
	if w == nil {
		t.Skip("no world from step 3")
	}
	var matrix, heat, series, oldStyle aItem
	for _, it := range w.items["Movies"] {
		switch it.Title {
		case "The Matrix":
			matrix = it
		case "Heat":
			heat = it
		}
	}
	for _, it := range w.items["Shows"] {
		switch {
		case it.Kind == "series" && it.Title == "Test Show":
			series = it
		case it.Kind == "series" && it.Title == "Old Style Show":
			oldStyle = it
		}
	}
	st.ids["matrix"], st.ids["heat"], st.ids["series"] = matrix.ID, heat.ID, series.ID

	t.Run("movie played and unplayed", func(t *testing.T) {
		st.t = t
		st.mustCtl("a", "played", matrix.ID)
		it := st.itemAs("a", matrix.ID)
		if !it.UserData.Played || it.UserData.PlayCount < 1 {
			t.Errorf("after played: %+v", it.UserData)
		}
		if got := listAll[aItem](st, "a", "items", "--library", st.ids["lib:Movies"], "--played"); !hasID(got, matrix.ID) {
			t.Errorf("--played does not list the movie")
		}
		if got := listAll[aItem](st, "a", "items", "--library", st.ids["lib:Movies"], "--unplayed"); hasID(got, matrix.ID) {
			t.Errorf("--unplayed lists the played movie")
		}
		// Idempotent: a second PUT must not blow up or change the state.
		r := st.apiAs("a", "PUT", "/api/v1/items/"+matrix.ID+"/played", nil)
		var ud udJSON
		_ = r.json(&ud)
		if r.status != 200 || !ud.Played {
			t.Errorf("second PUT played: %d %s", r.status, r.body)
		}
		st.mustCtl("a", "unplayed", matrix.ID)
		if it := st.itemAs("a", matrix.ID); it.UserData.Played {
			t.Errorf("after unplayed: %+v", it.UserData)
		}
		// Left played for the restart step.
		st.mustCtl("a", "played", matrix.ID)
	})

	t.Run("movie favourite and home", func(t *testing.T) {
		st.t = t
		st.mustCtl("a", "favourite", matrix.ID)
		if it := st.itemAs("a", matrix.ID); !it.UserData.Favourite {
			t.Errorf("favourite not set: %+v", it.UserData)
		}
		var h homeRes
		st.mustAPI(t, "a", "/api/v1/home", &h)
		if !hasID(h.Favourite, matrix.ID) {
			t.Errorf("home favourites lack the movie: %v", h.Favourite)
		}
		if got := listAll[aItem](st, "a", "items", "--favourite"); !hasID(got, matrix.ID) {
			t.Errorf("--favourite does not list the movie")
		}
		st.mustCtl("a", "unfavourite", matrix.ID)
		st.mustAPI(t, "a", "/api/v1/home", &h)
		if hasID(h.Favourite, matrix.ID) {
			t.Errorf("home favourites still list the unfavourited movie")
		}
		st.mustCtl("a", "favourite", matrix.ID)
	})

	t.Run("isolation between users", func(t *testing.T) {
		st.t = t
		// B sees the Matrix, but not A's state.
		if it := st.itemAs("b", matrix.ID); it.UserData.Played || it.UserData.Favourite || it.UserData.PlayCount != 0 {
			t.Errorf("B sees A's state on the Matrix: %+v", it.UserData)
		}
		var hb homeRes
		st.mustAPI(t, "b", "/api/v1/home", &hb)
		if hasID(hb.Favourite, matrix.ID) {
			t.Errorf("B's home favourites show A's favourite")
		}
		if got := listAll[aItem](st, "b", "items", "--played"); len(got) != 0 {
			t.Errorf("B's --played lists %d items", len(got))
		}
		st.mustCtl("b", "played", heat.ID)
		st.mustCtl("b", "favourite", heat.ID)
		if it := st.itemAs("a", heat.ID); it.UserData.Played || it.UserData.Favourite {
			t.Errorf("B's play of Heat shows on A: %+v", it.UserData)
		}
		if it := st.itemAs("b", heat.ID); !it.UserData.Played || !it.UserData.Favourite {
			t.Errorf("B's own state lost: %+v", it.UserData)
		}
		// B cannot touch what B cannot see.
		if r := st.apiAs("b", "PUT", "/api/v1/items/"+series.ID+"/played", nil); r.status != http.StatusNotFound {
			t.Errorf("B marks an invisible series played: %d", r.status)
		}
	})

	t.Run("series container", func(t *testing.T) {
		st.t = t
		st.mustCtl("a", "played", series.ID)
		s := st.itemAs("a", series.ID)
		if !s.UserData.Played {
			t.Errorf("series not played after played on the container: %+v", s.UserData)
		}
		if s.UnplayedCount == nil || *s.UnplayedCount != 0 {
			t.Errorf("series unplayed_count %v after played", s.UnplayedCount)
		}
		eps := apiPages[aItem](st, "a", "/api/v1/items/"+series.ID+"/episodes")
		if len(eps) != 6 {
			t.Errorf("Test Show lists %d episodes, want 6", len(eps))
		}
		for _, e := range eps {
			if !e.UserData.Played {
				t.Errorf("episode %s S%vE%v not played", e.Title, e.SeasonNumber, e.IndexNumber)
			}
		}
		for _, se := range apiPages[aItem](st, "a", "/api/v1/items/"+series.ID+"/children") {
			if !se.UserData.Played {
				t.Errorf("season %v not played", se.IndexNumber)
			}
		}
		// Unplay one episode: the series is no longer played; count is 1.
		st.mustCtl("a", "unplayed", eps[0].ID)
		s = st.itemAs("a", series.ID)
		if s.UserData.Played || s.UnplayedCount == nil || *s.UnplayedCount != 1 {
			t.Errorf("series after one unplayed episode: played=%v unplayed_count=%v", s.UserData.Played, s.UnplayedCount)
		}
		// Favouriting a container is the container's own.
		st.mustCtl("a", "favourite", series.ID)
		s = st.itemAs("a", series.ID)
		if !s.UserData.Favourite {
			t.Errorf("series not favourite")
		}
		if e := st.itemAs("a", eps[1].ID); e.UserData.Favourite {
			t.Errorf("favourite on the series spread to its episodes")
		}
		var h homeRes
		st.mustAPI(t, "a", "/api/v1/home", &h)
		if !hasID(h.Favourite, series.ID) {
			t.Errorf("home favourites lack the series")
		}
		// Played all again; unplay the whole series via the container.
		st.mustCtl("a", "unplayed", series.ID)
		for _, e := range apiPages[aItem](st, "a", "/api/v1/items/"+series.ID+"/episodes") {
			if e.UserData.Played {
				t.Errorf("episode still played after unplayed on the series")
			}
		}
		st.mustCtl("a", "played", series.ID) // final state for the restart step
	})

	t.Run("next up", func(t *testing.T) {
		st.t = t
		eps := apiPages[aItem](st, "a", "/api/v1/items/"+oldStyle.ID+"/episodes")
		if len(eps) != 2 {
			t.Fatalf("Old Style Show has %d episodes", len(eps))
		}
		st.mustCtl("a", "played", eps[0].ID)
		var h homeRes
		st.mustAPI(t, "a", "/api/v1/home", &h)
		if !hasID(h.NextUp, eps[1].ID) {
			t.Errorf("next_up lacks the unplayed second episode after playing the first: %v", titlesOf(h.NextUp))
		}
		st.mustCtl("a", "unplayed", eps[0].ID)
	})
}

func hasID(items []aItem, id string) bool {
	for _, i := range items {
		if i.ID == id {
			return true
		}
	}
	return false
}

func titlesOf(items []aItem) []string {
	var out []string
	for _, i := range items {
		out = append(out, i.Title)
	}
	return out
}
