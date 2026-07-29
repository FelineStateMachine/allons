









-- name: TopTags :many



SELECT tag, notes
FROM tag_facets
WHERE workspace_id = ?
ORDER BY notes DESC, tag ASC
LIMIT ?;

-- name: CountLiveNotes :one

SELECT COUNT(*) FROM notes_v WHERE workspace_id = ?;
