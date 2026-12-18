package httprange

import (
	"net/http"
	"testing"
)

// TestStrictLists: what a list names after the strict reading, for each of
// the three readers (If-None-Match weak with and without the wildcard, and
// If-Match strong).
func TestStrictLists(t *testing.T) {
	tag := ETag("a")
	for _, c := range []struct {
		list               string
		none, names, match bool
	}{
		{tag + "\t", true, true, true},
		{tag + "   ", true, true, true},
		{tag + " \t , \"b\"", true, true, true},
		{tag + ";", false, false, false},
		{tag + " ;", false, false, false},
		{tag + ",", true, true, true},
		{tag + ",,", true, true, true},
		{`"b",`, false, false, false},
		{`"x", *`, true, false, true},
		{`"x", *, ` + tag, true, true, true},
		{`*, ` + tag, true, true, true},
		{`* ` + tag, false, false, false},
		{`*` + tag, false, false, false},
		{`*;`, false, false, false},
		{`* ,`, true, false, true},
		{`*`, true, false, true},
		{`"x", W/` + tag, true, true, false},
		{`W/"x", ` + tag, true, true, true},
		{`W/` + tag + ` , "x"`, true, true, false},
		{`"x" "y", ` + tag, false, false, false},
		{`"x", "y"junk, ` + tag, false, false, false},
		{`"x", ` + tag + `junk`, false, false, false},
		{`"x"junk`, false, false, false},
		{`"x"`, false, false, false},
	} {
		none := NoneMatch(http.Header{"If-None-Match": {c.list}}, tag)
		names := NamesTag(http.Header{"If-None-Match": {c.list}}, tag)
		match := listNames(http.Header{"If-Match": {c.list}}, "If-Match", tag, false, true)
		if none != c.none || names != c.names || match != c.match {
			t.Errorf("%q: NoneMatch %v NamesTag %v IfMatch %v, want %v %v %v", c.list, none, names, match, c.none, c.names, c.match)
		}
	}
	// Several field lines are one list.
	if !NamesTag(http.Header{"If-None-Match": {`"x"`, tag}}, tag) || NamesTag(http.Header{"If-None-Match": {`"x" `, `junk`, tag}}, tag) {
		t.Error("field lines")
	}
	// An empty tag is never named, but a wildcard still matches If-Match.
	if NamesTag(http.Header{"If-None-Match": {`""`}}, "") || NamesTag(http.Header{"If-None-Match": {`*`}}, "") {
		t.Error("empty etag named")
	}
	if !listNames(http.Header{"If-Match": {"*"}}, "If-Match", "", false, true) || listNames(http.Header{"If-Match": {`""`}}, "If-Match", "", false, true) {
		t.Error("If-Match with an empty etag")
	}
}

// TestWellFormedListsStillMatch: every list that was well formed under the
// loose reading names what it did.
func TestWellFormedListsStillMatch(t *testing.T) {
	tag := ETag("0123abcd")
	for _, l := range []string{tag, "W/" + tag, `"x",` + tag, `"x" , ` + tag, `"x",	` + tag, tag + ` , "x"`, `W/"x", W/` + tag, "*", " * ", `"x", *`, `*,"x"`} {
		if !NoneMatch(http.Header{"If-None-Match": {l}}, tag) {
			t.Errorf("%q no longer matches", l)
		}
	}
}
