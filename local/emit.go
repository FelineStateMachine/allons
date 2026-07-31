package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// The write path, entire.
//
//	repository method → Emit → sign → append to ops → reducer → materialized state
//
// A repository does not write rows. It emits an operation, and the reducer
// writes. That is not indirection for its own sake: it is what makes a local
// write and a remote write the same event, so state after a local commit is
// exactly what a peer applying the same operation arrives at (DESIGN.md rule 2,
// §7.4).
//
// The temptation this design exists to refuse is a fast path — write the row
// directly *and* append the operation, since we already know the answer. That
// is two writers, and two writers is where divergence lives: the moment the
// direct path and the reducer disagree about anything, one replica is wrong and
// nothing detects it short of a fingerprint mismatch.

// Emit signs an operation, appends it to the log, and reduces it into
// materialized state, all inside the caller's transaction.
//
// Used by generated code. Authors reach this through a typed repository, whose
// options make an impossible mutation fail to compile.
func (tx *Tx) Emit(kind string, payload []byte) (OpID, error) {
	if err := oplog.ValidateKind(kind); err != nil {
		return OpID{}, err
	}
	// Application code may not author framework vocabulary.
	//
	// Without this the hole is quiet and it widens with time: `auth.grant` has no
	// reducer today, so emitting one is stored unapplied at step 3 below — and
	// quarantine *forwards*. The operation is signed by this replica, so at
	// v0.2.0, when peers do have a membership reducer, they would reduce an
	// application-authored grant as a real one. The freeze is what makes that
	// predictable enough to close now rather than discover then.
	if FrameworkKind(kind) {
		return OpID{}, Reject(ReasonUnauthorized,
			fmt.Sprintf("%s is framework vocabulary and cannot be emitted by an application"+
				"\n  The %s namespace is reserved (see `allons protocol-check --vocabulary`).",
				kind, KindNamespace(kind)))
	}
	return tx.emitAny(kind, payload)
}

// emitAny is Emit without the reserved-namespace refusal, for the framework's
// own operations. It exists so that there is exactly one authoring path — the
// framework's membership and epoch operations must be signed, logged and reduced
// by the same code an application's are, or "one reducer" holds for inbound
// operations and not for ours.
func (tx *Tx) emitAny(kind string, payload []byte) (OpID, error) {
	if max := tx.ws.app.limits.MaxOpPayload; len(payload) > max {
		return OpID{}, Reject(ReasonPayloadTooLarge,
			fmt.Sprintf("%s payload is %d bytes, over the %d-byte limit", kind, len(payload), max))
	}

	seq, err := tx.nextSeq()
	if err != nil {
		return OpID{}, err
	}

	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(tx.ws.id),
		ReplicaID:   oplog.ReplicaID(tx.ws.replicaID),
		Seq:         seq,
		HLC:         oplog.HLC(tx.hlc),
		SchemaVer:   tx.ws.app.cfg.Schema.AppSchemaVersion,
		EpochID:     tx.ws.epochID,
		Kind:        kind,
		Payload:     payload,
	}
	if err := env.Sign(tx.ws.signingKey); err != nil {
		return OpID{}, fmt.Errorf("local: sign %s: %w", kind, err)
	}

	// Apply takes the same path an inbound operation takes. The only thing
	// local authorship changes is that the signature was produced a moment ago
	// rather than by somebody else — and it is still verified, because a path
	// that trusts its own input is a path that stops being tested.
	if _, err := tx.apply(env); err != nil {
		return OpID{}, err
	}
	return OpID(env.OpID), nil
}

// nextSeq allocates this replica's next sequence number. Sequences are gapless
// and monotonic per (workspace, replica), which is what lets a peer express
// what it is missing as a contiguous range rather than a set of identifiers
// (DESIGN.md §8.3).
//
// It is allocated inside the transaction, so a rolled-back commit does not burn
// a sequence number and leave a permanent hole that every peer would wait
// forever to have filled.
func (tx *Tx) nextSeq() (uint64, error) {
	var next uint64
	err := tx.sqlTx.QueryRowContext(tx.ctx,
		`SELECT next_seq FROM replica_seq WHERE workspace_id = ?`, tx.ws.id).Scan(&next)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		next = 1
	case err != nil:
		return 0, fmt.Errorf("local: read replica sequence: %w", err)
	}

	if _, err := tx.sqlTx.ExecContext(tx.ctx,
		`INSERT INTO replica_seq (workspace_id, next_seq, last_hlc) VALUES (?, ?, ?)
		 ON CONFLICT (workspace_id) DO UPDATE SET next_seq = ?, last_hlc = ?`,
		tx.ws.id, next+1, uint64(tx.hlc), next+1, uint64(tx.hlc)); err != nil {
		return 0, fmt.Errorf("local: advance replica sequence: %w", err)
	}
	tx.emitted++
	return next, nil
}

