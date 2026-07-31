package local

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// DESIGN.md §9.4's retroactive re-evaluation pass: the stolen laptop.
//
// "Mallory's laptop is stolen at T; the admin revokes at T+1h with
// `effective_hlc = T`; but Bob already applied Mallory's ops from T+30m." The
// revocation is an ordinary operation and it converges on its own — every
// replica agrees Mallory was revoked from T. What does not happen on its own is
// the unwinding: Bob's materialized state still contains the thirty minutes of
// writes that the revocation says were never authorized.
//
// §9.4 says exactly what to do about it:
//
//	On applying a `Revoke` with `effective_hlc < now`, the engine runs a
//	re-evaluation pass: it scans `ops` for the subject with `hlc ≥
//	effective_hlc`, marks them `applied = 0` (quarantined, retained for audit),
//	and recomputes the affected entities from the log — bounded by the current
//	epoch … It runs in one transaction, emits `local:workspace-changed`, and
//	logs an audit record.
//
// # Why the recompute is not scoped to the affected entities
//
// It cannot be, and the reason is a property the rest of the design depends on.
// The only thing that can say which rows an operation wrote is the reducer's
// [Touched] report, and a reducer re-applied for an operation already in the
// state reports *nothing*: "the merge comparison makes a re-apply a no-op rather
// than a duplicate effect" (local/reduce.go). So the set of entities Mallory's
// operations touched is not recoverable by re-running them — by construction,
// not by omission — and there is no operation-to-entity index to consult
// (0001_framework.sql has none, and adding one is a schema change this unit does
// not own).
//
// What is recoverable is the whole write model, because that is what a log
// *is*: clear the tables the fingerprint covers and replay every operation that
// remains applied, in HLC order. The result is exactly the state a replica that
// never received Mallory's operations would hold, which is the state §9.4 is
// asking for. It costs a replay of the epoch rather than of a handful of rows,
// and DESIGN's own bound is the epoch ("bounded by compaction, not by history
// length"). It runs when a revocation actually un-applies something, which is a
// human-triggered event on the order of a stolen device.
//
// # The limitation, stated rather than smoothed over
//
// "Entities whose entire history is below the epoch floor cannot be recomputed;
// those are reported in the diagnostics bundle as 'unrecoverable retroactive
// revocation' with the list of affected IDs. This is an honest limitation,
// surfaced, not hidden."
//
// Below the floor the operations are gone and the state that stands in for them
// is a snapshot (§12.1). This build has no snapshot restore — snapshots are
// v0.5.0 — so when the floor is above zero a replay cannot reconstruct anything
// at all, and clearing the tables would destroy history it cannot rebuild. The
// pass therefore refuses to recompute in that case, marks the operations
// `applied = 0` as §9.4 requires, and records an unrecoverable-retroactive-
// revocation diagnostic naming the operations. It does not half-succeed and it
// does not pretend: DESIGN describes the report, and the report is what a
// replica with a compacted log gets.

// metaKeyUnrecoverable is where the unrecoverable-retroactive-revocation
// diagnostics accumulate.
//
// `schema_meta` is a key/value table and this is a list of records, which is not
// what a key/value table is for. It is used anyway because the alternative is a
// new table, and 0001 and 0002 are another unit's files — writing rows is in
// this unit's scope and adding DDL is not. The shape is JSON so that whatever
// assembles §14.4's diagnostics bundle reads it without a migration, and
// [Workspace.UnrecoverableRevocations] is the accessor so that no caller has to
// know the key or the encoding.
const metaKeyUnrecoverable = "reevaluation_unrecoverable"

