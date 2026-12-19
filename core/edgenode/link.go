package edgenode

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
)

// linkGroups is the one key exchange the link offers: the hybrid
// post-quantum group, so a link that cannot agree it does not connect.
var linkGroups = []tls.CurveID{tls.X25519MLKEM768}

// maxAnswer bounds a link answer read into memory.
const maxAnswer = 1 << 20

// newLinkClient is the generated link client over TLS 1.3 to CoreAddr,
// with SNI and the certificate check for the core's name. Proxies from
// the environment and redirects are never followed: the core is a fixed
// peer. objects is the same link without the minute's limit on a whole
// call, for object bodies, which the inventory sync bounds by progress.
func newLinkClient(s Settings) (link, objects *edgegen.Client, err error) {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, s.CoreAddr)
		},
		TLSClientConfig: &tls.Config{
			ServerName:       s.CoreName,
			RootCAs:          s.CoreCAs,
			MinVersion:       tls.VersionTLS13,
			CurvePreferences: linkGroups,
		},
		ForceAttemptHTTP2:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
	}
	noRedirect := func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	hc := &http.Client{Transport: tr, Timeout: time.Minute, CheckRedirect: noRedirect}
	if link, err = edgegen.NewClient(s.CoreURL+"/edge/v1", edgegen.WithHTTPClient(hc)); err != nil {
		return nil, nil, err
	}
	objects, err = edgegen.NewClient(s.CoreURL+"/edge/v1", edgegen.WithHTTPClient(&http.Client{Transport: tr, CheckRedirect: noRedirect}))
	return link, objects, err
}

// The generated client's typed answers would hold the credential and the
// ticket key as plain strings; the link reads its secret answers itself.

type enrolJSON struct {
	EdgeID     string   `json:"edge_id"`
	ObjectURL  string   `json:"object_url"`
	Credential keyField `json:"credential"`
	TicketKey  keyField `json:"ticket_key"`
}

type credentialJSON struct {
	Credential keyField `json:"credential"`
}

// errRevoked is a credential the core no longer accepts.
var errRevoked = errors.New("edgenode: the core refused the edge's credential: the edge was revoked or enrolled again; give it a new enrolment code and remove edge.json")

// errBadCode is a code the core refused.
var errBadCode = fmt.Errorf("edgenode: %s: the core refused the code (unknown, used or expired); make a new one", envCodeFile)

// readAnswer reads a 200's body into v and clears the bytes read.
func readAnswer(resp *http.Response, v any) error {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	defer clear(b)
	if err != nil {
		return fmt.Errorf("edgenode: reading the core's answer: %w", err)
	}
	if json.Unmarshal(b, v) != nil {
		return errors.New("edgenode: the core's answer is not what the link expects")
	}
	return nil
}

// enrol consumes code and returns the new state.
func enrol(ctx context.Context, c *edgegen.Client, code []byte, version, coreURL string, now time.Time) (state, error) {
	if len(code) != 43 || !base64URL(code) {
		return state{}, fmt.Errorf("edgenode: %s: want the code as the admin was given it (base64url of 32 bytes)", envCodeFile)
	}
	v, _ := json.Marshal(version)
	var body bytes.Buffer
	defer func() { clear(body.Bytes()[:body.Cap()]) }()
	body.Grow(len(v) + 80)
	body.WriteString(`{"code":"`)
	body.Write(code)
	body.WriteString(`","version":`)
	body.Write(v)
	body.WriteString(`}`)
	resp, err := c.EnrolEdgeWithBody(ctx, "application/json", bytes.NewReader(body.Bytes()))
	if err != nil {
		return state{}, fmt.Errorf("edgenode: enrolling: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return state{}, errBadCode
	default:
		return state{}, fmt.Errorf("edgenode: enrolling: the core answered %s", resp.Status)
	}
	var a enrolJSON
	if err := readAnswer(resp, &a); err != nil {
		return state{}, err
	}
	if !uuidShaped(a.EdgeID) || !a.Credential.ok || !a.TicketKey.ok {
		return state{}, errors.New("edgenode: the core's enrolment answer is not what the link expects")
	}
	return state{
		edgeID: a.EdgeID, coreURL: coreURL, objectURL: a.ObjectURL,
		credential: a.Credential.k, ticketKey: a.TicketKey.k, rotatedAt: now.UnixMilli(),
	}, nil
}

func base64URL(b []byte) bool {
	for _, c := range b {
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// uuidShaped checks the edge id's form before it is written anywhere.
func uuidShaped(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
		} else if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return false
		}
	}
	return true
}
