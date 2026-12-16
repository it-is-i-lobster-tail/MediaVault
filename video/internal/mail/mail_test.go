package mail_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/mail"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/mail/mailtest"
)

func start(t *testing.T, o mailtest.Options, cfg mail.Config) (*mailtest.Server, *mail.Sender, *syncBuf) {
	t.Helper()
	srv, err := mailtest.New(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	cfg.Addr, cfg.RootCAs = srv.Addr, srv.Pool
	if cfg.From == "" {
		cfg.From = "cueMarkD <noreply@example.com>"
	}
	var logs syncBuf
	s, err := mail.New(cfg, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go s.Run(ctx)
	return srv, s, &logs
}

func TestSendOverStartTLSWithAuth(t *testing.T) {
	srv, s, logs := start(t, mailtest.Options{Username: "relay", Password: "pw"}, mail.Config{Username: "relay", Password: "pw"})
	s.SendSignInCode("Ada@Example.com", "01234567", 10*time.Minute)
	m, ok := srv.Wait(10 * time.Second)
	if !ok {
		t.Fatalf("no message; log: %s", logs)
	}
	if !m.TLS || m.Auth != "relay" || m.From != "noreply@example.com" || len(m.To) != 1 || m.To[0] != "Ada@Example.com" {
		t.Fatalf("message %+v", m)
	}
	if m.Code() != "01234567" || !strings.Contains(m.Data, "valid for 10 minutes") || !strings.Contains(m.Data, "Content-Type: text/plain; charset=utf-8") {
		t.Fatalf("body %q", m.Data)
	}
	if strings.Contains(logs.String(), "01234567") || strings.Contains(strings.ToLower(logs.String()), "ada@") {
		t.Fatalf("log leaks: %s", logs)
	}
}

func TestImplicitTLS(t *testing.T) {
	srv, s, logs := start(t, mailtest.Options{Implicit: true}, mail.Config{TLS: mail.TLSImplicit})
	s.SendSignInCode("bob@example.com", "11112222", 10*time.Minute)
	if m, ok := srv.Wait(10 * time.Second); !ok || !m.TLS || m.Code() != "11112222" {
		t.Fatalf("got %+v %v; log %s", m, ok, logs)
	}
}

func TestRefusesPlainText(t *testing.T) {
	srv, s, logs := start(t, mailtest.Options{NoStartTLS: true}, mail.Config{Username: "u", Password: "p"})
	s.SendSignInCode("bob@example.com", "11112222", 10*time.Minute)
	if _, ok := srv.Wait(time.Second); ok {
		t.Fatal("sent without TLS")
	}
	if !strings.Contains(logs.String(), "STARTTLS") {
		t.Fatalf("log: %s", logs.String())
	}
}

func TestUntrustedCertificate(t *testing.T) {
	srv, err := mailtest.New(mailtest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	var logs syncBuf
	s, _ := mail.New(mail.Config{Addr: srv.Addr, From: "a@example.com"}, slog.New(slog.NewTextHandler(&logs, nil)))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go s.Run(ctx)
	s.SendSignInCode("bob@example.com", "11112222", 10*time.Minute)
	if _, ok := srv.Wait(time.Second); ok {
		t.Fatal("sent to a relay with an unverified certificate")
	}
}

func TestStepTimeout(t *testing.T) {
	srv, s, logs := start(t, mailtest.Options{Stall: true}, mail.Config{Timeout: 200 * time.Millisecond})
	_ = srv
	s.SendSignInCode("bob@example.com", "11112222", 10*time.Minute)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "not delivered") {
		if time.Now().After(deadline) {
			t.Fatalf("a stalled relay held the sender; log %s", logs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestHeaderInjection(t *testing.T) {
	for _, a := range []string{
		"bob@example.com\r\nBcc: eve@example.com",
		"bob@example.com\nBcc: eve@example.com",
		"bob@example.com, eve@example.com",
		"Bob <bob@example.com>\r\nX: y",
		"\x00bob@example.com",
		"not an address",
	} {
		if _, err := mail.ParseAddress(a); err == nil {
			t.Errorf("%q accepted", a)
		}
	}
	if _, err := mail.New(mail.Config{Addr: "x:25", From: "a@example.com\r\nBcc: e@x"}, nil); err == nil {
		t.Error("from with CRLF accepted")
	}
	// A bad recipient that reached the queue is never sent.
	srv, s, _ := start(t, mailtest.Options{}, mail.Config{})
	s.SendSignInCode("bob@example.com\r\nBcc: eve@example.com", "11112222", 10*time.Minute)
	s.SendSignInCode("ok@example.com", "33334444", 10*time.Minute)
	m, ok := srv.Wait(10 * time.Second)
	if !ok || m.To[0] != "ok@example.com" || strings.Contains(m.Data, "eve@") {
		t.Fatalf("got %+v", m)
	}
	if n := len(srv.Messages()); n != 1 {
		t.Fatalf("%d messages", n)
	}
}

func TestQueueBoundedAndDummies(t *testing.T) {
	var logs syncBuf
	s, err := mail.New(mail.Config{Addr: "127.0.0.1:1", From: "a@example.com", QueueSize: 2}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// Not running: the queue fills and then drops without blocking.
	for range 5 {
		s.SendSignInCode("bob@example.com", "11112222", time.Minute)
		s.SendNothing()
	}
	if !strings.Contains(logs.String(), "queue full") || strings.Contains(logs.String(), "bob@") || strings.Contains(logs.String(), "11112222") {
		t.Fatalf("log: %s", logs.String())
	}
}

func TestConfigValidation(t *testing.T) {
	for _, c := range []mail.Config{
		{Addr: "nohost", From: "a@example.com"},
		{Addr: "x:25", From: "bad"},
		{Addr: "x:25", From: "a@example.com", TLS: "none"},
		{Addr: "x:25", From: "a@example.com", Password: "p"},
	} {
		if _, err := mail.New(c, nil); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

// syncBuf is a log sink safe to read while the sender writes to it.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A failed delivery logs the step and the relay's status code only: the
// relay's text quotes the recipient, which must never reach the log.
func TestFailureLogsStepAndCodeOnly(t *testing.T) {
	_, s, logs := start(t, mailtest.Options{RejectRcpt: true}, mail.Config{})
	s.SendSignInCode("victim.person@example.com", "01234567", 10*time.Minute)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(logs.String(), "not delivered") {
		if time.Now().After(deadline) {
			t.Fatalf("no failure logged: %s", logs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	l := logs.String()
	if !strings.Contains(l, `step="RCPT TO"`) || !strings.Contains(l, "smtp_code=550") {
		t.Fatalf("log lacks the step or the code: %s", l)
	}
	for _, leak := range []string{"victim", "Recipient", "rejected", "01234567"} {
		if strings.Contains(l, leak) {
			t.Fatalf("log holds %q: %s", leak, l)
		}
	}
}

// ValidAddress is the one address rule: what it accepts, ParseAddress
// reads back unchanged with no display name.
func TestValidAddressMatchesParse(t *testing.T) {
	for _, a := range []string{
		"a@b", "a+b@example.com", "o'brien@example.com", "ünï@exämple.com", "a.b@example.com",
		"a,b@example.com", "a;b@example.com", "a<b@example.com", `a"b@example.com`, "a(b)@example.com",
		`a\b@example.com`, "a[b]@example.com", "a:b@example.com", "a@[127.0.0.1]", "a b@example.com",
		"ada@example.com.", ".a@example.com", "a..b@example.com", "a@@b", "@b", "a@", "",
		"a\u202e@example.com", "a\u2028@example.com", strings.Repeat("a", 250) + "@b.cc",
	} {
		err := mail.ValidAddress(a)
		pa, perr := mail.ParseAddress(a)
		if err == nil && (perr != nil || pa.Address != a || pa.Name != "") {
			t.Errorf("%q valid but parses as %v %v", a, pa, perr)
		}
		// Non-ASCII is refused on purpose (R8), whatever net/mail says.
		if err != nil && perr == nil && isASCII(a) {
			t.Errorf("%q refused by ValidAddress but accepted by ParseAddress", a)
		}
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// R8: addresses are ASCII only, so every stored address is deliverable
// without SMTPUTF8; an internationalised domain is given punycoded.
func TestValidAddressASCIIOnly(t *testing.T) {
	for _, a := range []string{"ünï@example.com", "a@exämple.com", "ada@例え.jp", "аda@example.com", "a b@example.com"} {
		if mail.ValidAddress(a) == nil {
			t.Errorf("%q accepted", a)
		}
	}
	for _, a := range []string{"ada@xn--exmple-cua.com", "ada@xn--r8jz45g.jp", "o'brien@example.com"} {
		if err := mail.ValidAddress(a); err != nil {
			t.Errorf("%q refused: %v", a, err)
		}
	}
}
