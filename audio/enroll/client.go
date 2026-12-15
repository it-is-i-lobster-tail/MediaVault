package enroll

import (
	"bytes"
	"context"
	"crypto/mldsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/transport"
)

// RedeemResult is a verified redemption.
type RedeemResult struct {
	Response   RedeemResponse
	Status     int               // 201 first issue, 200 replay
	Root       *x509.Certificate // the pinned server root
	Chain      []*x509.Certificate
	ClientCert tls.Certificate // chain plus the key, ready for the main listener
}

// ClientOptions tune Redeem for tests and tooling.
type ClientOptions struct {
	// Connect overrides the address dialed (the QR's enroll address is still
	// the URL host). Used when a test or compose network maps ports.
	Connect string
	Timeout time.Duration
}

// RedeemError is a non-2xx answer from the enrollment listener.
type RedeemError struct {
	Status int
	Code   string
}

func (e *RedeemError) Error() string {
	return fmt.Sprintf("enrollment refused: %d %s", e.Status, e.Code)
}

// Redeem performs the client side of enrollment for key, in the order the
// iOS client must follow:
//
//  1. Parse and check the QR payload (ParseQR) and reject an expired code.
//  2. Build the CSR: ML-DSA-65 key, empty subject, challengePassword = code.
//  3. Connect to enroll_address with TLS 1.3 + X25519MLKEM768 only and
//     verify the server chain against the root it sends, accepted only if
//     SHA-256(root DER) equals server_ca_sha256 (transport.PinnedEnrollClientConfig).
//  4. POST {code, csr_pem}. Nothing is sent before step 3 succeeds.
//  5. Check the response: server_ca_pem is exactly the pinned root,
//     server_name and api_address match the QR, the leaf holds our public
//     key and the device URI, and is a clientAuth leaf issued by the
//     intermediate in the chain.
//  6. Store key, chain and root; use them for the main listener.
func Redeem(ctx context.Context, q QR, key *mldsa.PrivateKey, o ClientOptions) (*RedeemResult, error) {
	if time.Now().Unix() >= q.ExpiresAt {
		return nil, errors.New("enrollment code expired")
	}
	der, e := BuildCSR(key, q.Code)
	if e != nil {
		return nil, e
	}
	body, _ := json.Marshal(RedeemRequest{Code: q.Code, CSRPEM: EncodeCSR(der)})
	var mu sync.Mutex
	var pinned *x509.Certificate
	cfg := transport.PinnedEnrollClientConfig(q.ServerName, q.ServerCASHA256, func(c *x509.Certificate) { mu.Lock(); pinned = c; mu.Unlock() })
	if o.Timeout == 0 {
		o.Timeout = 20 * time.Second
	}
	d := &net.Dialer{Timeout: o.Timeout}
	tr := &http.Transport{TLSClientConfig: cfg, DisableKeepAlives: true, ForceAttemptHTTP2: false, Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if o.Connect != "" {
				addr = o.Connect
			}
			return d.DialContext(ctx, network, addr)
		}}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Transport: tr, Timeout: o.Timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	hr, e := http.NewRequestWithContext(ctx, "POST", "https://"+q.EnrollAddress+RedeemPath, bytes.NewReader(body))
	if e != nil {
		return nil, e
	}
	hr.Header.Set("Content-Type", "application/json")
	res, e := cl.Do(hr)
	if e != nil {
		return nil, e
	}
	defer res.Body.Close()
	raw, e := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if e != nil {
		return nil, e
	}
	if res.StatusCode != 200 && res.StatusCode != 201 {
		var p struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(raw, &p)
		return nil, &RedeemError{res.StatusCode, p.Code}
	}
	mu.Lock()
	root := pinned
	mu.Unlock()
	if root == nil {
		return nil, errors.New("no pinned root")
	}
	var out RedeemResponse
	d2 := json.NewDecoder(bytes.NewReader(raw))
	d2.DisallowUnknownFields()
	if e = d2.Decode(&out); e != nil {
		return nil, e
	}
	return VerifyRedeemResponse(q, key, root, out, res.StatusCode)
}

// VerifyRedeemResponse is step 5 of Redeem.
func VerifyRedeemResponse(q QR, key *mldsa.PrivateKey, root *x509.Certificate, out RedeemResponse, status int) (*RedeemResult, error) {
	bad := func(s string) (*RedeemResult, error) { return nil, errors.New("redeem response: " + s) }
	rb, rest := pem.Decode([]byte(out.ServerCAPEM))
	if rb == nil || rb.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) != 0 || sha256.Sum256(rb.Bytes) != q.ServerCASHA256 || !bytes.Equal(rb.Bytes, root.Raw) {
		return bad("server_ca_pem is not the pinned root")
	}
	if out.ServerName != q.ServerName || out.APIAddress != q.APIAddress {
		return bad("server_name or api_address differs from the QR payload")
	}
	var chain []*x509.Certificate
	rest = []byte(out.CertificateChainPEM)
	for len(bytes.TrimSpace(rest)) > 0 {
		var b *pem.Block
		b, rest = pem.Decode(rest)
		if b == nil || b.Type != "CERTIFICATE" {
			return bad("certificate_chain_pem")
		}
		c, e := x509.ParseCertificate(b.Bytes)
		if e != nil || !transport.IsMLDSA65(c) {
			return bad("certificate_chain_pem")
		}
		chain = append(chain, c)
	}
	if len(chain) != 2 {
		return bad("chain must be leaf and issuing intermediate")
	}
	leaf, inter := chain[0], chain[1]
	if !key.PublicKey().Equal(leaf.PublicKey) || len(leaf.URIs) != 1 || leaf.URIs[0].String() != out.DeviceURI || !transport.IsDevice(out.DeviceURI) ||
		leaf.IsCA || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageClientAuth || leaf.CheckSignatureFrom(inter) != nil || leaf.NotAfter.Unix() != out.NotAfter {
		return bad("leaf does not match the request")
	}
	kd, e := x509.MarshalPKCS8PrivateKey(key)
	if e != nil {
		return nil, e
	}
	cert, e := tls.X509KeyPair([]byte(out.CertificateChainPEM), pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kd}))
	if e != nil {
		return nil, e
	}
	return &RedeemResult{Response: out, Status: status, Root: root, Chain: chain, ClientCert: cert}, nil
}
