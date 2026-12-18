package httprange

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
)

// The one place that answers ranged and conditional reads of stored bytes
// (RFC 9110 sections 13 and 14). Only a single byte range is ever served:
// a multipart/byteranges answer would let one request fan out into many
// reads of an object, and no client of ours asks for one.

var (
	// ErrMultiRange: the request names several ranges (several Range
	// field lines, or a comma in the set).
	ErrMultiRange = errors.New("several byte ranges")
	// ErrRangeMalformed: a bytes Range that does not parse.
	ErrRangeMalformed = errors.New("malformed byte range")
	// ErrRangeUnsatisfiable: the range starts at or past the end, or is
	// an empty suffix ("bytes=-0"). ServeRange has set Content-Range to
	// "bytes */<size>" when it returns it.
	ErrRangeUnsatisfiable = errors.New("byte range not satisfiable")
	// ErrPreconditionFailed: If-Match names no current representation, or
	// If-None-Match matches on a method other than GET and HEAD (412).
	ErrPreconditionFailed = errors.New("precondition failed")
	// ErrIncomplete wraps a failure after the status line went out: the
	// client holds a truncated body under a success status, so the caller
	// must abort the response (panic(http.ErrAbortHandler)), never let it
	// end cleanly.
	ErrIncomplete = errors.New("response body incomplete")
)

// ETag quotes v as a strong entity tag. v must be etagc characters (a hex
// digest or an id) naming bytes that never change: a strong tag lets a
// client splice a ranged read onto bytes it already holds.
func ETag(v string) string { return `"` + v + `"` }

// RangeSpec is one byte range as the client wrote it: Start-End, Start-
// (End -1, to the end), or the last End bytes (Start -1).
type RangeSpec struct {
	Start, End int64
}

// ParseRange reads the Range field of h. ok is false when there is none
// to apply: no field, a unit other than bytes (which RFC 9110 has the
// server ignore) or an empty set. A zero-length suffix is
// ErrRangeUnsatisfiable whatever the size; several ranges are
// ErrMultiRange; anything else that does not parse is ErrRangeMalformed.
// Whitespace around the numbers is accepted, as net/http does; signs are
// not.
func ParseRange(h http.Header) (spec RangeSpec, ok bool, err error) {
	vals := h.Values("Range")
	if len(vals) == 0 {
		return RangeSpec{}, false, nil
	}
	if len(vals) > 1 {
		return RangeSpec{}, false, ErrMultiRange
	}
	unit, set, found := strings.Cut(textproto.TrimString(vals[0]), "=")
	if !found || !strings.EqualFold(unit, "bytes") {
		return RangeSpec{}, false, nil
	}
	if strings.Contains(set, ",") {
		return RangeSpec{}, false, ErrMultiRange
	}
	if set = textproto.TrimString(set); set == "" {
		return RangeSpec{}, false, nil
	}
	first, last, found := strings.Cut(set, "-")
	if !found {
		return RangeSpec{}, false, ErrRangeMalformed
	}
	first, last = textproto.TrimString(first), textproto.TrimString(last)
	if first == "" {
		n, good := digits(last)
		switch {
		case !good:
			return RangeSpec{}, false, ErrRangeMalformed
		case n == 0:
			return RangeSpec{}, false, ErrRangeUnsatisfiable
		}
		return RangeSpec{Start: -1, End: n}, true, nil
	}
	a, good := digits(first)
	if !good {
		return RangeSpec{}, false, ErrRangeMalformed
	}
	if last == "" {
		return RangeSpec{Start: a, End: -1}, true, nil
	}
	b, good := digits(last)
	if !good || b < a {
		return RangeSpec{}, false, ErrRangeMalformed
	}
	return RangeSpec{Start: a, End: b}, true, nil
}

// digits parses 1*DIGIT that fits an int64.
func digits(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(s, 10, 64)
	return n, err == nil
}

// ByteRange is the part of a representation an answer carries: Length
// bytes from Start.
type ByteRange struct {
	Start, Length int64
}

