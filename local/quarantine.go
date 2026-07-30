package local

import (
	"context"
	"fmt"
	"log/slog"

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
// now understands. It returns how many were applied.
//
// Replaying in HLC order is not required for correctness — reducers are
// commutative, which is the whole reason a drain is safe at all — but it is
// what makes the change events it produces resemble the order the work
// actually happened in, and it costs nothing.
func (w *Workspace) DrainQuarantine(ctx context.Context) (int, error) {
	return w.impl.drainQuarantine(ctx)
}

func (w *workspaceImpl) drainQuarantine(ctx context.Context) (int, error) {
	rows, err := w.store.Read().QueryContext(ctx,
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops
		  WHERE workspace_id = ? AND applied = 0
		  ORDER BY hlc, replica_id, seq`, w.id)
	if err != nil {
		return 0, fmt.Errorf("local: scan quarantine: %w", err)
	}

	var pending []oplog.Envelope
	for rows.Next() {
		var (
			env                       oplog.Envelope
			opID, replica, epoch, sig []byte
			seq, hlc, schemaVer       int64
		)
		if err := rows.Scan(&opID, &replica, &seq, &hlc, &schemaVer,
			&epoch, &env.Kind, &env.Payload, &sig); err != nil {
			rows.Close()
			return 0, fmt.Errorf("local: read quarantined operation: %w", err)
		}
		copy(env.OpID[:], opID)
		copy(env.ReplicaID[:], replica)
		copy(env.EpochID[:], epoch)
		copy(env.Signature[:], sig)
		env.WorkspaceID = oplog.WorkspaceID(w.id)
		env.Seq = uint64(seq)
		env.HLC = oplog.HLC(hlc)
		env.SchemaVer = uint32(schemaVer)
		pending = append(pending, env)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("local: scan quarantine: %w", err)
	}
	if len(pending) == 0 {
		return 0, nil
	}

	applied := 0
	for _, env := range pending {
		// Still unknown after the upgrade? Leave it. A drain that discarded
		// what it could not interpret would turn "retained for later" into
		// "silently dropped on upgrade", which is the failure quarantine
		// exists to prevent.
		reducer, known := w.app.reducers[env.Kind]
		if !known || env.SchemaVer > reducer.SchemaVersion() {
			continue
		}

		err := w.commit(ctx, func(tx *Tx) error {
			touched, err := reducer.Apply(tx, headerFrom(env), env.Payload)
			if err != nil {
				return err
			}
			// The drain reduces outside tx.apply — the operation is already in
			// the log and steps 1 to 3 have all been settled — so the two things
			// tx.apply would have done for the read model are done here. Without
			// them a drained operation moves materialized state and leaves every
			// state-derived projection behind it, which is the same defect as the
			// remote path had and would be invisible for the same reason.
			tx.record(touched)
			tx.applied++
			_, err = tx.Exec(
				`UPDATE ops SET applied = 1 WHERE op_id = ?`, OpID(env.OpID))
			return err
		})
		if err != nil {
			// One operation that will not reduce must not strand the rest.
			// It stays quarantined and is reported, which is the honest
			// outcome: the data is retained and the problem is visible.
			w.log.Error("quarantined operation still will not apply",
				slog.String("op_id", env.OpID.Short()),
				slog.String("kind", env.Kind),
				slog.String("err", err.Error()))
			continue
		}
		applied++
	}

	if applied > 0 {
		w.log.Info("quarantine drained",
			slog.Int("applied", applied), slog.Int("scanned", len(pending)))
	}
	return applied, nil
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
