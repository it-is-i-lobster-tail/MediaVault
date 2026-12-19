//go:build unix

package db

import (
	"net"
	"testing"
	"time"
)

// tcpPair is a connected loopback pair: the client end and the server end.
func tcpPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := ln.Accept()
		accepted <- c
	}()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	s := <-accepted
	if s == nil {
		t.Fatal("accept failed")
	}
	t.Cleanup(func() { c.Close(); s.Close() })
	return c, s
}

// The peek sees what the server sent, and its close, without taking it.
func TestSentUnaskedPeeks(t *testing.T) {
	c, s := tcpPair(t)
	if sentUnasked(c) {
		t.Fatal("an idle connection reads as having data")
	}
	s.Write([]byte("E"))
	deadline := time.Now().Add(5 * time.Second)
	for !sentUnasked(c) {
		if time.Now().After(deadline) {
			t.Fatal("the server's byte was not seen")
		}
		time.Sleep(10 * time.Millisecond)
	}
	b := make([]byte, 1)
	if _, err := c.Read(b); err != nil || b[0] != 'E' {
		t.Fatalf("the peek consumed the byte: %q, %v", b, err)
	}
	s.Close()
	for !sentUnasked(c) {
		if time.Now().After(deadline) {
			t.Fatal("the close was not seen")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// pgx can leave a read of its own in flight on an idle connection (its
// background reader). The peek must not wait behind that read: it once
// did, and the pool then hung for ever handing out that connection.
func TestSentUnaskedDoesNotWaitBehindARead(t *testing.T) {
	c, s := tcpPair(t)
	reading := make(chan struct{})
	go func() {
		close(reading)
		c.Read(make([]byte, 1))
	}()
	<-reading
	time.Sleep(100 * time.Millisecond) // let the read block in the poller
	done := make(chan bool, 1)
	go func() { done <- sentUnasked(c) }()
	select {
	case got := <-done:
		if got {
			t.Error("an idle connection reads as having data")
		}
	case <-time.After(5 * time.Second):
		s.Close() // ends the read, and the stuck peek with it
		t.Fatal("the peek waited behind a read in flight")
	}
}
