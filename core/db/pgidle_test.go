//go:build unix

package db

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// fakeServer accepts one connection on a loopback listener and answers
// a pgx startup (an SSL request first when tlsConf is set) with trust
// authentication, then hands its side of the connection to the test.
func fakeServer(t *testing.T, tlsConf *tls.Config) (addr string, server <-chan net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	ch := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		t.Cleanup(func() { c.Close() })
		msg := func() []byte {
			var n [4]byte
			if _, err := io.ReadFull(c, n[:]); err != nil {
				return nil
			}
			b := make([]byte, binary.BigEndian.Uint32(n[:])-4)
			if _, err := io.ReadFull(c, b); err != nil {
				return nil
			}
			return b
		}
		m := msg()
		if tlsConf != nil {
			if len(m) != 4 || binary.BigEndian.Uint32(m) != 80877103 {
				c.Close()
				return
			}
			if _, err := c.Write([]byte{'S'}); err != nil {
				return
			}
			tc := tls.Server(c, tlsConf)
			if err := tc.Handshake(); err != nil {
				return
			}
			c = tc
			msg()
		}
		// AuthenticationOk, then ReadyForQuery (idle).
		if _, err := c.Write([]byte{'R', 0, 0, 0, 8, 0, 0, 0, 0, 'Z', 0, 0, 0, 5, 'I'}); err != nil {
			return
		}
		ch <- c
	}()
	return ln.Addr().String(), ch
}

func testServerTLS(t *testing.T) *tls.Config {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		IPAddresses:  []net.IP{net.IPv4(127, 0, 0, 1)},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	// No session tickets: they would be bytes the server sent unasked.
	return &tls.Config{
		Certificates:           []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		SessionTicketsDisabled: true,
	}
}

// idleConn is a pgx connection, idle after its startup, to a fake
// server, and the server's end of it.
func idleConn(t *testing.T, useTLS bool) (*pgx.Conn, net.Conn) {
	t.Helper()
	var tlsConf *tls.Config
	mode := "disable"
	if useTLS {
		tlsConf, mode = testServerTLS(t), "require"
	}
	addr, server := fakeServer(t, tlsConf)
	cfg, err := pgx.ParseConfig("postgres://u@" + addr + "/d?sslmode=" + mode)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.PgConn().Conn().Close() })
	if _, ok := c.PgConn().Conn().(*tls.Conn); ok != useTLS {
		t.Fatalf("connection is TLS: %v, want %v", ok, useTLS)
	}
	select {
	case s := <-server:
		return c, s
	case <-time.After(5 * time.Second):
		t.Fatal("the fake server did not finish the startup")
		return nil, nil
	}
}

// checkWithin runs the reuse check, failing the test if it does not
// return within a few seconds rather than letting it hang the run.
func checkWithin(t *testing.T, c *pgx.Conn) bool {
	t.Helper()
	got := make(chan bool, 1)
	go func() {
		got <- shouldPing(context.Background(), stdlib.ShouldPingParams{Conn: c})
	}()
	select {
	case v := <-got:
		return v
	case <-time.After(3 * time.Second):
		t.Fatal("the reuse check blocked")
		return false
	}
}

// waitUntil gives the kernel a moment to deliver what the server sent.
func waitUntil(t *testing.T, c *pgx.Conn) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !sentUnasked(c.PgConn().Conn()) {
		if time.Now().After(deadline) {
			t.Fatal("what the server sent never reached the socket")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestReuseCheck(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		name := "tcp"
		if useTLS {
			name = "tls"
		}
		t.Run(name+"/quiet", func(t *testing.T) {
			c, _ := idleConn(t, useTLS)
			if checkWithin(t, c) {
				t.Error("a quiet open connection would be pinged")
			}
		})
		t.Run(name+"/closed", func(t *testing.T) {
			c, s := idleConn(t, useTLS)
			s.Close()
			waitUntil(t, c)
			if !checkWithin(t, c) {
				t.Error("a connection the server closed would be reused")
			}
		})
		t.Run(name+"/sent", func(t *testing.T) {
			c, s := idleConn(t, useTLS)
			// A NoticeResponse with no fields: one message the server sent
			// unasked, the connection left open.
			if _, err := s.Write([]byte{'N', 0, 0, 0, 5, 0}); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, c)
			if !checkWithin(t, c) {
				t.Error("a connection the server wrote to would be reused")
			}
		})
		// pgconn's background reader, started by a slow write, can still
		// be parked in Read on the connection when it goes back to the
		// pool; the check must not wait for that read to end.
		t.Run(name+"/reader_parked", func(t *testing.T) {
			c, _ := idleConn(t, useTLS)
			nc := c.PgConn().Conn()
			go func() {
				var b [1]byte
				_, _ = nc.Read(b[:])
			}()
			time.Sleep(100 * time.Millisecond)
			if checkWithin(t, c) {
				t.Error("a quiet open connection would be pinged")
			}
		})
		// The parked reader takes the end of the stream as well, but a
		// closed socket stays readable, so the close is still seen.
		t.Run(name+"/reader_parked_closed", func(t *testing.T) {
			c, s := idleConn(t, useTLS)
			nc := c.PgConn().Conn()
			read := make(chan struct{})
			go func() {
				defer close(read)
				var b [1]byte
				_, _ = nc.Read(b[:])
			}()
			time.Sleep(100 * time.Millisecond)
			s.Close()
			<-read
			if !checkWithin(t, c) {
				t.Error("a connection the server closed would be reused")
			}
		})
	}
}

// Many checks at once on a connection whose reader is parked all return,
// and a peek leaves what the server sent for the reader that follows.
func TestReuseCheckParallelAndNonConsuming(t *testing.T) {
	for _, useTLS := range []bool{false, true} {
		name := "tcp"
		if useTLS {
			name = "tls"
		}
		t.Run(name+"/parallel_parked", func(t *testing.T) {
			c, _ := idleConn(t, useTLS)
			nc := c.PgConn().Conn()
			go func() {
				var b [1]byte
				_, _ = nc.Read(b[:])
			}()
			time.Sleep(100 * time.Millisecond)
			const n = 32
			done := make(chan bool, n)
			for i := 0; i < n; i++ {
				go func() {
					done <- shouldPing(context.Background(), stdlib.ShouldPingParams{Conn: c})
				}()
			}
			for i := 0; i < n; i++ {
				select {
				case v := <-done:
					if v {
						t.Error("a quiet open connection would be pinged")
					}
				case <-time.After(5 * time.Second):
					t.Fatal("a parallel reuse check blocked")
				}
			}
		})
		t.Run(name+"/peek_keeps_byte", func(t *testing.T) {
			c, s := idleConn(t, useTLS)
			if _, err := s.Write([]byte{'N', 0, 0, 0, 5, 0}); err != nil {
				t.Fatal(err)
			}
			waitUntil(t, c)
			for i := 0; i < 3; i++ {
				if !sentUnasked(c.PgConn().Conn()) {
					t.Fatalf("check %d lost the byte", i)
				}
			}
			nc := c.PgConn().Conn()
			_ = nc.SetReadDeadline(time.Now().Add(3 * time.Second))
			var b [1]byte
			if _, err := io.ReadFull(nc, b[:]); err != nil || b[0] != 'N' {
				t.Fatalf("read after the checks = %q, %v; want N", b[0], err)
			}
		})
	}
}
