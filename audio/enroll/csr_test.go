package enroll

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"net/url"
	"strings"
	"testing"
)

func mustKey(t testing.TB, p mldsa.Parameters) *mldsa.PrivateKey {
	t.Helper()
	k, e := mldsa.GenerateKey(p)
	if e != nil {
		t.Fatal(e)
	}
	return k
}

func spkiOf(t testing.TB, pub crypto.PublicKey) []byte {
	t.Helper()
	b, e := x509.MarshalPKIXPublicKey(pub)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

func emptySubject() []byte {
	b, _ := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true})
	return b
}

// attribute encodes one PKCS#10 attribute with the given values.
func attribute(t testing.TB, oid asn1.ObjectIdentifier, values ...[]byte) []byte {
	t.Helper()
	o, _ := asn1.Marshal(oid)
	var vals []byte
	for _, v := range values {
		vals = append(vals, v...)
	}
	set, _ := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: vals})
	a, e := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: append(o, set...)})
	if e != nil {
		t.Fatal(e)
	}
	return a
}

func utf8(s string) []byte      { b, _ := asn1.MarshalWithParams(s, "utf8"); return b }
func printable(s string) []byte { b, _ := asn1.MarshalWithParams(s, "printable"); return b }
func ia5(s string) []byte       { b, _ := asn1.MarshalWithParams(s, "ia5"); return b }

// smuggledExtensions is an extensionRequest asking for an operator URI SAN,
// the serverAuth EKU and CA:true.
func smuggledExtensions(t testing.TB) []byte {
	t.Helper()
	u, _ := url.Parse("urn:neptone:operator:evil")
	tmpl := &x509.CertificateRequest{URIs: []*url.URL{u}, ExtraExtensions: []pkix.Extension{
		{Id: asn1.ObjectIdentifier{2, 5, 29, 37}, Value: mustMarshal(t, []asn1.ObjectIdentifier{{1, 3, 6, 1, 5, 5, 7, 3, 1}})},
		{Id: asn1.ObjectIdentifier{2, 5, 29, 19}, Critical: true, Value: mustMarshal(t, struct{ IsCA bool }{true})},
	}}
	k := mustKey(t, mldsa.MLDSA65())
	der, e := x509.CreateCertificateRequest(rand.Reader, tmpl, k)
	if e != nil {
		t.Fatal(e)
	}
	req, e := x509.ParseCertificateRequest(der)
	if e != nil || len(req.Extensions) != 3 {
		t.Fatalf("smuggling fixture: %v %d", e, len(req.Extensions))
	}
	// Re-encode the parsed extensions as an extensionRequest attribute.
	exts := mustMarshal(t, req.Extensions)
	return attribute(t, asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 14}, exts)
}

func mustMarshal(t testing.TB, v any) []byte {
	t.Helper()
	b, e := asn1.Marshal(v)
	if e != nil {
		t.Fatal(e)
	}
	return b
}

const testCode = "abcdefgh234567abcdefgh234567abcdef"

func TestBuildAndParseCSR(t *testing.T) {
	k := mustKey(t, mldsa.MLDSA65())
	der, e := BuildCSR(k, testCode)
	if e != nil {
		t.Fatal(e)
	}
	r, e := ParseCSR(EncodeCSR(der), true)
	if e != nil || r.Challenge != testCode || !r.PublicKey.Equal(k.Public()) || len(r.Fingerprint) != 64 {
		t.Fatalf("parse: %v %+v", e, r)
	}
	if _, e = ParseCSR(EncodeCSR(der), false); e == nil {
		t.Fatal("challenge accepted for renewal")
	}
	plain, e := BuildCSR(k, "")
	if e != nil {
		t.Fatal(e)
	}
	if r, e = ParseCSR(EncodeCSR(plain), false); e != nil || r.Challenge != "" {
		t.Fatalf("renewal CSR: %v", e)
	}
	if _, e = ParseCSR(EncodeCSR(plain), true); e == nil {
		t.Fatal("missing challenge accepted for enrollment")
	}
	// Go's own verifier accepts what we build.
	req, e := x509.ParseCertificateRequest(der)
	if e != nil || req.CheckSignature() != nil {
		t.Fatalf("x509 rejects BuildCSR output: %v", e)
	}
}

