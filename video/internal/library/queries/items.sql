-- name: GetItemDetailFields :one
SELECT overview, tagline, ended, external_ids FROM items WHERE id = ?;

-- name: GetItemRefs :one
SELECT p.id AS parent_id, p.title AS parent_title, p.kind AS parent_kind,
       s.id AS series_id, s.title AS series_title
FROM items i
LEFT JOIN items p ON p.id = i.parent_id
LEFT JOIN items s ON s.id = i.series_id
WHERE i.id = ?;

-- name: ListItemGenres :many
SELECT g.id, g.name FROM item_genres ig JOIN genres g ON g.id = ig.genre_id
WHERE ig.item_id = ? ORDER BY g.name;

-- name: ListItemStudios :many
SELECT st.id, st.name FROM item_studios ist JOIN studios st ON st.id = ist.studio_id
WHERE ist.item_id = ? ORDER BY st.name;

-- name: ListItemCredits :many
SELECT p.id, p.name, ip.role, ip.character, ip.position,
       a.id AS photo_id, a.etag AS photo_etag, a.width AS photo_width, a.height AS photo_height
FROM item_people ip
JOIN people p ON p.id = ip.person_id
LEFT JOIN artwork a ON a.person_id = p.id
WHERE ip.item_id = ?
ORDER BY CASE ip.role WHEN 'creator' THEN 0 WHEN 'director' THEN 1 WHEN 'writer' THEN 2
                      WHEN 'actor' THEN 3 WHEN 'guest' THEN 4 ELSE 5 END,
         ip.position, p.sort_name;

-- name: ListItemMediaFiles :many
SELECT id, version_name, part_index, container, duration_ms, bit_rate, size, probe, probe_error, missing_since
FROM media_files WHERE item_id = ? ORDER BY version_name, part_index, rel_path;

-- name: ListItemSubtitles :many
SELECT s.id, s.media_file_id, s.format, s.language, s.title, s.forced, s.sdh, s.is_default
FROM subtitles s JOIN media_files m ON m.id = s.media_file_id
WHERE m.item_id = ? ORDER BY s.is_default DESC, s.language IS NOT NULL, s.language, s.rel_path; -- tracks without a language first, in both databases

-- name: GetEpisodeNeighbours :one
WITH eps AS (
    SELECT id,
           LAG(id) OVER w AS prev_id,
           LEAD(id) OVER w AS next_id
    FROM items
    WHERE series_id = sqlc.arg(series_id) AND kind = 'episode'
    WINDOW w AS (ORDER BY COALESCE(season_number, 0), COALESCE(index_number, 0), sort_title, id)
)
SELECT CAST(COALESCE(prev_id, '') AS TEXT) AS prev_id, CAST(COALESCE(next_id, '') AS TEXT) AS next_id
FROM eps WHERE id = sqlc.arg(id);

-- name: GetMediaFileLocation :one
SELECT m.id, m.library_id, COALESCE(m.item_id, '') AS item_id, f.root, f.path, m.rel_path, m.size, m.mtime,
       COALESCE(m.container, '') AS container
FROM media_files m JOIN library_folders f ON f.id = m.folder_id
WHERE m.id = sqlc.arg(id) AND m.missing_since IS NULL
  AND (CAST(sqlc.arg(all_libraries) AS INTEGER) = 1
    OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = sqlc.arg(user_id) AND a.library_id = m.library_id));

-- name: GetSubtitleLocation :one
SELECT s.id, m.library_id, COALESCE(m.item_id, '') AS item_id, f.root, f.path, s.rel_path, s.format
FROM subtitles s
JOIN media_files m ON m.id = s.media_file_id
JOIN library_folders f ON f.id = m.folder_id
WHERE s.id = sqlc.arg(id)
  AND (CAST(sqlc.arg(all_libraries) AS INTEGER) = 1
    OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = sqlc.arg(user_id) AND a.library_id = m.library_id));

-- name: GetArtwork :one
-- An item's artwork is visible with its library; a person's photo only when
-- the person is credited on at least one item in a visible library.
SELECT a.id, a.item_id, a.person_id, a.kind, a.source, a.etag, a.width, a.height, a.updated_at
FROM artwork a
WHERE a.id = sqlc.arg(id)
  AND (CAST(sqlc.arg(all_libraries) AS INTEGER) = 1
    OR EXISTS (SELECT 1 FROM items i JOIN user_library_access ua ON ua.library_id = i.library_id
               WHERE i.id = a.item_id AND ua.user_id = sqlc.arg(user_id))
    OR EXISTS (SELECT 1 FROM item_people ip
               JOIN items i ON i.id = ip.item_id
               JOIN user_library_access ua ON ua.library_id = i.library_id
               WHERE ip.person_id = a.person_id AND ua.user_id = sqlc.arg(user_id)));
