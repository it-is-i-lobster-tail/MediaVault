# 15 Library changes keep identities

**Purpose.** Ordinary library maintenance never breaks what listeners built
on top of the catalog: moved, renamed, retagged, re-encoded and replaced
files keep their logical track ids (docs/music.md, "Identity"); a re-rip
with no shared identity is offered to the operator as unmatched and linked
onto the vanished track; a large removal is held until the offline
`neptone-api approve-removal` with the API stopped.

**Phase.** Serial (restarts and stops the API). **Test.**
`e2e/s15_library_changes_test.go`, library `lab-music` (only this scenario
changes it). About 35 s: the API is restarted after each scan because it
imports every manifest at start.

## Steps

1. Generate five 3 s tones in a run-specific album folder: four FLAC with
   MusicBrainz recording/release ids, one MP3 without.
2. Scan, import; create a playlist with all five and favourite track 1.
3. In one scan: move+rename track 1 into a sub-folder; replace track 2 with a
   re-encoded, retitled file (same recording id, new name); overwrite track
   5 in place with different audio; delete track 3 and add a re-rip with an
   unrelated recording id.
4. Resolve the five ids (`/music/tracks?ids=`); play track 2 with its old
   and new `audio_version`.
5. List `/admin/libraries/lab-music/unmatched`; link as a listener, link an
   available track over another, then link the re-rip onto track 3.
6. Delete the album folder, scan, restart the API.
7. Run `approve-removal` with the API running and with a malformed digest;
   stop the API; run it with the SHA-256 of `exchange/lab-music.json`; start.

## Expected

- Step 4: track 1 keeps id, `audio_version` and favourite (digest match);
  track 2 keeps its id with the new title and a new `audio_version`
  (MusicBrainz match), the old version is `409 media_revision_changed`, the
  new one plays; track 5 keeps its id with a new `audio_version` (path
  match); track 3 is unavailable.
- Step 5: the re-rip is listed with track 3 as best candidate; the listener
  gets 403 `operator_required`, the bad link 409 `link_conflict`; the link
  keeps track 3's id (now available, the re-rip's audio) and every playlist
  entry is available again; audited as `music-link`.
- Step 6: removing 5 of the library's active tracks (≥3 and ≥1/5) is not
  applied: `/admin/scans` shows `manifest_requires_removal_approval` on the
  previous generation and every track stays visible.
- Step 7: against the live API the command fails on the state lock; a
  malformed digest is refused; offline approval lets the next import apply
  the removal: the five tracks are listed by id as unavailable, the playlist
  keeps its five (unavailable) entries, `failure_code` is empty and the
  audit log has `approve-removal` by `offline` for `lab-music:<digest>`.
