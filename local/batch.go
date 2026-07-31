package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strconv"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// The catch-up write path.
//
// Workspace.Apply is correct and, for catch-up, wasteful. Every call is its own
// store.Write, which is its own transaction. That is exactly right for a local
// commit — a user pressing save should have durable state when the call
// returns, and DESIGN.md §3.2 promises it — and it is the wrong unit entirely
// for a peer that has been shut for a month and hands us three hundred thousand
// operations.
//
// ApplyBatch changes the unit and nothing else. The pipeline is still
// DESIGN.md §7.4's, still tx.apply, still one reducer for local and remote
// alike; what moves is the transaction boundary, so a batch's operations share
// one commit.
//
// What that buys is smaller than the usual telling. DESIGN.md §6 runs WAL with
// synchronous=NORMAL, so a commit does *not* fsync — the fsync happens at a
// checkpoint, and the per-commit cost is the transaction itself: BEGIN
// IMMEDIATE, the lock handoff on the single writer connection, the WAL header
// and index update, COMMIT. Measured on the Gate A workload (docs/gate-a.md)
// that is worth about 1.7x from one operation per transaction to 256, not the
// order of magnitude an fsync-per-operation story would predict. It is still
// the cheapest correctness-preserving win available on this path, and the rest
// of the gate's cost is elsewhere.
//
// The batch is capped rather than unbounded, and the cap is not about memory.
// A transaction holds the single writer connection for its whole life
// (DESIGN.md §6), so a local commit that queues behind a catch-up batch waits
// for it. DESIGN.md §16.1's MaxOpsPerBatch of 256 — the same number §8.3 uses
// to bound a Live push — is the ceiling on how long a keystroke can be made to
// wait, which is why a caller handing over a million operations gets them
// split rather than served in one lock hold. §19.1 names this contention as
// the risk the number exists to bound.

// authNamespace is the kind namespace whose operations move the membership view,
// and so the only namespace whose arrival can change an authorization verdict
// (DESIGN.md §3.3: authorization is a pure function of actor, op, and the
// membership snapshot).
//
// Derived from a frozen kind rather than spelled out again. local/vocabulary.go
// is the single declaration of these strings for the reason it gives at length,
// and a literal "auth" here would be a second copy of a value that can never
// change and must never be allowed to disagree.
var authNamespace = KindNamespace(KindAuthGrant)

// BatchResult is the outcome of one ApplyBatch call, counted by what happened
// to each operation.
//
// The counts sum to the number of operations passed in. A caller that wants to
// know *which* operations failed reads Errors, which holds one entry per
// rejection in input order.
type BatchResult struct {
	// Applied is the number of operations whose reducer ran.
	Applied int

	// AlreadyApplied is the number whose op_id was already in the log.
	// Duplicate delivery is free (DESIGN.md §7.1), and a catch-up that
	// overlaps what we already hold is the normal case rather than an error.
	AlreadyApplied int

	// Quarantined is the number verified and stored but not reduced: an
	// unknown kind, or a schema version above what our reducer declares
	// readable. They are retained and forwardable (DESIGN.md §10.2).
	Quarantined int

	// Rejected is the number refused and not stored. It equals len(Errors).
	Rejected int

	// Errors holds one error per rejected operation, in input order. It is
	// never truncated: a caller counting strikes (DESIGN.md §8.4) needs every
	// reason, and a silently shortened list would under-count a peer that is
	// sending garbage.
	Errors []error
}

// Total is the number of operations this result accounts for.
func (r BatchResult) Total() int {
	return r.Applied + r.AlreadyApplied + r.Quarantined + r.Rejected
}

// add folds one chunk's result into a running total.
func (r *BatchResult) add(o BatchResult) {
	r.Applied += o.Applied
	r.AlreadyApplied += o.AlreadyApplied
	r.Quarantined += o.Quarantined
	r.Rejected += o.Rejected
	r.Errors = append(r.Errors, o.Errors...)
}

