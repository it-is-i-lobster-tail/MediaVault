package enroll

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/json"
	"net/url"
	"testing"
)

// BadCSRBodies returns redeem bodies for code whose CSR must be refused:
// wrong algorithms, bad signatures, missing or wrong challenge encodings and
// requests that try to choose identity or extensions.
func BadCSRBodies(t testing.TB, code string) map[string]string {
	t.Helper()
	k := mustKey(t, mldsa.MLDSA65())
	spki := spkiOf(t, k.Public())
	challenge := attribute(t, oidChallengePassword, utf8(code))
	body := func(der []byte) string {
		b, _ := json.Marshal(RedeemRequest{Code: code, CSRPEM: EncodeCSR(der)})
		return string(b)
	}
	must := func(der []byte, e error) []byte {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
		return der
	}
	ec, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	k44, k87 := mustKey(t, mldsa.MLDSA44()), mustKey(t, mldsa.MLDSA87())
	u, _ := url.Parse("urn:neptone:operator:evil")
	cn, _ := asn1.Marshal(pkix.Name{CommonName: "urn:neptone:operator:evil"}.ToRDNSequence())
	flipped := must(assembleCSR(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, challenge))
	flipped[len(flipped)-5] ^= 1
	return map[string]string{
		"ecdsa_p384":          body(must(x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, ec))),
		"rsa":                 body(must(x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, rk))),
		"mldsa44":             body(must(assembleCSR(k44, &mldsa.Options{}, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 17}, emptySubject(), spkiOf(t, k44.Public()), challenge))),
		"mldsa87":             body(must(assembleCSR(k87, &mldsa.Options{}, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 19}, emptySubject(), spkiOf(t, k87.Public()), challenge))),
		"bad_self_signature":  body(flipped),
		"foreign_signature":   body(must(assembleCSR(mustKey(t, mldsa.MLDSA65()), &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, challenge))),
		"missing_challenge":   body(must(BuildCSR(k, ""))),
		"smuggled_san_eku_ca": body(must(assembleCSR(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, append(append([]byte{}, challenge...), smuggledExtensions(t)...)))),
		"subject_operator":    body(must(assembleCSR(k, &mldsa.Options{}, oidMLDSA65, cn, spki, challenge))),
		"go_uri_san_no_chal":  body(must(x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{URIs: []*url.URL{u}}, k))),
		"challenge_ia5":       body(must(assembleCSR(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, attribute(t, oidChallengePassword, ia5(code))))),
		"not_pem":             `{"code":"` + code + `","csr_pem":"MIIB"}`,
	}
}
