package podcast

import (
	"database/sql"
	"encoding/json"
	"net/url"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
)

type searchResult struct {
	Kind    string               `json:"kind"`
	Score   float64              `json:"score"`
	Show    *struct{ ID string } `json:"show"`
	Episode *struct{ ID string } `json:"episode"`
}

func (r searchResult) id() string {
	if r.Show != nil {
		return r.Show.ID
	}
	if r.Episode != nil {
		return r.Episode.ID
	}
	return ""
}

// search catches the index up and returns the hits of q as kind/id.
func (s *pods) search(cert *audiocoretest.Caller, q, kinds string) []searchResult {
	s.t.Helper()
	if e := s.x.App.CatchUpSearch(s.t.Context()); e != nil {
		s.t.Fatal(e)
	}
	target := "/v1/search?scope=podcasts&q=" + url.QueryEscape(q)
	if kinds != "" {
		target += "&kinds=" + kinds
	}
	var v struct {
		Results []searchResult `json:"results"`
	}
	if e := json.Unmarshal(s.do(cert, "GET", target, "", nil, 200), &v); e != nil {
		s.t.Fatal(e)
	}
	for i, r := range v.Results {
		if r.Score <= 0 || r.Score > 1 || i > 0 && r.Score > v.Results[i-1].Score {
			s.t.Fatalf("search %q: scores out of order or range: %+v", q, v.Results)
		}
	}
	return v.Results
}

func ids(rs []searchResult) map[string]string {
	out := map[string]string{}
	for _, r := range rs {
		out[r.id()] = r.Kind
	}
	return out
}

func TestPodcastSearchIndex(t *testing.T) {
	s := newPods(t)
	s.batch("b1", 1, []string{"Pilot Episode", "Second Talk"}, nil, nil)
	pilot, _ := s.episode("Pilot Episode")
	second, _ := s.episode("Second Talk")
	var show string
	if e := s.x.App.Read().QueryRow("SELECT id FROM podcast_shows").Scan(&show); e != nil {
		t.Fatal(e)
	}
	if got := ids(s.search(s.a, "pilot", "")); len(got) != 1 || got[pilot] != "episode" {
		t.Fatalf("pilot: %v", got)
	}
	// Publisher and the show's title reach shows and episodes respectively.
	if got := ids(s.search(s.a, "publisher", "")); len(got) != 1 || got[show] != "show" {
		t.Fatalf("publisher: %v", got)
	}
	if got := ids(s.search(s.a, "fixture", "episode")); len(got) != 2 || got[pilot] == "" || got[second] == "" {
		t.Fatalf("episodes by show title: %v", got)
	}

	// A collected episode is found without a restart; an episode titled
	// like its show scores the same as the show, which comes first.
	s.batch("b2", 2, []string{"Pilot Episode", "Second Talk", "Fresh News", "Fixture Show"}, nil, nil)
	fresh, _ := s.episode("Fresh News")
	namesake, _ := s.episode("Fixture Show")
	if got := ids(s.search(s.a, "fresh", "")); len(got) != 1 || got[fresh] != "episode" {
		t.Fatalf("fresh: %v", got)
	}
	res := s.search(s.a, "fixture show", "")
	if len(res) < 2 || res[0].id() != show || res[1].id() != namesake || res[0].Score != res[1].Score {
		t.Fatalf("show before an equal episode: %+v", res)
	}

	// A show rename updates every episode's document, recorded in one
	// statement for the episodes and once for the show.
	var before int
	_ = s.x.App.Read().QueryRow("SELECT count(*) FROM search_changes WHERE index_name='podcasts'").Scan(&before)
	s.show = "Renamed Programme"
	s.batch("b3", 3, []string{"Fresh News"}, nil, nil)
	var after int
	_ = s.x.App.Read().QueryRow("SELECT count(*) FROM search_changes WHERE index_name='podcasts'").Scan(&after)
	if after-before != 5 {
		t.Fatalf("a rename of a show with 4 episodes recorded %d changes, want 5", after-before)
	}
	if got := ids(s.search(s.a, "programme", "episode")); len(got) != 4 {
		t.Fatalf("episodes after the rename: %v", got)
	}
	if got := ids(s.search(s.a, "fixture", "")); len(got) != 1 || got[namesake] != "episode" {
		t.Fatalf("old show title still matches: %v", got)
	}
	// An import that changes nothing searchable records nothing for search.
	_ = s.x.App.Read().QueryRow("SELECT count(*) FROM search_changes WHERE index_name='podcasts'").Scan(&before)
	s.batch("b4", 4, []string{"Fresh News"}, nil, nil)
	_ = s.x.App.Read().QueryRow("SELECT count(*) FROM search_changes WHERE index_name='podcasts'").Scan(&after)
	if after != before {
		t.Fatalf("an unchanged import recorded %d search changes", after-before)
	}

	// Grants: a revoked account sees nothing; a re-grant brings hits back.
	s.grant("bob")
	if got := s.search(s.b, "programme", ""); len(got) != 0 {
		t.Fatalf("hits without a grant: %+v", got)
	}
	s.grant("bob", "demo")
	if got := ids(s.search(s.b, "programme", "show")); len(got) != 1 || got[show] != "show" {
		t.Fatalf("hits after the re-grant: %v", got)
	}

	// A restart rebuilds from the tables alone, without the change rows.
	s.x.App.Close()
	if e := db.Tx(t.Context(), s.x.DB, func(tx *sql.Tx) error {
		_, e := tx.Exec("DELETE FROM search_changes")
		return e
	}); e != nil {
		t.Fatal(e)
	}
	s.x.Open(t)
	s.h = s.x.Handler()
	if got := ids(s.search(s.a, "programme", "")); len(got) != 5 || got[show] != "show" || got[pilot] != "episode" {
		t.Fatalf("after a restart: %v", got)
	}
}
