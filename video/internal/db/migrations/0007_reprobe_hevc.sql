-- Probes now carry an HEVC stream's profile, tier, level and constraint
-- flags as the stream's configuration states them (hevc), which a copied
-- rendition's CODECS must name exactly. Files whose stored probe has HEVC
-- video without it are probed again by the next scan; the stored probe
-- serves until then.
UPDATE media_files SET probed_at = NULL
WHERE probe IS NOT NULL AND probed_at IS NOT NULL
  AND EXISTS (
    SELECT 1 FROM json_each(media_files.probe, '$.video') AS v
    WHERE json_extract(v.value, '$.codec') = 'hevc'
      AND json_type(v.value, '$.hevc') IS NULL
  );
