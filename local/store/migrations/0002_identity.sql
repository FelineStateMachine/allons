-- Identity (DESIGN.md §9): the tables §6.1 does not spell, the columns §9.3,
-- §9.5 and §9.6 require, and the first owner of an upgraded workspace.
--
-- Additive only, like every migration (DESIGN.md §6.3, local/store/migrate.go).
-- 0001 is SHA-256 checked on every open and cannot be edited even to correct a
-- comment, so nothing here alters it: this file only adds columns, adds tables,
-- and adds indexes.
--
-- Every table is STRICT for 0001's reason, which is worth repeating because it
-- bites harder here: an ed25519 key silently stored as TEXT is a key that no
-- longer equals itself in a comparison, and a capability lookup that misses
-- reads as "this device was never a member".
--
-- Byte widths in the comments are enforced by the Go scanners in local/id.go,
-- not by SQLite: STRICT constrains storage class, not length.

-- ---------- membership_history gains the columns the rules need ----------
--
-- 0001's membership_history records (kind, subject, role, effective_hlc, actor,
-- cert), which is enough to *show* a membership change and not enough to
-- *decide* one. Every column below is an input to a rule in local/auth that has
-- nowhere else to come from:
--
--   hlc          §9.3 rule 2's ordering key. `effective_hlc` is a revocation's
--                reach, not when a record was authored, and ordering grants by
--                it would let a revoke dated to last year outrank a grant made
--                this morning.
--   author_seq   the genesis test (ROADMAP decision 3): a self-signed grant
--                founds a workspace iff it is operation 1 of its author's log.
--                membership_history.seq is a local view counter, not the
--                envelope's sequence number, so it cannot answer this.
--   subject_user §9.2 Grant.subject_user — the human the issuer asserts the
--                subject belongs to.
--   not_before   §9.3 rule 5's half-open window, evaluated at op HLC. NULL
--   not_after    not_after means no expiry, matching members.not_after.
--   from_key     §9.2 Rotate.old_replica: the key whose authority moved here.
--                Without it a rotation is a record of a key that appeared from
--                nowhere with a role nobody granted it.
--   invite_id    §9.5: "Every enrollment lands in membership_history with the
--                invite_id, so who let this device in is always answerable" —
--                and it is also what makes max_uses countable from replicated
--                state rather than from the issuer's private bookkeeping
--                (ROADMAP decision 4).
--   branch       §9.6: capabilities granted under a losing ownership branch
--                remain valid, and "every one is recorded in membership_history
--                with its branch". The op_id of the last transfer on the chain
--                in force when the record was applied; NULL for the founding
--                branch.
--
-- The NOT NULL columns carry defaults because SQLite requires one to add a NOT
-- NULL column. The default is never reached by real data: nothing in v0.1.0 ever
-- wrote a membership_history row, so the table is empty on every database in the
-- field. The one row this migration inserts wants hlc = 0 and author_seq = 1
-- explicitly, for the reasons given below.
ALTER TABLE membership_history ADD COLUMN hlc          INTEGER NOT NULL DEFAULT 0;
ALTER TABLE membership_history ADD COLUMN author_seq   INTEGER NOT NULL DEFAULT 0;
ALTER TABLE membership_history ADD COLUMN subject_user BLOB;
ALTER TABLE membership_history ADD COLUMN not_before   INTEGER;
ALTER TABLE membership_history ADD COLUMN not_after    INTEGER;
ALTER TABLE membership_history ADD COLUMN from_key     BLOB;
ALTER TABLE membership_history ADD COLUMN invite_id    BLOB;
ALTER TABLE membership_history ADD COLUMN branch       BLOB;

-- One row per operation, enforced rather than assumed.
--
-- A reducer may be called again for an operation already applied — the drain
-- re-applies, and a duplicate delivery reaches step 4 of DESIGN.md §7.4 once but
-- an upgrade's drain reaches it again. membership_history's primary key is
-- (workspace_id, seq) where seq is a local counter, so a second insert of the
-- same operation would be a second row with a new counter: two grants where the
-- log holds one, and — because §9.5's cap is counted from these rows — an
-- invitation that appears twice as used.
CREATE UNIQUE INDEX membership_history_op ON membership_history(workspace_id, op_id);

-- The lookup every authorization decision makes, on the apply path, per
-- operation: the records naming one subject, in HLC order.
--
-- Led by (workspace_id, subject) so the decision costs a seek and a short range
-- scan over the records for that one key — bounded by how many membership
-- operations have ever named it, which is a handful, and independent of how many
-- operations the workspace holds. docs/gate-a.md §7.4 is the reason this is
-- spelled out rather than assumed: the cost that grew there was invisible
-- because the row *counts* were flat, so the property to state is what the
-- statement can seek, not how many rows come back.
CREATE INDEX membership_history_subject ON membership_history(workspace_id, subject, hlc);

