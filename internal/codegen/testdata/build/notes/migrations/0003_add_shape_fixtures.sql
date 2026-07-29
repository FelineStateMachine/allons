-- allons migration 0003_add_shape_fixtures
--
-- Sealed. Frozen, hashed in migrations/lock.json, and applied in number order
-- before any other statement. Editing it changes a hash that peers compare
-- against, so add a new migration instead (DESIGN.md §5.3).

CREATE TABLE bags (
  workspace_id BLOB NOT NULL,
  id           BLOB NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE TABLE bags_items (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  element      TEXT    NOT NULL,
  tag          BLOB    NOT NULL,
  removed      INTEGER NOT NULL DEFAULT 0,
  hlc          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id, element, tag)
) STRICT;

CREATE TABLE pings (
  workspace_id BLOB NOT NULL,
  id           BLOB NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE TABLE tallies (
  workspace_id BLOB NOT NULL,
  id           BLOB NOT NULL,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE TABLE tallies_hits (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  replica_id   BLOB    NOT NULL,
  pos          INTEGER NOT NULL DEFAULT 0,
  neg          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id, replica_id)
) STRICT;

CREATE TABLE widgets (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  str          TEXT    NOT NULL DEFAULT '',
  str_hlc      INTEGER NOT NULL DEFAULT 0,
  str_rep      BLOB,
  flag         INTEGER NOT NULL DEFAULT 0,
  flag_hlc     INTEGER NOT NULL DEFAULT 0,
  flag_rep     BLOB,
  n            INTEGER NOT NULL DEFAULT 0,
  n_hlc        INTEGER NOT NULL DEFAULT 0,
  n_rep        BLOB,
  n8           INTEGER NOT NULL DEFAULT 0,
  n8_hlc       INTEGER NOT NULL DEFAULT 0,
  n8_rep       BLOB,
  n16          INTEGER NOT NULL DEFAULT 0,
  n16_hlc      INTEGER NOT NULL DEFAULT 0,
  n16_rep      BLOB,
  n32          INTEGER NOT NULL DEFAULT 0,
  n32_hlc      INTEGER NOT NULL DEFAULT 0,
  n32_rep      BLOB,
  n64          INTEGER NOT NULL DEFAULT 0,
  n64_hlc      INTEGER NOT NULL DEFAULT 0,
  n64_rep      BLOB,
  u8           INTEGER NOT NULL DEFAULT 0,
  u8_hlc       INTEGER NOT NULL DEFAULT 0,
  u8_rep       BLOB,
  u16          INTEGER NOT NULL DEFAULT 0,
  u16_hlc      INTEGER NOT NULL DEFAULT 0,
  u16_rep      BLOB,
  u32          INTEGER NOT NULL DEFAULT 0,
  u32_hlc      INTEGER NOT NULL DEFAULT 0,
  u32_rep      BLOB,
  f32          REAL    NOT NULL DEFAULT 0.0,
  f32_hlc      INTEGER NOT NULL DEFAULT 0,
  f32_rep      BLOB,
  f64          REAL    NOT NULL DEFAULT 0.0,
  f64_hlc      INTEGER NOT NULL DEFAULT 0,
  f64_rep      BLOB,
  ref          BLOB    NOT NULL DEFAULT x'00000000000000000000000000000000',
  ref_hlc      INTEGER NOT NULL DEFAULT 0,
  ref_rep      BLOB,
  seen         INTEGER NOT NULL DEFAULT 0,
  seen_hlc     INTEGER NOT NULL DEFAULT 0,
  seen_rep     BLOB,
  raw          BLOB    NOT NULL DEFAULT x'',
  raw_hlc      INTEGER NOT NULL DEFAULT 0,
  raw_rep      BLOB,
  attn_hash    BLOB    NOT NULL DEFAULT x'',
  attn_hlc     INTEGER NOT NULL DEFAULT 0,
  attn_rep     BLOB,
  gone         INTEGER NOT NULL DEFAULT 0,
  gone_hlc     INTEGER NOT NULL DEFAULT 0,
  gone_rep     BLOB,
  created_hlc  INTEGER NOT NULL DEFAULT 0,
  updated_hlc  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE INDEX bags_items_live ON bags_items(workspace_id, id, element) WHERE removed = 0;

CREATE VIEW bags_v AS
SELECT v.workspace_id,
       v.id
FROM bags v;

CREATE VIEW pings_v AS
SELECT v.workspace_id,
       v.id
FROM pings v;

CREATE VIEW tallies_v AS
SELECT v.workspace_id,
       v.id,
       (SELECT COALESCE(SUM(pos) - SUM(neg), 0) FROM tallies_hits c WHERE c.workspace_id = v.workspace_id AND c.id = v.id) AS hits
FROM tallies v;

CREATE VIEW widgets_v AS
SELECT v.workspace_id,
       v.id,
       v.str,
       v.flag,
       v.n,
       v.n8,
       v.n16,
       v.n32,
       v.n64,
       v.u8,
       v.u16,
       v.u32,
       v.f32,
       v.f64,
       v.ref,
       v.seen,
       v.raw,
       v.attn_hash,
       v.gone,
       v.created_hlc,
       v.updated_hlc
FROM widgets v
WHERE v.gone = 0;

-- allons:descriptor begin
-- allons.schema.v1
-- version	3
-- min_readable	1
-- model	Bag	bags	local:bags-changed
-- field	Bag	ID	id	id	local.ID		false
-- field	Bag	Items	items	orset	[]string	string	false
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
-- model	Ping	pings	local:pings-changed
-- field	Ping	ID	id	id	local.ID		false
-- model	Tally	tallies	local:tallies-changed
-- field	Tally	Hits	hits	counter	int64		false
-- field	Tally	ID	id	id	local.ID		false
-- model	Widget	widgets	local:widgets-changed
-- field	Widget	Attn	attn_hash	blob	local.Blob		false
-- field	Widget	Born	created_hlc	created	local.HLC		false
-- field	Widget	F32	f32	lww	float32		false
-- field	Widget	F64	f64	lww	float64		false
-- field	Widget	Flag	flag	lww	bool		false
-- field	Widget	Gone	gone	tombstone	bool		false
-- field	Widget	ID	id	id	local.ID		false
-- field	Widget	N	n	lww	int		false
-- field	Widget	N16	n16	lww	int16		false
-- field	Widget	N32	n32	lww	int32		false
-- field	Widget	N64	n64	lww	int64		false
-- field	Widget	N8	n8	lww	int8		false
-- field	Widget	Raw	raw	lww	[]byte		false
-- field	Widget	Ref	ref	lww	local.ID		false
-- field	Widget	Seen	seen	lww	local.HLC		false
-- field	Widget	Str	str	lww	string		false
-- field	Widget	Touched	updated_hlc	updated	local.HLC		false
-- field	Widget	U16	u16	lww	uint16		false
-- field	Widget	U32	u32	lww	uint32		false
-- field	Widget	U8	u8	lww	uint8		false
-- allons:descriptor end
