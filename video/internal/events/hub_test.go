package events

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

func fixedNow() time.Time { return time.UnixMilli(1_700_000_000_123) }

// drain reads every event until the channel closes or nothing arrives for a
// while.
func drain(t *testing.T, s *Subscriber) (evs []Event, closed bool) {
	t.Helper()
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				return evs, true
			}
			evs = append(evs, ev)
		case <-time.After(50 * time.Millisecond):
			return evs, false
		}
	}
}

func types(evs []Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Type
	}
	return out
}

func TestHelloFirstAndDelivery(t *testing.T) {
	h := New(Options{Now: fixedNow})
	s := h.Subscribe("u1", "as1", "d1")
	other := h.Subscribe("u2", "as2", "d2")
	if err := h.Publish("u1", TypeLibraryChanged, map[string]string{"library_id": "L"}); err != nil {
		t.Fatal(err)
	}
	evs, closed := drain(t, s)
	if closed || len(evs) != 2 || evs[0].Type != TypeHello || evs[1].Type != TypeLibraryChanged {
		t.Fatalf("got %v closed=%v", types(evs), closed)
	}
	if string(evs[0].Data) != `{"server_time":1700000000123}` {
		t.Errorf("hello data %s", evs[0].Data)
	}
	if string(evs[1].Data) != `{"library_id":"L"}` {
		t.Errorf("data %s", evs[1].Data)
	}
	if evs[1].ID <= evs[0].ID {
		t.Errorf("ids not increasing: %d then %d", evs[0].ID, evs[1].ID)
	}
	// u2 got only its hello.
	if evs, _ := drain(t, other); len(evs) != 1 || evs[0].Type != TypeHello {
		t.Errorf("other user got %v", types(evs))
	}
}

func TestPublishToSharesOneIDAndDedupes(t *testing.T) {
	h := New(Options{})
	a := h.Subscribe("u1", "s1", "d1")
	a2 := h.Subscribe("u1", "s1b", "d1b")
	b := h.Subscribe("u2", "s2", "d2")
	if err := h.PublishTo([]string{"u1", "u2", "u1", "nobody"}, TypeLibraryChanged, struct{}{}); err != nil {
		t.Fatal(err)
	}
	var ids []uint64
	for _, s := range []*Subscriber{a, a2, b} {
		evs, _ := drain(t, s)
		if len(evs) != 2 {
			t.Fatalf("%s got %v", s.DeviceID(), types(evs))
		}
		ids = append(ids, evs[1].ID)
	}
	if ids[0] != ids[1] || ids[1] != ids[2] {
		t.Errorf("one publish, several ids: %v", ids)
	}
}

func TestPublishRejects(t *testing.T) {
	h := New(Options{})
	if err := h.Publish("u", "bad\ntype", 1); err == nil {
		t.Error("type with a newline accepted")
	}
	if err := h.Publish("u", "", 1); err == nil {
		t.Error("empty type accepted")
	}
	if err := h.Publish("u", TypeError, func() {}); err == nil {
		t.Error("unencodable payload accepted")
	}
}

func TestOverflowDropsWithErrorEvent(t *testing.T) {
	h := New(Options{Buffer: 4})
	s := h.Subscribe("u", "as", "d")
	for i := range 10 {
		if err := h.Publish("u", TypeUserDataChanged, map[string]int{"n": i}); err != nil {
			t.Fatal(err)
		}
	}
	evs, closed := drain(t, s)
	if !closed {
		t.Fatal("overflowed subscriber not closed")
	}
	// hello + 3 events fill the buffer of 4, the 4th publish overflows.
	want := []string{TypeHello, TypeUserDataChanged, TypeUserDataChanged, TypeUserDataChanged, TypeError}
	if fmt.Sprint(types(evs)) != fmt.Sprint(want) {
		t.Fatalf("got %v, want %v", types(evs), want)
	}
	if string(evs[4].Data) != `{"code":"overflow"}` {
		t.Errorf("error data %s", evs[4].Data)
	}
	for i := 1; i < len(evs); i++ {
		if evs[i].ID <= evs[i-1].ID {
			t.Errorf("ids not increasing: %v", evs)
		}
	}
	if s.Reason() != ReasonOverflow || h.Subscribers() != 0 {
		t.Errorf("reason %v, %d subscribers", s.Reason(), h.Subscribers())
	}
	select {
	case <-s.Done():
	default:
		t.Error("Done not closed")
	}
	// Later publishes neither block nor panic.
	if err := h.Publish("u", TypeUserDataChanged, 1); err != nil {
		t.Fatal(err)
	}
}

func TestSlowSubscriberDoesNotAffectOthers(t *testing.T) {
	h := New(Options{Buffer: 2})
	slow := h.Subscribe("u", "as1", "d1")
	fast := h.Subscribe("u", "as2", "d2")
	got := 0
	for range 20 {
		_ = h.Publish("u", TypeLibraryChanged, 1)
		for len(fast.Events()) > 0 {
			<-fast.Events()
			got++
		}
	}
	if slow.Reason() != ReasonOverflow || fast.Reason() != ReasonOpen || got != 21 {
		t.Errorf("slow %v fast %v, fast got %d", slow.Reason(), fast.Reason(), got)
	}
}

