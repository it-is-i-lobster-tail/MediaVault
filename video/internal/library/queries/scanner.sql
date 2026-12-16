-- name: ListKnownFiles :many
SELECT id, rel_path, file_key, size, mtime, item_id, probed_at, missing_since, probe_error, probe_error_code
FROM media_files WHERE folder_id = ? ORDER BY rel_path;

-- name: GetFolder :one
SELECT id, library_id, root, path FROM library_folders WHERE id = ?;

-- name: UpsertMediaFile :one
INSERT INTO media_files (id, library_id, folder_id, rel_path, file_key, size, mtime, added_at)
VALUES (sqlc.arg(id), sqlc.arg(library_id), sqlc.arg(folder_id), sqlc.arg(rel_path), sqlc.arg(file_key),
        sqlc.arg(size), sqlc.arg(mtime), sqlc.arg(now))
ON CONFLICT (folder_id, rel_path) DO UPDATE SET
    file_key      = excluded.file_key,
    probed_at     = CASE WHEN media_files.size = excluded.size AND media_files.mtime = excluded.mtime
                         THEN media_files.probed_at END,
    size          = excluded.size,
    mtime         = excluded.mtime,
    missing_since = NULL
RETURNING id;

-- name: MoveMediaFile :execrows
UPDATE media_files SET folder_id = sqlc.arg(folder_id), rel_path = sqlc.arg(rel_path), missing_since = NULL
WHERE id = sqlc.arg(id);

-- name: SetProbeResult :execrows
UPDATE media_files SET container = sqlc.arg(container), duration_ms = sqlc.arg(duration_ms),
    bit_rate = sqlc.arg(bit_rate), probe = sqlc.arg(probe), probe_error = NULL, probe_error_code = NULL,
    probed_at = sqlc.arg(now)
WHERE id = sqlc.arg(id);

-- name: SetProbeError :execrows
UPDATE media_files SET probe_error = sqlc.arg(probe_error), probe_error_code = sqlc.arg(probe_error_code),
    probed_at = sqlc.arg(now)
WHERE id = sqlc.arg(id);

-- name: MarkFilesMissing :execrows
UPDATE media_files SET missing_since = sqlc.arg(now)
WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids))) AND missing_since IS NULL;

-- name: DeleteFilesMissingBefore :execrows
DELETE FROM media_files
WHERE library_id = sqlc.arg(library_id) AND missing_since IS NOT NULL AND missing_since < sqlc.arg(before);

-- name: DeleteMediaFilesByIDs :execrows
DELETE FROM media_files WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids)));

-- name: AttachMediaFile :execrows
-- Touches the row only when the attachment changes.
UPDATE media_files SET item_id = sqlc.arg(item_id), version_name = sqlc.arg(version_name), part_index = sqlc.arg(part_index)
WHERE id = sqlc.arg(id)
  AND (COALESCE(item_id, '') <> COALESCE(sqlc.arg(item_id), '') OR version_name <> sqlc.arg(version_name) OR part_index <> sqlc.arg(part_index));

-- name: GetMediaFileByPath :one
SELECT id, file_key, size, mtime, missing_since FROM media_files WHERE folder_id = ? AND rel_path = ?;

-- name: GetItemByScanKey :one
SELECT id, parent_id, series_id, title, sort_title, original_title, overview, tagline, year, premiered, ended,
       official_rating, community_rating, season_number, index_number, index_number_end, extra_kind, external_ids
FROM items WHERE library_id = ? AND kind = ? AND scan_key = ?;

-- name: GetItemLibraryKind :one
SELECT library_id, kind FROM items WHERE id = ?;

-- name: GetMediaFileLibrary :one
SELECT library_id FROM media_files WHERE id = ?;

-- name: InsertItem :exec
INSERT INTO items (id, library_id, kind, parent_id, series_id, scan_key, title, sort_title, original_title,
    overview, tagline, year, premiered, ended, official_rating, community_rating, season_number,
    index_number, index_number_end, extra_kind, external_ids, added_at, updated_at)