// UnrecoverableRevocation is one report of §9.4's honest limitation: a
// retroactive revocation whose effects could not be unwound from the log.
//
// It is durable because the condition is durable. The operations stay
// `applied = 0`, the materialized state stays as it was, and the two disagree
// until somebody with the missing history repairs it — so a report that lived
// only in a log line would be gone by the time anybody asked.
type UnrecoverableRevocation struct {
	// Subject is the revoked key.
	Subject string `json:"subject"`
	// Effective is the revocation's effective HLC: the moment from which the
	// subject's operations no longer count.
	Effective uint64 `json:"effective_hlc"`
	// RevokedBy is the operation that ordered the re-evaluation.
	RevokedBy string `json:"revoked_by_op"`
	// EpochFloor is the floor that made the recompute impossible.
	EpochFloor uint64 `json:"epoch_floor"`
	// Ops are the operations marked `applied = 0` whose effects remain in
	// materialized state.
	Ops []string `json:"ops"`
	// Entities are the affected entity ids where they could be named. It is
	// empty when the pass could not enumerate them, which is the case §9.4's
	// "entire history below the floor" produces: without the operations there
	// is nothing to read an entity id out of. An empty list beside a non-empty
	// Ops is therefore a statement, not a missing field.
	Entities []string `json:"entities"`
	// Reason is prose for the bundle and the inspector row.
	Reason string `json:"reason"`
}

// UnrecoverableRevocations returns every unrecoverable retroactive revocation
// this workspace has recorded, oldest first. It is what §14.4's diagnostics
// bundle reports and what an inspector panel renders.
func (w *Workspace) UnrecoverableRevocations(ctx context.Context) ([]UnrecoverableRevocation, error) {
	var raw string
	err := w.impl.store.Read().QueryRowContext(ctx,
		`SELECT value FROM schema_meta WHERE key = ?`, metaKeyUnrecoverable).Scan(&raw)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("local: read the retroactive-revocation diagnostics: %w", err)
	}
	var out []UnrecoverableRevocation
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, fmt.Errorf("local: decode the retroactive-revocation diagnostics: %w", err)
	}
	return out, nil
}

