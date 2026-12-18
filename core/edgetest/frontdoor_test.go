package edgetest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// The two public names. DNS for the core's name points at the edge
// machine for clients there and at the core's front door for everyone
// else; the harness's clients choose by which they are.
const (
	coreName    = "core.mediavault.test"
	objectsName = "edge.mediavault.test"
	viaHeader   = "X-MediaVault-Via"
)

// pki is a throwaway CA and the certificates of the two names.
type pki struct {
	caPEM   []byte
	pool    *x509.CertPool
	core    tls.Certificate
	objects tls.Certificate
}

func newPKI(t *testing.T) *pki {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "edgetest CA"},
		NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	if ca, err = x509.ParseCertificate(caDER); err != nil {
		t.Fatal(err)
	}
	p := &pki{caPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), pool: x509.NewCertPool()}
	p.pool.AddCert(ca)
	leaf := func(serial int64, name string) tls.Certificate {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name}, DNSNames: []string{name},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &k.PublicKey, caKey)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}
	}
	p.core, p.objects = leaf(2, coreName), leaf(3, objectsName)
	return p
}

// serverTLS is the front doors' profile: TLS 1.3 and only the hybrid
// post-quantum group, so a peer that cannot agree it does not connect.
func serverTLS(cert tls.Certificate) *tls.Config {
	return &tls.Config{
		Certificates:     []tls.Certificate{cert},
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
		NextProtos:       []string{"h2", "http/1.1"},
	}
}

// forwarder is a reverse proxy to a plain-HTTP backend that sets
// X-Forwarded-For from its own peer (the backend trusts loopback) and the
// via mark as the bind says: viaEdge sets it, otherwise any client copy
// is dropped.
func forwarder(backend string, viaEdge bool) http.Handler {
	u := &url.URL{Scheme: "http", Host: backend}
	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(u)
			pr.Out.Host = pr.In.Host
			pr.SetXForwarded()
			pr.Out.Header.Del(viaHeader)
			if viaEdge {
				pr.Out.Header.Set(viaHeader, "edge")
			}
		},
		// Long polls and byte streams go out as they come.
		FlushInterval: -1,
	}
}

// chanListener is a net.Listener fed connections by the SNI router, so
// the server behind it sees the client's own address, as the core's edge
// bind does through PROXY v2.
type chanListener struct {
	addr net.Addr
	c    chan net.Conn
	once sync.Once
	done chan struct{}
}

func newChanListener(addr net.Addr) *chanListener {
	return &chanListener{addr: addr, c: make(chan net.Conn), done: make(chan struct{})}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.c:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) push(c net.Conn) {
	select {
	case l.c <- c:
	case <-l.done:
		c.Close()
	}
}

func (l *chanListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *chanListener) Addr() net.Addr { return l.addr }

// fronts is the network around the two processes:
//   - the core's front door: the main bind (a TCP listener, TLS for the
//     core's name, the via mark stripped) and the edge bind (TLS for the
//     core's name, the via mark set), both forwarding to the core;
//   - the edge machine: one TCP listener that splits by SNI, sending the
//     core's name on, still encrypted, to the core's edge bind, and
//     ending TLS for the objects name itself, where only /o/v1/ and
//     /s/v1/ go to the edge process.
type fronts struct {
	mainBind    net.Listener
	edgeMachine net.Listener
	servers     []*http.Server
	wg          sync.WaitGroup
}

func startFronts(t *testing.T, p *pki, coreAddr, edgeAddr string) *fronts {
	t.Helper()
	f := &fronts{}
	var err error
	if f.mainBind, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	if f.edgeMachine, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	edgeBind := newChanListener(f.edgeMachine.Addr())
	objects := newChanListener(f.edgeMachine.Addr())
	objectsH := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/o/v1/") || strings.HasPrefix(r.URL.Path, "/s/v1/") {
			forwarder(edgeAddr, false).ServeHTTP(w, r)
			return
		}
		http.NotFound(w, r)
	})
	serve := func(ln net.Listener, cert tls.Certificate, h http.Handler) {
		hs := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second}
		f.servers = append(f.servers, hs)
		f.wg.Go(func() { _ = hs.Serve(tls.NewListener(ln, serverTLS(cert))) })
	}
	serve(f.mainBind, p.core, forwarder(coreAddr, false))
	serve(edgeBind, p.core, forwarder(coreAddr, true))
	serve(objects, p.objects, objectsH)
	f.wg.Go(func() {
		for {
			c, err := f.edgeMachine.Accept()
			if err != nil {
				edgeBind.Close()
				objects.Close()
				return
			}
			go func() {
				sni, conn, err := peekSNI(c)
				switch {
				case err != nil:
					c.Close()
				case sni == coreName:
					edgeBind.push(conn)
				case sni == objectsName:
					objects.push(conn)
				default:
					c.Close()
				}
			}()
		}
	})
	t.Cleanup(f.close)
	return f
}

func (f *fronts) close() {
	f.mainBind.Close()
	f.edgeMachine.Close()
	for _, s := range f.servers {
		s.Close()
	}
	f.wg.Wait()
}

// peekSNI reads the ClientHello's server name and returns a connection
// that replays what was read, so the TLS server it goes to sees the
// stream untouched.
func peekSNI(c net.Conn) (string, net.Conn, error) {
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var seen bytes.Buffer
	var sni string
	errPeeked := errors.New("peeked")
	err := tls.Server(readOnly{io.TeeReader(c, &seen)}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			sni = h.ServerName
			return nil, errPeeked
		},
	}).Handshake()
	_ = c.SetReadDeadline(time.Time{})
	if sni == "" {
		return "", nil, errors.Join(errors.New("no server name"), err)
	}
	return sni, &replayConn{Conn: c, r: io.MultiReader(&seen, c)}, nil
}

// readOnly is the peek's side of the connection: it writes nothing back.
type readOnly struct{ r io.Reader }

func (c readOnly) Read(p []byte) (int, error)     { return c.r.Read(p) }
func (readOnly) Write(p []byte) (int, error)      { return len(p), nil }
func (readOnly) Close() error                     { return nil }
func (readOnly) LocalAddr() net.Addr              { return nil }
func (readOnly) RemoteAddr() net.Addr             { return nil }
func (readOnly) SetDeadline(time.Time) error      { return nil }
func (readOnly) SetReadDeadline(time.Time) error  { return nil }
func (readOnly) SetWriteDeadline(time.Time) error { return nil }

// replayConn is the client's connection with the peeked bytes in front.
type replayConn struct {
	net.Conn
	r io.Reader
}

func (c *replayConn) Read(p []byte) (int, error) { return c.r.Read(p) }
