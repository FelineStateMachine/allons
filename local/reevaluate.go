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

// DESIGN.md §9.4's retroactive re-evaluation pass: the stolen laptop, and the
// one other arrival that can un-authorize an operation already applied.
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
// # Why a `Revoke` is not the only trigger
//
// §9.4 names the revocation because that is the scenario it is written about,
// and taking the trigger as the whole of the rule cost convergence. There is a
// second arrival that makes an applied operation unauthorized, and it is
// §9.5's usage cap: the enrollments against an invitation are admitted in
// (HLC, op_id) order up to `max_uses`, so an enrollment arriving *below* one
// already admitted takes its seat. Two devices redeeming a single-use link
// across a partition reach that state on purpose — it is the case DESIGN calls
// out — and without this pass they stayed there, each replica admitting
// whichever enrollment it happened to see first, forever. A quarantine is
// recoverable because the drain re-examines it; an admission is only
// recoverable here.
//
// So the trigger is "an operation whose arrival can invalidate one already
// applied", of which this build knows two. Both reach the same three steps: ask
// [Tx.authorize] again about the operations the arrival can have reached,
// un-apply the ones it no longer admits, and recompute. Neither trigger has a
// rule of its own — the answer is auth.Authorize's in both cases, which is what
// keeps the pass from being a second implementation of authorization.
//
// # Termination
//
// A pass runs inside the transaction that applied the arriving operation and
// only ever moves `applied` from 1 to 0. It never applies anything, so no
// reducer runs, so no pass is re-entered: the recursion a trigger could
// otherwise cause does not exist as a code path. Within one pass the candidate
// set is read once and each candidate is examined once, so the work is bounded
// by the operations the arrival reaches.
//
// Across the mesh the enrollment trigger terminates because the order it admits
// by is fixed. Let T be the first `max_uses` enrollments against an invitation
// in (HLC, op_id) order over the operations that will ever exist. An enrollment
// in T has fewer than `max_uses` predecessors *in total*, so its count can never
// reach the cap and it is never un-applied. An enrollment outside T has at least
// `max_uses` predecessors, all in T, so it is un-applied as soon as they have
// all arrived and is never re-admitted afterwards — the drain re-examines it and
// gets the same answer. Each arrival therefore moves the admitted set strictly
// towards T and never away from it, and there is nothing for two enrollments to
// oscillate about: the order between them does not depend on which is applied.
//
// One arrival un-applies at most one enrollment, which is worth stating because
// it bounds the cost rather than the termination. The admitted enrollments below
// a given one number 0, 1, 2, … in order, so inserting one raises every later
// count by exactly one and only the last can cross the cap. The pass does not
// rely on that — it re-asks the question after each un-apply, so it reaches the
// same fixed point from a state no sequence of arrivals could have produced.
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

// withdrawal is one subject whose authority a pass took away, and the operations
// it un-applied on the strength of that.
//
// It exists so the diagnostic and the audit line can name a subject and a moment
// rather than a list of op ids. A revocation produces exactly one; a displaced
// enrollment produces one per device that lost its seat, which is one in every
// case an arrival can construct (see the file comment's bound) and is written as
// a set anyway, because a pass that assumed the count would be wrong in exactly
// the state nobody tests.
type withdrawal struct {
	subject   auth.SubjectKey
	effective auth.HLC
	ops       []string
}

// reevaluate runs §9.4's pass for an operation that has just reduced, and does
// nothing at all for the operations that cannot invalidate one already applied.
//
// It is called from both apply paths — tx.apply and the quarantine drain — for
// the reason the drain's authorization is: a revocation that arrived while this
// build could not interpret it, and drained on upgrade, invalidates exactly the
// same operations as one that arrived today. A pass that ran on only one of the
// two paths would leave a workspace whose state depends on when the revocation
// happened to become readable.
func (tx *Tx) reevaluate(h OpHeader, payload []byte) error {
	switch h.Kind {
	case KindAuthRevoke:
		return tx.reevaluateRevoked(h, payload)
	case KindAuthEnroll:
		return tx.reevaluateDisplaced(h, payload)
	default:
		return nil
	}
}