func TestParseCSRRejections(t *testing.T) {
	k := mustKey(t, mldsa.MLDSA65())
	spki := spkiOf(t, k.Public())
	challenge := attribute(t, oidChallengePassword, utf8(testCode))
	build := func(signer crypto.Signer, opts crypto.SignerOpts, alg asn1.ObjectIdentifier, subject, spki, attrs []byte) string {
		der, e := assembleCSR(signer, opts, alg, subject, spki, attrs)
		if e != nil {
			t.Fatal(e)
		}
		return EncodeCSR(der)
	}
	valid := build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, challenge)
	if _, e := ParseCSR(valid, true); e != nil {
		t.Fatalf("control: %v", e)
	}
	ec, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecDER, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, ec)
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	rsaDER, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, rk)
	k44, k87 := mustKey(t, mldsa.MLDSA44()), mustKey(t, mldsa.MLDSA87())
	other := mustKey(t, mldsa.MLDSA65())
	cn, _ := asn1.Marshal(pkix.Name{CommonName: "urn:neptone:operator:evil"}.ToRDNSequence())
	flipped := func() string {
		der, _ := assembleCSR(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, challenge)
		der[len(der)-10] ^= 0x40
		return EncodeCSR(der)
	}()
	for name, pemText := range map[string]string{
		"ecdsa":                          EncodeCSR(ecDER),
		"rsa":                            EncodeCSR(rsaDER),
		"mldsa44 with challenge":         build(k44, &mldsa.Options{}, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 17}, emptySubject(), spkiOf(t, k44.Public()), challenge),
		"mldsa87 with challenge":         build(k87, &mldsa.Options{}, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 19}, emptySubject(), spkiOf(t, k87.Public()), challenge),
		"mldsa65 key, mldsa87 algorithm": build(k, &mldsa.Options{}, asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 19}, emptySubject(), spki, challenge),
		"bad self-signature":             flipped,
		"signed by another key":          build(other, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, challenge),
		"signature with context":         build(k, &mldsa.Options{Context: "neptone"}, oidMLDSA65, emptySubject(), spki, challenge),
		"missing challenge":              build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, nil),
		"challenge as IA5String":         build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, attribute(t, oidChallengePassword, ia5(testCode))),
		"two challenge values":           build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, attribute(t, oidChallengePassword, utf8(testCode), utf8(testCode))),
		"two challenge attributes":       build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, append(append([]byte{}, challenge...), challenge...)),
		"empty challenge":                build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, attribute(t, oidChallengePassword, utf8(""))),
		"extension smuggling":            build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, append(append([]byte{}, challenge...), smuggledExtensions(t)...)),
		"extension request only":         build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, smuggledExtensions(t)),
		"unknown attribute":              build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, attribute(t, asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 2}, utf8("x"))),
		"subject naming an operator":     build(k, &mldsa.Options{}, oidMLDSA65, cn, spki, challenge),
		"trailing junk":                  valid + "junk",
		"two PEM blocks":                 valid + valid,
		"wrong PEM type":                 strings.ReplaceAll(valid, "CERTIFICATE REQUEST", "CERTIFICATE"),
		"PEM headers":                    strings.Replace(valid, "-----\n", "-----\nProc-Type: 4,ENCRYPTED\n\n", 1),
		"leading text":                   "hello\n" + valid,
		"empty":                          "",
		"oversized":                      strings.Repeat("A", MaxCSRPEM+1),
		"not PEM":                        "csr",
	} {
		t.Run(name, func(t *testing.T) {
			if r, e := ParseCSR(pemText, true); e == nil {
				t.Fatalf("accepted: %+v", r)
			}
		})
	}
	// Go-built CSRs carrying SANs or extensions are refused for renewal too.
	u, _ := url.Parse("urn:neptone:device:x")
	sanDER, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{URIs: []*url.URL{u}}, k)
	cnDER, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{Subject: pkix.Name{CommonName: "x"}}, k)
	for name, der := range map[string][]byte{"uri SAN": sanDER, "subject CN": cnDER} {
		if _, e := ParseCSR(EncodeCSR(der), false); e == nil {
			t.Fatalf("renewal accepted %s", name)
		}
	}
	plainDER, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k)
	if _, e := ParseCSR(EncodeCSR(plainDER), false); e != nil {
		t.Fatalf("plain Go CSR refused for renewal: %v", e)
	}
	if _, e := ParseCSR(build(k, &mldsa.Options{}, oidMLDSA65, emptySubject(), spki, attribute(t, oidChallengePassword, printable(testCode))), true); e != nil {
		t.Fatalf("PrintableString challenge refused: %v", e)
	}
}

func FuzzParseCSR(f *testing.F) {
	k := mustKey(f, mldsa.MLDSA65())
	der, _ := BuildCSR(k, testCode)
	f.Add(EncodeCSR(der), true)
	plain, _ := BuildCSR(k, "")
	f.Add(EncodeCSR(plain), false)
	f.Add("-----BEGIN CERTIFICATE REQUEST-----\nMAA=\n-----END CERTIFICATE REQUEST-----\n", true)
	f.Fuzz(func(t *testing.T, s string, challenge bool) {
		r, e := ParseCSR(s, challenge)
		if e != nil {
			return
		}
		if r.PublicKey.Parameters() != mldsa.MLDSA65() || (r.Challenge != "") != challenge || len(r.Fingerprint) != 64 {
			t.Fatalf("accepted inconsistent request %+v", r)
		}
	})
}

func FuzzParseCSRDER(f *testing.F) {
	k := mustKey(f, mldsa.MLDSA65())
	der, _ := BuildCSR(k, testCode)
	f.Add(der)
	f.Fuzz(func(t *testing.T, b []byte) {
		if r, e := ParseCSRDER(b, true); e == nil && (r.Challenge == "" || r.PublicKey == nil) {
			t.Fatal("inconsistent accept")
		}
	})
}