VALUES (sqlc.arg(id), sqlc.arg(library_id), sqlc.arg(kind), sqlc.arg(parent_id), sqlc.arg(series_id),
    sqlc.arg(scan_key), sqlc.arg(title), sqlc.arg(sort_title), sqlc.arg(original_title), sqlc.arg(overview),
    sqlc.arg(tagline), sqlc.arg(year), sqlc.arg(premiered), sqlc.arg(ended), sqlc.arg(official_rating),
    sqlc.arg(community_rating), sqlc.arg(season_number), sqlc.arg(index_number), sqlc.arg(index_number_end),
    sqlc.arg(extra_kind), sqlc.arg(external_ids), sqlc.arg(added_at), sqlc.arg(added_at));

-- name: UpdateItem :exec
UPDATE items SET parent_id = sqlc.arg(parent_id), series_id = sqlc.arg(series_id), title = sqlc.arg(title),
    sort_title = sqlc.arg(sort_title), original_title = sqlc.arg(original_title), overview = sqlc.arg(overview),
    tagline = sqlc.arg(tagline), year = sqlc.arg(year), premiered = sqlc.arg(premiered), ended = sqlc.arg(ended),
    official_rating = sqlc.arg(official_rating), community_rating = sqlc.arg(community_rating),
    season_number = sqlc.arg(season_number), index_number = sqlc.arg(index_number),
    index_number_end = sqlc.arg(index_number_end), extra_kind = sqlc.arg(extra_kind),
    external_ids = sqlc.arg(external_ids), updated_at = sqlc.arg(updated_at)
WHERE id = sqlc.arg(id);

-- name: GetItemForSearch :one
SELECT id, library_id, kind, title, original_title, overview FROM items WHERE id = ?;

-- name: ItemPeopleNames :one
-- In person id order, so both databases give the same text.
SELECT CAST(COALESCE(group_concat(x.name, ' '), '') AS TEXT) AS names
FROM (SELECT p.name FROM (SELECT DISTINCT person_id FROM item_people WHERE item_id = ?) ip
      JOIN people p ON p.id = ip.person_id ORDER BY p.id) x;

-- name: GetSearchDoc :one
SELECT doc_id FROM search_refs WHERE ref_id = ?;

-- name: DeleteSearchRef :exec
DELETE FROM search_refs WHERE ref_id = ?;

-- name: NextSearchDoc :one
SELECT CAST(COALESCE(MAX(doc_id), 0) + 1 AS INTEGER) AS doc_id FROM search_refs;

-- name: InsertSearchRef :exec
INSERT INTO search_refs (ref_id, doc_id) VALUES (?, ?);

-- name: DeleteOrphanSearchRefs :exec
DELETE FROM search_refs
WHERE ref_id NOT IN (SELECT id FROM items) AND ref_id NOT IN (SELECT id FROM people);

-- name: FindPerson :one
SELECT id FROM people WHERE name_key = ?;

-- name: InsertPerson :exec
INSERT INTO people (id, name, name_key, sort_name) VALUES (?, ?, ?, ?);

-- name: ListItemCreditRows :many
SELECT person_id, role, character, position FROM item_people WHERE item_id = ?
ORDER BY person_id, role, character;

-- name: DeleteItemPeople :exec
DELETE FROM item_people WHERE item_id = ?;

-- name: InsertItemPerson :exec
INSERT INTO item_people (item_id, person_id, role, character, position) VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING;

-- name: FindGenre :one
SELECT id FROM genres WHERE name_key = ?;

-- name: InsertGenre :exec
INSERT INTO genres (id, name, name_key) VALUES (?, ?, ?);

-- name: ListItemGenreIDs :many
SELECT genre_id FROM item_genres WHERE item_id = ? ORDER BY genre_id;

-- name: DeleteItemGenres :exec
DELETE FROM item_genres WHERE item_id = ?;

-- name: InsertItemGenre :exec
INSERT INTO item_genres (item_id, genre_id) VALUES (?, ?) ON CONFLICT DO NOTHING;

-- name: FindStudio :one
SELECT id FROM studios WHERE name_key = ?;

-- name: InsertStudio :exec
INSERT INTO studios (id, name, name_key) VALUES (?, ?, ?);

-- name: ListItemStudioIDs :many
SELECT studio_id FROM item_studios WHERE item_id = ? ORDER BY studio_id;

