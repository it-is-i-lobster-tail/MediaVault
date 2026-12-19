// Package mail sends MediaVault's one kind of email, the sign-in code, through
// the configured SMTP relay with net/smtp. Messages wait in a bounded
// in-memory queue served by one sender goroutine; a full queue drops the
// message. The relay is the only outbound connection this package makes,
// TLS is always on (STARTTLS or implicit TLS, certificate verified) and
// codes and addresses are never logged.
package mail

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// TLS modes.
const (
	// TLSStartTLS connects in plain text and upgrades with STARTTLS before
	// anything else is sent; a relay that does not offer it is refused.
	TLSStartTLS = "starttls"
	// TLSImplicit speaks TLS from the first byte (port 465).
	TLSImplicit = "tls"
)

// Config configures the sender.
type Config struct {
	// Addr is the relay's host:port.
	Addr string
	// From is the sender address (an RFC 5322 address, with or without a
	// display name).
	From string
	// Username and Password, when Username is set, authenticate with
	// AUTH PLAIN, only ever over TLS.
	Username string
	Password string
	// TLS is TLSStartTLS (the default) or TLSImplicit.
	TLS string
	// RootCAs verifies the relay's certificate; nil means the system pool.
	RootCAs *x509.CertPool
	// Timeout bounds each step of a delivery (dial, TLS, every command);
	// zero means 30 seconds.
	Timeout time.Duration
	// QueueSize bounds the queue; zero means 100.
	QueueSize int
	// ServerName names MediaVault in the message's text and Message-ID
	// domain; empty means "MediaVault".
	ServerName string
}

type job struct {
	to, code string
	validFor time.Duration
	dummy    bool
}

// Sender queues and sends messages. Create it with New, call Run in a
// goroutine, and stop it by cancelling Run's context.
type Sender struct {
	cfg   Config
	from  *mail.Address
	host  string
	log   *slog.Logger
	queue chan job

	mu   sync.Mutex
	sent int
}

// New validates cfg.
func New(cfg Config, log *slog.Logger) (*Sender, error) {
	if log == nil {
		log = logging.Discard()
	}
	host, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil || host == "" || port == "" {
		return nil, fmt.Errorf("mail: relay address %q: want host:port", cfg.Addr)
	}
	from, err := ParseAddress(cfg.From)
	if err != nil {
		return nil, fmt.Errorf("mail: from address: %w", err)
	}
	switch cfg.TLS {
	case "":
		cfg.TLS = TLSStartTLS
	case TLSStartTLS, TLSImplicit:
	default:
		return nil, fmt.Errorf("mail: tls mode %q: want %s or %s", cfg.TLS, TLSStartTLS, TLSImplicit)
	}
	if cfg.Username == "" && cfg.Password != "" {
		return nil, errors.New("mail: a password without a username")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 100
	}
	if cfg.ServerName == "" {
		cfg.ServerName = "MediaVault"
	}
	return &Sender{cfg: cfg, from: from, host: host, log: log, queue: make(chan job, cfg.QueueSize)}, nil
}

// ParseAddress accepts one RFC 5322 address and nothing that could break
// out of a header: no CR, LF or other control character, no group, no
// second address. The bare address (a.Address) passes ValidAddress.
func ParseAddress(s string) (*mail.Address, error) {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return nil, errors.New("address contains a control character")
		}
	}
	a, err := mail.ParseAddress(s)
	if err != nil {
		return nil, errors.New("not a valid email address")
	}
	if err := ValidAddress(a.Address); err != nil {
		return nil, err
	}
	return a, nil
}

// MaxAddressLen is the longest address accepted (RFC 5321's path limit
// less the angle brackets).
const MaxAddressLen = 254