// apply is DESIGN.md §7.4's pipeline, and the ordering of its steps is the
// specification rather than an implementation detail. Verification precedes
// decoding so that a malformed payload from an unauthenticated sender is never
// parsed; the duplicate check precedes verification because it is a primary-key
// lookup and signature verification is not.
func (tx *Tx) apply(env oplog.Envelope) (ApplyResult, error) {
	// 1. Already applied? A content-addressed op_id makes duplicate delivery
	//    free — this is the whole cost of receiving an operation twice.
	var exists int
	err := tx.sqlTx.QueryRowContext(tx.ctx,
		`SELECT 1 FROM ops WHERE op_id = ?`, OpID(env.OpID)).Scan(&exists)
	switch {
	case err == nil:
		return AlreadyApplied, nil
	case !errors.Is(err, sql.ErrNoRows):
		return Rejected, fmt.Errorf("local: check for a duplicate operation: %w", err)
	}

	// 2. Verify before any expensive work, and before touching the payload.
	if err := env.Verify(); err != nil {
		return Rejected, Reject(ReasonBadSignature, err.Error())
	}
	if WorkspaceID(env.WorkspaceID) != tx.ws.id {
		return Rejected, Reject(ReasonWorkspaceMismatch,
			fmt.Sprintf("operation is for workspace %s", env.WorkspaceID.Short()))
	}

	// 3. Authorize (DESIGN.md §7.4 step 5), against the membership view as of
	//    this operation's HLC and not as of now — which is what makes a
	//    forwarded operation verifiable long after its author disconnects
	//    (§9.2), and what a retroactive revocation depends on (§9.4).
	//
	//    Before step 4 rather than after it, because §7.4 puts step 5 above its
	//    step 6: an operation this build cannot interpret is still an operation
	//    somebody authored, and asking "may they?" does not need a reducer. The
	//    practical difference is confined to material that Forbid catches —
	//    forged bytes of an unknown kind are refused here instead of being
	//    stored and forwarded as a mixed-version relay would.
	//
	//    Only the three dispositions, and no boolean anywhere near them: see
	//    auth.Disposition for why the collapse to "not admitted, therefore
	//    refuse" is the bug that costs convergence.
	switch d, err := tx.authorize(headerFrom(env), env.Payload); {
	case err != nil:
		// A storage failure, reported as a storage failure. The view answers
		// "nothing is known" when it cannot read, which would quarantine — an
		// unreadable disk must not be recorded as an unauthorized peer.
		return Rejected, err
	case d.Disposition == auth.Forbid:
		// The only disposition that refuses, and it is reachable only from the
		// operation's own bytes — a forged certificate, a self-contradictory
		// enrollment, an expiry the operation's own HLC is past. Nothing
		// arriving later changes any of those, so nothing is stored and the
		// sender earns a strike (DESIGN.md §8.4).
		return Rejected, Reject(ReasonUnauthorized, d.Reason)
	case d.Disposition != auth.Admit:
		// Quarantine, and whatever a later build adds. ROADMAP decision 1
		// overrules §7.4's literal `Reject(Unauthorized)` here: a rejected
		// operation is never inserted, so `contiguous_seq` stalls at the gap
		// (see advanceHead), anti-entropy re-requests it forever, and because
		// `contiguous_seq` feeds `peer_acks` the compaction floor never
		// advances. Storing it unapplied costs a row and forwards it; the
		// drain re-examines it when the grant arrives.
		if err := tx.insertOp(env, false); err != nil {
			return Rejected, err
		}
		return Quarantined, nil
	}

	// 4. Can we interpret it? An unknown kind, or one whose schema version is
	//    beyond what our reducer declares readable, is stored unapplied rather
	//    than guessed at — which is what turns an out-of-date peer from a
	//    liability into a relay (DESIGN.md §10.2).
	reducer, known := tx.ws.app.reducers[env.Kind]
	switch {
	case !known:
		if err := tx.insertOp(env, false); err != nil {
			return Rejected, err
		}
		return Quarantined, nil
	case env.SchemaVer > reducer.SchemaVersion():
		if err := tx.insertOp(env, false); err != nil {
			return Rejected, err
		}
		return Quarantined, nil
	}

	// 5. Reduce. One reducer, one transaction, local and remote alike. The
	//    reducer's report of what it wrote is what a state-derived projection
	//    refreshes from, and this is the only place it can be collected: the
	//    local path has a repository behind it that could have said, and the
	//    remote path has nothing but this call (DESIGN.md §7.5).
	touched, err := reducer.Apply(tx, headerFrom(env), env.Payload)
	if err != nil {
		return Rejected, err
	}
	tx.record(touched)
	if err := tx.insertOp(env, true); err != nil {
		return Rejected, err
	}

	// 5b. A revocation may invalidate operations already applied, and unwinding
	//     those is §9.4's re-evaluation pass — in this transaction, because a
	//     revocation that landed and an unwinding that did not would leave the
	//     workspace holding state its own membership records say is
	//     unauthorized. It does nothing for every other kind.
	//
	//     After the reducer rather than before it: the pass asks the membership
	//     view whether each candidate is still authorized, and the revocation
	//     has to be in `membership_history` for that answer to include it.
	if err := tx.reevaluate(headerFrom(env), env.Payload); err != nil {
		return Rejected, err
	}

	// 5a. Op-derived projections see the operation in the transaction that
	//     reduced it, so a query never observes materialized state and a
	//     projection out of step with each other. One that fails takes the
	//     operation down with it, which is the only outcome that keeps that
	//     promise (DESIGN.md §7.5).
	if err := tx.applyProjections(headerFrom(env), env.Payload); err != nil {
		return Rejected, err
	}

	// 6. Queue the effects this operation triggers, in this transaction. The
	//    duplicate check at step 1 means an operation delivered twice reaches
	//    here once, and the outbox's own uniqueness constraint catches the
	//    case it does not — belt and braces, because an effect that fires
	//    twice is the failure DESIGN.md §7.6 exists to prevent.
	if err := tx.queueScopedEffects(env); err != nil {
		return Rejected, err
	}

	// 7. Fold the reading into our clock so anything we author afterwards
	//    sorts above what we have seen. Only for accepted operations: doing it
	//    for rejected ones would let a peer with a broken clock drag ours
	//    forward by sending garbage.
	tx.ws.clock.Observe(HLC(env.HLC))
	return Applied, nil
}

