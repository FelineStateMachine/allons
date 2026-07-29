-- allons migration 0002_add_rank_cover_legacy
--
-- Sealed. Frozen, hashed in migrations/lock.json, and applied in number order
-- before any other statement. Editing it changes a hash that peers compare
-- against, so add a new migration instead (DESIGN.md §5.3).

ALTER TABLE notes ADD COLUMN rank REAL NOT NULL DEFAULT 0.0;

ALTER TABLE notes ADD COLUMN rank_hlc INTEGER NOT NULL DEFAULT 0;

ALTER TABLE notes ADD COLUMN rank_rep BLOB;

ALTER TABLE notes ADD COLUMN cover_hash BLOB NOT NULL DEFAULT x'';

ALTER TABLE notes ADD COLUMN cover_hlc INTEGER NOT NULL DEFAULT 0;

ALTER TABLE notes ADD COLUMN cover_rep BLOB;

ALTER TABLE notes ADD COLUMN legacy TEXT NOT NULL DEFAULT '';

ALTER TABLE notes ADD COLUMN legacy_hlc INTEGER NOT NULL DEFAULT 0;

ALTER TABLE notes ADD COLUMN legacy_rep BLOB;

DROP VIEW IF EXISTS notes_v;

CREATE VIEW notes_v AS
SELECT v.workspace_id,
       v.id,
       v.title,
       v.body,
       v.pinned,
       v.rank,
       (SELECT COALESCE(SUM(pos) - SUM(neg), 0) FROM notes_views c WHERE c.workspace_id = v.workspace_id AND c.id = v.id) AS views,
       v.cover_hash,
       v.deleted,
       v.created_hlc,
       v.updated_hlc
FROM notes v
WHERE v.deleted = 0;

-- allons:descriptor begin
-- allons.schema.v1
-- version	2
-- min_readable	1
-- model	Note	notes	local:notes-changed
-- field	Note	Body	body	lww	string		false
-- field	Note	Cover	cover_hash	blob	local.Blob		false
-- field	Note	CreatedAt	created_hlc	created	local.HLC		false
-- field	Note	Deleted	deleted	tombstone	bool		false
-- field	Note	ID	id	id	local.ID		false
-- field	Note	Legacy	legacy	lww	string		true
-- field	Note	Pinned	pinned	lww	bool		false
-- field	Note	Rank	rank	lww	float64		false
-- field	Note	Tags	tags	orset	[]string	string	false
-- field	Note	Title	title	lww	string		false
-- field	Note	UpdatedAt	updated_hlc	updated	local.HLC		false
-- field	Note	Views	views	counter	int64		false
-- allons:descriptor end
