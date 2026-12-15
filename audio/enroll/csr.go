package enroll

import (
	"bytes"
	"crypto"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
)

// MaxCSRPEM bounds the csr_pem member. An ML-DSA-65 CSR is about 7.3 KiB of PEM.
const MaxCSRPEM = 12 << 10

var (
	oidChallengePassword = asn1.ObjectIdentifier{1, 2, 840, 113549, 1, 9, 7}
	oidMLDSA65           = asn1.ObjectIdentifier{2, 16, 840, 1, 101, 3, 4, 3, 18}
)

// ErrCSR is returned for any CSR that is not exactly what enrollment accepts.
var ErrCSR = errors.New("invalid CSR")

// Request is a validated CSR: an ML-DSA-65 public key proven by a
// self-signature, and the challengePassword if present. Nothing else in a
// CSR is ever used: identity, role, account, validity and extensions come
// only from the server-side record.
type Request struct {
	PublicKey   *mldsa.PublicKey
	SPKI        []byte
	Fingerprint string // hex SHA-256 of the SPKI, the binding key
	Challenge   string
}

// BuildCSR creates a PKCS#10 request signed by key with an empty subject and,
// when challenge is non-empty, exactly one attribute: challengePassword as a
// UTF8String. Renewal requests carry no attributes.
func BuildCSR(key *mldsa.PrivateKey, challenge string) ([]byte, error) {
	spki, e := x509.MarshalPKIXPublicKey(key.Public())
	if e != nil {
		return nil, e
	}
	var attrs []byte
	if challenge != "" {
		val, e := asn1.MarshalWithParams(challenge, "utf8")
		if e != nil {
			return nil, e
		}
		set, e := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSet, IsCompound: true, Bytes: val})
		if e != nil {
			return nil, e
		}
		oid, e := asn1.Marshal(oidChallengePassword)
		if e != nil {
			return nil, e
		}
		if attrs, e = asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: append(oid, set...)}); e != nil {
			return nil, e
		}
	}
	return signCSR(key, spki, attrs)
}

// signCSR assembles and signs a request with an empty subject.
func signCSR(key *mldsa.PrivateKey, spki, attrs []byte) ([]byte, error) {
	subject, _ := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true})
	return assembleCSR(key, &mldsa.Options{}, oidMLDSA65, subject, spki, attrs)
}

// assembleCSR builds and signs a PKCS#10 request from raw parts. Tests use it
// to construct malformed and smuggling requests.
func assembleCSR(signer crypto.Signer, opts crypto.SignerOpts, alg asn1.ObjectIdentifier, subject, spki, attrs []byte) ([]byte, error) {
	version, _ := asn1.Marshal(0)
	attrField, e := asn1.Marshal(asn1.RawValue{Class: asn1.ClassContextSpecific, Tag: 0, IsCompound: true, Bytes: attrs})
	if e != nil {
		return nil, e
	}
	body := append(append(append(version, subject...), spki...), attrField...)
	tbs, e := asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: body})
	if e != nil {
		return nil, e
	}
	sig, e := signer.Sign(rand.Reader, tbs, opts)
	if e != nil {
		return nil, e
	}
	algID, _ := asn1.Marshal(struct{ Algorithm asn1.ObjectIdentifier }{alg})
	bits, _ := asn1.Marshal(asn1.BitString{Bytes: sig, BitLength: len(sig) * 8})
	return asn1.Marshal(asn1.RawValue{Class: asn1.ClassUniversal, Tag: asn1.TagSequence, IsCompound: true, Bytes: append(append(tbs, algID...), bits...)})
}

// EncodeCSR returns PEM for a DER request.
func EncodeCSR(der []byte) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: der}))
}

// ParseCSR validates a PEM request. requireChallenge selects enrollment
// (exactly one challengePassword attribute) or renewal (no attributes).
func ParseCSR(pemText string, requireChallenge bool) (*Request, error) {
	if len(pemText) == 0 || len(pemText) > MaxCSRPEM {
		return nil, ErrCSR
	}
	raw := bytes.TrimSpace([]byte(pemText))
	block, rest := pem.Decode(raw)
	if block == nil || block.Type != "CERTIFICATE REQUEST" || len(block.Headers) != 0 || len(bytes.TrimSpace(rest)) != 0 || !bytes.HasPrefix(raw, []byte("-----BEGIN CERTIFICATE REQUEST-----")) {
		return nil, ErrCSR
	}
	return ParseCSRDER(block.Bytes, requireChallenge)
}