// reevaluateRevoked is §9.4 as written: the operations of the key a revocation
// names, at or above its effective HLC.
func (tx *Tx) reevaluateRevoked(h OpHeader, payload []byte) error {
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
	candidates, err := tx.opsFrom(v.Subject, v.Effective)
	if err != nil {
		return err
	}
	unapplied, err := tx.unapplyUnauthorized(candidates)
	if err != nil || len(unapplied) == 0 {
		return err
	}
	return tx.unwind(h, "retroactive revocation", []withdrawal{{
		subject:   v.Subject,
		effective: v.Effective,
		ops:       opIDs(unapplied),
	}})
}

// reevaluateDisplaced is the second trigger: an enrollment that has just been
// admitted takes a seat under §9.5's cap, and the enrollments above it in
// (HLC, op_id) order may no longer have one.
//
// Only the enrollments *above* it are examined. The cap counts predecessors, so
// an arrival changes the count of the enrollments that sort after it and of no
// others — asking about the ones below would be asking a question whose answer
// this operation cannot have changed.
func (tx *Tx) reevaluateDisplaced(h OpHeader, payload []byte) error {
	e, err := auth.UnmarshalEnroll(payload)
	if err != nil {
		return fmt.Errorf("local: re-evaluate %s: %w", h.Kind, err)
	}

	candidates, err := tx.enrollmentsAfter(e.InviteID, h)
	if err != nil {
		return err
	}
	displaced, err := tx.unapplyUnauthorized(candidates)
	if err != nil || len(displaced) == 0 {
		return err
	}

	// A device that lost its seat was never a member, so the work it authored
	// from the moment it enrolled is unauthorized too — the same set §9.4 scans
	// for a revoked key, reached by a different route. Asked *after* the
	// enrollment was un-applied, because the membership record it wrote is what
	// the authorization of those operations reads, and asking first would get
	// the answer that was true a moment ago.
	taken := make([]withdrawal, 0, len(displaced))
	for _, env := range displaced {
		w := withdrawal{
			subject:   auth.SubjectKey(env.ReplicaID),
			effective: auth.HLC(env.HLC),
			ops:       []string{env.OpID.String()},
		}
		theirs, err := tx.opsFrom(w.subject, w.effective)
		if err != nil {
			return err
		}
		gone, err := tx.unapplyUnauthorized(theirs)
		if err != nil {
			return err
		}
		w.ops = append(w.ops, opIDs(gone)...)
		taken = append(taken, w)
	}
	return tx.unwind(h, "an enrollment displaced by an earlier redemption of the same invitation", taken)
}

// unapplyUnauthorized asks the apply path's question about each candidate, in
// order, and un-applies the ones the answer no longer admits. It returns those.
//
// Not every candidate is invalidated. A grant authored after a revocation's
// effective HLC re-admits the subject (auth.RevokedAt), and §9.6 grandfathers
// capabilities granted under a losing ownership branch, so "the subject's
// operations above the effective HLC" is a superset of "the operations that are
// no longer authorized". Asking the same question the apply path asks is what
// keeps the two answers the same — this pass must not be a second implementation
// of authorization any more than the drain is.
//
// Each answer is given *after* the un-applies before it, and the interleaving is
// load-bearing rather than incidental: un-applying an enrollment frees the seat
// the next candidate is asking about, so a pass that decided the whole set
// against the state it started in would quarantine every enrollment above the
// arrival instead of the one that lost.
func (tx *Tx) unapplyUnauthorized(candidates []oplog.Envelope) ([]oplog.Envelope, error) {
	var out []oplog.Envelope
	for _, env := range candidates {
		d, err := tx.authorize(headerFrom(env), env.Payload)
		if err != nil {
			return nil, err
		}
		if d.Disposition == auth.Admit {
			continue
		}
		if err := tx.unapply(env); err != nil {
			return nil, err
		}
		out = append(out, env)
	}
	return out, nil
}