// reevaluate runs §9.4's pass for an operation that has just reduced, and does
// nothing at all for the operations that are not a revocation.
//
// It is called from both apply paths — tx.apply and the quarantine drain — for
// the reason the drain's authorization is: a revocation that arrived while this
// build could not interpret it, and drained on upgrade, invalidates exactly the
// same operations as one that arrived today. A pass that ran on only one of the
// two paths would leave a workspace whose state depends on when the revocation
// happened to become readable.
func (tx *Tx) reevaluate(h OpHeader, payload []byte) error {
	if h.Kind != KindAuthRevoke {
		return nil
	}
	v, err := auth.UnmarshalRevoke(payload)
	if err != nil {
		// Unreachable: the reducer decoded the same bytes a moment ago, and
		// auth.Authorize decoded them before that. Reported rather than
		// ignored, because the three disagreeing means one of them is wrong.
		return fmt.Errorf("local: re-evaluate %s: %w", h.Kind, err)
	}

	// The scan is not conditioned on `effective_hlc < now`, and the departure is
	// deliberate. §9.4's condition describes the case it is worried about — a
	// revocation reaching backwards — but the set that matters is the one the
	// query names: the subject's operations at or above the effective HLC that
	// this replica has already applied. Operations arrive out of order (§7.1's
	// "any peer can relay any op"), so a revocation effective *now* can still
	// find applied operations above it, delivered early by a third peer. Running
	// the query always costs one indexed lookup that usually returns nothing;
	// conditioning it on the literal sentence would leave those applied.
	candidates, err := tx.opsReachedBy(v)
	if err != nil {
		return err
	}
	if len(candidates) == 0 {
		return nil
	}

	// Not every candidate is invalidated. A grant authored after the
	// revocation's effective HLC re-admits the subject (auth.RevokedAt), and
	// §9.6 grandfathers capabilities granted under a losing ownership branch, so
	// "the subject's operations above the effective HLC" is a superset of "the
	// operations that are no longer authorized". Asking the same question the
	// apply path asks is what keeps the two answers the same — this pass must
	// not be a second implementation of authorization any more than the drain is.
	var doomed []oplog.Envelope
	for _, env := range candidates {
		d, err := tx.authorize(headerFrom(env), env.Payload)
		if err != nil {
			return err
		}
		if d.Disposition != auth.Admit {
			doomed = append(doomed, env)
		}
	}
	if len(doomed) == 0 {
		return nil
	}

	// §9.4: "marks them applied = 0 (quarantined, retained for audit)". Retained
	// is the operative word — nothing here deletes an operation. They are
	// re-examined by the quarantine drain like any other quarantined operation,
	// which is what makes a revocation issued in error repairable by a later
	// grant rather than permanent.
	ids := make([]string, 0, len(doomed))
	for _, env := range doomed {
		if _, err := tx.Exec(`UPDATE ops SET applied = 0 WHERE op_id = ?`, OpID(env.OpID)); err != nil {
			return fmt.Errorf("local: quarantine %s for retroactive revocation: %w",
				env.OpID.Short(), err)
		}
		ids = append(ids, env.OpID.String())
	}

	view := newMembershipView(tx.ctx, tx.sqlTx, tx.ws.id)
	floor := view.EpochFloor()
	if err := view.Err(); err != nil {
		return err
	}

	if floor != 0 {
		// The honest refusal. See the file comment: below the floor the
		// operations are gone and the state standing in for them is a snapshot
		// this build cannot restore (v0.5.0). Clearing the write model would
		// destroy exactly the history that cannot be rebuilt, so the pass stops
		// here, and says so where somebody will find it.
		rec := UnrecoverableRevocation{
			Subject:    auth.SubjectKey(v.Subject).String(),
			Effective:  uint64(v.Effective),
			RevokedBy:  h.OpID.String(),
			EpochFloor: uint64(floor),
			Ops:        ids,
			Reason: fmt.Sprintf(
				"the epoch floor is %d, so the log does not reach the whole history of the "+
					"affected entities and this build cannot restore the snapshot that stands "+
					"in for it (snapshots arrive at v0.5.0). %d operations are retained "+
					"unapplied for audit and their effects remain in materialized state",
				floor, len(ids)),
		}
		if err := tx.recordUnrecoverable(rec); err != nil {
			return err
		}
		tx.ws.log.Warn("retroactive revocation could not be unwound",
			slog.String("subject", auth.SubjectKey(v.Subject).Short()),
			slog.Uint64("effective_hlc", uint64(v.Effective)),
			slog.Uint64("epoch_floor", uint64(floor)),
			slog.Int("ops", len(ids)))
		tx.Notify(TopicWorkspaceChanged)
		return nil
	}

	before, err := tx.writeModelEntities()
	if err != nil {
		return err
	}
	if err := tx.rebuildWriteModel(HLC(floor)); err != nil {
		return err
	}
	after, err := tx.writeModelEntities()
	if err != nil {
		return err
	}

	// What the rebuild did not bring back. With a floor of zero the log is
	// complete, so an entity that is gone is one whose whole history was
	// authored by the revoked key — removing it is the point of the pass, not a
	// failure of it. The set is still computed and logged, because "five notes
	// disappeared" is the first thing a user will ask about and the audit record
	// is where the answer has to be.
	removed := missing(before, after)

	tx.ws.log.Warn("retroactive revocation re-evaluated",
		slog.String("subject", auth.SubjectKey(v.Subject).Short()),
		slog.String("revoked_by_op", h.OpID.Short()),
		slog.Uint64("effective_hlc", uint64(v.Effective)),
		slog.Int("ops_quarantined", len(ids)),
		slog.Int("entities_removed", len(removed)),
		slog.String("reason", v.Reason))

	// §9.4: "emits local:workspace-changed". Every entity in the workspace may
	// have moved, so this is the event that says so rather than a per-model one.
	tx.Notify(TopicWorkspaceChanged)
	return nil
}

