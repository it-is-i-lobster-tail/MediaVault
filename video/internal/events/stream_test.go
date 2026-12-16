package events

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type streamServer struct {
	hub  *Hub
	srv  *httptest.Server
	errs chan error
	subs chan *Subscriber
}

// newStreamServer serves one stream per request for user "u", device from
// the query.
func newStreamServer(t *testing.T, o StreamOptions, writeTimeout time.Duration) *streamServer {
	t.Helper()
	ss := &streamServer{hub: New(Options{Now: fixedNow}), errs: make(chan error, 10), subs: make(chan *Subscriber, 10)}
	ss.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sub := ss.hub.Subscribe("u", "as-"+r.URL.Query().Get("d"), r.URL.Query().Get("d"))
		ss.subs <- sub
		ss.errs <- Stream(r.Context(), w, sub, o)
	}))
	ss.srv.Config.WriteTimeout = writeTimeout
	ss.srv.Start()
	t.Cleanup(ss.srv.Close)
	return ss
}

func (ss *streamServer) open(t *testing.T, ctx context.Context, device string) (*http.Response, *bufio.Reader, *Subscriber) {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", ss.srv.URL+"/?d="+device, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp, bufio.NewReader(resp.Body), <-ss.subs
}

// block reads one SSE block (lines up to a blank line).
func block(t *testing.T, br *bufio.Reader) []string {
	t.Helper()
	var lines []string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if len(lines) == 0 {
				return nil
			}
			t.Fatalf("read: %v after %q", err, lines)
		}
		line = strings.TrimSuffix(line, "\n")
		if line == "" {
			return lines
		}
		lines = append(lines, line)
	}
}

func TestStreamWire(t *testing.T) {
	ss := newStreamServer(t, StreamOptions{Ping: 50 * time.Millisecond, Retry: 5 * time.Second}, 0)
	resp, br, sub := ss.open(t, context.Background(), "d1")
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Errorf("Content-Type %q", ct)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "no-store" {
		t.Errorf("Cache-Control %q", cc)
	}
	if got := block(t, br); len(got) != 1 || got[0] != "retry: 5000" {
		t.Fatalf("first block %q", got)
	}
	hello := block(t, br)
	if len(hello) != 3 || !strings.HasPrefix(hello[0], "id: ") || hello[1] != "event: hello" || hello[2] != `data: {"server_time":1700000000123}` {
		t.Fatalf("hello %q", hello)
	}
	if err := ss.hub.Publish("u", TypePlaybackProgress, map[string]any{"position_ms": 5, "state": "playing"}); err != nil {
		t.Fatal(err)
	}
	// Pings may come before the event.
	var ev []string
	pings := 0
	for ev == nil {
		b := block(t, br)
		if len(b) == 1 && b[0] == ": ping" {
			pings++
			continue
		}
		ev = b
	}
	if len(ev) != 3 || ev[1] != "event: playback.progress" || ev[2] != `data: {"position_ms":5,"state":"playing"}` || ev[0] <= hello[0] {
		t.Fatalf("event %q after hello %q", ev, hello)
	}
	// Then at least one ping while idle.
	if b := block(t, br); len(b) != 1 || b[0] != ": ping" {
		t.Fatalf("idle block %q, want a ping", b)
	}
	// Revoking the session sends session.revoked and ends the response.
	ss.hub.CloseSession(sub.SessionID())
	var last []string
	for {
		b := block(t, br)
		if b == nil {
			break
		}
		if len(b) == 1 && b[0] == ": ping" {
			continue
		}
		last = b
	}
	if len(last) != 3 || last[1] != "event: session.revoked" || last[2] != "data: {}" {
		t.Fatalf("last block %q", last)
	}
	if err := <-ss.errs; err != nil {
		t.Errorf("Stream: %v", err)
	}
}

func TestStreamEndsWhenClientLeaves(t *testing.T) {
	ss := newStreamServer(t, StreamOptions{Ping: time.Hour}, 0)
	ctx, cancel := context.WithCancel(context.Background())
	_, br, sub := ss.open(t, ctx, "d1")
	block(t, br)
	block(t, br)
	cancel()
	select {
	case err := <-ss.errs:
		if err != nil {
			t.Errorf("Stream: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not end after the client left")
	}
	if sub.Reason() != ReasonClosed || ss.hub.Subscribers() != 0 {
		t.Errorf("reason %v, %d subscribers", sub.Reason(), ss.hub.Subscribers())
	}
}

func TestStreamReplacedDevice(t *testing.T) {
	ss := newStreamServer(t, StreamOptions{Ping: time.Hour}, 0)
	_, br1, _ := ss.open(t, context.Background(), "d1")
	block(t, br1)
	block(t, br1)
	_, br2, _ := ss.open(t, context.Background(), "d1")
	if b := block(t, br1); b != nil {
		t.Fatalf("old stream got %q, want the end", b)
	}
	block(t, br2)
	if b := block(t, br2); len(b) != 3 || b[1] != "event: hello" {
		t.Fatalf("new stream %q", b)
	}
}

// TestStreamOutlivesServerWriteTimeout: the server's whole-response
// write deadline would cut a stream; Stream replaces it with a
// per-write one.
func TestStreamOutlivesServerWriteTimeout(t *testing.T) {
	ss := newStreamServer(t, StreamOptions{Ping: 30 * time.Millisecond}, 150*time.Millisecond)
	_, br, _ := ss.open(t, context.Background(), "d1")
	block(t, br)
	block(t, br)
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if b := block(t, br); b == nil {
			t.Fatal("stream cut by the server's write timeout")
		}
	}
	if err := ss.hub.Publish("u", TypeLibraryChanged, map[string]string{"library_id": "L"}); err != nil {
		t.Fatal(err)
	}
	for {
		b := block(t, br)
		if b == nil {
			t.Fatal("stream ended before the event")
		}
		if len(b) == 3 && b[1] == "event: library.changed" {
			break
		}
	}
}

func TestStreamWithoutFlusher(t *testing.T) {
	// A ResponseWriter with no Flush or deadlines still gets the stream.
	h := New(Options{Now: fixedNow})
	sub := h.Subscribe("u", "as", "d")
	h.CloseSession("as")
	rec := &plainWriter{header: http.Header{}}
	if err := Stream(context.Background(), rec, sub, StreamOptions{}); err != nil {
		t.Fatal(err)
	}
	want := "retry: 5000\n\nid: 1\nevent: hello\ndata: {\"server_time\":1700000000123}\n\nid: 2\nevent: session.revoked\ndata: {}\n\n"
	if rec.body.String() != want || rec.status != 200 {
		t.Errorf("status %d body %q", rec.status, rec.body.String())
	}
}

type plainWriter struct {
	header http.Header
	body   strings.Builder
	status int
}

func (p *plainWriter) Header() http.Header         { return p.header }
func (p *plainWriter) Write(b []byte) (int, error) { return p.body.Write(b) }
func (p *plainWriter) WriteHeader(s int)           { p.status = s }
