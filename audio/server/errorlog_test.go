package server

import (
	"bytes"
	"log"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
)

func TestServerErrorLog(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(old)
	var n atomic.Uint64
	l := log.New(handshakeCounter{&n, "main"}, "", 0)
	l.Print("http: TLS handshake error from 192.0.2.7:51234: remote error: bad certificate")
	l.Print("http: Accept error: too many open files; retrying in 5ms")
	l.Print("http2: received GOAWAY from [2001:db8::1]:443 and 198.51.100.4:9 closing")
	if n.Load() != 1 {
		t.Fatalf("handshake count %d", n.Load())
	}
	out := buf.String()
	if strings.Contains(out, "handshake") || !strings.Contains(out, "Accept error: too many open files") || !strings.Contains(out, `"listener":"main"`) {
		t.Fatalf("log %s", out)
	}
	for _, peer := range []string{"192.0.2.7", "2001:db8", "198.51.100.4"} {
		if strings.Contains(out, peer) {
			t.Fatalf("peer %s logged: %s", peer, out)
		}
	}
}
