




-- name: TopTags :many


SELECT tag, notes
FROM tag_facets
WHERE workspace_id = ?
ORDER BY notes DESC, tag ASC
LIMIT ?;

-- name: CountLiveNotes :one

SELECT COUNT(*) FROM notes_v WHERE workspace_id = ?;

-- name: RecentActivity :many




SELECT a.hlc, a.replica_id, a.kind, n.title
FROM activity a
LEFT JOIN notes_v n ON n.workspace_id = a.workspace_id
WHERE a.workspace_id = ?
ORDER BY a.hlc DESC, a.replica_id DESC, a.seq DESC
LIMIT ?;
