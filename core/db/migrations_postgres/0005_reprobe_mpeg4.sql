-- Probe again files whose stored probe has MPEG-4 Part 2 video without
-- b_frames; see migrations/0005_reprobe_mpeg4.sql. A key that is absent
-- (not one that is JSON null) is what SQLite's json_type(...) IS NULL finds.
UPDATE media_files SET probed_at = NULL
WHERE probe IS NOT NULL AND probed_at IS NOT NULL
  AND EXISTS (
    SELECT 1 FROM jsonb_array_elements(CASE WHEN jsonb_typeof(probe::jsonb -> 'video') = 'array'
        THEN probe::jsonb -> 'video' ELSE '[]'::jsonb END) AS v
    WHERE v ->> 'codec' = 'mpeg4'
      AND v -> 'b_frames' IS NULL
  );