// ApplyBatch applies many operations in one transaction: the batch shares a
// single commit rather than paying one per operation as Workspace.Apply does.
//
// The result is identical to calling Apply once per envelope in the same order
// — same materialized state, same fingerprint, same quarantine, same outbox
// rows. Only the transaction boundary, the change events, and the number of
// fsyncs differ.
//
// Batches larger than Limits.MaxOpsPerBatch (256 by default, DESIGN.md §16.1)
// are split internally and applied as consecutive transactions. That is not a
// convenience: the write connection is single (DESIGN.md §6), so a transaction
// this long is a lock a local commit waits behind, and an uncapped batch would
// make a keystroke wait for a peer's backlog (DESIGN.md §19.1). A caller that
// wants an all-or-nothing batch must therefore keep it under the cap itself.
//
// A rejected operation does not abort the batch. One bad signature among 256
// operations costs that operation and nothing else: the reject is recorded in
// Errors, its partial writes are rolled back to a savepoint, and the remaining
// operations still apply. This is deliberately the opposite of Commit, where
// an error from the author's own function rolls the whole transaction back —
// there the error means "this command should not happen", while here it means
// "this peer sent one bad operation", and letting a stranger's malformed
// envelope discard 255 legitimate ones would hand any member a cheap denial of
// service (DESIGN.md §8.4).
//
// A failure that is not attributable to one operation — a driver error, a full
// disk, a cancelled context — aborts the batch and is returned as the error.
// Its transaction rolls back whole. The BatchResult returned alongside
// accounts for the batches that had already committed, so a caller can resume
// from what landed rather than reapplying everything.
func (w *Workspace) ApplyBatch(ctx context.Context, envs []oplog.Envelope) (BatchResult, error) {
	return w.impl.applyBatch(ctx, envs)
}

func (w *workspaceImpl) applyBatch(ctx context.Context, envs []oplog.Envelope) (BatchResult, error) {
	var total BatchResult
	if len(envs) == 0 {
		return total, nil
	}

	w.mu.RLock()
	closed := w.closed
	storage := w.storage
	w.mu.RUnlock()
	if closed {
		return total, ErrClosed
	}
	if storage == diag.Recovering {
		return total, ErrReadOnly
	}

	limit := w.app.limits.MaxOpsPerBatch
	if limit <= 0 {
		limit = DefaultLimits().MaxOpsPerBatch
	}

	membership := false
	for start := 0; start < len(envs); start += limit {
		end := min(start+limit, len(envs))
		chunk, applied, err := w.applyChunk(ctx, envs[start:end])
		total.add(chunk)
		membership = membership || applied
		if err != nil {
			return total, err
		}
	}
	if membership {
		w.drainAfterMembership(ctx)
	}
	return total, nil
}

// drainAfterMembership is the liveness half of ROADMAP decision 1.
//
// Decision 1 says an unauthorized operation is quarantined, `applied = 0`,
// "drained when the grant arrives". The authorization half landed with the apply
// path; the arrival half did not, and nothing called DrainQuarantine at all — so
// an operation that quarantined for want of a capability stayed quarantined after
// the capability turned up, until something else happened to drain. This is what
// makes the sentence true.
//
// # Why the condition, and what the condition costs
//
// Draining after *every* batch would be correct and would be a cost that
// docs/gate-a.md §7.4 is precisely the warning about: a per-batch cost that looks
// flat and is not. The drain scans the whole quarantine backlog and re-authorizes
// what it finds, so a device catching up on a month of history would rescan the
// same backlog once per 256-operation batch — quadratic in the backlog, and
// invisible until somebody has one.
//
// So it fires on the condition instead: a batch that *applied* at least one
// `auth.*` operation. Nothing else can change an authorization verdict, because
// authorization is a pure function of the operation and the membership view
// (DESIGN.md §3.3) and `auth.*` is the only vocabulary that moves the view.
//
// The condition itself costs one namespace comparison per applied operation —
// no query, no allocation, and only for operations whose reducer actually ran.
// A catch-up batch of two hundred ordinary domain operations pays two hundred
// string compares and nothing else.
//
// When it does fire, the drain costs one indexed read of the backlog
// (`ops_unapplied`, a partial index on `applied = 0`, so proportional to the
// quarantine and not to the log), one transaction per operation it re-applies,
// and one extra pass to observe the fixpoint. That is once per batch carrying
// membership, which for a workspace at rest is once per new device and once per
// revocation — not once per keystroke.
//
// # Why a failure here does not fail the batch
//
// The batch has already committed. Returning the drain's error would tell a
// caller that operations it can see in the database did not apply, and the sync
// engine reads that error as a reason to end the session — a peer disconnected
// because *our* backlog would not re-apply. The drain is idempotent and the next
// membership operation retries it, so it is logged and the batch stands.
func (w *workspaceImpl) drainAfterMembership(ctx context.Context) {
	applied, err := w.drainQuarantine(ctx)
	if err != nil {
		w.log.Error("a membership operation arrived and the quarantine would not drain",
			slog.String("err", err.Error()))
		return
	}
	if applied > 0 {
		w.log.Info("a membership operation released quarantined work",
			slog.Int("applied", applied))
	}
}

