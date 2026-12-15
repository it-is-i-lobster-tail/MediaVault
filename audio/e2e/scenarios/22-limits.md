# 22 Limits and back-pressure

**Purpose.** Every documented limit refuses with its problem code (and
`Retry-After` where documented) instead of failing or degrading, and the
service is healthy afterwards (docs/api-conventions.md, docs/transcoding.md,
docs/enrollment.md "Listener limits").

**Phase.** Serial (saturates shared limits). **Test.** `e2e/s22_limits_test.go`.

## Steps

1. Request size: a 17 KiB JSON body, a 2100-byte query on `/v1/albums` and a 4200-byte one on
   `/v1/music/tracks` (which accepts 4096), a 420-byte path.
2. Per-device streams: open four unread streams of the 85 MB WAV tone in
   lab-long; read `active_streams`; open a fifth; stream from a second
   device; close one and retry.
3. Total streams: 16 devices × 4 streams (opened 40 ms apart, under the
   32-new-connections-per-second listener limit), then one more from a 17th
   device.
4. Live transcode slots (`live_streams: 4` in the compose config): four
   `?profile=320&t=…` live streams on four devices, a fifth, an original
   from the same device; close one and retry.
5. Rate limit: one device calls `/v1/me` until refused; another device of
   the same account calls once; wait `Retry-After` and call again.
6. Connection burst: 80 simultaneous handshakes from the host.
7. `active_streams`, `handler_panics`, one more ranged read.

## Expected

- Oversized body `400`/`413` problem, long query and long path
  `400 invalid_request`.
- The fifth stream on a device is `429 stream_limit` while other devices
  stream; closing a stream frees a slot.
- Exactly 64 streams are active and the 65th is `429 stream_limit`; all are
  released after closing.
- Live streams answer `200` with `X-Neptone-Representation-State:
  streaming`; the fifth is `429 transcode_limit` with `Retry-After: 5`;
  originals are still served; closing one frees a slot.
- `429 request_limit` after about 600 requests (590–610) with
  `Retry-After` 1–60; other devices are unaffected; after waiting the device
  works again.
- The burst is shed: some handshakes are refused and
  `connection_refusals` grows by the same amount; nothing crashes.
- Afterwards `active_streams` is 0, `handler_panics` unchanged, streaming
  works.
