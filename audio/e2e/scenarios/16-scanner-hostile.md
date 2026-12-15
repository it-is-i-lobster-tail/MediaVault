# 16 Scanner hostile inputs

**Purpose.** Whatever lands in a library folder, the networkless indexer
contains it: bad files become per-file errors in the manifest, symlinks
never lead outside the root, odd but valid names are imported, nothing is
logged with media paths, and the rest of the library (and every other
library) keeps scanning.

**Phase.** Parallel (indexer runs serialized by `ScanMu`).
**Test.** `e2e/s16_scanner_hostile_test.go`, library `lab-hostile` (book root
`/media/lab-hostile/books`, music root `/media/lab-hostile/music`). About a
minute plus one API import tick.

## Steps

1. Generate six distinct untagged tones and a small JPEG (toolbox ffmpeg).
2. Add to the music root: a zero-byte `.flac`, random bytes `.mp3`, a JPEG
   named `.m4a`, an MP3 named `.flac`, text named `.ogg`, a `.wma`, an
   unreadable (mode 0) `.mp3`; symlinks to `/etc/passwd`, to a file of the
   book root, to `/`, to `.` (a loop), to a missing file and to a host path
   of another library; valid files named with an NFD accent and emoji, a
   right-to-left override, and a 200-byte name. Add a zero-byte `.mp3` and a
   random `.m4b` as a book in the book root.
3. Run the indexer; wait for the API to accept both roots.
4. List lab-hostile tracks and books as a granted listener; play the valid
   odd-name tracks; search for `passwd`.
5. Add `17 Act 1: Overture \ Part 2.mp3` (a valid file whose name has `:`
   and `\`) and scan.
6. Add `Locked/01 hidden.mp3` and scan; then make `Locked/` unreadable
   (mode 0) and scan again; then make it readable again.
7. Remove the hostile files and scan again.

## Expected

- Step 3: no root fails; the music root reports at least 7 file errors and
  the book root 2, in the indexer summary and `GET /v1/admin/scans`
  (`failure_code` empty); the indexer log names no media path.
- Step 4: the three odd-name tracks are listed and range-playable; no track
  or book comes from a bad file or a symlink; no file content leaks.
- Step 5: the root scans; the colon track is imported and range-playable;
  `file_error_codes` counts one `special_file` per symlink and no
  `invalid_path`.
- Step 6: the hidden track is imported; with the folder unreadable the root
  still scans, `file_error_codes.unreadable_directory` is 1, `failure_code`
  is empty, and the hidden track stays listed and available (an unreadable
  folder never reads as a removal).
- Step 7: the music root scans clean (0 file errors).

## Not covered

FIFOs and device nodes in a library (a blocking open could stall the
indexer, which would hold the shared scan lock); they are skipped by the
regular-file check in the walk.