-- name: DeleteItemStudios :exec
DELETE FROM item_studios WHERE item_id = ?;

-- name: InsertItemStudio :exec
INSERT INTO item_studios (item_id, studio_id) VALUES (?, ?) ON CONFLICT DO NOTHING;

-- name: ListSubtitleRows :many
SELECT id, rel_path, format, language, title, forced, sdh, is_default FROM subtitles
WHERE media_file_id = ? ORDER BY rel_path;

-- name: DeleteSubtitle :exec
DELETE FROM subtitles WHERE id = ?;

-- name: UpdateSubtitle :exec
UPDATE subtitles SET format = ?, language = ?, title = ?, forced = ?, sdh = ?, is_default = ? WHERE id = ?;

-- name: InsertSubtitle :exec
INSERT INTO subtitles (id, media_file_id, rel_path, format, language, title, forced, sdh, is_default)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListArtworkForItem :many
SELECT * FROM artwork WHERE item_id = ? ORDER BY kind;

-- name: GetPersonArtwork :one
SELECT * FROM artwork WHERE person_id = ?;

-- name: GetItemArtworkByKind :one
SELECT * FROM artwork WHERE item_id = ? AND kind = ?;

-- name: UpsertItemArtwork :one
INSERT INTO artwork (id, item_id, kind, source, etag, width, height, updated_at)
VALUES (sqlc.arg(id), sqlc.arg(item_id), sqlc.arg(kind), sqlc.arg(source), sqlc.arg(etag), sqlc.arg(width), sqlc.arg(height), sqlc.arg(now))
ON CONFLICT (item_id, kind) WHERE item_id IS NOT NULL DO UPDATE SET
    source = excluded.source, etag = excluded.etag, width = excluded.width,
    height = excluded.height, updated_at = excluded.updated_at
RETURNING id;

-- name: UpsertPersonArtwork :one
INSERT INTO artwork (id, person_id, kind, source, etag, width, height, updated_at)
VALUES (sqlc.arg(id), sqlc.arg(person_id), 'photo', sqlc.arg(source), sqlc.arg(etag), sqlc.arg(width), sqlc.arg(height), sqlc.arg(now))
ON CONFLICT (person_id) WHERE person_id IS NOT NULL DO UPDATE SET
    source = excluded.source, etag = excluded.etag, width = excluded.width,
    height = excluded.height, updated_at = excluded.updated_at
RETURNING id;

-- name: DeleteItemArtwork :many
DELETE FROM artwork WHERE item_id = sqlc.arg(item_id) AND kind = sqlc.arg(kind) RETURNING id;

-- name: OrphanLeafIDs :many
-- Playable leaves with no media file row left (missing files still count).
SELECT i.id FROM items i
WHERE i.library_id = ? AND i.kind IN ('movie', 'episode', 'video', 'extra')
  AND NOT EXISTS (SELECT 1 FROM media_files m WHERE m.item_id = i.id);

-- name: EmptyContainerIDs :many
SELECT i.id FROM items i
WHERE i.library_id = sqlc.arg(library_id) AND i.kind = sqlc.arg(kind)
  AND NOT EXISTS (SELECT 1 FROM items c WHERE c.parent_id = i.id OR c.series_id = i.id);

-- name: DeleteItemsByIDs :execrows
DELETE FROM items WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids)));

-- name: ArtworkIDsForItems :many
SELECT a.id FROM artwork a WHERE a.item_id IN (SELECT value FROM json_each(sqlc.arg(ids)));

-- name: ItemsWithDescendants :many
-- The given items and every item below them (by parent or series), so a
-- delete can count and clean up what ON DELETE CASCADE would take.
WITH RECURSIVE sub(id) AS (
    SELECT i.id FROM items i WHERE i.id IN (SELECT value FROM json_each(sqlc.arg(ids)))
    UNION
    -- One recursive term (Postgres allows no more).
    SELECT c.id FROM items c JOIN sub ON c.parent_id = sub.id OR c.series_id = sub.id
)
SELECT CAST(id AS TEXT) AS id FROM sub;