// ValidAddress reports whether addr, a bare address (local@domain, no
// display name, no angle brackets), is one this sender delivers. It is
// the only address rule: auth stores no address that fails it, so every
// stored address can receive a code. net/mail must read addr back as
// exactly addr with no name; the address has one @, both parts non-empty,
// at most MaxAddressLen bytes, ASCII only (an internationalised domain is
// given in its punycode form, xn--...; a non-ASCII local part would need
// SMTPUTF8, which a relay may not offer, so it is refused), and none of
// the characters that separate, quote or comment addresses in a header
// (, ; < > " ( ) : \ [ ]), no white space and no control character.
func ValidAddress(addr string) error {
	bad := errors.New("not a valid email address")
	if addr == "" || len(addr) > MaxAddressLen || strings.Count(addr, "@") != 1 {
		return bad
	}
	for i := 0; i < len(addr); i++ {
		if addr[i] >= utf8.RuneSelf {
			return bad
		}
	}
	local, domain, _ := strings.Cut(addr, "@")
	if local == "" || domain == "" {
		return bad
	}
	if strings.ContainsAny(addr, ",;<>\"():\\[]") || strings.ContainsFunc(addr, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	}) {
		return bad
	}
	a, err := mail.ParseAddress(addr)
	if err != nil || a.Name != "" || a.Address != addr {
		return bad
	}
	return nil
}

// SendSignInCode queues a sign-in code for to. It never blocks: when the
// queue is full the message is dropped and the drop logged (without the
// address or code).
func (s *Sender) SendSignInCode(to, code string, validFor time.Duration) {
	s.enqueue(job{to: to, code: code, validFor: validFor})
}

// SendNothing takes a queue slot exactly as SendSignInCode does and is
// discarded by the sender, so a request for an address without an account
// costs the caller the same as one with.
func (s *Sender) SendNothing() { s.enqueue(job{dummy: true}) }

func (s *Sender) enqueue(j job) {
	select {
	case s.queue <- j:
	default:
		if !j.dummy {
			s.log.Warn("mail: queue full; sign-in code dropped")
		}
	}
}

// Run sends queued messages until ctx is cancelled.
func (s *Sender) Run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case j := <-s.queue:
			if j.dummy {
				continue
			}
			if err := s.deliver(ctx, j); err != nil {
				// Only the step and the relay's status code: the relay's
				// text may quote the recipient, and errors from the
				// address check would too.
				step, code := failure(err)
				s.log.Warn("mail: sign-in code not delivered", "relay", s.cfg.Addr, "step", step, "smtp_code", code)
				continue
			}
			s.mu.Lock()
			s.sent++
			s.mu.Unlock()
		}
	}
}

// Sent reports how many messages the relay accepted (for tests and logs).
func (s *Sender) Sent() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sent
}

// deliver runs one SMTP session. Every step gets a fresh deadline of
// cfg.Timeout on the connection, so a stalled relay costs at most that
// per step.
func (s *Sender) deliver(ctx context.Context, j job) error {
	to, err := ParseAddress(j.to)
	if err != nil {
		return stepErr("recipient", err)
	}
	msg, err := s.message(to, j.code, j.validFor)
	if err != nil {
		return stepErr("message", err)
	}
	tcfg := &tls.Config{ServerName: s.host, RootCAs: s.cfg.RootCAs, MinVersion: tls.VersionTLS12}
	d := &net.Dialer{Timeout: s.cfg.Timeout}
	dctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	var conn net.Conn
	if s.cfg.TLS == TLSImplicit {
		conn, err = (&tls.Dialer{NetDialer: d, Config: tcfg}).DialContext(dctx, "tcp", s.cfg.Addr)
	} else {
		conn, err = d.DialContext(dctx, "tcp", s.cfg.Addr)
	}
	if err != nil {
		return stepErr("connect", err)
	}
	defer conn.Close()
	step := func() { _ = conn.SetDeadline(time.Now().Add(s.cfg.Timeout)) }
	step()
	c, err := smtp.NewClient(conn, s.host)
	if err != nil {
		return stepErr("greeting", err)
	}
	defer c.Close()
	step()
	if err := c.Hello("localhost"); err != nil {
		return stepErr("EHLO", err)
	}
	if s.cfg.TLS == TLSStartTLS {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return stepErr("STARTTLS", errors.New("the relay does not offer STARTTLS; refusing to send in plain text"))
		}
		step()
		if err := c.StartTLS(tcfg); err != nil {
			return stepErr("STARTTLS", err)
		}
	}
	if s.cfg.Username != "" {
		step()
		// net/smtp's PlainAuth refuses to send credentials over a
		// connection that is not TLS (other than to localhost); here it
		// always is.
		if err := c.Auth(smtp.PlainAuth("", s.cfg.Username, s.cfg.Password, s.host)); err != nil {
			return stepErr("AUTH", err)
		}
	}
	step()
	if err := c.Mail(s.from.Address); err != nil {
		return stepErr("MAIL FROM", err)
	}
	step()
	if err := c.Rcpt(to.Address); err != nil {
		return stepErr("RCPT TO", err)
	}
	step()
	w, err := c.Data()
	if err != nil {
		return stepErr("DATA", err)
	}
	if _, err := w.Write(msg); err != nil {
		return stepErr("write message", err)
	}
	step()
	if err := w.Close(); err != nil {
		return stepErr("end of message", err)
	}
	step()
	_ = c.Quit()
	return nil
}

