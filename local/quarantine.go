package local

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// Quarantine is what makes a mixed-version mesh survivable rather than merely
// tolerable (DESIGN.md §10.2).
//
// An operation whose kind this build does not know, or whose schema version is
// beyond what its reducer declares readable, is verified, stored, and
// forwarded — just not reduced. So a three-device household where one laptop
// is a version behind still converges the other two *through* it: verification
// and forwarding need only the envelope, and the envelope's format is governed
// by protocol version, not schema version.
//
// The other half of that bargain is this file. On upgrade, migrations run and
// then the drain re-applies everything stored with applied=0, in HLC order.
// Without it, the operations an old build quarantined would sit there forever
// and the upgrade would silently lose data that was, in fact, safely retained.

// DrainQuarantine re-applies stored-but-unapplied operations that this build
// now understands *and* now authorizes. It returns how many were applied.
//
// Replaying in HLC order is not required for correctness — reducers are
// commutative, which is the whole reason a drain is safe at all — but it is
// what makes the change events it produces resemble the order the work
// actually happened in, and it costs nothing.
func (w *Workspace) DrainQuarantine(ctx context.Context) (int, error) {
	return w.impl.drainQuarantine(ctx)
}

// drainQuarantine is the other half of quarantine, and since v0.2.0 it answers
// two questions per operation rather than one.
//
// # Why the drain authorizes (ROADMAP decision 2)
//
// A v0.1.0 replica has no `auth.*` reducers, so it quarantines every membership
// operation it is handed — and quarantine *forwards*, so the backlog an upgraded
// workspace finds may hold grants, revocations and transfers authored by anyone
// who could reach any peer in the mesh. Registering the reducers without
// authorizing here would open a second entry into them with no check at all: an
// `auth.grant` naming its own author owner, stored by an old build, applied by a
// new one. The check therefore lives at both entry points and is literally the
// same call (tx.authorize), because two implementations of a trust boundary are
// one implementation and one hole.
//
// # The ordering problem, and why it is a fixpoint
//
// Draining changes what is authorized: an `auth.grant` that applies in this pass
// is the reason the operation after it may apply. So a single pass in an
// arbitrary order leaves applicable operations quarantined, and the workspace's
// state then depends on the order rows came back from SQLite.
//
// HLC order is the obvious fix and it is not sufficient. A grant's authority is
// evaluated over its *window*, not over its authoring instant: auth.RoleAt
// admits an operation at HLC 10 on the strength of a grant authored at HLC 100
// whose `not_before` is 0 (local/auth/membership.go, grantedRoleAt). So a
// quarantined grant can authorize an operation *older* than itself, and
// ascending order examines that operation first.
//
// The pass therefore repeats until a pass applies nothing, with the operations
// ordered by (hlc, replica_id, seq) within each pass — ascending order resolves
// the ordinary case in the first pass and keeps the emitted change events in
// something like the order the work happened.
//
// **Termination.** The drain never inserts a row into `ops` and only ever moves
// `applied` from 0 to 1, so the pending set is finite and never grows. Each pass
// either applies at least one operation — strictly shrinking the pending set — or
// applies none, which ends the loop. So the number of passes is bounded by the
// number of operations in the backlog plus one, and the ordinary upgrade costs
// two: one that applies everything and one that confirms there is nothing left.
func (w *workspaceImpl) drainQuarantine(ctx context.Context) (int, error) {
	pending, err := w.quarantined(ctx)
	if err != nil {
		return 0, err
	}
	if len(pending) == 0 {
		return 0, nil
	}
	scanned := len(pending)

	applied := 0
	for len(pending) > 0 {
		progress := 0
		var again []oplog.Envelope

		for _, env := range pending {
			// Still unknown after the upgrade? Leave it. A drain that discarded
			// what it could not interpret would turn "retained for later" into
			// "silently dropped on upgrade", which is the failure quarantine
			// exists to prevent. Dropped from the pending set rather than
			// carried, because no later pass makes a reducer appear.
			reducer, known := w.app.reducers[env.Kind]
			if !known || env.SchemaVer > reducer.SchemaVersion() {
				continue
			}

			outcome, err := w.drainOne(ctx, env, reducer)
			switch {
			case err != nil:
				// One operation that will not reduce must not strand the rest.
				// It stays quarantined and is reported, which is the honest
				// outcome: the data is retained and the problem is visible.
				w.log.Error("quarantined operation still will not apply",
					slog.String("op_id", env.OpID.Short()),
					slog.String("kind", env.Kind),
					slog.String("err", err.Error()))
			case outcome == drainRetry:
				again = append(again, env)
			case outcome == drainApplied:
				applied++
				progress++
			}
		}

		if progress == 0 {
			pending = again
			break
		}
		pending = again
	}

	if applied > 0 {
		w.log.Info("quarantine drained",
			slog.Int("applied", applied), slog.Int("scanned", scanned))
	}
	if len(pending) > 0 {
		// Not an error: an operation whose grant has genuinely not arrived is
		// the case quarantine exists for, and it will drain on the next pass
		// after the grant does. Said out loud because the same line covers the
		// case where the grant is never coming.
		w.log.Info("operations remain quarantined for want of authorization",
			slog.Int("pending", len(pending)))
	}
	return applied, nil
}