// applyChunk applies at most MaxOpsPerBatch operations in one transaction.
//
// It is the whole point of the file: one BeginTx and one Commit however many
// operations. Everything else here exists to make that unit behave like the
// per-operation one.
//
// The second return value reports whether a membership operation was among the
// ones that *applied*, which is what [workspaceImpl.drainAfterMembership] keys
// on. It is returned rather than added to [BatchResult] because BatchResult is
// an application's view of what happened to its operations, and "the framework
// now owes itself a drain" is not that.
func (w *workspaceImpl) applyChunk(ctx context.Context, envs []oplog.Envelope) (BatchResult, bool, error) {
	var res BatchResult
	membership := false

	// One clock reading per transaction, as in commit: a batch is one point in
	// logical time for anything it authors. It authors nothing today — every
	// envelope arrived signed — but taking the reading here keeps the two
	// paths the same shape, and Observe below still folds in what each
	// operation carried.
	hlc := w.clock.Now()

	var tx *Tx
	err := w.store.Write(ctx, func(sqlTx *sql.Tx) error {
		tx = &Tx{ctx: ctx, sqlTx: sqlTx, ws: w, hlc: hlc}

		for i := range envs {
			out, err := tx.applyGuarded(envs[i])
			switch {
			case err == nil:
				switch out {
				case Applied:
					res.Applied++
					// The drain trigger's condition, evaluated where the answer is
					// already known. `AlreadyApplied` deliberately does not count:
					// a grant delivered twice changed the membership view the
					// first time, and the drain that followed has already had its
					// look at the backlog.
					membership = membership || KindNamespace(envs[i].Kind) == authNamespace
				case AlreadyApplied:
					res.AlreadyApplied++
				case Quarantined:
					res.Quarantined++
				}
			case isOperationFault(err):
				res.Rejected++
				res.Errors = append(res.Errors,
					fmt.Errorf("local: operation %d of %d (%s %s): %w",
						i+1, len(envs), envs[i].Kind, envs[i].OpID.Short(), err))
			default:
				// Not this operation's fault. A driver that cannot execute one
				// statement will not execute the next 255, and recording 256
				// identical "rejections" would report a storage failure as if
				// the peer had sent garbage.
				return err
			}
		}

		// State-derived projections refresh once for the whole batch, with
		// everything it touched — the same contract commit keeps, for the same
		// reason: the entity set is only complete when the transaction is, and
		// refreshing per operation would recompute the same rows 256 times
		// (DESIGN.md §7.5).
		//
		// Op-derived projections are *not* batched, and cannot be: an
		// OpProjection's whole subject is the individual operation and its
		// position in HLC order, so projection_run.go feeds it from tx.apply,
		// once per operation. That is a per-operation cost this file does not
		// remove, and an application that registers an expensive OpProjection
		// pays it on catch-up.
		if err := tx.refreshProjections(); err != nil {
			return err
		}

		// The reading persisted is the clock's state *after* the batch, not
		// the one taken before it. Every accepted operation called Observe, so
		// the pre-batch reading would under-record what this replica has seen
		// and a restart could re-issue a reading it has already been dragged
		// past (DESIGN.md §7.2).
		_, err := sqlTx.ExecContext(ctx,
			`INSERT INTO schema_meta (key, value) VALUES (?, ?)
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
			metaKeyLastHLC, strconv.FormatUint(uint64(w.clock.Last()), 10))
		return err
	})
	if err != nil {
		// The transaction rolled back, so nothing in res landed. Reporting the
		// counts anyway would tell a caller that operations applied when the
		// database disagrees.
		return BatchResult{}, false, err
	}

	// One event per topic for the whole batch, published after the commit.
	// A catch-up that fired a change event per operation would repaint a
	// fragment 256 times for one transaction's worth of change, which on a
	// month's backlog is the difference between a UI that updates and a UI
	// that is unusable while it does (DESIGN.md §11.3).
	w.publish(ctx, coalesceNotices(tx.notices))
	w.wakeEffects()
	return res, membership, nil
}

// applyGuarded runs one operation through DESIGN.md §7.4's pipeline inside a
// savepoint, so that a rejection costs that operation and nothing else.
//
// The savepoint is what makes "keep going" honest. A reducer that fails
// halfway — materialize succeeded, a merge did not — has already written rows,
// and a batch that simply carried on would commit that half. SQLite's
// statement-level rollback covers the failing statement only; the savepoint
// covers the operation.
//
// The in-memory bookkeeping unwinds with it. tx.notices, tx.applied and the
// reducers' report of what they wrote are what the projection refresh and the
// change events read, and a rolled-back operation must not leave its entity in
// any of them, or the batch would refresh a projection for a row it did not
// write and publish an event for a change that did not happen.
//
// touchedAll does not unwind, deliberately. A reducer that could not enumerate
// what it wrote may well have written rows before it failed, and the savepoint
// takes those back — but "the set is incomplete" is a statement about this
// transaction's knowledge, and quietly restoring it to complete would hand the
// projections a partial set as if it were the whole one. The cost of keeping it
// is a full recompute the batch might not have needed.
func (tx *Tx) applyGuarded(env oplog.Envelope) (ApplyResult, error) {
	if _, err := tx.sqlTx.ExecContext(tx.ctx, "SAVEPOINT "+opSavepoint); err != nil {
		return Rejected, fmt.Errorf("local: open a savepoint for %s: %w", env.OpID.Short(), err)
	}

	notices, applied, touched := len(tx.notices), tx.applied, len(tx.touched)
	out, err := tx.apply(env)
	if err != nil {
		tx.notices = tx.notices[:notices]
		tx.applied = applied
		tx.touched = tx.touched[:touched]
		if _, rbErr := tx.sqlTx.ExecContext(tx.ctx, "ROLLBACK TO "+opSavepoint); rbErr != nil {
			// A savepoint that will not roll back leaves the transaction in a
			// state nobody can reason about, so it is fatal to the batch
			// regardless of what the operation itself did wrong.
			return Rejected, fmt.Errorf("local: roll back %s: %w (original failure: %v)",
				env.OpID.Short(), rbErr, err)
		}
		// ROLLBACK TO leaves the savepoint on the stack; only RELEASE pops it,
		// and a stack that grows by one per rejected operation would outlive
		// the batch.
		if _, relErr := tx.sqlTx.ExecContext(tx.ctx, "RELEASE "+opSavepoint); relErr != nil {
			return Rejected, fmt.Errorf("local: release the savepoint for %s: %w (original failure: %v)",
				env.OpID.Short(), relErr, err)
		}
		return out, err
	}

	if _, err := tx.sqlTx.ExecContext(tx.ctx, "RELEASE "+opSavepoint); err != nil {
		return Rejected, fmt.Errorf("local: release the savepoint for %s: %w", env.OpID.Short(), err)
	}
	return out, nil
}

// opSavepoint is a fixed name rather than a generated one because savepoints
// nest by position: the batch opens exactly one at a time and always releases
// it before the next, so reusing the name cannot shadow a live savepoint.
const opSavepoint = "allons_op"

// isOperationFault reports whether an error belongs to the operation that
// produced it rather than to the database underneath.
//
// The test is the presence of a RejectError, which is the vocabulary every
// per-operation refusal in the pipeline already speaks (DESIGN.md §7.4's
// rejection reasons, §14.2's stable codes). Anything else — a driver failure,
// a cancelled context, a projection or effect that could not write — is
// infrastructure, and treating it as one peer's bad operation would turn a
// disk that has filled up into a report that everybody is sending garbage.
func isOperationFault(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var re *RejectError
	return errors.As(err, &re)
}

// coalesceNotices reduces a batch's notices to one per topic with each entity
// named once.
//
// Without it a 256-operation batch editing one note publishes that note's
// identifier 256 times in a single event, and every subscriber walks the list.
// The publisher already groups by topic; what it does not do is deduplicate,
// because a single command's notices are few enough that it never mattered.
func coalesceNotices(in []notice) []notice {
	if len(in) <= 1 {
		return in
	}
	type entityKey struct {
		topic, model, id string
	}

	type slot struct{ notice, entity int }

	out := make([]notice, 0, 4)
	byTopic := make(map[string]int, 4)
	seen := make(map[entityKey]slot, len(in))

	for _, n := range in {
		i, ok := byTopic[n.topic]
		if !ok {
			i = len(out)
			byTopic[n.topic] = i
			out = append(out, notice{topic: n.topic})
		}
		for _, e := range n.entities {
			k := entityKey{topic: n.topic, model: e.Model, id: e.ID.String()}
			if s, dup := seen[k]; dup {
				// The entity is already named; only the fields it was named
				// for can be new. Dropping them would tell a fragment that
				// refreshes on one field that the field did not change.
				out[s.notice].entities[s.entity].Fields =
					appendUnique(out[s.notice].entities[s.entity].Fields, e.Fields)
				continue
			}
			seen[k] = slot{notice: i, entity: len(out[i].entities)}
			out[i].entities = append(out[i].entities,
				EntityRef{Model: e.Model, ID: e.ID, Fields: append([]string(nil), e.Fields...)})
		}
	}
	return out
}

// appendUnique adds the fields of add that dst does not already carry. The
// slices are one entity's changed columns, never long enough for a set to beat
// a scan.
func appendUnique(dst []string, add []string) []string {
	for _, f := range add {
		found := false
		for _, have := range dst {
			if have == f {
				found = true
				break
			}
		}
		if !found {
			dst = append(dst, f)
		}
	}
	return dst
}