// unapply is §9.4's "marks them applied = 0 (quarantined, retained for audit)",
// and the withdrawal of whatever the operation wrote that authorization reads.
//
// Retained is the operative word for the first half — nothing here deletes an
// operation, and they are re-examined by the quarantine drain like any other
// quarantined operation, which is what makes a revocation issued in error
// repairable by a later grant rather than permanent.
//
// The second half is `membership_history`, which local/membership.go calls
// append-only and which is append-only with respect to the *applied* log: every
// row is derived from an operation that applied, the reducer re-inserts it
// verbatim if the drain applies it again (ON CONFLICT DO NOTHING), and a row
// left behind for an un-applied operation is worse than a deleted one in two
// specific ways. It keeps conferring the role — auth.RoleAt reads records, not
// `ops` — so a displaced enrollment would go on making its device a member. And
// §9.5's cap is counted from these rows, so it would go on spending the seat it
// just lost, which is the divergence this pass exists to end.
//
// What it deliberately does not withdraw is the `revocations` row a revoke
// writes. That table is the sync layer's and is not an authorization input
// (local/membership.go), and its key is (workspace, key, effective_hlc) — two
// revocations of one key from one moment share a row, so deleting on behalf of
// one would silently retract the other. An un-applied revocation is rare enough
// and the row is inert enough that leaving it is the safer of the two wrongs;
// it is named here rather than left to be discovered.
func (tx *Tx) unapply(env oplog.Envelope) error {
	if _, err := tx.Exec(`UPDATE ops SET applied = 0 WHERE op_id = ?`, OpID(env.OpID)); err != nil {
		return fmt.Errorf("local: quarantine %s for re-evaluation: %w", env.OpID.Short(), err)
	}

	var subject []byte
	err := tx.QueryRow(`SELECT subject FROM membership_history WHERE workspace_id = ? AND op_id = ?`,
		tx.ws.id, env.OpID[:]).Scan(&subject)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil // an ordinary operation: it wrote no membership record
	case err != nil:
		return fmt.Errorf("local: read the membership record of %s: %w", env.OpID.Short(), err)
	}
	if _, err := tx.Exec(`DELETE FROM membership_history WHERE workspace_id = ? AND op_id = ?`,
		tx.ws.id, env.OpID[:]); err != nil {
		return fmt.Errorf("local: withdraw the membership record of %s: %w", env.OpID.Short(), err)
	}
	var key auth.SubjectKey
	copy(key[:], subject)
	return refreshMember(tx, key)
}

// unwind is the half of the pass both triggers share: the operations are already
// un-applied, and materialized state has to be brought back into step with the
// log that remains.
func (tx *Tx) unwind(h OpHeader, trigger string, taken []withdrawal) error {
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
		for _, w := range taken {
			rec := UnrecoverableRevocation{
				Subject:    w.subject.String(),
				Effective:  uint64(w.effective),
				RevokedBy:  h.OpID.String(),
				EpochFloor: uint64(floor),
				Ops:        w.ops,
				Reason: fmt.Sprintf(
					"%s. The epoch floor is %d, so the log does not reach the whole history of "+
						"the affected entities and this build cannot restore the snapshot that "+
						"stands in for it (snapshots arrive at v0.5.0). %d operations are "+
						"retained unapplied for audit and their effects remain in materialized "+
						"state", trigger, floor, len(w.ops)),
			}
			if err := tx.recordUnrecoverable(rec); err != nil {
				return err
			}
			tx.ws.log.Warn("re-evaluation could not be unwound",
				slog.String("trigger", trigger),
				slog.String("subject", w.subject.Short()),
				slog.Uint64("effective_hlc", uint64(w.effective)),
				slog.Uint64("epoch_floor", uint64(floor)),
				slog.Int("ops", len(w.ops)))
		}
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
	// authored by the un-applied operations — removing it is the point of the
	// pass, not a failure of it. The set is still computed and logged, because
	// "five notes disappeared" is the first thing a user will ask about and the
	// audit record is where the answer has to be.
	removed := missing(before, after)

	for _, w := range taken {
		tx.ws.log.Warn("re-evaluated the operations of a key that lost its authority",
			slog.String("trigger", trigger),
			slog.String("subject", w.subject.Short()),
			slog.String("ordered_by_op", h.OpID.Short()),
			slog.Uint64("effective_hlc", uint64(w.effective)),
			slog.Int("ops_quarantined", len(w.ops)),
			slog.Int("entities_removed", len(removed)))
	}

	// §9.4: "emits local:workspace-changed". Every entity in the workspace may
	// have moved, so this is the event that says so rather than a per-model one.
	tx.Notify(TopicWorkspaceChanged)
	return nil
}

func opIDs(envs []oplog.Envelope) []string {
	out := make([]string, 0, len(envs))
	for _, env := range envs {
		out = append(out, env.OpID.String())
	}
	return out
}