// drainOutcome is what one pass did with one operation. It is three-valued for
// the reason auth.Disposition is: "did not apply" and "should be tried again"
// are different statements, and a boolean that conflated them counted a refused
// operation as a drained one — which is a drain that reports work it did not do.
type drainOutcome uint8

const (
	// drainRefused: authorization forbade it, or the disposition was one this
	// build does not know. Not applied, not offered again, and not deleted.
	drainRefused drainOutcome = iota
	// drainApplied: the reducer ran and the row is now marked applied.
	drainApplied
	// drainRetry: quarantined again. A grant this pass has not reached yet may
	// make it applicable, so a later pass sees it.
	drainRetry
)

// drainOne re-applies one quarantined operation and reports what happened.
//
// An operation that is forbidden is not offered again — and is not deleted
// either. Removing it would be a data-loss rule DESIGN does not authorize, and
// the row is what an audit of "what did that peer send us" reads (§9.4's
// "retained for audit").
func (w *workspaceImpl) drainOne(ctx context.Context, env oplog.Envelope, reducer Reducer) (drainOutcome, error) {
	outcome := drainRefused
	err := w.commit(ctx, func(tx *Tx) error {
		// The same question the live path asks, through the same function. See
		// tx.authorize.
		d, err := tx.authorize(headerFrom(env), env.Payload)
		if err != nil {
			return err
		}
		switch d.Disposition {
		case auth.Admit:
		case auth.Forbid:
			w.log.Warn("a quarantined operation is refused and stays unapplied",
				slog.String("op_id", env.OpID.Short()),
				slog.String("kind", env.Kind),
				slog.String("replica", env.ReplicaID.Short()),
				slog.String("reason", d.Reason))
			return nil
		default:
			outcome = drainRetry
			return nil
		}

		touched, err := reducer.Apply(tx, headerFrom(env), env.Payload)
		if err != nil {
			return err
		}
		// The drain reduces outside tx.apply — the operation is already in
		// the log and its duplicate, signature and interpretation checks have
		// all been settled — so the things tx.apply would have done for the read
		// model are done here. Without them a drained operation moves
		// materialized state and leaves every state-derived projection behind
		// it, which is the same defect as the remote path had and would be
		// invisible for the same reason.
		tx.record(touched)
		tx.applied++
		if _, err := tx.Exec(
			`UPDATE ops SET applied = 1 WHERE op_id = ?`, OpID(env.OpID)); err != nil {
			return err
		}
		outcome = drainApplied
		// And §9.4's pass, for the same reason it runs on the live path: a
		// revocation that could not be interpreted when it arrived invalidates
		// exactly the same operations when it finally can be.
		return tx.reevaluate(headerFrom(env), env.Payload)
	})
	if err != nil {
		// The transaction rolled back, so nothing was applied whatever the
		// closure had recorded before it failed.
		return drainRefused, err
	}
	return outcome, nil
}

// quarantined reads the backlog: everything stored unapplied, oldest first.
func (w *workspaceImpl) quarantined(ctx context.Context) ([]oplog.Envelope, error) {
	rows, err := w.store.Read().QueryContext(ctx,
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops
		  WHERE workspace_id = ? AND applied = 0
		  ORDER BY hlc, replica_id, seq`, w.id)
	if err != nil {
		return nil, fmt.Errorf("local: scan quarantine: %w", err)
	}
	envs, err := scanEnvelopes(rows, w.id)
	if err != nil {
		return nil, fmt.Errorf("local: scan quarantine: %w", err)
	}
	return envs, nil
}

// QuarantineCount reports how many operations are stored but unapplied,
// grouped by kind and schema version. This is what the inspector's quarantine
// panel renders and what the diagnostics bundle records — counts only, never
// payloads (DESIGN.md §14.4).
func (w *Workspace) QuarantineCount(ctx context.Context) (map[QuarantineKey]int, error) {
	rows, err := w.impl.store.Read().QueryContext(ctx,
		`SELECT kind, schema_ver, COUNT(*) FROM ops
		  WHERE workspace_id = ? AND applied = 0
		  GROUP BY kind, schema_ver`, w.impl.id)
	if err != nil {
		return nil, fmt.Errorf("local: count quarantine: %w", err)
	}
	defer rows.Close()

	out := map[QuarantineKey]int{}
	for rows.Next() {
		var k QuarantineKey
		var n int
		if err := rows.Scan(&k.Kind, &k.SchemaVersion, &n); err != nil {
			return nil, err
		}
		out[k] = n
	}
	return out, rows.Err()
}

// QuarantineKey groups quarantined operations the way the inspector shows
// them: by what could not be interpreted, never by who sent it.
type QuarantineKey struct {
	Kind          string
	SchemaVersion uint32
}
