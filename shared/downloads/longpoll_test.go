package downloads

import (
	"net/http/httptest"
	"testing"
	"time"
)

// TestLongPollWildcardAnswersAtOnce: the long poll is keyed to a revision
// the client holds, and "*" names none, so a wildcard If-None-Match is
// answered 200 with the document at once, never held and never 304 over
// a download that is changing.
func TestLongPollWildcardAnswersAtOnce(t *testing.T) {
	f := newFx(t, nil, nil)
	f.fake.Size = 50_000
	book, _ := f.addBook("Book", mp3(128, 60_000), mp3(32, 30_000))
	f.fake.Gate = make(chan struct{})
	defer close(f.fake.Gate)
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "64"), nil), 201))
	f.eventually("encoder running", func() bool { return f.dl(v.ID).Files[0].State == "transcoding" })
	for _, q := range []string{"", "?wait=10"} {
		start := time.Now()
		w := f.as("GET", "/v1/me/downloads/"+v.ID+q, "", map[string]string{"If-None-Match": "*"})
		if w.Code != 200 || w.Header().Get("ETag") == "" {
			t.Fatalf("%q with *: %d", q, w.Code)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("%q with * waited %v", q, time.Since(start))
		}
	}
}

// TestLongPollNamedTagWaits: a current tag named in a list, weakly, holds
// the poll: 304 at the deadline, 200 as soon as the revision changes.
func TestLongPollNamedTagWaits(t *testing.T) {
	f := newFx(t, nil, nil)
	f.fake.Size = 50_000
	book, _ := f.addBook("Book", mp3(128, 60_000), mp3(32, 30_000))
	f.fake.Gate = make(chan struct{})
	v := created(t, f.mustStatus(f.as("POST", "/v1/me/downloads", bookItem(book, "64"), nil), 201))
	f.eventually("encoder running", func() bool { return f.dl(v.ID).Files[0].State == "transcoding" })
	cur := decode[Download](t, f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID, "", nil), 200))
	inm := map[string]string{"If-None-Match": `"other", W/` + cur.ETag()}
	start := time.Now()
	f.mustStatus(f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=1", "", inm), 304)
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("long poll returned before its deadline")
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- f.as("GET", "/v1/me/downloads/"+v.ID+"?wait=10", "", inm) }()
	time.Sleep(50 * time.Millisecond)
	close(f.fake.Gate)
	select {
	case w := <-result:
		if got := decode[Download](t, f.mustStatus(w, 200)); got.ETag() == cur.ETag() {
			t.Fatal("200 with the unchanged revision")
		}
	case <-time.After(8 * time.Second):
		t.Fatal("long poll held past the change")
	}
}