-- name: OrphanPersonArtworkIDs :many
SELECT a.id FROM artwork a
WHERE a.person_id IS NOT NULL
  AND NOT EXISTS (SELECT 1 FROM item_people ip WHERE ip.person_id = a.person_id);

-- name: DeleteOrphanPeople :execrows
DELETE FROM people WHERE NOT EXISTS (SELECT 1 FROM item_people ip WHERE ip.person_id = people.id);

-- name: DeleteOrphanGenres :execrows
DELETE FROM genres WHERE NOT EXISTS (SELECT 1 FROM item_genres ig WHERE ig.genre_id = genres.id);

-- name: DeleteOrphanStudios :execrows
DELETE FROM studios WHERE NOT EXISTS (SELECT 1 FROM item_studios ist WHERE ist.studio_id = studios.id);

-- name: RecomputeLeafRuntimes :exec
UPDATE items SET runtime_ms = (
    SELECT SUM(m.duration_ms) FROM media_files m
    WHERE m.item_id = items.id
      AND m.version_name = (SELECT MIN(m2.version_name) FROM media_files m2 WHERE m2.item_id = items.id)
)
WHERE items.library_id = sqlc.arg(library_id) AND items.kind IN ('movie', 'episode', 'video', 'extra');

-- name: RecomputeChildCounts :exec
UPDATE items SET child_count = CASE kind
    WHEN 'series' THEN (SELECT COUNT(*) FROM items l WHERE l.series_id = items.id AND l.kind = 'episode')
    WHEN 'season' THEN (SELECT COUNT(*) FROM items l WHERE l.parent_id = items.id AND l.kind = 'episode')
    WHEN 'channel' THEN (SELECT COUNT(*) FROM items l WHERE l.parent_id = items.id AND l.kind = 'video')
    ELSE 0 END
WHERE items.library_id = sqlc.arg(library_id) AND items.kind IN ('series', 'season', 'channel');

-- name: RecomputeLeafRuntimesFor :exec
UPDATE items SET runtime_ms = (
    SELECT SUM(m.duration_ms) FROM media_files m
    WHERE m.item_id = items.id
      AND m.version_name = (SELECT MIN(m2.version_name) FROM media_files m2 WHERE m2.item_id = items.id)
)
WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids))) AND kind IN ('movie', 'episode', 'video', 'extra');

-- name: RecomputeChildCountsFor :exec
UPDATE items SET child_count = CASE kind
    WHEN 'series' THEN (SELECT COUNT(*) FROM items l WHERE l.series_id = items.id AND l.kind = 'episode')
    WHEN 'season' THEN (SELECT COUNT(*) FROM items l WHERE l.parent_id = items.id AND l.kind = 'episode')
    WHEN 'channel' THEN (SELECT COUNT(*) FROM items l WHERE l.parent_id = items.id AND l.kind = 'video')
    ELSE 0 END
WHERE kind IN ('series', 'season', 'channel')
  AND (id IN (SELECT value FROM json_each(sqlc.arg(ids)))
    OR id IN (SELECT parent_id FROM items WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids))))
    OR id IN (SELECT series_id FROM items WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids)))));

-- name: ListItemKeys :many
SELECT id, kind, scan_key, parent_id FROM items WHERE library_id = ? ORDER BY id;

-- name: SetItemScanKey :execrows
UPDATE items SET scan_key = sqlc.arg(scan_key), updated_at = sqlc.arg(now) WHERE id = sqlc.arg(id);

-- name: ListUnprobedFiles :many
-- Present, attached files that need a probe: never probed, changed since
-- the last probe, or last failed for a transient reason.
SELECT id, folder_id, rel_path, item_id, size, mtime FROM media_files
WHERE library_id = ? AND missing_since IS NULL AND item_id IS NOT NULL
  AND (probed_at IS NULL OR probe_error_code IN ('timeout', 'busy', 'unavailable'))
ORDER BY folder_id, rel_path;

-- name: ListFileProbes :many
SELECT id, probe FROM media_files
WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids))) AND probe IS NOT NULL;

-- name: ListLibraryItemArtwork :many
SELECT a.* FROM artwork a JOIN items i ON i.id = a.item_id WHERE i.library_id = ? ORDER BY a.item_id, a.kind;
