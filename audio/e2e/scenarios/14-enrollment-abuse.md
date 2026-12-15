# 14 Enrollment abuse

**Purpose.** The enrollment listener withstands guessing, replay and
flooding, gives uniform refusals, and serves nothing but redeem.

**Phase.** Parallel. **Test.** `e2e/s14_enrollment_abuse_test.go`.
All abusive traffic comes from one-shot containers with random addresses on
the stack network (`h.Steps`), so lockouts never touch the host's source,
which the other scenarios share, or a repeated run's earlier source.

## Steps

1. Source 1: five wrong secrets for a known selector, then the right code;
   an unknown selector; a malformed code; a CSR whose challenge differs; an
   ECDSA, a challenge-less and a garbage CSR; redeem + replay + another key
   on one code; a cancelled code (cancelling twice); an oversized body; an
   unknown member; GET/POST/OPTIONS on other paths.
2. Enrollment states, audit, reusing the locked label, cancelling it.
3. Source 2: 20 refusals, then a valid code; the same code from the host.
4. Source 3: 63 redeem replays within a minute (60/min configured).
5. Source 4: 10 simultaneous connections.
6. A code created at the start, redeemed after its 60 s TTL.

## Expected

- Wrong, locked, unknown, malformed, mismatched, consumed and cancelled
  codes: uniform `403 enrollment_refused`; bad CSRs `400 invalid_csr`;
  oversized or unknown members `400 invalid_request`; redeem `201`, replay
  `200`; every other path or method `404 not_found` (JSON).
- The 5th wrong secret locks the enrollment (`locked`, 5 failures, audit
  `enrollment-locked`); bad CSRs and unknown selectors leave the target's
  failure count at 0; the locked label stays in use until cancelled.
- After 20 refusals the source gets `429 rate_limited` even for a valid
  code, which the host can still redeem.
- At most 60 requests a minute are served from one source, the rest
  `429 rate_limited`; at most 4 concurrent connections complete.
- The expired code is refused and listed as `expired`.