// Resolve is the part of a representation of size bytes the spec selects,
// clamped to the end; ErrRangeUnsatisfiable when it starts at or past the
// end (always, for an empty representation).
func (s RangeSpec) Resolve(size int64) (ByteRange, error) {
	if s.Start < 0 {
		if s.End == 0 || size == 0 {
			return ByteRange{}, ErrRangeUnsatisfiable
		}
		n := min(s.End, size)
		return ByteRange{Start: size - n, Length: n}, nil
	}
	if s.Start >= size {
		return ByteRange{}, ErrRangeUnsatisfiable
	}
	last := size - 1
	if s.End >= 0 {
		last = min(s.End, last)
	}
	return ByteRange{Start: s.Start, Length: last - s.Start + 1}, nil
}

// ContentRange is the Content-Range value of b within size bytes.
func (b ByteRange) ContentRange(size int64) string {
	return "bytes " + strconv.FormatInt(b.Start, 10) + "-" + strconv.FormatInt(b.Start+b.Length-1, 10) + "/" + strconv.FormatInt(size, 10)
}

// NoneMatch reports whether h's If-None-Match names etag (weak
// comparison) or is "*": the client already holds this representation.
func NoneMatch(h http.Header, etag string) bool {
	return listNames(h, "If-None-Match", etag, true, true)
}

// NamesTag is NoneMatch with the wildcard naming nothing. A caller wants
// it when the answer is keyed to a revision the client holds, as a long
// poll that waits for a change to it is: "*" names no revision.
func NamesTag(h http.Header, etag string) bool {
	return listNames(h, "If-None-Match", etag, true, false)
}

// listNames reports whether the field's entity-tag list (over all its
// lines) names etag, or, with wildcard, is "*". Each element is "*" or
// one entity-tag, followed only by optional whitespace and then a comma
// or the end; empty elements are skipped. A malformed list names nothing
// from the fault on, the faulty element included. Weak comparison
// ignores W/ on both sides; strong comparison needs two equal strong
// tags.
func listNames(h http.Header, field, etag string, weak, wildcard bool) bool {
	list := strings.Join(h.Values(field), ",")
	for {
		list = strings.TrimLeft(list, " \t,")
		if list == "" {
			return false
		}
		var t string
		if list[0] == '*' {
			t, list = "*", list[1:]
		} else {
			var ok bool
			if t, list, ok = scanETag(list); !ok {
				return false
			}
		}
		if list = strings.TrimLeft(list, " \t"); list != "" && list[0] != ',' {
			return false
		}
		switch {
		case t == "*":
			if wildcard {
				return true
			}
		case weak && strings.TrimPrefix(t, "W/") == strings.TrimPrefix(etag, "W/") && etag != "",
			!weak && t == etag && strongTag(etag):
			return true
		}
	}
}

// scanETag reads one entity-tag ([W/] DQUOTE *etagc DQUOTE) from the
// start of s.
func scanETag(s string) (tag, rest string, ok bool) {
	start := 0
	if strings.HasPrefix(s, "W/") {
		start = 2
	}
	if len(s) < start+2 || s[start] != '"' {
		return "", "", false
	}
	for i := start + 1; i < len(s); i++ {
		switch c := s[i]; {
		case c == '"':
			return s[:i+1], s[i+1:], true
		case c == 0x21 || c >= 0x23 && c != 0x7f:
		default:
			return "", "", false
		}
	}
	return "", "", false
}

// strongTag reports whether t is a whole strong entity tag.
func strongTag(t string) bool {
	tag, rest, ok := scanETag(t)
	return ok && rest == "" && !strings.HasPrefix(tag, "W/")
}

// RangeOptions are a caller's documented choices.
type RangeOptions struct {
	// IfRangeRequired honours a Range only with an If-Range naming the
	// ETag. For bytes that are made again rather than stored (an encode
	// after an eviction is not the same bytes), a resumed read must prove
	// it holds these bytes before it gets a part of them.
	IfRangeRequired bool
	// IgnoreBadRange answers a malformed or multi-range Range with the
	// whole body (a server may ignore Range) instead of ErrRangeMalformed
	// as a 416 and ErrMultiRange.
	IgnoreBadRange bool
}

