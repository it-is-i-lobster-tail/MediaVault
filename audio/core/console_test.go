package core_test

import (
	"database/sql"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

func TestStrictQuery(t *testing.T) {
	for _, ok := range []string{"", "q=a", "q=%C3%A9t%C3%A9&limit=2", "q=", "q=a+b"} {
		if _, e := core.StrictQuery(ok, "q", "limit"); e != nil {
			t.Errorf("%q refused: %v", ok, e)
		}
	}
	for _, bad := range []string{"q=%zz", "q=%", "q=%G0", "q=a;limit=2", "=x", "q=a&q=b", "other=1", "q%zz=1", "&", "q=a&"} {
		if _, e := core.StrictQuery(bad, "q", "limit"); e == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	v, _ := core.StrictQuery("q=%C3%89T%C3%89+x", "q")
	if v.Get("q") != "ÉTÉ x" {
		t.Fatal(v)
	}
}

func TestFoldIsUnicodeInSQL(t *testing.T) {
	db, e := sql.Open("sqlite", ":memory:")
	if e != nil {
		t.Fatal(e)
	}
	defer db.Close()
	var got string
	if e = db.QueryRow("SELECT neptone_fold(?)", "ÉLODIE Ünïcode ΣΑΣ").Scan(&got); e != nil {
		t.Fatal(e)
	}
	if want := core.Fold("ÉLODIE Ünïcode ΣΑΣ"); got != want || got != "élodie ünïcode σασ" {
		t.Fatalf("got %q want %q", got, want)
	}
}
