# 10 Device revocation

**Purpose.** Revoking one device ends its access immediately, including on
connections it already has open and streams in flight; its downloads are
deleted; the account's other devices carry on.

**Phase.** Parallel. **Test.** `e2e/s10_revocation_test.go`. Any fixture
set: the downloaded track is the `music-main` track with the
most audio (duration x bitrate), the album its album. The in-flight stream uses the large lab-long WAV so it cannot fit in the usual socket buffers.

## Steps

1. Account with two devices (phone, tablet). The phone downloads an album
   (`original`) and a book (`24`, transcoded); the tablet downloads a track.
2. The phone streams a track; the operator revokes the phone mid-stream.
3. The phone retries on its open connection (me, audio, download file,
   new download) and on a new connection (me, renewal).
4. Operator download list, `download_files_revoked`; the tablet's me,
   download, audio and `device=all` list.
5. Operator device list and audit; redeeming the phone's code again with the
   phone's key; enrolling the same label again.

## Expected

- Every phone request after the revocation is `403 device_denied`, on old
  and new connections, renewal included.
- No download of the phone remains (operator view), the counter
  `download_files_revoked` increases, the tablet's download, streaming and
  listings work and do not show the phone's downloads.
- The device is inactive and a `revoke` audit entry names it; the redeem
  replay is `403 enrollment_refused`; the label can be enrolled again and
  gets a new device id.
- Both fixture sets must deliver at least the first KiB, cut the stream short,
  finish draining within ten seconds of acknowledgement and deny a fresh range.
