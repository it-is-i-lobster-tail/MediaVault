-- name: SetLeafPlayed :exec
-- at is the change's effective time: last_played_at (when marking played)
-- and progress_at take it; updated_at is the server's clock.
INSERT INTO user_data (user_id, item_id, played, play_count, position_ms, last_played_at, progress_at, updated_at)
VALUES (sqlc.arg(user_id), sqlc.arg(item_id), sqlc.arg(played), sqlc.arg(played), 0,
        CASE WHEN CAST(sqlc.arg(played) AS INTEGER) = 1 THEN CAST(sqlc.arg(at) AS INTEGER) END,
        CAST(sqlc.arg(at) AS INTEGER), sqlc.arg(now))
ON CONFLICT (user_id, item_id) DO UPDATE SET
    play_count     = user_data.play_count + (CASE WHEN excluded.played = 1 AND user_data.played = 0 THEN 1 ELSE 0 END),
    position_ms    = CASE WHEN excluded.played = 1 THEN 0 ELSE user_data.position_ms END,
    last_played_at = CASE WHEN excluded.played = 1 THEN excluded.progress_at ELSE user_data.last_played_at END,
    played         = excluded.played,
    progress_at    = excluded.progress_at,
    updated_at     = excluded.updated_at;

-- name: GetProgressAt :one
SELECT progress_at FROM user_data
WHERE user_id = sqlc.arg(user_id) AND item_id = sqlc.arg(item_id);

-- name: ListPlayableLeaves :many
SELECT id FROM items
WHERE kind IN ('episode', 'video')
  AND (series_id = sqlc.arg(container_id) OR parent_id = sqlc.arg(container_id));

-- name: SetFavourite :exec
-- favourited_at is set when favourite turns on and kept while it stays on,
-- so re-favouriting does not move an item in the favourites row.
INSERT INTO user_data (user_id, item_id, favourite, favourited_at, updated_at)
VALUES (sqlc.arg(user_id), sqlc.arg(item_id), sqlc.arg(favourite),
        CASE WHEN CAST(sqlc.arg(favourite) AS INTEGER) = 1 THEN CAST(sqlc.arg(now) AS INTEGER) END, sqlc.arg(now))
ON CONFLICT (user_id, item_id) DO UPDATE SET
    favourited_at = CASE WHEN excluded.favourite = 0 THEN NULL
                         WHEN user_data.favourite = 1 AND user_data.favourited_at IS NOT NULL THEN user_data.favourited_at
                         ELSE excluded.favourited_at END,
    favourite     = excluded.favourite,
    updated_at    = excluded.updated_at;

-- name: ContinueWatchingIDs :many
SELECT i.id FROM user_data ud JOIN items i ON i.id = ud.item_id
WHERE ud.user_id = sqlc.arg(user_id) AND ud.position_ms > 0 AND ud.played = 0
  AND (CAST(sqlc.arg(system) AS INTEGER) = 1
          OR i.library_id IN (SELECT value FROM json_each(sqlc.arg(libs)))
          OR i.title_id IN (SELECT value FROM json_each(sqlc.arg(titles))))
ORDER BY COALESCE(ud.last_played_at, ud.updated_at) DESC, i.id
LIMIT sqlc.arg(lim);

-- name: FavouriteIDs :many
SELECT i.id FROM user_data ud JOIN items i ON i.id = ud.item_id
WHERE ud.user_id = sqlc.arg(user_id) AND ud.favourite = 1
  AND (CAST(sqlc.arg(system) AS INTEGER) = 1
          OR i.library_id IN (SELECT value FROM json_each(sqlc.arg(libs)))
          OR i.title_id IN (SELECT value FROM json_each(sqlc.arg(titles))))
-- favourited_at orders the row; a favourite row written without it (not
-- through SetFavourite) falls back to updated_at.
ORDER BY COALESCE(ud.favourited_at, ud.updated_at) DESC, i.id
LIMIT sqlc.arg(lim);

