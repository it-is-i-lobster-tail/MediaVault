# 29 Channel caps, corrupt sources and cumulative removal approval

**Purpose.** Generated lab tracks exercise three transcoding and catalog
rules: a lossy target is capped at what the encoder accepts per output
channel; a source that probes but is truncated never produces a complete
live stream or download; and small removals accumulate until an offline
approval is needed (`docs/transcoding.md`, `docs/music.md` "Removals";
`api/neptone.yaml` `TrailerFinal`).

**Phase.** Serial (rescans `lab-long`, restarts and stops the API). **Test.**
`e2e/s29_lab_media_test.go`. Media is generated, so it runs on either
fixture set.

## Steps

1. Remove anything an earlier failed run left under `S29 Artist` (approving
   if held); count lab-long's available tracks (baseline).
2. Generate a 20 s mono pink-noise FLAC, a 60 s stereo FLAC truncated to 40%
   of its bytes, and five 3 s MP3 tones; place them as one album; scan and
   import.
3. Read the mono track's representations; stream its `320` URL live.
4. Stream the truncated track live at `96`; download it at `160`.
5. Remove two tones, scan; remove a third, scan; approve the held manifest
   offline (`approve-removal` with the API stopped).
6. Remove the rest, scan, approve again.

## Expected

- All seven files import; the truncated FLAC reports its header duration
  (about 60 s).
- Mono `320` is `bitrate_kbps` 256, `channels` 1, `note` `capped_256k`, and
  its live stream completes with `X-Neptone-Representation-Final`.
- The truncated live stream starts (`200`) and is aborted: the client sees an
  error and no Final trailer (a refusal before the first byte, `409
  output_verification_failed`, is also allowed); its download ends `failed`
  with `output_verification_failed`.
- Two removals apply without approval; the third (cumulative 3, at least a
  fifth of the peak) is held with `failure_code`
  `manifest_requires_removal_approval` and the track stays available until
  the approval, then becomes unavailable. The final removal is held and
  approved too; lab-long is back to its baseline, and the audit log has the
  offline `approve-removal` entries for lab-long.
