-- The in-memory search index's sources (searchindex.go): pages of items
-- and people for a build, and the same rows by id for a change. Item kinds
-- are passed as a JSON array so the list lives in one place
-- (searchableKinds).

-- name: SearchItemsPage :many
SELECT id, library_id, kind, title, original_title, overview, added_at FROM items
WHERE id > sqlc.arg(after) AND kind IN (SELECT value FROM json_each(sqlc.arg(kinds)))
ORDER BY id
LIMIT sqlc.arg(lim);

-- name: SearchItemsByIDs :many
SELECT id, library_id, kind, title, original_title, overview, added_at FROM items
WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids)))
  AND kind IN (SELECT value FROM json_each(sqlc.arg(kinds)))
ORDER BY id;

-- name: SearchItemPeople :many
-- The names credited on each of the items, each person once, in person id
-- order so a document's text is the same whichever way it was loaded.
SELECT ip.item_id, p.name
FROM (SELECT DISTINCT item_id, person_id FROM item_people
      WHERE item_id IN (SELECT value FROM json_each(sqlc.arg(ids)))) ip
JOIN people p ON p.id = ip.person_id
ORDER BY ip.item_id, p.id;

-- name: SearchPeoplePage :many
SELECT id, name FROM people WHERE id > sqlc.arg(after) ORDER BY id LIMIT sqlc.arg(lim);

-- name: SearchPeopleByIDs :many
SELECT id, name FROM people WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids))) ORDER BY id;

-- name: ItemKind :one
SELECT kind FROM items WHERE id = ?;

-- name: ItemKindsByIDs :many
SELECT id, kind FROM items WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids))) ORDER BY id;

-- name: LibraryItemKinds :many
SELECT id, kind FROM items WHERE library_id = ? ORDER BY id;

-- name: OrphanPersonIDs :many
SELECT id FROM people WHERE NOT EXISTS (SELECT 1 FROM item_people ip WHERE ip.person_id = people.id) ORDER BY id;

-- name: UserLibraryIDs :many
SELECT library_id FROM user_library_access WHERE user_id = ? ORDER BY library_id;