-- name: NextUpIDs :many
-- For each visible series with a played episode and no episode in progress:
-- the first unplayed episode after the most recently played one, in series
-- order, specials (season 0) excluded. Series most recently watched first.
WITH eps AS (
    SELECT e.id, e.series_id,
           printf('%06d|%09d|', COALESCE(e.season_number, 0), COALESCE(e.index_number, 0)) || e.sort_title || '|' || e.id AS k,
           COALESCE(ud.played, 0) AS played,
           COALESCE(ud.position_ms, 0) AS position_ms,
           COALESCE(ud.last_played_at, 0) AS last_played_at,
           COALESCE(e.season_number, 0) AS season_number
    FROM items e
    LEFT JOIN user_data ud ON ud.user_id = sqlc.arg(user_id) AND ud.item_id = e.id
    WHERE e.kind = 'episode'
      AND (CAST(sqlc.arg(system) AS INTEGER) = 1
          OR e.library_id IN (SELECT value FROM json_each(sqlc.arg(libs)))
          OR e.title_id IN (SELECT value FROM json_each(sqlc.arg(titles))))
),
watched AS (
    SELECT series_id, k, last_played_at,
           ROW_NUMBER() OVER (PARTITION BY series_id ORDER BY last_played_at DESC, k DESC) AS rn
    FROM eps WHERE played = 1
),
latest AS (
    SELECT w.series_id, w.k, w.last_played_at FROM watched w
    WHERE w.rn = 1
      AND NOT EXISTS (SELECT 1 FROM eps p WHERE p.series_id = w.series_id AND p.played = 0 AND p.position_ms > 0)
)
SELECT CAST(next_id AS TEXT) AS next_id FROM (
    SELECT (SELECT n.id FROM eps n
            WHERE n.series_id = l.series_id AND n.k > l.k AND n.played = 0 AND n.season_number <> 0
            ORDER BY n.k LIMIT 1) AS next_id,
           l.last_played_at, l.series_id
    FROM latest l
)
WHERE next_id IS NOT NULL
ORDER BY last_played_at DESC, series_id
LIMIT sqlc.arg(lim);

-- name: LatestIDs :many
-- Newest movies and videos, and series by their newest episode.
SELECT CAST(id AS TEXT) AS id FROM (
    SELECT i.id, i.added_at AS t FROM items i
    WHERE i.library_id = sqlc.arg(library_id) AND i.kind IN ('movie', 'video')
    UNION ALL
    SELECT s.id, (SELECT MAX(e.added_at) FROM items e WHERE e.series_id = s.id AND e.kind = 'episode') AS t
    FROM items s
    WHERE s.library_id = sqlc.arg(library_id) AND s.kind = 'series'
)
WHERE t IS NOT NULL
ORDER BY t DESC, id
LIMIT sqlc.arg(lim);

-- name: GetUserDataProgress :one
SELECT played, play_count, position_ms, progress_at FROM user_data
WHERE user_id = sqlc.arg(user_id) AND item_id = sqlc.arg(item_id);

-- name: UpsertProgress :exec
-- Favourite state is not touched. at is the change's effective time
-- (last_played_at and progress_at); updated_at is the server's clock.
INSERT INTO user_data (user_id, item_id, played, play_count, position_ms, last_played_at, progress_at, updated_at)
VALUES (sqlc.arg(user_id), sqlc.arg(item_id), sqlc.arg(played), sqlc.arg(play_count), sqlc.arg(position_ms),
        sqlc.arg(at), sqlc.arg(at), sqlc.arg(now))
ON CONFLICT (user_id, item_id) DO UPDATE SET
    played         = excluded.played,
    play_count     = excluded.play_count,
    position_ms    = excluded.position_ms,
    last_played_at = excluded.last_played_at,
    progress_at    = excluded.progress_at,
    updated_at     = excluded.updated_at;
