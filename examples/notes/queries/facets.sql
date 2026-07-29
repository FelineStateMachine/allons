-- Joins, aggregates, and search go here rather than into the generated
-- repository, which deliberately covers one model only (DESIGN.md §5.1). This
-- is the one-file step, not the wall.
--
-- Every query in this directory must be a SELECT, enforced at generate time.
-- An INSERT or UPDATE through sqlc would mutate state without appending an
-- operation: the replica would diverge silently, with no error and no
-- detection short of a fingerprint mismatch in testing (DESIGN.md §5.3).
-- Writes go through generated repositories, always.

-- name: TopTags :many
-- Reads the tag_facets projection rather than aggregating notes_tags on every
-- request. That is the whole argument for a projection: the count is expensive
-- to compute and cheap to maintain, so it is maintained (DESIGN.md §7.5).
SELECT tag, notes
FROM tag_facets
WHERE workspace_id = ?
ORDER BY notes DESC, tag ASC
LIMIT ?;

-- name: CountLiveNotes :one
-- An aggregate over the read view, which already hides tombstoned rows.
SELECT COUNT(*) FROM notes_v WHERE workspace_id = ?;
