package downloads

import (
	"testing"
	"time"
)

// TestLongPollWildcardInLists: a "*" beside other tags names nothing, so
// the poll waits only when the current revision is named too.
func TestLongPollWildcardInLists(t *testing.T) {
	f := newFx(t, nil, nil)
	f.fake.Size = 50_000
	book, _ := f.addBook("Book", mp3(128, 60_000), mp3(32, 30_000))
	f.fake.Gate = make(chan struct{})
	defer close(f.fake.Gate)
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "64"), nil), 201))
	f.eventually("encoder running", func() bool { return f.dl(v.ID).Files[0].State == "transcoding" })
	cur := decode[Download](t, f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID, "", nil), 200))

	for _, c := range []struct {
		inm  string
		code int
		wait bool
	}{
		{`"x", *`, 200, false},
		{`*, "x"`, 200, false},
		{`*, ` + cur.ETag(), 304, true},
		{cur.ETag() + `, *`, 304, true},
		{cur.ETag() + ` "x"`, 200, false}, // malformed from the fault on
		{`"x" ` + cur.ETag(), 200, false},
		{cur.ETag() + "\t", 304, true},
	} {
		start := time.Now()
		f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=1", "", map[string]string{"If-None-Match": c.inm}), c.code)
		took := time.Since(start)
		if c.wait && took < 900*time.Millisecond || !c.wait && took > 500*time.Millisecond {
			t.Errorf("If-None-Match %q: %d after %v", c.inm, c.code, took)
		}
	}
}
