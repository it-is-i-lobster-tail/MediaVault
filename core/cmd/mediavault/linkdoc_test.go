package main

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

// jsonNames are the JSON member names of t's fields.
func jsonNames(t *testing.T, typ reflect.Type) map[string]reflect.StructField {
	t.Helper()
	out := map[string]reflect.StructField{}
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		out[name] = f
	}
	return out
}

// TestLinkDocIsTheWholeDocument: the edge link carries every field of
// shared/search.Document, each under a JSON name the edge spec's
// SearchDocument defines, and nothing else. It fills each field by
// reflection, so a field added to Document (MED-74's title id, say) fails
// here until it has a name the spec knows, and then reaches the edge with
// no change to the link.
func TestLinkDocIsTheWholeDocument(t *testing.T) {
	var d search.Document
	v := reflect.ValueOf(&d).Elem()
	spec := jsonNames(t, reflect.TypeFor[edgegen.SearchDocument]())
	names := map[string]bool{}
	for i := range v.NumField() {
		f := v.Type().Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			t.Fatalf("search.Document.%s has no JSON name: give it the edge spec's", f.Name)
		}
		if _, ok := spec[name]; !ok {
			t.Fatalf("search.Document.%s is %q, which edge.yaml's SearchDocument does not define", f.Name, name)
		}
		names[name] = true
		fv := v.Field(i)
		switch fv.Kind() {
		case reflect.String:
			fv.SetString(fmt.Sprintf("value of %s \u00e9\u00a0", f.Name))
		case reflect.Int, reflect.Int64, reflect.Int32:
			fv.SetInt(int64(1000 + i))
		case reflect.Slice:
			if fv.Type().Elem().Kind() != reflect.String {
				t.Fatalf("search.Document.%s: teach this test its type %s", f.Name, fv.Type())
			}
			fv.Set(reflect.ValueOf([]string{"one of " + f.Name, "", "three"}))
		case reflect.Pointer:
			if fv.Type().Elem().Kind() != reflect.String {
				t.Fatalf("search.Document.%s: teach this test its type %s", f.Name, fv.Type())
			}
			s := "pointed to by " + f.Name
			fv.Set(reflect.ValueOf(&s))
		default:
			t.Fatalf("search.Document.%s: teach this test its type %s", f.Name, fv.Type())
		}
	}

	ld, err := linkDoc(d)
	if err != nil {
		t.Fatal(err)
	}
	if ld.Kind != d.Kind || ld.ID != d.ID || ld.Library != d.Scope {
		t.Fatalf("the link's own key and library: %+v", ld)
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(ld.JSON, &members); err != nil {
		t.Fatal(err)
	}
	if len(members) != len(names) {
		t.Fatalf("%d members on the wire, %d fields in the document: %s", len(members), len(names), ld.JSON)
	}
	for n := range names {
		if _, ok := members[n]; !ok {
			t.Errorf("%q does not reach the edge", n)
		}
	}
	var back search.Document
	if err := json.Unmarshal(ld.JSON, &back); err != nil || !reflect.DeepEqual(back, d) {
		t.Fatalf("the edge reads back %+v, not %+v (%v)", back, d, err)
	}

	// A document without fields still has a list on the wire, as the
	// spec requires.
	ld, err = linkDoc(search.Document{Kind: "person", ID: "p"})
	if err != nil || !strings.Contains(string(ld.JSON), `"fields":[]`) {
		t.Fatalf("no fields: %s %v", ld.JSON, err)
	}
}
