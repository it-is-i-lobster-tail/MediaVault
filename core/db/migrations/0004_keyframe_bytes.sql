-- Bytes of each keyframe interval of the indexed video stream, encoded like
-- times (unsigned varints, not delta-coded); NULL for an index stored
-- before it was recorded. The variant's BANDWIDTH is measured from it.
ALTER TABLE media_keyframes ADD COLUMN gop_bytes BLOB;