// authorize asks DESIGN.md §7.4 step 5's question, and it is the only place in
// this package that asks it.
//
// One function, reached from both apply paths — tx.apply above and the
// quarantine drain in quarantine.go — because ROADMAP decision 2 is precisely
// that there must not be two entry points into the reducers with different
// trust. A v0.1.0 replica quarantines-and-forwards `auth.*` operations it cannot
// interpret, and quarantine forwards, so the backlog an upgraded workspace
// drains may hold anything from anyone.
//
// The view is built per call and thrown away, which is what auth.Snapshot's
// contract requires of any membership view: it memoizes its reads, so two
// questions asked of one view get answers from one snapshot, and §9.4's
// re-evaluation replays those questions expecting the same answers. It reads
// through the transaction handle, so a grant reduced a moment ago in this same
// transaction is visible to the operation that depends on it.
//
// The policy is the default. DESIGN.md §3.3 permits an application to supply its
// own — "authors override per-kind or per-workspace by supplying their own
// Policy" — and Config has no field for one. Adding that field is config.go's
// and app_impl.go's to do, not this unit's, so it is reported rather than
// invented here.
func (tx *Tx) authorize(h OpHeader, payload []byte) (auth.Decision, error) {
	view := newMembershipView(tx.ctx, tx.sqlTx, tx.ws.id)
	// The application's policy, not the framework's. DESIGN.md §3.3 says authors
	// "override per-kind or per-workspace by supplying their own Policy", and a
	// hardwired DefaultPolicy here would make that sentence false however the
	// field were spelled. A nil Policy is the ordinary case and needs no guard:
	// auth.Authorize substitutes DefaultPolicy for it.
	d := auth.Authorize(tx.ws.app.cfg.Policy, authHeader(h), payload, view)
	// Checked after the decision, not before it: MembershipView's methods
	// cannot return an error — they are pure questions about a snapshot — so a
	// database that cannot be read answers "nothing is known", which
	// quarantines. Safe, and silent. This is what turns that silence back into
	// the storage failure it was (local/membership.go, membershipView.err).
	if err := view.Err(); err != nil {
		return auth.Decision{}, err
	}
	return d, nil
}

