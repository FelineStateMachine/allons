-- The sqlc inputs. Joins, aggregates, and search live here rather than in the
-- generated repository, which covers one model only (DESIGN.md §5.1). Every
-- query is checked before sqlc sees it: a SELECT, and nothing that reads CRDT
-- merge metadata (DESIGN.md §5.3).

-- name: TopTags :many
-- Reads the tag_facets projection rather than aggregating notes_tags on every
-- request, which is the whole argument for a projection.
SELECT tag, notes
FROM tag_facets
WHERE workspace_id = ?
ORDER BY notes DESC, tag ASC
LIMIT ?;

-- name: CountLiveNotes :one
-- An aggregate over the read view, which already hides tombstoned rows.
SELECT COUNT(*) FROM notes_v WHERE workspace_id = ?;

-- name: RecentActivity :many
-- The activity feed, joined against the notes it names. A feed rendered from an
-- op projection has to tolerate insertion-in-the-past: an operation from a
-- long-offline peer sorts into the middle of this result, not onto the end
-- (DESIGN.md §7.5).
SELECT a.hlc, a.replica_id, a.kind, n.title
FROM activity a
LEFT JOIN notes_v n ON n.workspace_id = a.workspace_id
WHERE a.workspace_id = ?
ORDER BY a.hlc DESC, a.replica_id DESC, a.seq DESC
LIMIT ?;
