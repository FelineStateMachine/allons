-- Framework tables (DESIGN.md §6.1) plus the effect outbox (§7.6).
--
-- Every table is STRICT: a replica that silently coerced a BLOB replica_id to
-- TEXT would produce ops that hash differently on two devices, and the
-- divergence would surface only as a fingerprint mismatch weeks later.
--
-- Byte widths named in the comments are enforced by the Go scanners in
-- local/id.go, not by SQLite: STRICT constrains storage class, not length.

-- ---------- identity & workspace ----------
CREATE TABLE workspaces (
  workspace_id  BLOB PRIMARY KEY,          -- 32B, = hash of genesis op
  name          TEXT NOT NULL,
  genesis_op    BLOB NOT NULL,
  created_hlc   INTEGER NOT NULL,
  epoch_id      BLOB NOT NULL,             -- current compaction epoch
  degraded      TEXT                       -- NULL | 'upgrade-required' | 'quarantined'
) STRICT;

CREATE TABLE local_identity (          -- exactly one row; never replicated
  rowid_guard   INTEGER PRIMARY KEY CHECK (rowid_guard = 1),
  user_id       BLOB NOT NULL,             -- ed25519 pub, human identity
  replica_id    BLOB NOT NULL,             -- ed25519 pub, this device's signing key
  endpoint_id   BLOB NOT NULL,             -- iroh EndpointId (rotatable)
  device_label  TEXT NOT NULL,
  created_at    INTEGER NOT NULL
) STRICT;

CREATE TABLE members (                 -- materialized view of auth.* ops
  workspace_id  BLOB NOT NULL,
  replica_id    BLOB NOT NULL,
  user_id       BLOB NOT NULL,
  role          INTEGER NOT NULL,          -- 0 reader 1 editor 2 admin 3 owner
  not_before    INTEGER NOT NULL,          -- HLC
  not_after     INTEGER,                   -- HLC, NULL = no expiry
  granted_by    BLOB NOT NULL,
  granted_hlc   INTEGER NOT NULL,
  cert          BLOB NOT NULL,             -- the signed capability, retained verbatim
  PRIMARY KEY (workspace_id, replica_id)
) STRICT;

CREATE TABLE membership_history (      -- durable, append-only, never compacted
  workspace_id  BLOB NOT NULL,
  seq           INTEGER NOT NULL,          -- per-workspace monotonic (local view order)
  op_id         BLOB NOT NULL,
  kind          TEXT NOT NULL,             -- grant | revoke | rotate | retire | transfer
  subject       BLOB NOT NULL,
  role          INTEGER,
  effective_hlc INTEGER NOT NULL,
  actor         BLOB NOT NULL,
  cert          BLOB NOT NULL,
  PRIMARY KEY (workspace_id, seq)
) STRICT;

CREATE TABLE revocations (
  workspace_id  BLOB NOT NULL,
  replica_id    BLOB NOT NULL,
  effective_hlc INTEGER NOT NULL,          -- ops with hlc >= this are invalid
  reason        TEXT,
  revoked_by    BLOB NOT NULL,
  cert          BLOB NOT NULL,
  PRIMARY KEY (workspace_id, replica_id, effective_hlc)
) STRICT;

CREATE TABLE endpoints (               -- replica_id <-> EndpointId hints, many-to-one
  workspace_id  BLOB NOT NULL,
  replica_id    BLOB NOT NULL,
  endpoint_id   BLOB NOT NULL,
  last_seen     INTEGER,
  relay_url     TEXT,
  PRIMARY KEY (workspace_id, replica_id, endpoint_id)
) STRICT;

-- ---------- the operation log ----------
CREATE TABLE ops (
  op_id         BLOB PRIMARY KEY,          -- 32B BLAKE3 of canonical body -> idempotent
  workspace_id  BLOB NOT NULL,
  replica_id    BLOB NOT NULL,
  seq           INTEGER NOT NULL,          -- monotonic per replica, gapless
  hlc           INTEGER NOT NULL,          -- packed: 48b wall_ms | 16b counter
  schema_ver    INTEGER NOT NULL,
  epoch_id      BLOB NOT NULL,
  kind          TEXT NOT NULL,
  payload       BLOB NOT NULL,
  signature     BLOB NOT NULL,
  received_at   INTEGER NOT NULL,
  applied       INTEGER NOT NULL DEFAULT 0, -- 0 = quarantined (unknown kind/version)
  UNIQUE (workspace_id, replica_id, seq)
) STRICT;
CREATE INDEX ops_by_ws_hlc   ON ops(workspace_id, hlc);
CREATE INDEX ops_unapplied   ON ops(workspace_id, applied) WHERE applied = 0;

