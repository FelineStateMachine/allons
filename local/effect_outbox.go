package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// The outbox is the durable half of DESIGN.md §7.6. Nothing here dispatches;
// everything here runs inside somebody else's transaction.
//
// The one property worth stating plainly: a row is written in the *same*
// SQLite transaction as the state change that caused it. There is no instant
// at which the operation is durable and the effect is not queued, so a process
// killed between committing and dispatching finds the work waiting rather than
// losing it. A second store — a file, a queue, a channel — would reopen
// exactly the window this closes, and would then need its own consistency
// story with the database.

// queueEffect writes one outbox row inside the caller's transaction.
//
// ON CONFLICT DO NOTHING against UNIQUE (effect, idem_key) is what makes
// duplicate operation delivery free: the same operation arriving twice — once
// from a peer, once from an anti-entropy round — queues one row and therefore
// runs one effect. That constraint, not any check in the dispatcher, is what
// makes the whole path idempotent.
func (w *workspaceImpl) queueEffect(tx *Tx, effect string, idemKey, payload []byte) error {
	if effect == "" {
		return errors.New("local: queue an effect with no name")
	}
	if len(idemKey) == 0 {
		// An empty key would collide with every other queue of the same
		// effect, so the second one would silently vanish into the UNIQUE
		// constraint. Refusing is the only way that stays visible.
		return fmt.Errorf("local: effect %q was queued with an empty idem_key — "+
			"it is half of the outbox's uniqueness key, so every queue of %q would "+
			"collapse into one row", effect, effect)
	}
	if _, known := w.app.effectIndex[effect]; !known {
		return fmt.Errorf("local: no effect named %q is registered — "+
			"register it with App.UseEffects before anything queues it", effect)
	}
	if payload == nil {
		payload = []byte{}
	}

	res, err := tx.sqlTx.ExecContext(tx.ctx,
		`INSERT INTO effect_outbox (effect, idem_key, payload, attempts, next_attempt, state)
		 VALUES (?, ?, ?, 0, ?, ?)
		 ON CONFLICT (effect, idem_key) DO NOTHING`,
		effect, idemKey, payload, w.app.now().UnixMilli(), int(EffectPending))
	if err != nil {
		return fmt.Errorf("local: queue effect %s: %w", effect, err)
	}

	// Only a row that actually landed is worth waking the dispatcher for. A
	// conflict means the work is already queued or already done, and waking a
	// sleeping goroutine to rediscover that costs a query per duplicate.
	if n, err := res.RowsAffected(); err == nil && n > 0 {
		if d := w.effects.Load(); d != nil {
			d.queued.Store(true)
		}
	}
	return nil
}

// queueScopedEffects queues every registered effect whose scope matches this
// operation. It runs inside the apply transaction, after the reducer, so the
// effect and the state change it describes are one atomic write (DESIGN.md
// §7.6).
//
// The scope check is the whole reason effects are not simply hung off a
// reducer: an operation applies on every replica, so an unscoped effect would
// send the same invitation email once per device in the mesh.
func (tx *Tx) queueScopedEffects(env oplog.Envelope) error {
	app := tx.ws.app
	if len(app.effects) == 0 {
		return nil
	}
	authored := ReplicaID(env.ReplicaID) == tx.ws.replicaID

	for _, e := range app.effects {
		if e.Scope() == OnLocalCommit && !authored {
			continue
		}
		// The op payload travels with the row so that the record stays
		// self-contained: an effect that runs an hour after a restart must not
		// depend on the operation still being in the log, which compaction
		// (DESIGN.md §12.4) does not guarantee.
		if err := tx.ws.queueEffect(tx, e.Name(),
			defaultIdemKey(OpID(env.OpID), e.Name()), env.Payload); err != nil {
			return err
		}
	}
	return nil
}

// defaultIdemKey is DESIGN.md §7.6's op_id ‖ effect name. Deriving it rather
// than generating one is what makes the uniqueness constraint mean "this work,
// for this operation" across restarts and across duplicate delivery.
func defaultIdemKey(op OpID, effect string) []byte {
	k := make([]byte, 0, len(op)+len(effect))
	k = append(k, op[:]...)
	return append(k, effect...)
}

// opFromIdemKey recovers the operation a row was queued for. The check is
// exact rather than a prefix guess: a key that is not byte-for-byte
// defaultIdemKey's output came from a hand-written Queue and names no
// operation, and inventing one for it would put a wrong op_id in the log.
func opFromIdemKey(idemKey []byte, effect string) (OpID, bool) {
	var op OpID
	if len(idemKey) != len(op)+len(effect) {
		return OpID{}, false
	}
	if string(idemKey[len(op):]) != effect {
		return OpID{}, false
	}
	copy(op[:], idemKey)
	return op, true
}