func TestOneStreamPerDevice(t *testing.T) {
	h := New(Options{})
	old := h.Subscribe("u", "as", "d")
	nu := h.Subscribe("u", "as", "d")
	if evs, closed := drain(t, old); !closed || len(evs) != 1 || old.Reason() != ReasonReplaced {
		t.Fatalf("old: %v closed=%v reason=%v", types(evs), closed, old.Reason())
	}
	_ = h.Publish("u", TypeLibraryChanged, 1)
	if evs, closed := drain(t, nu); closed || len(evs) != 2 {
		t.Fatalf("new: %v closed=%v", types(evs), closed)
	}
	if h.Subscribers() != 1 {
		t.Errorf("%d subscribers", h.Subscribers())
	}
	// Closing the replaced one later must not unregister the new one.
	old.Close()
	_ = h.Publish("u", TypeLibraryChanged, 1)
	if evs, _ := drain(t, nu); len(evs) != 1 {
		t.Errorf("new subscriber lost after closing the old: %v", types(evs))
	}
	// Devices without an id are never replaced.
	a, b := h.Subscribe("u", "as", ""), h.Subscribe("u", "as", "")
	if a.Reason() != ReasonOpen || b.Reason() != ReasonOpen {
		t.Error("empty device id replaced a stream")
	}
}

func TestCloseSession(t *testing.T) {
	h := New(Options{})
	s1 := h.Subscribe("u", "as1", "d1")
	s2 := h.Subscribe("u", "as2", "d2")
	s3 := h.Subscribe("v", "as3", "d3")
	_ = h.Publish("u", TypeLibraryChanged, 1)
	h.CloseSession("as1")
	evs, closed := drain(t, s1)
	if !closed || fmt.Sprint(types(evs)) != fmt.Sprint([]string{TypeHello, TypeLibraryChanged, TypeSessionRevoked}) {
		t.Fatalf("s1: %v closed=%v", types(evs), closed)
	}
	if string(evs[2].Data) != "{}" || s1.Reason() != ReasonRevoked {
		t.Errorf("revoked data %s reason %v", evs[2].Data, s1.Reason())
	}
	if s2.Reason() != ReasonOpen || s3.Reason() != ReasonOpen {
		t.Fatal("CloseSession closed other sessions")
	}
	h.CloseSession("as2")
	if evs, closed := drain(t, s2); !closed || evs[len(evs)-1].Type != TypeSessionRevoked {
		t.Errorf("s2: %v closed=%v", types(evs), closed)
	}
	if s3.Reason() != ReasonOpen || h.Subscribers() != 1 {
		t.Errorf("CloseSession: s3 %v, %d subscribers", s3.Reason(), h.Subscribers())
	}
	h.CloseSession("unknown")
}

func TestRevokeOnFullBufferStillFits(t *testing.T) {
	h := New(Options{Buffer: 3})
	s := h.Subscribe("u", "as", "d")
	_ = h.Publish("u", TypeLibraryChanged, 1)
	_ = h.Publish("u", TypeLibraryChanged, 2) // buffer now full (3 of 3)
	h.CloseSession("as")                      // must not block
	evs, closed := drain(t, s)
	if !closed || len(evs) != 4 || evs[3].Type != TypeSessionRevoked {
		t.Fatalf("%v closed=%v", types(evs), closed)
	}
}

func TestShutdown(t *testing.T) {
	h := New(Options{})
	s := h.Subscribe("u", "as", "d")
	h.Shutdown()
	if evs, closed := drain(t, s); !closed || len(evs) != 1 || s.Reason() != ReasonShutdown {
		t.Fatalf("%v closed=%v reason=%v", types(evs), closed, s.Reason())
	}
	late := h.Subscribe("u", "as", "d")
	if evs, closed := drain(t, late); !closed || len(evs) != 0 || late.Reason() != ReasonShutdown {
		t.Errorf("subscribe after shutdown: %v closed=%v", types(evs), closed)
	}
	if err := h.Publish("u", TypeLibraryChanged, 1); err != nil {
		t.Error(err)
	}
	h.Shutdown()
}

func TestCloseIdempotent(t *testing.T) {
	h := New(Options{})
	s := h.Subscribe("u", "as", "d")
	s.Close()
	s.Close()
	h.CloseSession("as")
	if s.Reason() != ReasonClosed || h.Subscribers() != 0 {
		t.Errorf("reason %v, %d subscribers", s.Reason(), h.Subscribers())
	}
	if evs, closed := drain(t, s); !closed || len(evs) != 1 {
		t.Errorf("%v closed=%v", types(evs), closed)
	}
}

// TestConcurrent exercises every entry point at once; run with -race.
func TestConcurrent(t *testing.T) {
	h := New(Options{Buffer: 8})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for p := range 4 {
		wg.Go(func() {
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				_ = h.Publish(fmt.Sprintf("u%d", i%3), TypeUserDataChanged, map[string]int{"p": p, "i": i})
				if i%50 == 0 {
					h.CloseSession(fmt.Sprintf("as%d", i%5))
				}
			}
		})
	}
	var consumers sync.WaitGroup
	for c := range 12 {
		consumers.Go(func() {
			for round := range 30 {
				s := h.Subscribe(fmt.Sprintf("u%d", c%3), fmt.Sprintf("as%d", c%5), fmt.Sprintf("d%d", c%6))
				var last uint64
				n := 0
				for ev := range s.Events() {
					if ev.ID <= last {
						t.Errorf("ids not increasing: %d after %d", ev.ID, last)
					}
					last = ev.ID
					var v any
					if err := json.Unmarshal(ev.Data, &v); err != nil {
						t.Errorf("bad data %q", ev.Data)
					}
					if n++; n > 5+round%7 {
						s.Close()
					}
				}
			}
		})
	}
	consumers.Wait()
	close(stop)
	wg.Wait()
	h.Shutdown()
	if n := h.Subscribers(); n != 0 {
		t.Errorf("%d subscribers left", n)
	}
}