// ParseCSRDER validates a DER request; see ParseCSR.
func ParseCSRDER(der []byte, requireChallenge bool) (*Request, error) {
	req, e := x509.ParseCertificateRequest(der)
	if e != nil || req.Version != 0 || req.SignatureAlgorithm != x509.MLDSA65 {
		return nil, ErrCSR
	}
	pub, ok := req.PublicKey.(*mldsa.PublicKey)
	if !ok || pub.Parameters() != mldsa.MLDSA65() {
		return nil, ErrCSR
	}
	if req.CheckSignature() != nil {
		return nil, ErrCSR
	}
	// Re-parse the signed body ourselves: Go's parser silently drops
	// attributes it does not understand, and enrollment must see all of them.
	challenge, e := parseInfo(req.RawTBSCertificateRequest, req.RawSubjectPublicKeyInfo)
	if e != nil || (challenge == "") == requireChallenge {
		return nil, ErrCSR
	}
	if len(req.Extensions) != 0 || len(req.DNSNames)+len(req.URIs)+len(req.EmailAddresses)+len(req.IPAddresses) != 0 {
		return nil, ErrCSR
	}
	sum := sha256.Sum256(req.RawSubjectPublicKeyInfo)
	return &Request{PublicKey: pub, SPKI: req.RawSubjectPublicKeyInfo, Fingerprint: hex.EncodeToString(sum[:]), Challenge: challenge}, nil
}

func next(b []byte) (asn1.RawValue, []byte, error) {
	var v asn1.RawValue
	rest, e := asn1.Unmarshal(b, &v)
	return v, rest, e
}

// parseInfo checks CertificationRequestInfo: version 0, an EMPTY subject, the
// SPKI, and attributes that are either empty or exactly one single-valued
// challengePassword (UTF8String or PrintableString). It returns the challenge.
func parseInfo(tbs, spki []byte) (string, error) {
	seq, rest, e := next(tbs)
	if e != nil || len(rest) != 0 || seq.Class != asn1.ClassUniversal || seq.Tag != asn1.TagSequence || !seq.IsCompound {
		return "", ErrCSR
	}
	b := seq.Bytes
	var v asn1.RawValue
	if v, b, e = next(b); e != nil || v.Class != asn1.ClassUniversal || v.Tag != asn1.TagInteger || !bytes.Equal(v.Bytes, []byte{0}) {
		return "", ErrCSR
	}
	if v, b, e = next(b); e != nil || v.Class != asn1.ClassUniversal || v.Tag != asn1.TagSequence || len(v.Bytes) != 0 {
		return "", ErrCSR // a subject is identity the CSR must not carry
	}
	if v, b, e = next(b); e != nil || !bytes.Equal(v.FullBytes, spki) {
		return "", ErrCSR
	}
	if v, b, e = next(b); e != nil || len(b) != 0 || v.Class != asn1.ClassContextSpecific || v.Tag != 0 || !v.IsCompound {
		return "", ErrCSR
	}
	attrs := v.Bytes
	if len(attrs) == 0 {
		return "", nil
	}
	attr, rest, e := next(attrs)
	if e != nil || len(rest) != 0 || attr.Tag != asn1.TagSequence || attr.Class != asn1.ClassUniversal {
		return "", ErrCSR // more than one attribute, e.g. an extensionRequest
	}
	var oid asn1.ObjectIdentifier
	vals, e := asn1.Unmarshal(attr.Bytes, &oid)
	if e != nil || !oid.Equal(oidChallengePassword) {
		return "", ErrCSR
	}
	set, rest, e := next(vals)
	if e != nil || len(rest) != 0 || set.Class != asn1.ClassUniversal || set.Tag != asn1.TagSet {
		return "", ErrCSR
	}
	val, rest, e := next(set.Bytes)
	if e != nil || len(rest) != 0 || val.Class != asn1.ClassUniversal || (val.Tag != asn1.TagUTF8String && val.Tag != asn1.TagPrintableString) || len(val.Bytes) == 0 || len(val.Bytes) > 128 {
		return "", ErrCSR
	}
	return string(val.Bytes), nil
}