CREATE TABLE replica_seq (             -- our own next sequence number
  workspace_id  BLOB PRIMARY KEY,
  next_seq      INTEGER NOT NULL,
  last_hlc      INTEGER NOT NULL       -- for HLC monotonicity across restarts
) STRICT;

CREATE TABLE peer_heads (              -- what WE have from each replica
  workspace_id   BLOB NOT NULL,
  replica_id     BLOB NOT NULL,
  contiguous_seq INTEGER NOT NULL,     -- highest gapless seq we hold
  max_seq        INTEGER NOT NULL,     -- highest seq seen (may exceed contiguous)
  PRIMARY KEY (workspace_id, replica_id)
) STRICT;

CREATE TABLE peer_acks (               -- what a PEER told us it durably has
  workspace_id   BLOB NOT NULL,
  peer_replica   BLOB NOT NULL,        -- who acked
  replica_id     BLOB NOT NULL,        -- whose ops
  acked_seq      INTEGER NOT NULL,
  acked_at       INTEGER NOT NULL,
  PRIMARY KEY (workspace_id, peer_replica, replica_id)
) STRICT;

-- ---------- compaction & snapshots ----------
CREATE TABLE epochs (
  workspace_id  BLOB NOT NULL,
  epoch_id      BLOB NOT NULL,
  parent_epoch  BLOB,
  floor_hlc     INTEGER NOT NULL,      -- ops older than this are no longer accepted
  created_hlc   INTEGER NOT NULL,
  created_by    BLOB NOT NULL,
  snapshot_hash BLOB NOT NULL,         -- BLAKE3 of canonical snapshot bytes
  cert          BLOB NOT NULL,
  PRIMARY KEY (workspace_id, epoch_id)
) STRICT;

CREATE TABLE snapshots (
  workspace_id  BLOB NOT NULL,
  epoch_id      BLOB NOT NULL,
  chunk_no      INTEGER NOT NULL,
  bytes         BLOB NOT NULL,
  PRIMARY KEY (workspace_id, epoch_id, chunk_no)
) STRICT;

-- ---------- attachments ----------
CREATE TABLE attachments (
  workspace_id  BLOB NOT NULL,
  hash          BLOB NOT NULL,         -- BLAKE3-256
  size          INTEGER NOT NULL,
  mime          TEXT,
  state         INTEGER NOT NULL,      -- 0 metadata-only 1 fetching 2 present 3 failed
  refcount      INTEGER NOT NULL DEFAULT 0,
  first_seen    INTEGER NOT NULL,
  last_ref_hlc  INTEGER NOT NULL,
  PRIMARY KEY (workspace_id, hash)
) STRICT;

CREATE TABLE blob_gc_candidates (
  hash          BLOB PRIMARY KEY,
  unreferenced_since INTEGER NOT NULL
) STRICT;

-- ---------- effects (DESIGN.md §7.6) ----------
-- Framework-owned, local-only, never replicated. It lives in the framework
-- migration because the outbox row is written in the same transaction as the
-- state change, which is what closes the crash window between "committed" and
-- "will fire" without a second store.
CREATE TABLE effect_outbox (
  id           INTEGER PRIMARY KEY,
  effect       TEXT NOT NULL,
  idem_key     BLOB NOT NULL,        -- usually op_id || effect name
  payload      BLOB NOT NULL,
  attempts     INTEGER NOT NULL DEFAULT 0,
  next_attempt INTEGER NOT NULL,
  state        INTEGER NOT NULL,     -- 0 pending 1 running 2 done 3 dead
  last_error   TEXT,
  UNIQUE (effect, idem_key)
) STRICT;

-- ---------- versions ----------
CREATE TABLE schema_meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) STRICT;
-- rows: db_migration_version, app_migration_version, app_schema_version,
--       app_schema_min_readable, app_schema_hash, protocol_version,
--       protocol_min, framework_version