// ServeRange answers a GET or HEAD for one representation of size bytes
// whose strong tag is etag ("" when the bytes are not fixed: then no
// If-Range matches). It evaluates If-Match, If-None-Match (a 304 written
// here, with the ETag and whatever cache fields the caller set), If-Range
// and Range in RFC 9110's order. The caller sets Content-Type and
// Cache-Control before; ServeRange sets ETag, Accept-Ranges,
// Content-Length and Content-Range.
//
// ErrPreconditionFailed, ErrMultiRange and ErrRangeUnsatisfiable return
// with nothing written; for the last, Content-Range "bytes */<size>" is
// set, and the caller writes the 416 in its own style. An empty
// representation is answered whole with a 200 for any well-formed single
// range, as clients that put a Range on every request expect; an empty
// suffix ("bytes=-0") is still ErrRangeUnsatisfiable, and a malformed
// range (ErrRangeUnsatisfiable) or several ranges (ErrMultiRange) still
// fail as for any size, unless IgnoreBadRange answers those two whole.
//
// open is called only when bytes will be sent (a GET with a non-empty
// answer), before the status line: an error from it returns unchanged with
// nothing written, so a caller that must check its first bytes (decrypt
// and authenticate a chunk) does that inside open and answers the failure
// itself. The reader it returns yields the Length bytes from Start of the
// range it is given, and is closed here. A read or write failure after the
// status line returns wrapped in ErrIncomplete.
func ServeRange(w http.ResponseWriter, r *http.Request, size int64, etag string, o RangeOptions, open func(ByteRange) (io.ReadCloser, error)) error {
	h := w.Header()
	if etag != "" {
		h.Set("ETag", etag)
	}
	if len(r.Header.Values("If-Match")) > 0 && !listNames(r.Header, "If-Match", etag, false, true) {
		return ErrPreconditionFailed
	}
	if len(r.Header.Values("If-None-Match")) > 0 && NoneMatch(r.Header, etag) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			return ErrPreconditionFailed
		}
		h.Del("Content-Type")
		h.Del("Content-Length")
		w.WriteHeader(http.StatusNotModified)
		return nil
	}
	br, partial, err := selectRange(r, size, etag, o)
	if err != nil {
		if errors.Is(err, ErrRangeUnsatisfiable) {
			h.Set("Content-Range", "bytes */"+strconv.FormatInt(size, 10))
		}
		return err
	}
	var body io.ReadCloser
	if r.Method != http.MethodHead && br.Length > 0 {
		if body, err = open(br); err != nil {
			return err
		}
		defer body.Close()
	}
	h.Set("Accept-Ranges", "bytes")
	h.Set("Content-Length", strconv.FormatInt(br.Length, 10))
	status := http.StatusOK
	if partial {
		status = http.StatusPartialContent
		h.Set("Content-Range", br.ContentRange(size))
	}
	w.WriteHeader(status)
	if body == nil {
		return nil
	}
	if _, err := io.CopyN(w, body, br.Length); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return fmt.Errorf("%w: %w", ErrIncomplete, err)
	}
	return nil
}

// selectRange is the part of the representation the request gets;
// partial is false for the whole of it.
func selectRange(r *http.Request, size int64, etag string, o RangeOptions) (ByteRange, bool, error) {
	whole := ByteRange{Length: size}
	if ir := r.Header.Get("If-Range"); ir != "" {
		// Strong comparison only: a weak tag or a date never matches, so
		// a client cannot splice bytes of two versions.
		if ir != etag || !strongTag(etag) {
			return whole, false, nil
		}
	} else if o.IfRangeRequired {
		return whole, false, nil
	}
	spec, ok, err := ParseRange(r.Header)
	switch {
	case errors.Is(err, ErrRangeUnsatisfiable):
		return ByteRange{}, false, err
	case err != nil && o.IgnoreBadRange:
		return whole, false, nil
	case errors.Is(err, ErrRangeMalformed):
		return ByteRange{}, false, ErrRangeUnsatisfiable
	case err != nil:
		return ByteRange{}, false, err
	case !ok || size == 0:
		return whole, false, nil
	}
	br, err := spec.Resolve(size)
	if err != nil {
		return ByteRange{}, false, err
	}
	return br, true, nil
}