// deliveryError is a failed delivery: the step that failed and the
// underlying error, which may quote the recipient (the relay's reply text,
// the address check) and so is never logged.
type deliveryError struct {
	step string
	err  error
}

func (e *deliveryError) Error() string { return e.step + ": " + e.err.Error() }
func (e *deliveryError) Unwrap() error { return e.err }

func stepErr(step string, err error) error { return &deliveryError{step: step, err: err} }

// failure returns what may be logged of a delivery error: the step, and
// the relay's SMTP status code (0 when the relay gave none).
func failure(err error) (step string, code int) {
	step = "unknown"
	var de *deliveryError
	if errors.As(err, &de) {
		step = de.step
	}
	var te *textproto.Error
	if errors.As(err, &te) {
		code = te.Code
	}
	return step, code
}

// message builds the plain-text message. Every header value is either
// fixed text or an address that went through ParseAddress, re-encoded by
// net/mail; nothing from a request is written raw.
func (s *Sender) message(to *mail.Address, code string, validFor time.Duration) ([]byte, error) {
	for _, r := range code {
		if r < '0' || r > '9' {
			return nil, errors.New("code is not decimal digits")
		}
	}
	var id [12]byte
	_, _ = rand.Read(id[:])
	domain := "mediavault.invalid"
	if _, d, ok := strings.Cut(s.from.Address, "@"); ok && d != "" {
		domain = d
	}
	mins := int(validFor.Round(time.Minute) / time.Minute)
	name := sanitizeLine(s.cfg.ServerName)
	var b strings.Builder
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", s.from.String())
	h("To", (&mail.Address{Address: to.Address}).String())
	h("Subject", mimeWord("Your "+name+" sign-in code"))
	h("Date", time.Now().UTC().Format(time.RFC1123Z))
	h("Message-ID", "<"+hex.EncodeToString(id[:])+"@"+domain+">")
	h("MIME-Version", "1.0")
	h("Content-Type", "text/plain; charset=utf-8")
	h("Content-Transfer-Encoding", "8bit")
	h("Auto-Submitted", "auto-generated")
	b.WriteString("\r\n")
	fmt.Fprintf(&b, "Your sign-in code for %s is:\r\n\r\n    %s\r\n\r\n", name, code)
	fmt.Fprintf(&b, "It is valid for %d minutes and can be used once.\r\n", mins)
	b.WriteString("If you did not ask to sign in, ignore this message: nobody can sign in without the code.\r\n")
	return []byte(b.String()), nil
}

func sanitizeLine(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// mimeWord encodes a header text as an RFC 2047 word when it is not plain
// ASCII.
func mimeWord(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return mime.QEncoding.Encode("utf-8", s)
		}
	}
	return s
}
