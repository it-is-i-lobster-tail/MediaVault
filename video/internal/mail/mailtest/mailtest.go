// Package mailtest is a fake SMTP relay for tests: it listens on
// 127.0.0.1, offers STARTTLS (or speaks implicit TLS) with a certificate
// from a CA it makes up, takes AUTH PLAIN, and keeps every message it is
// given. It speaks just enough ESMTP for net/smtp.
package mailtest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/pem"
	"math/big"
	"net"
	"net/textproto"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Message is one delivered message.
type Message struct {
	From string
	To   []string
	Data string // headers and body, CRLF line ends, dot-unstuffed
	// TLS reports whether the message arrived over TLS; Auth is the
	// username it authenticated as ("" for none).
	TLS  bool
	Auth string
}

// Options shape the server.
type Options struct {
	// Implicit makes the server speak TLS from the first byte.
	Implicit bool
	// NoStartTLS leaves STARTTLS out of the EHLO answer.
	NoStartTLS bool
	// Username and Password, when set, are the only credentials accepted;
	// mail is then refused until the client authenticates.
	Username, Password string
	// Stall, when set, makes the server stop answering after the greeting.
	Stall bool
	// RejectRcpt, when set, refuses every recipient with a 550 whose text
	// quotes the address, as real relays do.
	RejectRcpt bool
}

// Server is a running fake relay.
type Server struct {
	// Addr is host:port to give the client.
	Addr string
	// CAPEM is the certificate of the CA that signed the server's
	// certificate (for a CA file); Pool holds it.
	CAPEM []byte
	Pool  *x509.CertPool

	opts Options
	ln   net.Listener
	tls  *tls.Config
	mu   sync.Mutex
	msgs []Message
	ch   chan Message
	wg   sync.WaitGroup
	done chan struct{}
}

// New starts a server; Close stops it.
func New(o Options) (*Server, error) {
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	caTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "mailtest CA"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ca, _ := x509.ParseCertificate(caDER)
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}, DNSNames: []string{"localhost"},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	s := &Server{
		Addr: ln.Addr().String(), CAPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), Pool: pool,
		opts: o, ln: ln, ch: make(chan Message, 100), done: make(chan struct{}),
		tls: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}, MinVersion: tls.VersionTLS12},
	}
	s.wg.Add(1)
	go s.accept()
	return s, nil
}

// Close stops the server and waits for its connections.
func (s *Server) Close() {
	close(s.done)
	s.ln.Close()
	s.wg.Wait()
}

// Messages returns what has been delivered so far.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.msgs...)
}

// Wait returns the next delivered message, or false after d.
func (s *Server) Wait(d time.Duration) (Message, bool) {
	select {
	case m := <-s.ch:
		return m, true
	case <-time.After(d):
		return Message{}, false
	}
}

var codeRE = regexp.MustCompile(`(?m)^\s+(\d{8})\r?$`)

// Code extracts the 8-digit sign-in code from a message body.
func (m Message) Code() string {
	if sm := codeRE.FindStringSubmatch(m.Data); sm != nil {
		return sm[1]
	}
	return ""
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer c.Close()
			s.serve(c)
		}()
	}
}

func (s *Server) serve(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	isTLS := false
	if s.opts.Implicit {
		tc := tls.Server(c, s.tls)
		if tc.Handshake() != nil {
			return
		}
		c, isTLS = tc, true
	}
	tp := textproto.NewConn(c)
	_ = tp.PrintfLine("220 mailtest ESMTP")
	if s.opts.Stall {
		<-s.done
		return
	}
	var (
		from string
		to   []string
		user string
	)
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		verb, arg, _ := strings.Cut(line, " ")
		switch strings.ToUpper(verb) {
		case "EHLO", "HELO":
			lines := []string{"mailtest"}
			if !isTLS && !s.opts.NoStartTLS {
				lines = append(lines, "STARTTLS")
			}
			if isTLS {
				lines = append(lines, "AUTH PLAIN")
			}
			lines = append(lines, "8BITMIME")
			for i, l := range lines {
				sep := "-"
				if i == len(lines)-1 {
					sep = " "
				}
				_ = tp.PrintfLine("250%s%s", sep, l)
			}
		case "STARTTLS":
			if isTLS || s.opts.NoStartTLS {
				_ = tp.PrintfLine("503 bad sequence")
				continue
			}
			_ = tp.PrintfLine("220 go ahead")
			tc := tls.Server(c, s.tls)
			if tc.Handshake() != nil {
				return
			}
			c, isTLS = tc, true
			tp = textproto.NewConn(c)
			from, to, user = "", nil, ""
		case "AUTH":
			mech, resp, _ := strings.Cut(arg, " ")
			if !isTLS || !strings.EqualFold(mech, "PLAIN") {
				_ = tp.PrintfLine("504 no")
				continue
			}
			raw, err := base64.StdEncoding.DecodeString(resp)
			parts := strings.Split(string(raw), "\x00")
			if err != nil || len(parts) != 3 || parts[1] != s.opts.Username || parts[2] != s.opts.Password {
				_ = tp.PrintfLine("535 authentication failed")
				continue
			}
			user = parts[1]
			_ = tp.PrintfLine("235 ok")
		case "MAIL":
			if s.opts.Username != "" && user == "" {
				_ = tp.PrintfLine("530 authentication required")
				continue
			}
			from = addrArg(arg)
			_ = tp.PrintfLine("250 ok")
		case "RCPT":
			if s.opts.RejectRcpt {
				_ = tp.PrintfLine("550 5.1.1 <%s>: Recipient address rejected: User unknown", addrArg(arg))
				continue
			}
			to = append(to, addrArg(arg))
			_ = tp.PrintfLine("250 ok")
		case "DATA":
			_ = tp.PrintfLine("354 go on")
			b, err := tp.ReadDotBytes()
			if err != nil {
				return
			}
			m := Message{From: from, To: to, Data: strings.ReplaceAll(string(b), "\n", "\r\n"), TLS: isTLS, Auth: user}
			s.mu.Lock()
			s.msgs = append(s.msgs, m)
			s.mu.Unlock()
			select {
			case s.ch <- m:
			default:
			}
			from, to = "", nil
			_ = tp.PrintfLine("250 queued")
		case "RSET":
			from, to = "", nil
			_ = tp.PrintfLine("250 ok")
		case "NOOP":
			_ = tp.PrintfLine("250 ok")
		case "QUIT":
			_ = tp.PrintfLine("221 bye")
			return
		default:
			_ = tp.PrintfLine("502 not implemented")
		}
	}
}

// addrArg takes the address out of "FROM:<a@b> SIZE=..." or "TO:<a@b>".
func addrArg(arg string) string {
	if i := strings.IndexByte(arg, '<'); i >= 0 {
		if j := strings.IndexByte(arg[i:], '>'); j > 0 {
			return arg[i+1 : i+j]
		}
	}
	return arg
}
