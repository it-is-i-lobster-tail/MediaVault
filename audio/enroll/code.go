// Package enroll implements device enrollment and certificate lifecycle:
// listener accounts, one-time enrollment codes, redemption on the
// unauthenticated enrollment listener, renewal over mTLS, and the client side
// of redemption used by tooling and tests.
package enroll

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

// Codes are 34 lowercase RFC 4648 base32 characters: an 8-character public
// selector (40 bits, identifies the enrollment for failure counting) and a
// 26-character secret (130 bits from crypto/rand). The whole code is the
// PKCS#9 challengePassword of the redeeming CSR. Only SHA-256 of the code
// is stored.
const (
	selectorLen = 8
	secretLen   = 26
	CodeLen     = selectorLen + secretLen
)

var codePattern = regexp.MustCompile(`^[a-z2-7]{34}$`)
var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewCode returns a fresh code.
func NewCode() (string, error) {
	var b [25]byte // 200 bits; 34 characters use 170 of them
	if _, e := rand.Read(b[:]); e != nil {
		return "", e
	}
	return strings.ToLower(b32.EncodeToString(b[:]))[:CodeLen], nil
}

// NormalizeCode lowercases and validates a code.
func NormalizeCode(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	return s, codePattern.MatchString(s)
}

// Selector is the public part of a valid code.
func Selector(code string) string { return code[:selectorLen] }

// HashCode is the stored form of a code.
func HashCode(code string) string {
	h := sha256.Sum256([]byte("neptone-enrollment-code-v1\x00" + code))
	return hex.EncodeToString(h[:])
}

// codeMatches compares a presented code with a stored hash in constant time.
func codeMatches(code, stored string) bool {
	return subtle.ConstantTimeCompare([]byte(HashCode(code)), []byte(stored)) == 1
}

// QR is the enrollment payload scanned by the phone. Version 1 encodes it as
//
//	neptone://enroll?v=1&n=<server_name>&e=<enroll host:port>&a=<api host:port>&ca=<base64url SHA-256 of server root DER>&c=<code>&x=<unix expiry>
//
// in exactly this order; values contain only [A-Za-z0-9.-_:~] except IPv6
// brackets, which are percent-encoded.
type QR struct {
	ServerName     string   `json:"server_name"`
	EnrollAddress  string   `json:"enroll_address"`
	APIAddress     string   `json:"api_address"`
	ServerCASHA256 [32]byte `json:"-"`
	Code           string   `json:"code"`
	ExpiresAt      int64    `json:"expires_at"`
}

// QRFields is the JSON form of the payload's field set.
type QRFields struct {
	ServerName     string `json:"server_name"`
	EnrollAddress  string `json:"enroll_address"`
	APIAddress     string `json:"api_address"`
	ServerCASHA256 string `json:"server_ca_sha256"` // base64url, no padding
	Code           string `json:"code"`
	ExpiresAt      int64  `json:"expires_at"` // unix seconds
}

// Fields returns the JSON field set.
func (q QR) Fields() QRFields {
	return QRFields{q.ServerName, q.EnrollAddress, q.APIAddress, base64.RawURLEncoding.EncodeToString(q.ServerCASHA256[:]), q.Code, q.ExpiresAt}
}

func esc(s string) string {
	var b strings.Builder
	for _, r := range []byte(s) {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.IndexByte(".-_:~", r) >= 0 {
			b.WriteByte(r)
		} else {
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{r})))
		}
	}
	return b.String()
}

// String encodes the version 1 payload.
func (q QR) String() string {
	return "neptone://enroll?v=1&n=" + esc(q.ServerName) + "&e=" + esc(q.EnrollAddress) + "&a=" + esc(q.APIAddress) +
		"&ca=" + base64.RawURLEncoding.EncodeToString(q.ServerCASHA256[:]) + "&c=" + q.Code + "&x=" + strconv.FormatInt(q.ExpiresAt, 10)
}

var dnsName = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?(\.[a-zA-Z0-9]([a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?)*$`)

// qrKeys is the payload's exact key order.
var qrKeys = [...]string{"v", "n", "e", "a", "ca", "c", "x"}

// ParseQR strictly decodes a version 1 payload: the exact prefix, exactly the
// seven keys in the documented order, and every value in canonical form (the
// encoding String produces: no percent-encoding of characters that may
// appear literally, upper-case hex otherwise). The raw query is parsed
// directly, never through a map.
func ParseQR(s string) (QR, error) {
	var q QR
	bad := errors.New("invalid enrollment payload")
	const prefix = "neptone://enroll?"
	if len(s) > 1024 || !strings.HasPrefix(s, prefix) || strings.ContainsAny(s, "#+ ") {
		return q, bad
	}
	parts := strings.Split(s[len(prefix):], "&")
	if len(parts) != len(qrKeys) {
		return q, bad
	}
	val := map[string]string{}
	for i, part := range parts {
		k, raw, ok := strings.Cut(part, "=")
		if !ok || k != qrKeys[i] {
			return q, bad
		}
		v, e := url.QueryUnescape(raw)
		if e != nil || esc(v) != raw {
			return q, bad
		}
		val[k] = v
	}
	if val["v"] != "1" {
		return q, errors.New("unsupported enrollment payload version")
	}
	q.ServerName, q.EnrollAddress, q.APIAddress = val["n"], val["e"], val["a"]
	if len(q.ServerName) > 253 || !dnsName.MatchString(q.ServerName) || !core.ValidAddress(q.EnrollAddress) || !core.ValidAddress(q.APIAddress) {
		return q, bad
	}
	ca, e := base64.RawURLEncoding.DecodeString(val["ca"])
	if e != nil || len(ca) != 32 || base64.RawURLEncoding.EncodeToString(ca) != val["ca"] {
		return q, bad
	}
	copy(q.ServerCASHA256[:], ca)
	var ok bool
	if q.Code, ok = NormalizeCode(val["c"]); !ok || q.Code != val["c"] {
		return q, bad
	}
	if q.ExpiresAt, e = strconv.ParseInt(val["x"], 10, 64); e != nil || q.ExpiresAt <= 0 || strconv.FormatInt(q.ExpiresAt, 10) != val["x"] {
		return q, bad
	}
	return q, nil
}
