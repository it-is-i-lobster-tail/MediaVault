package objectstore

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	algorithm = "AWS4-HMAC-SHA256"
	service   = "s3"
	// unsignedPayload stands in for the body hash in a presigned URL: the
	// holder chooses the body.
	unsignedPayload = "UNSIGNED-PAYLOAD"
	// emptyHash is SHA-256 of the empty string.
	emptyHash  = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	amzDate    = "20060102T150405Z"
	amzDay     = "20060102"
	maxPresign = 7 * 24 * time.Hour
)

// signer computes AWS Signature Version 4 for S3. It is the whole of the
// protocol this package needs: header signatures for its own requests and
// query signatures for presigned URLs.
type signer struct {
	creds  *credSlot
	region string
}

// credSlot keeps the keys two pointers deep (signer -> credSlot ->
// credentials). fmt walks unexported fields without calling their methods
// and, on its bad-verb path (%s, %x, %d on a pointer), prints what one
// pointer points to; it never follows a second. So a Client, an S3 or a
// signer printed with any verb, by slog or by encoding/json (no exported
// fields) shows at most an address.
type credSlot struct{ c *credentials }

type credentials struct{ accessKey, secretKey string }

func newCreds(accessKey, secretKey string) *credSlot {
	return &credSlot{c: &credentials{accessKey, secretKey}}
}

func (s signer) accessKey() string { return s.creds.c.accessKey }

// signHeaders adds X-Amz-Date, X-Amz-Content-Sha256 and Authorization to
// req. Host, Range, Content-Type, Content-MD5 and every X-Amz-* header are
// signed (the checksum headers included); anything else (User-Agent, Accept-Encoding) may change in transit.
func (s signer) signHeaders(req *http.Request, payloadHash string, now time.Time) {
	now = now.UTC()
	req.Header.Set("X-Amz-Date", now.Format(amzDate))
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	names, canonHeaders := canonicalHeaders(req)
	signed := strings.Join(names, ";")
	creq := strings.Join([]string{
		req.Method,
		canonicalURI(req.URL),
		canonicalQuery(req.URL.Query()),
		canonHeaders,
		signed,
		payloadHash,
	}, "\n")
	scope := s.scope(now)
	sig := s.signature(now, scope, creq)
	req.Header.Set("Authorization", algorithm+" Credential="+s.accessKey()+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

// presign returns u with the query signature added. Only the host is
// signed, so the holder may send any body: the URL authorises one
// operation on one object until it expires.
func (s signer) presign(method string, u *url.URL, expires time.Duration, now time.Time) string {
	now = now.UTC()
	scope := s.scope(now)
	q := u.Query()
	q.Set("X-Amz-Algorithm", algorithm)
	q.Set("X-Amz-Credential", s.accessKey()+"/"+scope)
	q.Set("X-Amz-Date", now.Format(amzDate))
	q.Set("X-Amz-Expires", strconv.FormatInt(int64(expires/time.Second), 10))
	q.Set("X-Amz-SignedHeaders", "host")
	creq := strings.Join([]string{
		method,
		canonicalURI(u),
		canonicalQuery(q),
		"host:" + hostHeader(u) + "\n",
		"host",
		unsignedPayload,
	}, "\n")
	q.Set("X-Amz-Signature", s.signature(now, scope, creq))
	out := *u
	out.RawQuery = canonicalQuery(q)
	return out.String()
}

func (s signer) scope(now time.Time) string {
	return now.Format(amzDay) + "/" + s.region + "/" + service + "/aws4_request"
}

func (s signer) signature(now time.Time, scope, canonicalRequest string) string {
	sum := sha256.Sum256([]byte(canonicalRequest))
	toSign := algorithm + "\n" + now.Format(amzDate) + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	return hex.EncodeToString(hmacSHA256(s.signingKey(now), toSign))
}

// signingKey is derived per call and never kept: it signs a whole day's
// requests.
func (s signer) signingKey(now time.Time) []byte {
	k := hmacSHA256([]byte("AWS4"+s.creds.c.secretKey), now.Format(amzDay))
	k = hmacSHA256(k, s.region)
	k = hmacSHA256(k, service)
	return hmacSHA256(k, "aws4_request")
}

func hashOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

// hostHeader is what Go sends as Host: the port is dropped when it is the
// scheme's default, and the signature must match that.
func hostHeader(u *url.URL) string {
	h := u.Host
	if (u.Scheme == "https" && strings.HasSuffix(h, ":443")) || (u.Scheme == "http" && strings.HasSuffix(h, ":80")) {
		h = h[:strings.LastIndexByte(h, ':')]
	}
	return h
}

func canonicalHeaders(req *http.Request) ([]string, string) {
	vals := map[string]string{"host": hostHeader(req.URL)}
	if req.Host != "" {
		vals["host"] = req.Host
	}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "range" || lk == "content-type" || lk == "content-md5" || strings.HasPrefix(lk, "x-amz-") {
			trimmed := make([]string, len(v))
			for i, s := range v {
				trimmed[i] = strings.Join(strings.Fields(s), " ")
			}
			vals[lk] = strings.Join(trimmed, ",")
		}
	}
	names := make([]string, 0, len(vals))
	for k := range vals {
		names = append(names, k)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		b.WriteString(n)
		b.WriteByte(':')
		b.WriteString(vals[n])
		b.WriteByte('\n')
	}
	return names, b.String()
}

// canonicalURI encodes each path segment once; S3 does not normalise
// paths, so "a//b" and "a/./b" are kept as written.
func canonicalURI(u *url.URL) string {
	p := u.EscapedPath()
	if p == "" {
		return "/"
	}
	dec, err := url.PathUnescape(p)
	if err != nil {
		dec = u.Path
	}
	return uriEncode(dec, false)
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}
	return strings.Join(parts, "&")
}

// uriEncode is SigV4's encoding: RFC 3986 unreserved characters as they
// are, everything else as upper-case %XX of its UTF-8 bytes.
func uriEncode(s string, encodeSlash bool) string {
	const hexd = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '_', c == '.', c == '~':
			b.WriteByte(c)
		case c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(hexd[c>>4])
			b.WriteByte(hexd[c&15])
		}
	}
	return b.String()
}