// loadOpHeader fills in the operation an outbox row came from. A missing row
// is not an error: the operation may have been compacted away, and the effect
// still has its payload and its idem key, which is what Run is written
// against.
func loadOpHeader(tx *sql.Tx, ws *workspaceImpl, op OpID) OpHeader {
	h := OpHeader{OpID: op, WorkspaceID: ws.id}
	var (
		replica          ReplicaID
		epoch            []byte
		seq, hlc, schema int64
	)
	err := tx.QueryRow(
		`SELECT replica_id, seq, hlc, schema_ver, epoch_id, kind FROM ops WHERE op_id = ?`,
		op).Scan(&replica, &seq, &hlc, &schema, &epoch, &h.Kind)
	if err != nil {
		return OpHeader{OpID: op, WorkspaceID: ws.id}
	}
	h.ReplicaID = replica
	h.Seq = uint64(seq)
	h.HLC = HLC(hlc)
	h.SchemaVer = uint32(schema)
	copy(h.EpochID[:], epoch)
	return h
}

// ── diagnostics ─────────────────────────────────────────────────────────────

// DeadEffect is one exhausted outbox row: enough to name the work that never
// happened, and never its payload (DESIGN.md §14.4).
type DeadEffect struct {
	// ID is the outbox row, which is what a retry action targets.
	ID int64
	// Effect is the effect's name.
	Effect string
	// IdemKey is the key the effect would have presented to whatever external
	// system it talks to.
	IdemKey []byte
	// Attempts is how many tries it took to give up.
	Attempts int
	// LastError is the final failure, as the effect reported it.
	LastError string
}

// EffectStatus is the outbox at a glance: what the inspector's queues panel
// renders (DESIGN.md §14.5) and what makes §7.6's dead-letter policy mean
// something. A classification nothing surfaces is a classification nobody acts
// on.
type EffectStatus struct {
	// Pending is queued work waiting for its next attempt.
	Pending int
	// Running is claimed by the dispatcher right now.
	Running int
	// Done succeeded and has not yet been swept.
	Done int
	// Dead exhausted its retries.
	Dead int

	// UserVisible are the dead letters whose effect returns true from
	// UserVisible: consequential and silent, the invite email that never
	// sent. These earn a persistent, dismissible notification.
	UserVisible []DeadEffect

	// Silent are the rest: background work that the next apply will queue
	// again. These are diagnostics only.
	Silent []DeadEffect
}

// EffectStatus reports the outbox's depth and its dead letters, split the way
// DESIGN.md §7.6 classifies them.
func (w *Workspace) EffectStatus(ctx context.Context) (EffectStatus, error) {
	return w.impl.effectStatus(ctx)
}

func (w *workspaceImpl) effectStatus(ctx context.Context) (EffectStatus, error) {
	var st EffectStatus

	rows, err := w.store.Read().QueryContext(ctx,
		`SELECT state, COUNT(*) FROM effect_outbox GROUP BY state`)
	if err != nil {
		return st, fmt.Errorf("local: read effect outbox depth: %w", err)
	}
	for rows.Next() {
		var state, n int
		if err := rows.Scan(&state, &n); err != nil {
			rows.Close()
			return st, err
		}
		switch EffectState(state) {
		case EffectPending:
			st.Pending = n
		case EffectRunning:
			st.Running = n
		case EffectDone:
			st.Done = n
		case EffectDead:
			st.Dead = n
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, fmt.Errorf("local: read effect outbox depth: %w", err)
	}
	if st.Dead == 0 {
		return st, nil
	}

	dead, err := w.store.Read().QueryContext(ctx,
		`SELECT id, effect, idem_key, attempts, COALESCE(last_error, '')
		   FROM effect_outbox WHERE state = ? ORDER BY id`, int(EffectDead))
	if err != nil {
		return st, fmt.Errorf("local: read effect dead letters: %w", err)
	}
	defer dead.Close()

	for dead.Next() {
		var d DeadEffect
		if err := dead.Scan(&d.ID, &d.Effect, &d.IdemKey, &d.Attempts, &d.LastError); err != nil {
			return st, err
		}
		// An effect this build no longer registers cannot offer a retry action
		// and cannot state its own classification, so it goes to diagnostics.
		// Claiming a notification on its behalf would promise the user a
		// button that does nothing.
		e, known := w.app.effectIndex[d.Effect]
		if known && e.UserVisible() {
			st.UserVisible = append(st.UserVisible, d)
		} else {
			st.Silent = append(st.Silent, d)
		}
	}
	return st, dead.Err()
}
