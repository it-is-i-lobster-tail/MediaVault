package edge

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"
)

func idN(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", i) }

// TestPassSizeLimits: MaxPassIDs ids in any split encode, verify and fit
// MaxPassTextLen exactly; one more is ErrPassTooLarge; and the text limit
// the core's spec states for a pass is that constant.
func TestPassSizeLimits(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	exp := int64(vecNowMS + 1000)
	for _, split := range []int{0, 1, MaxPassIDs / 2, MaxPassIDs - 1, MaxPassIDs} {
		var libs, titles []string
		for i := range split {
			libs = append(libs, idN(i+1))
		}
		for i := range MaxPassIDs - split {
			titles = append(titles, idN(100000+i))
		}
		p := Pass{Service: Video, Session: vecSession, Expires: exp, Scope: Scope{Libraries: libs, Titles: titles}}
		s, err := EncodePass(p, keys["edge"], vecEdgeID, now)
		if err != nil {
			t.Fatalf("split %d: %v", split, err)
		}
		if len(s) != MaxPassTextLen {
			t.Errorf("split %d: %d characters, want exactly %d", split, len(s), MaxPassTextLen)
		}
		got, err := VerifyPass(s, keys["edge"], vecEdgeID, Video, 0, now)
		if err != nil || len(got.Scope.Libraries) != split || len(got.Scope.Titles) != MaxPassIDs-split {
			t.Errorf("split %d: verify %v", split, err)
		}
		over := p
		over.Scope.Titles = append(slicesClone(titles), idN(900000))
		if _, err := EncodePass(over, keys["edge"], vecEdgeID, now); err != ErrPassTooLarge {
			t.Errorf("split %d plus one: %v, want ErrPassTooLarge", split, err)
		}
	}
	// Repeats count once: the limit is on distinct ids.
	dup := Pass{Service: Video, Session: vecSession, Expires: exp, Scope: Scope{Libraries: []string{idN(1), idN(1)}}}
	if _, err := EncodePass(dup, keys["edge"], vecEdgeID, now); err != nil {
		t.Errorf("repeated id: %v", err)
	}
	// A pass one character over the text limit is refused whatever it holds.
	long := make([]byte, MaxPassTextLen+1)
	for i := range long {
		long[i] = 'A'
	}
	if _, err := VerifyPass(string(long), keys["edge"], vecEdgeID, Video, 0, now); err == nil {
		t.Error("an over-long pass verified")
	}
	spec, err := os.ReadFile("../api/core.yaml")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)EdgeSearchRequest:.*?pass:\s*type: string\s*maxLength: (\d+)`).FindSubmatch(spec)
	if m == nil {
		t.Fatal("EdgeSearchRequest.pass maxLength not found in core.yaml")
	}
	if n, _ := strconv.Atoi(string(m[1])); n != MaxPassTextLen {
		t.Errorf("core.yaml maxLength %d, MaxPassTextLen %d", n, MaxPassTextLen)
	}
}

func slicesClone(s []string) []string { return append([]string(nil), s...) }
