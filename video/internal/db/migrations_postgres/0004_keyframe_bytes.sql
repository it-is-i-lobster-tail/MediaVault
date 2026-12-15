-- Bytes of each keyframe interval of the indexed video stream; see
-- migrations/0004_keyframe_bytes.sql.
ALTER TABLE media_keyframes ADD COLUMN gop_bytes BYTEA;
