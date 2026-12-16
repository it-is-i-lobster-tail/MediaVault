# 13 Handshake refusal matrix

**Purpose.** All three listeners enforce their transport profile, and the
main listener separates roots and identities.

**Phase.** Parallel. **Test.** `e2e/s13_handshake_test.go`.

## Steps

1. Mint (systool, under the stack's own roots) certificates with the wrong
   identity form for their root, a bound URI with another key, unbound
   device keys under the issuing intermediate and directly under the
   listener root, and a collector URI; call `/v1/me` with each.
2. `tlstest.RunRefusalSuite` against the main listener with an enrolled
   device, plus refused client credentials: foreign listener, operator and
   issuing roots, a redeemed leaf without its intermediate, P-256, ML-DSA-44
   and ML-DSA-87 leaves and an expired leaf under the real intermediate.
3. The same suite against the enrollment listener (no client certificate).
4. The same suite against the console (browser profile, P-384 chain).
5. Cross-trust: the console's certificate against the API root and the
   API's against the console CA.

## Expected

- Every wrong-identity or unbound certificate is refused at the handshake
  or with `403 device_denied` (observed: wrong root/identity form at the
  handshake, binding failures as 403).
- Each listener accepts only TLS 1.3 with X25519MLKEM768, refuses TLS 1.2,
  classical groups, other hybrids, classical-only trust, unsatisfiable
  signature schemes and classical key shares, and never resumes; the main
  listener refuses missing, classical, wrong-root, wrong-parameter-set,
  chainless and expired client certificates.
- Neither certificate verifies under the other's trust.
