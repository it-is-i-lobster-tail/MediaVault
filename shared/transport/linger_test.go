package transport

import (
	"bytes"
	"io"
	"net"
	"testing"
	"time"
)

// The server closes with the client's request unread, as a refused TLS 1.3
// handshake does. The client must still read what the server sent before
// closing (the alert) and a clean end, never a reset.
func TestLingerKeepsTheLastWordFromBeingReset(t *testing.T) {
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	l := LingerListener(ln)
	defer l.Close()
	served := make(chan error, 1)
	go func() {
		c, e := l.Accept()
		if e != nil {
			served <- e
			return
		}
		// Wait until the request is in our receive buffer, unread.
		time.Sleep(50 * time.Millisecond)
		_, e = c.Write([]byte("alert"))
		c.Close()
		served <- e
	}()
	c, e := net.Dial("tcp", ln.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	if _, e := c.Write(bytes.Repeat([]byte("r"), 4096)); e != nil {
		t.Fatal(e)
	}
	if e := <-served; e != nil {
		t.Fatal(e)
	}
	// Give a reset every chance to arrive before we read; then keep writing,
	// as a client still sending its request would.
	time.Sleep(100 * time.Millisecond)
	if _, e := c.Write(bytes.Repeat([]byte("r"), 4096)); e != nil {
		t.Fatalf("write after the server closed: %v", e)
	}
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, e := io.ReadAll(c)
	if e != nil || string(got) != "alert" {
		t.Fatalf("read %q, %v; want the server's last word and a clean end", got, e)
	}
}

func TestLingerCloseIsBounded(t *testing.T) {
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	l := LingerListener(ln)
	defer l.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		accepted <- c
	}()
	c, e := net.Dial("tcp", ln.Addr().String())
	if e != nil {
		t.Fatal(e)
	}
	defer c.Close()
	s := <-accepted
	start := time.Now()
	if e := s.Close(); e != nil {
		t.Fatal(e)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("Close blocked %v", d)
	}
	if e := s.Close(); e == nil {
		t.Fatal("second Close succeeded")
	}
	// The client never closes; the server end must still go away.
	c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, e := io.ReadAll(c); e != nil {
		t.Fatalf("FIN expected after CloseWrite: %v", e)
	}
	// After the bound the socket is closed: a write is eventually refused.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, e := c.Write([]byte("x")); e != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server socket still open long after the linger bound")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