func (tx *Tx) insertOp(env oplog.Envelope, applied bool) error {
	n := 0
	if applied {
		n = 1
	}
	_, err := tx.sqlTx.ExecContext(tx.ctx,
		`INSERT OR IGNORE INTO ops
		   (op_id, workspace_id, replica_id, seq, hlc, schema_ver, epoch_id,
		    kind, payload, signature, received_at, applied)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		OpID(env.OpID), WorkspaceID(env.WorkspaceID), ReplicaID(env.ReplicaID),
		int64(env.Seq), int64(env.HLC),
		int64(env.SchemaVer), env.EpochID[:], env.Kind, env.Payload,
		env.Signature[:], tx.ws.app.now().UnixMilli(), n)
	if err != nil {
		return fmt.Errorf("local: append operation %s: %w", env.OpID.Short(), err)
	}
	return tx.advanceHead(ReplicaID(env.ReplicaID), env.Seq)
}

// advanceHead records how much of a replica's sequence we hold. contiguous_seq
// only moves when the gap fills, while max_seq tracks the frontier — which is
// what lets the UI say "3 of 200 operations behind" rather than just "behind"
// (DESIGN.md §8.3).
func (tx *Tx) advanceHead(replica ReplicaID, seq uint64) error {
	if _, err := tx.sqlTx.ExecContext(tx.ctx,
		`INSERT INTO peer_heads (workspace_id, replica_id, contiguous_seq, max_seq)
		 VALUES (?, ?, 0, ?)
		 ON CONFLICT (workspace_id, replica_id) DO UPDATE SET
		   max_seq = MAX(peer_heads.max_seq, excluded.max_seq)`,
		tx.ws.id, replica, int64(seq)); err != nil {
		return fmt.Errorf("local: advance head for %s: %w", replica.Short(), err)
	}

	// The arriving operation may have filled a gap, in which case everything
	// already held above it becomes contiguous too. Advancing by one would
	// leave 1,2,4,3 sitting at 3 with 4 in hand — harmless for convergence,
	// because we would merely re-request an operation we already have and
	// duplicates are free, but it makes "3 of 200 behind" a lie in the
	// direction that erodes trust (DESIGN.md §8.3, §14.1).
	//
	// The walk runs from the current head rather than from zero, so it costs
	// one row lookup per operation the gap released and nothing at all in the
	// ordinary in-order case.
	_, err := tx.sqlTx.ExecContext(tx.ctx,
		`UPDATE peer_heads SET contiguous_seq = (
		   WITH RECURSIVE walk(s) AS (
		     SELECT contiguous_seq FROM peer_heads p
		      WHERE p.workspace_id = peer_heads.workspace_id
		        AND p.replica_id = peer_heads.replica_id
		     UNION ALL
		     SELECT walk.s + 1 FROM walk
		      WHERE EXISTS (SELECT 1 FROM ops o
		                     WHERE o.workspace_id = peer_heads.workspace_id
		                       AND o.replica_id = peer_heads.replica_id
		                       AND o.seq = walk.s + 1)
		   )
		   SELECT MAX(s) FROM walk
		 )
		 WHERE workspace_id = ? AND replica_id = ?`,
		tx.ws.id, replica)
	if err != nil {
		return fmt.Errorf("local: advance head for %s: %w", replica.Short(), err)
	}
	return nil
}

// Apply reduces an operation that arrived from a peer. It is the same function
// a local commit reaches through Emit; nothing about the path differs.
//
// It exists as a method on Workspace because the sync engine, when it lands,
// needs to hand operations in from outside a command.
func (w *Workspace) Apply(ctx context.Context, env oplog.Envelope) (ApplyResult, error) {
	var res ApplyResult
	err := w.impl.commit(ctx, func(tx *Tx) error {
		var err error
		res, err = tx.apply(env)
		return err
	})
	return res, err
}

// headerFrom narrows an envelope to what a reducer is allowed to see. The
// payload and the signature are deliberately absent: a reducer that reached for
// the signature would be re-deciding a question the pipeline already settled,
// and one that re-parsed the payload would be doing its own job twice.
func headerFrom(env oplog.Envelope) OpHeader {
	return OpHeader{
		OpID:        OpID(env.OpID),
		WorkspaceID: WorkspaceID(env.WorkspaceID),
		ReplicaID:   ReplicaID(env.ReplicaID),
		Seq:         env.Seq,
		HLC:         HLC(env.HLC),
		SchemaVer:   env.SchemaVer,
		EpochID:     env.EpochID,
		Kind:        env.Kind,
	}
}