-- §9.5's advisory cap, counted from replicated state.
--
-- "Peers refuse enrollments beyond it once they have observed that many" — so
-- the count is COUNT(*) over the enrollments this replica holds for one
-- invitation below an HLC. A counter column would be smaller and would be wrong:
-- an increment is not idempotent under a re-apply, and these rows are.
CREATE INDEX membership_history_invite ON membership_history(workspace_id, invite_id, hlc)
  WHERE invite_id IS NOT NULL;

-- Ownership, §9.3 rule 3: the founding grant and every transfer, which is the
-- whole input to resolving who owns the workspace and whether the chain forked.
--
-- Partial, because these are a handful of rows in a table that grows with every
-- membership change, and the rule needs all of them on every lookup that has to
-- decide whether a revocation names the owner (§9.3 rule 4).
CREATE INDEX membership_history_governance ON membership_history(workspace_id, hlc)
  WHERE kind = 'auth.transfer_owner' OR author_seq = 1;

-- ---------- invitations (DESIGN.md §9.5) ----------
--
-- §6.1 defines no table for invitations and an unredeemed one is not recoverable
-- from membership_history by construction: history records enrollments, and an
-- invitation that nobody has redeemed has produced none. So minting one and then
-- restarting would lose the only copy of a bearer credential already pasted into
-- somebody's chat window, and `allons inspect invites` would have nothing to
-- list.
--
-- **This table does not replicate, at v0.2.0.** The decision and its cost:
--
--   * Replicating it would need either an eighth `auth.*` kind — the vocabulary
--     is frozen (local/vocabulary.go, DESIGN.md §10.2), so there is no eighth —
--     or a new sync frame, which is a protocol change and not this unit's to
--     make.
--   * The cost is exactly the deferral ROADMAP records: a peer that never saw
--     the invitation cannot verify an enrollment against it, so it quarantines
--     the enrollment (local/auth's InviteLookup) until the invitation reaches it
--     by some path. Today the only paths are minting it here and pasting the URL
--     here. §9.5's "any peer can verify" is therefore not yet true, and saying so
--     is better than inventing a wire field for a format about to be frozen.
--   * `body` holds the issuer's own bytes verbatim, so nothing here forecloses
--     replication later: a future frame can carry exactly this blob and a peer
--     can verify the signature over the bytes the admin actually signed.
--
-- There is no column for the private half, and that is a decision rather than an
-- omission: it is a bearer credential, the minting device has no further use for
-- it — the *joining* device signs the enrollment — so a column for it would be a
-- copy of the secret sitting in a file nobody thinks about. An invitation whose
-- URL was lost is replaced by minting another.
--
-- The denormalized columns beside `body` are what `allons inspect invites` and
-- Workspace.Invites render (§3.1). They are derived from `body` and are a cache
-- of it: if the two ever disagree, `body` is right, because `body` is what the
-- signature covers.
CREATE TABLE invites (
  workspace_id  BLOB NOT NULL,
  invite_id     BLOB NOT NULL,             -- 16B, derived from invite_pub
  invite_pub    BLOB NOT NULL,             -- 32B ed25519, the delegated capability
  role          INTEGER NOT NULL,          -- 0 reader 1 editor 2 admin 3 owner
  not_after     INTEGER NOT NULL,          -- HLC; an invitation always expires
  max_uses      INTEGER NOT NULL DEFAULT 0,-- 0 = unbounded; advisory (§9.5)
  issued_by     BLOB NOT NULL,             -- the admin key, from issuer_cert
  issued_hlc    INTEGER NOT NULL,          -- when this replica minted or observed it
  body          BLOB NOT NULL,             -- the signed invitation, retained verbatim
  label         TEXT,                      -- local note, never signed, never replicated
  PRIMARY KEY (workspace_id, invite_id)
) STRICT;

-- Revocation is keyed by public key (ROADMAP decision 5), and an invitation is
-- revoked by revoking `invite_pub`, so this is the join that answers "is this
-- invitation still live" without scanning.
CREATE INDEX invites_by_pub ON invites(workspace_id, invite_pub);

-- ---------- the durable peer block (DESIGN.md §8.4) ----------
--
-- "10 strikes across sessions ⇒ persistent block requiring user action."
-- local/sync/strike.go keeps that count in a map and says so: a restart forgives
-- a peer the user has not forgiven, which makes the second limit — the one that
-- exists precisely so a peer cannot reconnect its way out of the first — worth
-- nothing against anything that can wait.
--
-- Keyed by EndpointId and not by replica, matching the ledger: a strike is
-- usually earned before the handshake has established which replica is talking,
-- and quarantine is something only the network layer can enforce
-- (local/sync/strike.go, DESIGN.md §9.1).
--
-- Created here and written by nothing in this unit. The ledger that fills it is
-- the sync unit's.
CREATE TABLE peer_strikes (
  workspace_id      BLOB NOT NULL,
  endpoint_id       BLOB NOT NULL,         -- 32B iroh EndpointId
  strikes           INTEGER NOT NULL DEFAULT 0,  -- across sessions; never reset by a session
  blocked           INTEGER NOT NULL DEFAULT 0,  -- 0 | 1, cleared only by a user
  quarantined_until INTEGER,               -- unix ms, NULL = not quarantined
  last_reason       TEXT,                  -- the §8.4 strike reason, for the peers panel
  last_strike_at    INTEGER,               -- unix ms
  PRIMARY KEY (workspace_id, endpoint_id)
) STRICT;

-- ---------- the first owner of an upgraded workspace ----------
--
-- ROADMAP decision 3: a workspace's first owner is a self-signed `auth.grant` as
-- operation 1, and "the 0002 migration synthesizes the same grant for the local
-- replica of an upgraded 0.1.0 workspace. One code path, and no 'there are no
-- members yet' special case anywhere in the authorization check."
--
-- **When this fires, and why the condition needs no flag.** A workspace created
-- by v0.2.0 runs its migrations on an empty database — store.Open, then Migrate,
-- and only then is the `workspaces` row written (local/workspace_impl.go) — so
-- both SELECTs below are empty and this inserts nothing. That workspace gets its
-- owner from a real, signed, replicated operation 1, which is the only kind of
-- owner worth having. A workspace created by v0.1.0 already holds both rows, and
-- gets the synthesis. "Has a workspace row and a local identity at migration
-- time" *is* the definition of an upgraded workspace; a schema_meta flag would
-- be a second way to say the same thing and a second way to be wrong.
--
-- **What HLC.** Zero, in three places, each for its own reason:
--
--   not_before = 0 — the capability has to cover every operation already in the
--   log, including the ones authored before the upgrade. A not_before of "now"
--   would leave this replica's entire history authored by a key with no
--   capability at those HLCs, so §9.4's re-evaluation pass and the quarantine
--   drain would find nothing authorized and quarantine the workspace's whole
--   past. This is the value that makes the upgrade a non-event instead of a
--   data-loss event.
--
--   hlc = 0 — the record's authoring HLC sorts below every real operation, so
--   the first genuine `auth.grant` to arrive wins under §9.3 rule 2's
--   (HLC, op_id) ordering and supersedes this one. A synthesized owner should
--   lose to a signed one the moment there is a signed one.
--
--   effective_hlc = 0 — 0001 makes the column NOT NULL and it means "from the
--   beginning of this log" for a grant.
--
-- not_after is NULL: no expiry. §9.4's 90-day default is a capability that
-- renews "automatically while healthy", and nothing renews anything (DESIGN
-- specifies no renewal; ROADMAP carries the deferral). An expiring owner with no
-- renewal mechanism and nobody above them to re-grant is a workspace that locks
-- its own owner out on a timer.
--
-- **What provenance.** There is no operation, so the record says so rather than
-- inventing one:
--
--   op_id = 32 zero bytes — the only value OpID.IsZero() already names as "never
--   a real operation". SQLite cannot compute BLAKE3, and a derived-looking hash
--   that hashes nothing would be worse than an obvious absence.
--
--   cert = the empty blob — nobody signed this. An empty blob fails
--   auth.UnmarshalCert loudly (every field is required, local/auth/wire.go)
--   rather than decoding as a certificate for role 0, which is what 32 zero
--   bytes would do.
--
--   author_seq = 1 and actor = subject — the two conditions besides the
--   signature that make a founding grant unforgeable, asserted here so that
--   local/auth's genesis rule recognises this row with no special case. It is a
--   claim about a log position this replica's real operation 1 already holds,
--   which is exactly why the row goes in membership_history and NOT in `ops`:
--   there is no envelope, no signature, and nothing to replicate. An unsigned
--   row in `ops` would fail verification on the first peer that received it.
--
-- **What this does not do.** It makes *this* replica the owner. A v0.1.0
-- workspace that was paired to a second device gets one such row per device, on
-- that device, and none of them replicates — so after the upgrade each replica
-- holds a capability for itself and none for the other, and new operations from
-- the other quarantine (they are retained and forwarded, ROADMAP decision 1)
-- until an owner emits a real `auth.grant` for it. Already-applied history is
-- untouched. Decision 3 names only the local replica and this migration does
-- only what it names; grandfathering the peers it can see would be inventing a
-- membership rule out of the contents of a hint table.
INSERT INTO membership_history
  (workspace_id, seq, op_id, kind, subject, role, effective_hlc, actor, cert,
   hlc, author_seq, subject_user, not_before, not_after, from_key, invite_id, branch)
SELECT w.workspace_id, 1, zeroblob(32), 'auth.grant', li.replica_id, 3, 0,
       li.replica_id, x'', 0, 1, li.user_id, 0, NULL, NULL, NULL, NULL
  FROM workspaces w, local_identity li;

-- The materialized view of the same fact (0001's `members`), so the members list
-- and `allons inspect` show an owner rather than an empty workspace. It is
-- derived: local/membership.go recomputes it from the records above, and
-- authorization never reads it.
INSERT INTO members
  (workspace_id, replica_id, user_id, role, not_before, not_after, granted_by, granted_hlc, cert)
SELECT w.workspace_id, li.replica_id, li.user_id, 3, 0, NULL, li.replica_id, 0, x''
  FROM workspaces w, local_identity li;