// opsFrom reads the operations a withdrawal of authority reaches: the subject's
// own, at or above the moment its capability stopped covering them, that this
// replica has applied.
//
// Keyed on `replica_id` because that is what "scans `ops` for the subject"
// means — the subject of a revocation is the key that signed the operations,
// and an operation names its author there. It is one seek on the
// (workspace_id, replica_id, seq) unique index followed by a filter, which is
// the shape available; ops_by_ws_hlc does not lead with the replica.
func (tx *Tx) opsFrom(subject auth.SubjectKey, from auth.HLC) ([]oplog.Envelope, error) {
	rows, err := tx.Query(
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops
		  WHERE workspace_id = ? AND replica_id = ? AND hlc >= ? AND applied = 1
		  ORDER BY hlc, seq`,
		tx.ws.id, subject[:], int64(from))
	if err != nil {
		return nil, fmt.Errorf("local: scan the operations a withdrawal of authority reaches: %w", err)
	}
	return scanEnvelopes(rows, tx.ws.id)
}

// enrollmentsAfter reads the applied enrollments against one invitation that
// sort above the given operation in §9.3's (HLC, op_id) order.
//
// Joined through `membership_history` rather than read out of `ops` and decoded,
// because the invitation an enrollment redeems is in its payload and the
// question is "which enrollments spent this invitation" — which is what
// membership_history_invite indexes (0002_identity.sql). Reading `ops` would
// mean decoding every enrollment in the workspace to find the ones that name
// this invitation.
//
// The ordering is the comparison auth.Precedes makes, spelled in SQL because
// SQLite compares blobs by memcmp, which is what a Go comparison of the same
// bytes does. There is one order and this is it written twice, not two orders.
func (tx *Tx) enrollmentsAfter(id auth.InviteID, h OpHeader) ([]oplog.Envelope, error) {
	rows, err := tx.Query(
		`SELECT o.op_id, o.replica_id, o.seq, o.hlc, o.schema_ver, o.epoch_id,
		        o.kind, o.payload, o.signature
		   FROM membership_history m
		   JOIN ops o ON o.workspace_id = m.workspace_id AND o.op_id = m.op_id
		  WHERE m.workspace_id = ? AND m.invite_id = ? AND m.kind = ?
		    AND o.applied = 1
		    AND (m.hlc > ? OR (m.hlc = ? AND m.op_id > ?))
		  ORDER BY m.hlc, m.op_id`,
		tx.ws.id, id[:], KindAuthEnroll, int64(h.HLC), int64(h.HLC), h.OpID[:])
	if err != nil {
		return nil, fmt.Errorf("local: scan the enrollments against invitation %s: %w", id, err)
	}
	return scanEnvelopes(rows, tx.ws.id)
}

// EnrollmentsPreceding implements [auth.EnrollmentOrder] for the durable view:
// how many enrollments against this invitation this replica has admitted that
// sort below (at, op) in §9.3's (HLC, op_id) order.
//
// It belongs beside membershipView's other lookups in local/membership.go and is
// here because that file is another unit's in this change. The cost is
// EnrollmentsBefore's: one seek and a short range scan on the partial
// membership_history_invite index, with the tie-break applied to the rows it
// returns.
//
// The operation's own record is never counted — `op_id < op_id` is false — which
// matters because the pass in this file asks this question about operations that
// have already applied and whose record is therefore already in the table.
func (v *membershipView) EnrollmentsPreceding(id auth.InviteID, at auth.HLC, op auth.OpID) int {
	var n int
	err := v.q.QueryRowContext(v.ctx,
		`SELECT COUNT(*) FROM membership_history
		  WHERE workspace_id = ? AND invite_id = ? AND kind = ?
		    AND (hlc < ? OR (hlc = ? AND op_id < ?))`,
		v.ws, id[:], auth.KindEnroll, int64(at), int64(at), op[:]).Scan(&n)
	if err != nil {
		v.fail(fmt.Errorf("local: count enrollments against invitation %s: %w", id, err))
		// Zero would say "the cap is untouched", which admits an enrollment the
		// cap should have stopped. The largest int says the opposite, and the
		// opposite of admitting is quarantining, which is recoverable.
		return int(^uint(0) >> 1)
	}
	return n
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
