package edge

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strconv"
	"strings"
)

// shapeProblems reads a policy document's tokens against Policy's JSON
// shape before anything is unmarshalled. encoding/json matches member
// names without regard to case and keeps the last of repeated members, so
// `{"Mode":"pass"}` or two `revision`s would be read as something the
// admin never wrote; and its type errors name Go fields, not JSON paths.
// Here a member name must equal its JSON name exactly, appear once, and
// hold the type the specs give; every miss is a Problem naming its path.
// A document that is not JSON at all is an error, not a Problem.
func shapeProblems(b []byte) ([]Problem, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var ps problemList
	tok, err := dec.Token()
	if err != nil {
		return nil, errors.New("not a JSON document")
	}
	if err := walkShape(dec, tok, reflect.TypeFor[Policy](), "", &ps); err != nil {
		return nil, errors.New("not a JSON document")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("data after the document")
	}
	return ps.done(), nil
}

// MaxPolicyProblems bounds the problems one policy reports; past it the
// last problem says there are more.
const MaxPolicyProblems = 50

// problemList collects problems up to MaxPolicyProblems.
type problemList struct {
	list []Problem
	more bool
}

func (l *problemList) add(field, msg string) {
	if len(l.list) < MaxPolicyProblems-1 {
		l.list = append(l.list, Problem{Field: field, Message: msg})
	} else {
		l.more = true
	}
}

func (l *problemList) done() []Problem {
	if l.more {
		return append(l.list, Problem{Field: "$", Message: "more problems not listed"})
	}
	return l.list
}

// listLimit is the most elements a list of elem may hold, 0 for none.
func listLimit(elem reflect.Type) int {
	if elem == reflect.TypeFor[Placement]() {
		return MaxPlacements
	}
	return 0
}

// fieldOf is the struct field whose JSON name is exactly name.
func fieldOf(t reflect.Type, name string) (reflect.StructField, bool) {
	for i := range t.NumField() {
		f := t.Field(i)
		if tag, _, _ := strings.Cut(f.Tag.Get("json"), ","); tag == name {
			return f, true
		}
	}
	return reflect.StructField{}, false
}

func joinPath(path, member string) string {
	if path == "" {
		return member
	}
	return path + "." + member
}

// walkShape checks the value that starts with tok against t. It returns
// an error only for broken JSON; shape misses go to ps.
//
// A problem's field is built from the specs' names and list indexes only,
// never from the document: an unknown member is reported at its parent
// (once per parent), so no text of the document reaches a problem.
func walkShape(dec *json.Decoder, tok json.Token, t reflect.Type, path string, ps *problemList) error {
	field := path
	if field == "" {
		field = "$"
	}
	bad := func(msg string) error {
		ps.add(field, msg)
		return skipValue(dec, tok)
	}
	if tok == nil {
		return bad("must not be null")
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Struct:
		if tok != json.Delim('{') {
			return bad("must be an object")
		}
		seen := map[string]bool{}
		unknown := false
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return err
			}
			name, _ := kt.(string)
			vt, err := dec.Token()
			if err != nil {
				return err
			}
			mp := joinPath(path, name)
			f, ok := fieldOf(t, name)
			switch {
			case !ok:
				if !unknown {
					ps.add(field, "has an unknown member (names are exact and lower case)")
					unknown = true
				}
				if err := skipValue(dec, vt); err != nil {
					return err
				}
				continue
			case seen[name]:
				ps.add(mp, "appears more than once")
			}
			seen[name] = true
			if err := walkShape(dec, vt, f.Type, mp, ps); err != nil {
				return err
			}
		}
		_, err := dec.Token() // '}'
		return err
	case reflect.Slice:
		if tok != json.Delim('[') {
			return bad("must be an array")
		}
		limit := listLimit(t.Elem())
		for i := 0; dec.More(); i++ {
			vt, err := dec.Token()
			if err != nil {
				return err
			}
			if limit > 0 && i == limit {
				// Past the limit nothing is checked: the list gets one
				// problem and the rest is only read past.
				ps.add(field, "at most "+strconv.Itoa(limit))
				if err := skipValue(dec, vt); err != nil {
					return err
				}
				return skipValue(dec, json.Delim('['))
			}
			if err := walkShape(dec, vt, t.Elem(), path+"["+strconv.Itoa(i)+"]", ps); err != nil {
				return err
			}
		}
		_, err := dec.Token() // ']'
		return err
	case reflect.String:
		if _, ok := tok.(string); !ok {
			return bad("must be a string")
		}
		return nil
	case reflect.Int64:
		n, ok := tok.(json.Number)
		if !ok {
			return bad("must be a number")
		}
		if _, err := strconv.ParseInt(string(n), 10, 64); err != nil {
			if errors.Is(err, strconv.ErrRange) {
				return bad("is out of range")
			}
			return bad("must be a whole number without a fraction or exponent")
		}
		return nil
	}
	return bad("has no JSON form")
}

// skipValue consumes the rest of a value whose first token is tok.
func skipValue(dec *json.Decoder, tok json.Token) error {
	if tok != json.Delim('{') && tok != json.Delim('[') {
		return nil
	}
	for depth := 1; depth > 0; {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		switch t {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
	}
	return nil
}
