package events

import (
	"encoding/json"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

// TestXTinyBuffers: with a buffer of 1 the hello event fills the queue, so
// the first publish already drops the subscriber, and the final event still
// fits. With 2 one event fits.
func TestXTinyBuffers(t *testing.T) {
	for buf, wantDelivered := range map[int]int{1: 0, 2: 1, 3: 2} {
		h := New(Options{Buffer: buf, Now: fixedNow})
		s := h.Subscribe("u", "a", "d")
		delivered := 0
		for i := 0; i < 10 && s.Reason() == ReasonOpen; i++ {
			if err := h.Publish("u", "user_data.changed", i); err != nil {
				t.Fatal(err)
			}
			if s.Reason() == ReasonOpen {
				delivered++
			}
		}
		evs, closed := drain(t, s)
		if !closed || s.Reason() != ReasonOverflow {
			t.Errorf("buffer %d: closed=%v reason=%v", buf, closed, s.Reason())
		}
		if got := types(evs); got[len(got)-1] != "error" || got[0] != "hello" {
			t.Errorf("buffer %d: events %v", buf, got)
		}
		if delivered != wantDelivered {
			t.Errorf("buffer %d: %d events fit before the drop, want %d", buf, delivered, wantDelivered)
		}
		if h.Subscribers() != 0 {
			t.Errorf("buffer %d: dropped subscriber still counted", buf)
		}
	}
}

// TestXManyLiveStreamsOneStuck: one consumer that never reads cannot slow
// publishers of others: 5000 publishes over 200 subscribers, 1 stuck,
// finish quickly.
func TestXManyLiveStreamsOneStuck(t *testing.T) {
	h := New(Options{Buffer: 16})
	stuck := h.Subscribe("u", "as-stuck", "d-stuck")
	var live []*Subscriber
	for i := 0; i < 200; i++ {
		live = append(live, h.Subscribe("u", fmt.Sprint("as", i), fmt.Sprint("d", i)))
	}
	var wg sync.WaitGroup
	got := make([]int, len(live))
	for i, s := range live {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range s.Events() {
				got[i]++
			}
		}()
	}
	start := time.Now()
	for i := 0; i < 5000; i++ {
		_ = h.Publish("u", "playback.progress", map[string]int{"i": i})
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("publishing took %v", d)
	}
	if stuck.Reason() != ReasonOverflow {
		t.Errorf("stuck subscriber: %v", stuck.Reason())
	}
	h.Shutdown()
	wg.Wait()
	// Live readers may overflow too if they are slower than the publisher
	// (the spec allows it); at least hello arrived for each.
	for i, n := range got {
		if n == 0 {
			t.Errorf("subscriber %d got nothing", i)
		}
	}
}

// TestXNoGoroutinesOrSubscribersLeft: the hub itself starts no goroutines
// and forgets every subscriber however it ends.
func TestXNoGoroutinesOrSubscribersLeft(t *testing.T) {
	before := runtime.NumGoroutine()
	h := New(Options{Buffer: 2})
	var subs []*Subscriber
	for i := 0; i < 500; i++ {
		subs = append(subs, h.Subscribe(fmt.Sprint("u", i%7), fmt.Sprint("a", i%11), fmt.Sprint("d", i%13)))
	}
	for i := 0; i < 50; i++ {
		_ = h.Publish(fmt.Sprint("u", i%7), "library.changed", nil)
	}
	h.CloseSession("a3")
	h.CloseSession("a7")
	for _, s := range subs[:100] {
		s.Close()
		s.Close()
	}
	h.Shutdown()
	if n := h.Subscribers(); n != 0 {
		t.Errorf("%d subscribers remain", n)
	}
	for _, s := range subs {
		select {
		case <-s.Done():
		default:
			t.Fatal("a subscriber was not ended")
		}
	}
	h.mu.Lock()
	leak := len(h.byUser) + len(h.bySession) + len(h.byDevice)
	h.mu.Unlock()
	if leak != 0 {
		t.Errorf("hub keeps %d index entries", leak)
	}
	time.Sleep(20 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Errorf("goroutines %d -> %d", before, after)
	}
}

// TestXPayloadsCannotBreakFraming: any payload encodes to one line of
// valid JSON, and a hostile event type is refused rather than written.
func TestXPayloadsCannotBreakFraming(t *testing.T) {
	h := New(Options{})
	s := h.Subscribe("u", "a", "d")
	<-s.Events()
	hostile := []any{"line1\nline2", "a\r\nevent: session.revoked\r\ndata: {}", "  ", map[string]string{"k\n": "v\n"}, []string{"\x00", "\x1b[2J"}}
	for _, p := range hostile {
		if err := h.Publish("u", "user_data.changed", p); err != nil {
			t.Fatal(err)
		}
		ev := <-s.Events()
		for _, b := range ev.Data {
			if b == '\n' || b == '\r' {
				t.Errorf("raw line break in %q", ev.Data)
			}
		}
		if !json.Valid(ev.Data) {
			t.Errorf("invalid JSON %q", ev.Data)
		}
	}
	for _, typ := range []string{"", "a\nb", "a b", "A", "x:y", "a\r", string(make([]byte, 65)), "ünï"} {
		if err := h.Publish("u", typ, nil); err == nil {
			t.Errorf("type %q accepted", typ)
		}
	}
	if err := h.Publish("u", "user_data.changed", func() {}); err == nil {
		t.Error("unencodable payload accepted")
	}
	if err := h.Publish("u", "user_data.changed", make(chan int)); err == nil {
		t.Error("channel payload accepted")
	}
	if s.Reason() != ReasonOpen {
		t.Error("refused publishes disturbed the subscriber")
	}
}

// TestXConcurrentEverything under -race: publishes, subscribes, closes of
// every kind at once, ids strictly increasing per subscriber.
func TestXConcurrentEverything(t *testing.T) {
	h := New(Options{Buffer: 4})
	var wg sync.WaitGroup
	stop := make(chan struct{})
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				u := fmt.Sprint("u", (g+i)%3)
				switch i % 6 {
				case 0:
					s := h.Subscribe(u, fmt.Sprint("a", i%5), fmt.Sprint("d", i%4))
					var last uint64
					for ev := range s.Events() {
						if ev.ID <= last {
							t.Errorf("ids not increasing: %d after %d", ev.ID, last)
						}
						last = ev.ID
						if i%2 == 0 {
							s.Close()
						}
					}
				case 1:
					_ = h.Publish(u, "user_data.changed", i)
				case 2:
					_ = h.PublishTo([]string{u, "u0", u}, "library.changed", i)
				case 3:
					h.CloseSession(fmt.Sprint("a", i%5))
				case 4:
					h.CloseSession(fmt.Sprint("a", (i+1)%5))
				case 5:
					_ = h.Subscribers()
				}
			}
		}()
	}
	time.Sleep(700 * time.Millisecond)
	close(stop)
	h.Shutdown()
	wg.Wait()
}
