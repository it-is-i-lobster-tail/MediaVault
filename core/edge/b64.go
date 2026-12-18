package edge

import "encoding/base64"

var b64 = base64.RawURLEncoding.Strict()

// decodeB64 is the package's one reader of base64url: tickets, passes and
// ServiceOf's peek at a ticket all go through it. It refuses any byte
// outside the base64url alphabet before decoding, because
// encoding/base64 skips CR and LF even in strict mode (so one value
// would have many spellings, and a string of newlines would decode to
// nothing), and it returns the bytes only when there are between minLen
// and maxLen of them, so no caller indexes a slice of unknown length.
// With strict decoding and no padding, an accepted string is the one
// encoding of its bytes.
func decodeB64(s string, minLen, maxLen int) ([]byte, bool) {
	if len(s) < b64.EncodedLen(minLen) || len(s) > b64.EncodedLen(maxLen) {
		return nil, false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !('A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '_') {
			return nil, false
		}
	}
	b, err := b64.DecodeString(s)
	if err != nil || len(b) < minLen || len(b) > maxLen {
		return nil, false
	}
	return b, true
}
