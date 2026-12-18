package e2e

import (
	"encoding/json"
	"strings"
	"testing"
)

type scanJSON struct {
	ID           string `json:"id"`
	LibraryID    string `json:"library_id"`
	State        string `json:"state"`
	Trigger      string `json:"trigger"`
	CreatedAt    int64  `json:"created_at"`
	FilesSeen    int64  `json:"files_seen"`
	FilesAdded   int64  `json:"files_added"`
	FilesChanged int64  `json:"files_changed"`
	FilesRemoved int64  `json:"files_removed"`
	ItemsAdded   int64  `json:"items_added"`
	ItemsRemoved int64  `json:"items_removed"`
	Error        string `json:"error"`
	EntryCounts  *struct {
		Info, Warning, Error int64
	} `json:"entry_counts"`
}

type libJSON struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

var libSpecs = []struct{ name, kind, folder string }{
	{"Movies", "movies", "fx:movies"},
	{"Shows", "shows", "fx:shows"},
	{"YouTube", "youtube", "fx:youtube"},
}

func stepLibraries(t *testing.T, st *stack) {
	r := st.mustCtl("a", "admin", "roots")
	if !strings.Contains(r.out, "fx") || !strings.Contains(r.out, "bulk") {
		t.Errorf("admin roots: %s", r)
	}
	r = st.mustCtl("a", "admin", "dirs", "fx")
	for _, d := range []string{"movies", "shows", "youtube", "codecs"} {
		if !strings.Contains(r.out, d) {
			t.Errorf("admin dirs fx lacks %s: %s", d, r.out)
		}
	}
	for _, l := range libSpecs {
		var lib libJSON
		st.ctlJSON("a", &lib, "admin", "libraries", "create", "--name", l.name, "--kind", l.kind, "--folder", l.folder)
		st.ids["lib:"+l.name] = lib.ID
	}
	// Give A (an admin browses under the same rule as everyone) every library.
	st.mustCtl("a", "admin", "users", "set-libraries", "--all", st.ids["A"])

	for _, l := range libSpecs {
		var s scanJSON
		st.ctlJSON("a", &s, "admin", "scan", "start", "--wait", "--interval", "200ms", l.name)
		st.ids["scan:"+l.name] = s.ID
		if s.State != "done" {
			t.Errorf("scan %s: state %s: %s", l.name, s.State, s.Error)
		}
		t.Logf("scan %-8s seen=%d added=%d changed=%d removed=%d items+%d items-%d entries=%+v", l.name,
			s.FilesSeen, s.FilesAdded, s.FilesChanged, s.FilesRemoved, s.ItemsAdded, s.ItemsRemoved, s.EntryCounts)
		if s.FilesSeen == 0 || s.ItemsAdded == 0 || s.FilesAdded == 0 || s.FilesAdded > s.FilesSeen || s.FilesRemoved != 0 {
			t.Errorf("scan %s counters implausible: %+v", l.name, s)
		}
		t.Run("first scan removes nothing: "+l.name, func(t *testing.T) {
			if s.ItemsRemoved != 0 {
				t.Errorf("first scan of %s reports items_removed=%d (items_added=%d)", l.name, s.ItemsRemoved, s.ItemsAdded)
			}
		})
	}
	var status struct {
		Counts struct {
			Users, Libraries, Files int64
			Items                   map[string]int64
		}
		Worker struct {
			Reachable bool
			Error     string
		}
	}
	st.ctlJSON("a", &status, "admin", "status")
	if !status.Worker.Reachable || status.Counts.Libraries != 3 {
		t.Errorf("admin status: %+v", status)
	}
	t.Logf("status counts: %+v", status.Counts)

	// The search index rebuilt on demand holds the scanned items.
	st.mustCtl("a", "admin", "search", "rebuild", "--wait", "--interval", "100ms")
	var search struct {
		Indexes []struct {
			Index, State string
			Documents    int64
		}
	}
	st.ctlJSON("a", &search, "admin", "search", "status")
	if len(search.Indexes) != 1 || search.Indexes[0].Index != "video" || search.Indexes[0].State != "ready" || search.Indexes[0].Documents == 0 {
		t.Errorf("admin search status: %+v", search)
	}
	b, _ := json.Marshal(status.Counts)
	st.ids["counts"] = string(b)
}