// opsReachedBy reads the operations a revocation reaches: the subject's own, at
// or above the effective HLC, that this replica has applied.
//
// Keyed on `replica_id` because that is what "scans `ops` for the subject"
// means — the subject of a revocation is the key that signed the operations,
// and an operation names its author there. It is one seek on the
// (workspace_id, replica_id, seq) unique index followed by a filter, which is
// the shape available; ops_by_ws_hlc does not lead with the replica.
func (tx *Tx) opsReachedBy(v auth.Revoke) ([]oplog.Envelope, error) {
	rows, err := tx.Query(
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops
		  WHERE workspace_id = ? AND replica_id = ? AND hlc >= ? AND applied = 1
		  ORDER BY hlc, seq`,
		tx.ws.id, v.Subject[:], int64(v.Effective))
	if err != nil {
		return nil, fmt.Errorf("local: scan the operations a revocation reaches: %w", err)
	}
	return scanEnvelopes(rows, tx.ws.id)
}

// rebuildWriteModel clears the tables the fingerprint covers and replays every
// operation that is still applied, in HLC order.
//
// The fingerprint's table list is the write model's own definition of itself —
// "materialized CRDT state and its merge metadata", generated rather than
// discovered, deliberately excluding projections (local/fingerprint.go). Using
// it here means the set of tables this clears is exactly the set two replicas
// compare when they assert they have converged: a table missing from one is
// missing from the other, and a workspace that got that wrong is already failing
// its convergence test for the same reason.
//
// Replay order is (hlc, replica_id, seq), which is the order §10.2's drain uses
// and for the same reason: reducers are commutative, so order is not required
// for correctness, and the operations that are *not* commutative under replay —
// a counter's `pos = pos + excluded.pos` — are safe here precisely because the
// tables were cleared first and each operation is replayed exactly once.
func (tx *Tx) rebuildWriteModel(floor HLC) error {
	for _, t := range tx.ws.app.cfg.Schema.Fingerprint {
		if _, err := tx.Exec(
			`DELETE FROM `+quoteIdent(t.Table)+` WHERE workspace_id = ?`, tx.ws.id); err != nil {
			return fmt.Errorf("local: clear %s for a retroactive revocation: %w", t.Table, err)
		}
	}

	rows, err := tx.Query(
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops
		  WHERE workspace_id = ? AND applied = 1 AND hlc >= ?
		  ORDER BY hlc, replica_id, seq`, tx.ws.id, int64(floor))
	if err != nil {
		return fmt.Errorf("local: read the log for a retroactive revocation: %w", err)
	}
	envs, err := scanEnvelopes(rows, tx.ws.id)
	if err != nil {
		return err
	}

	for _, env := range envs {
		reducer, known := tx.ws.app.reducers[env.Kind]
		if !known || env.SchemaVer > reducer.SchemaVersion() {
			// An applied operation this build cannot reduce is a contradiction —
			// step 4 of tx.apply cannot have let it through — but a rebuild that
			// silently skipped one would produce a state nothing else in the
			// system agrees with. Reported, and the transaction takes the
			// revocation down with it.
			return fmt.Errorf(
				"local: %s is applied and this build has no reducer for %s, so the write model "+
					"cannot be recomputed from the log", env.OpID.Short(), env.Kind)
		}
		if _, err := reducer.Apply(tx, headerFrom(env), env.Payload); err != nil {
			return fmt.Errorf("local: replay %s (%s): %w", env.OpID.Short(), env.Kind, err)
		}
	}

	// The rebuild rewrote every row of the write model, so no enumeration of
	// entities could describe what a state-derived projection has to refresh.
	// This is [TouchedEverything]'s case exactly: a full recompute, which is
	// expensive and never wrong (local/tx.go, touchedAll).
	tx.record(TouchedEverything())
	tx.applied += len(envs)
	return nil
}

