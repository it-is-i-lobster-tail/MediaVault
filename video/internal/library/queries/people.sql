-- name: ListPeople :many
SELECT p.id, p.name, p.sort_name,
       a.id AS photo_id, a.etag AS photo_etag, a.width AS photo_width, a.height AS photo_height
FROM people p
LEFT JOIN artwork a ON a.person_id = p.id
WHERE EXISTS (
        SELECT 1 FROM item_people ip JOIN items i ON i.id = ip.item_id
        WHERE ip.person_id = p.id
          AND (sqlc.arg(library_id) = '' OR i.library_id = sqlc.arg(library_id))
          AND (CAST(sqlc.arg(system) AS INTEGER) = 1
          OR i.library_id IN (SELECT value FROM json_each(sqlc.arg(libs)))
          OR i.title_id IN (SELECT value FROM json_each(sqlc.arg(titles)))))
  AND (sqlc.arg(q) = '' OR instr(lower(p.name), lower(sqlc.arg(q))) > 0)
  AND (sqlc.arg(after_id) = '' OR p.sort_name > sqlc.arg(after_sort) OR (p.sort_name = sqlc.arg(after_sort) AND p.id > sqlc.arg(after_id)))
ORDER BY p.sort_name, p.id
LIMIT sqlc.arg(lim);

-- name: ListPeopleByIDs :many
SELECT p.id, p.name, p.sort_name,
       a.id AS photo_id, a.etag AS photo_etag, a.width AS photo_width, a.height AS photo_height
FROM people p
LEFT JOIN artwork a ON a.person_id = p.id
WHERE p.id IN (SELECT value FROM json_each(sqlc.arg(ids)))
  AND EXISTS (
        SELECT 1 FROM item_people ip JOIN items i ON i.id = ip.item_id
        WHERE ip.person_id = p.id
          AND (sqlc.arg(library_id) = '' OR i.library_id = sqlc.arg(library_id))
          AND (CAST(sqlc.arg(system) AS INTEGER) = 1
          OR i.library_id IN (SELECT value FROM json_each(sqlc.arg(libs)))
          OR i.title_id IN (SELECT value FROM json_each(sqlc.arg(titles)))));

-- name: ListGenres :many
SELECT g.id, g.name, COUNT(DISTINCT i.id) AS n
FROM genres g
JOIN item_genres ig ON ig.genre_id = g.id
JOIN items i ON i.id = ig.item_id
WHERE (sqlc.arg(library_id) = '' OR i.library_id = sqlc.arg(library_id))
  AND (CAST(sqlc.arg(system) AS INTEGER) = 1
          OR i.library_id IN (SELECT value FROM json_each(sqlc.arg(libs)))
          OR i.title_id IN (SELECT value FROM json_each(sqlc.arg(titles))))
GROUP BY g.id, g.name
ORDER BY g.name_key, g.id;

-- name: ListStudios :many
SELECT st.id, st.name, COUNT(DISTINCT i.id) AS n
FROM studios st
JOIN item_studios ist ON ist.studio_id = st.id
JOIN items i ON i.id = ist.item_id
WHERE (sqlc.arg(library_id) = '' OR i.library_id = sqlc.arg(library_id))
  AND (CAST(sqlc.arg(system) AS INTEGER) = 1
          OR i.library_id IN (SELECT value FROM json_each(sqlc.arg(libs)))
          OR i.title_id IN (SELECT value FROM json_each(sqlc.arg(titles))))
GROUP BY st.id, st.name
ORDER BY st.name_key, st.id;
