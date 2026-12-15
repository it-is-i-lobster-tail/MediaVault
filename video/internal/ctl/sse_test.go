package ctl

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func readAll(t *testing.T, r *sseReader) ([]sseEvent, error) {
	t.Helper()
	var out []sseEvent
	for {
		ev, err := r.Next()
		if err != nil {
			return out, err
		}
		out = append(out, ev)
		if len(out) > 1000 {
			t.Fatal("runaway reader")
		}
	}
}

func TestSSEReader(t *testing.T) {
	stream := "retry: 5000\n: ping\n\n" +
		"id: 1\nevent: hello\ndata: {\"server_time\":1}\n\n" +
		"id: 2\r\nevent: user_data.changed\r\ndata: {\"a\":\r\ndata: 1}\r\n\r\n" +
		": another ping\rdata:no space\r\r" +
		"event: ignored without data\n\n" +
		"data\n\n" +
		"unknown: field\nid: bad\x00id\nevent: x\ndata: y\n\n" +
		"event: cut off\ndata: never dispatched"
	for name, rd := range map[string]io.Reader{
		"whole":       strings.NewReader(stream),
		"byte a time": iotest.OneByteReader(strings.NewReader(stream)),
		"half reads":  iotest.HalfReader(strings.NewReader(stream)),
	} {
		t.Run(name, func(t *testing.T) {
			r := newSSEReader(rd)
			evs, err := readAll(t, r)
			if !errors.Is(err, io.EOF) {
				t.Fatalf("err = %v", err)
			}
			want := []sseEvent{
				{ID: "1", Type: "hello", Data: []byte(`{"server_time":1}`)},
				{ID: "2", Type: "user_data.changed", Data: []byte("{\"a\":\n1}")},
				{ID: "2", Type: "message", Data: []byte("no space")},
				{ID: "2", Type: "message", Data: []byte("")},
				{ID: "2", Type: "x", Data: []byte("y")},
			}
			if len(evs) != len(want) {
				t.Fatalf("events = %q", evs)
			}
			for i := range want {
				if evs[i].ID != want[i].ID || evs[i].Type != want[i].Type || string(evs[i].Data) != string(want[i].Data) {
					t.Errorf("event %d = %+v (%q), want %+v", i, evs[i], evs[i].Data, want[i])
				}
			}
			if r.Retry != 5000 || r.Comments != 2 {
				t.Errorf("retry %d, comments %d", r.Retry, r.Comments)
			}
		})
	}
}

func TestSSERetryIgnoresJunk(t *testing.T) {
	r := newSSEReader(strings.NewReader("retry: 100\nretry: x1\nretry: 99999999999\nretry:\ndata: a\n\n"))
	if _, err := r.Next(); err != nil {
		t.Fatal(err)
	}
	if r.Retry != 100 {
		t.Errorf("retry = %d", r.Retry)
	}
}

func TestSSEHostile(t *testing.T) {
	// One line over the limit, without a newline in sight.
	r := newSSEReader(strings.NewReader("data: " + strings.Repeat("x", sseMaxLine) + "\n\n"))
	if _, err := r.Next(); err == nil || !strings.Contains(err.Error(), "line over") {
		t.Errorf("oversized line: %v", err)
	}
	// Many lines each under the line limit, adding up past the data limit.
	line := "data: " + strings.Repeat("y", sseMaxLine/2) + "\n"
	r = newSSEReader(strings.NewReader(strings.Repeat(line, 2*sseMaxData/(sseMaxLine/2)+2) + "\n"))
	if _, err := r.Next(); !errors.Is(err, errSSETooBig) {
		t.Errorf("oversized event: %v", err)
	}
	// An endless stream of comments and blank lines ends at EOF without
	// buffering anything.
	r = newSSEReader(strings.NewReader(strings.Repeat(":\n\n\r\r\n", 10000)))
	if _, err := r.Next(); !errors.Is(err, io.EOF) || r.Comments != 10000 {
		t.Errorf("comments: %v, %d", err, r.Comments)
	}
	// A read error surfaces as itself.
	r = newSSEReader(iotest.ErrReader(errors.New("boom")))
	if _, err := r.Next(); err == nil || err.Error() != "boom" {
		t.Errorf("read error: %v", err)
	}
}

func FuzzSSEReader(f *testing.F) {
	f.Add([]byte("id: 1\nevent: hello\ndata: {}\n\n"))
	f.Add([]byte("data: a\r\ndata: b\r\r"))
	f.Fuzz(func(t *testing.T, b []byte) {
		r := newSSEReader(strings.NewReader(string(b)))
		for range 1000 {
			ev, err := r.Next()
			if err != nil {
				return
			}
			if ev.Type == "" || len(ev.Data) > sseMaxData {
				t.Fatalf("event %+v", ev)
			}
		}
	})
}