// writeModelEntities reads the entity ids present in the write model, per table.
//
// Every generated write-model table carries the entity's `id` — the model's own
// table and the side tables an or-set or a counter field materializes into
// (examples/notes/gen/fingerprint.go). A table that has no such column is not
// keyed by entity and cannot contribute an id; it is skipped rather than
// guessed at, because the only use of this set is a report and a report that
// invented an id would be worse than one that omitted a table.
func (tx *Tx) writeModelEntities() (map[string]struct{}, error) {
	out := map[string]struct{}{}
	for _, t := range tx.ws.app.cfg.Schema.Fingerprint {
		has, err := tx.hasIDColumn(t.Table)
		if err != nil {
			return nil, err
		}
		if !has {
			continue
		}
		rows, err := tx.Query(
			`SELECT DISTINCT id FROM `+quoteIdent(t.Table)+` WHERE workspace_id = ?`, tx.ws.id)
		if err != nil {
			return nil, fmt.Errorf("local: read the entities in %s: %w", t.Table, err)
		}
		for rows.Next() {
			var id []byte
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("local: read the entities in %s: %w", t.Table, err)
			}
			var ref ID
			copy(ref[:], id)
			out[ref.String()] = struct{}{}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, fmt.Errorf("local: read the entities in %s: %w", t.Table, err)
		}
	}
	return out, nil
}

func (tx *Tx) hasIDColumn(table string) (bool, error) {
	rows, err := tx.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return false, fmt.Errorf("local: read the columns of %s: %w", table, err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return false, fmt.Errorf("local: read the columns of %s: %w", table, err)
		}
		if name == "id" {
			return true, nil
		}
	}
	return false, rows.Err()
}

// recordUnrecoverable appends one diagnostic, keeping the ones already there.
func (tx *Tx) recordUnrecoverable(rec UnrecoverableRevocation) error {
	var raw string
	err := tx.QueryRow(`SELECT value FROM schema_meta WHERE key = ?`, metaKeyUnrecoverable).Scan(&raw)
	var held []UnrecoverableRevocation
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return fmt.Errorf("local: read the retroactive-revocation diagnostics: %w", err)
	default:
		if err := json.Unmarshal([]byte(raw), &held); err != nil {
			return fmt.Errorf("local: decode the retroactive-revocation diagnostics: %w", err)
		}
	}
	held = append(held, rec)
	encoded, err := json.Marshal(held)
	if err != nil {
		return fmt.Errorf("local: encode the retroactive-revocation diagnostics: %w", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO schema_meta (key, value) VALUES (?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
		metaKeyUnrecoverable, string(encoded)); err != nil {
		return fmt.Errorf("local: record the retroactive-revocation diagnostics: %w", err)
	}
	return nil
}

// missing returns the sorted ids in before and not in after.
func missing(before, after map[string]struct{}) []string {
	var out []string
	for id := range before {
		if _, still := after[id]; !still {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// scanEnvelopes reads the nine columns every operation read in this package
// selects, in that order, so the projection and the scanner cannot drift apart.
func scanEnvelopes(rows *sql.Rows, ws WorkspaceID) ([]oplog.Envelope, error) {
	defer rows.Close()

	var out []oplog.Envelope
	for rows.Next() {
		var (
			env                       oplog.Envelope
			opID, replica, epoch, sig []byte
			seq, hlc, schemaVer       int64
		)
		if err := rows.Scan(&opID, &replica, &seq, &hlc, &schemaVer,
			&epoch, &env.Kind, &env.Payload, &sig); err != nil {
			return nil, fmt.Errorf("local: read an operation: %w", err)
		}
		copy(env.OpID[:], opID)
		copy(env.ReplicaID[:], replica)
		copy(env.EpochID[:], epoch)
		copy(env.Signature[:], sig)
		env.WorkspaceID = oplog.WorkspaceID(ws)
		env.Seq = uint64(seq)
		env.HLC = oplog.HLC(hlc)
		env.SchemaVer = uint32(schemaVer)
		out = append(out, env)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("local: read operations: %w", err)
	}
	return out, nil
}

// quoteIdent quotes a table name for interpolation into a statement.
//
// The names come from the generated fingerprint rather than from user input, so
// this is not a defence against an injected string; it is a defence against a
// table called `order` failing to parse, and against the day somebody hands this
// a name from somewhere less trustworthy. A name containing a double quote is
// refused by the doubling rather than escaped past.
func quoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
