-- Probes now say whether a video stream has B-frames (b_frames), which
-- decides whether MPEG-4 Part 2 video can be copied. Files whose stored
-- probe has MPEG-4 Part 2 video without it are probed again by the next
-- scan; the stored probe serves until then.
UPDATE media_files SET probed_at = NULL
WHERE probe IS NOT NULL AND probed_at IS NOT NULL
  AND EXISTS (
    SELECT 1 FROM json_each(media_files.probe, '$.video') AS v
    WHERE json_extract(v.value, '$.codec') = 'mpeg4'
      AND json_type(v.value, '$.b_frames') IS NULL
  );
