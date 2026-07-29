-- allons migration 0001_init
--
-- Sealed. Frozen, hashed in migrations/lock.json, and applied in number order
-- before any other statement. Editing it changes a hash that peers compare
-- against, so add a new migration instead (DESIGN.md §5.3).

CREATE TABLE notes (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  title        TEXT    NOT NULL DEFAULT '',
  title_hlc    INTEGER NOT NULL DEFAULT 0,
  title_rep    BLOB,
  body         TEXT    NOT NULL DEFAULT '',
  body_hlc     INTEGER NOT NULL DEFAULT 0,
  body_rep     BLOB,
  pinned       INTEGER NOT NULL DEFAULT 0,
  pinned_hlc   INTEGER NOT NULL DEFAULT 0,
  pinned_rep   BLOB,
  deleted      INTEGER NOT NULL DEFAULT 0,
  deleted_hlc  INTEGER NOT NULL DEFAULT 0,
  deleted_rep  BLOB,
  created_hlc  INTEGER NOT NULL DEFAULT 0,
  updated_hlc  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE TABLE notes_tags (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  element      TEXT    NOT NULL,
  tag          BLOB    NOT NULL,
  removed      INTEGER NOT NULL DEFAULT 0,
  hlc          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id, element, tag)
) STRICT;

CREATE TABLE notes_views (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  replica_id   BLOB    NOT NULL,
  pos          INTEGER NOT NULL DEFAULT 0,
  neg          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id, replica_id)
) STRICT;

CREATE INDEX notes_tags_live ON notes_tags(workspace_id, id, element) WHERE removed = 0;

CREATE VIEW notes_v AS
SELECT v.workspace_id,
       v.id,
       v.title,
       v.body,
       v.pinned,
       (SELECT COALESCE(SUM(pos) - SUM(neg), 0) FROM notes_views c WHERE c.workspace_id = v.workspace_id AND c.id = v.id) AS views,
       v.deleted,
       v.created_hlc,
       v.updated_hlc
FROM notes v
WHERE v.deleted = 0;

CREATE INDEX notes_pinned_updated_hlc ON notes(pinned DESC, updated_hlc DESC) WHERE deleted = 0;

-- allons:descriptor begin
-- allons.schema.v1
-- version	1
-- min_readable	1
-- model	Note	notes	local:notes-changed
-- field	Note	Body	body	lww	string		false
-- field	Note	CreatedAt	created_hlc	created	local.HLC		false
-- field	Note	Deleted	deleted	tombstone	bool		false
-- field	Note	ID	id	id	local.ID		false
-- field	Note	Pinned	pinned	lww	bool		false
-- field	Note	Tags	tags	orset	[]string	string	false
-- field	Note	Title	title	lww	string		false
-- field	Note	UpdatedAt	updated_hlc	updated	local.HLC		false
-- field	Note	Views	views	counter	int64		false
-- allons:descriptor end
