package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FelineStateMachine/allons/local/store"
)

// One dispatcher goroutine per workspace, draining that workspace's outbox
// with exponential backoff (DESIGN.md §7.6).
//
// The rule the whole file is arranged around: the dispatcher never holds the
// write connection while an effect runs. Claim in one transaction, run outside
// any transaction, record the outcome in another. A workspace has exactly one
// writer (store.DB serializes on it), so an effect that spends thirty seconds
// on a webhook would otherwise stall every commit behind it — the user's next
// keystroke included.
//
// There is deliberately no worker pool. Effects are ordered by their next
// attempt and run one at a time, because concurrency here buys throughput
// nobody has asked for and costs the ability to reason about what a retry
// storm does to a laptop's network.

// effectDispatchGrace is how long App.Close waits for an in-flight effect to
// finish on its own before cancelling it. DESIGN.md §16.4 bounds shutdown
// overall; this is the effects' share of that budget, and it is capped by the
// policy's own Timeout because an effect that cannot run longer than that
// cannot need longer than that to stop.
const effectDispatchGrace = 2 * time.Second

// effectSweepInterval is how often an idle dispatcher looks for succeeded rows
// to retire. Done rows are diagnostics, so the sweep is lazy on purpose: it
// runs when there is nothing else to do rather than on a timer that wakes a
// sleeping laptop.
const effectSweepInterval = time.Minute

type effectDispatcher struct {
	ws     *workspaceImpl
	policy EffectPolicy
	log    *slog.Logger

	// ctx is cancelled to abort an effect mid-run; quit is closed first to
	// stop claiming new ones. The two are separate so that shutdown can be
	// polite before it is forceful.
	ctx    context.Context
	cancel context.CancelFunc
	quit   chan struct{}
	done   chan struct{}
	wake   chan struct{}

	// queued is set by queueEffect when a row actually lands, and read once
	// per commit. It keeps the wake-up off the commit path's hot loop: a
	// commit that queued nothing costs an atomic load and no query.
	queued atomic.Bool

	stopOnce sync.Once
}

// UseEffects registers the effect registry and the policy that bounds its
// retries.
//
// Call it between Open and Start. The dispatcher reads the registry when it
// starts, and the apply path reads it to decide what to queue, so an effect
// registered afterwards is simply absent from operations that already applied.
//
// A zero EffectPolicy means DefaultEffectPolicy.
func (a *App) UseEffects(effects Effects, policy EffectPolicy) error {
	return a.impl.useEffects(effects, policy)
}

func (a *appImpl) useEffects(effects Effects, policy EffectPolicy) error {
	index := make(map[string]Effect, len(effects))
	for _, e := range effects {
		name := e.Name()
		if name == "" {
			return fmt.Errorf("local: effect %T has an empty name", e)
		}
		switch e.Scope() {
		case OnLocalCommit, OnAnyApply:
		default:
			// Rejected here rather than skipped at queue time: an effect with
			// a scope nothing recognises would otherwise never run and never
			// say so, which is the failure mode DESIGN.md §7.6 spends its
			// whole dead-letter policy avoiding.
			return fmt.Errorf("local: effect %q declares scope %s, which is neither "+
				"OnLocalCommit nor OnAnyApply", name, e.Scope())
		}
		if prev, dup := index[name]; dup {
			return fmt.Errorf(
				"local: two effects are named %q (%T and %T) — the name is half of the "+
					"outbox's uniqueness key, so one of them would never run", name, prev, e)
		}
		index[name] = e
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return ErrClosed
	}
	if a.started {
		return errors.New("local: UseEffects must be called before Start — " +
			"the dispatchers are already running against the previous registry")
	}
	a.effects = append(Effects(nil), effects...)
	a.effectIndex = index
	a.effectPolicy = policy.withDefaults()
	return nil
}

// startEffects launches one dispatcher per open workspace. An application with
// no effects gets no goroutines and no timers at all.
func (a *appImpl) startEffects() {
	a.mu.RLock()
	effects := len(a.effects)
	policy := a.effectPolicy
	open := make([]*workspaceImpl, 0, len(a.open))
	for _, w := range a.open {
		open = append(open, w)
	}
	a.mu.RUnlock()

	if effects == 0 {
		return
	}
	for _, w := range open {
		w.startDispatcher(policy)
	}
}

// startDispatcher is idempotent per workspace: a workspace opened after Start
// gets its dispatcher from openWorkspaceAt, and one open before Start gets it
// from startEffects.
func (w *workspaceImpl) startDispatcher(policy EffectPolicy) {
	// Background, not the caller's context: Start may be handed a
	// request-scoped or setup-scoped context, and a dispatcher that died when
	// startup finished would leave the outbox undrained until the next launch.
	ctx, cancel := context.WithCancel(context.Background())
	d := &effectDispatcher{
		ws:     w,
		policy: policy.withDefaults(),
		log:    w.log.With(slog.String("component", "effects")),
		ctx:    ctx,
		cancel: cancel,
		quit:   make(chan struct{}),
		done:   make(chan struct{}),
		wake:   make(chan struct{}, 1),
	}
	if !w.effects.CompareAndSwap(nil, d) {
		cancel()
		return
	}
	go d.run()
}

// wakeEffects nudges the dispatcher after a commit that queued something, so a
// pending effect runs now rather than at the next idle poll.
func (w *workspaceImpl) wakeEffects() {
	d := w.effects.Load()
	if d == nil || !d.queued.Swap(false) {
		return
	}
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// stopEffects stops every dispatcher before the workspaces close under them.
// Ordering matters: a dispatcher still recording an outcome against a closed
// database would log a failure for work that actually succeeded.
func (a *appImpl) stopEffects(ctx context.Context, open []*workspaceImpl) {
	var wg sync.WaitGroup
	for _, w := range open {
		d := w.effects.Load()
		if d == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			d.stop(ctx)
		}()
	}
	wg.Wait()
}

// stop drains politely and then stops. DESIGN.md §16.4 is explicit that quit is
// bounded: an in-flight effect gets a short grace period to finish on its own,
// then its context is cancelled, and if it ignores that too we leave it and
// return. The row it holds is recovered on the next start, which is precisely
// what makes abandoning it safe.
func (d *effectDispatcher) stop(ctx context.Context) {
	d.stopOnce.Do(func() { close(d.quit) })

	grace := effectDispatchGrace
	if d.policy.Timeout < grace {
		grace = d.policy.Timeout
	}
	timer := time.NewTimer(grace)
	defer timer.Stop()

	select {
	case <-d.done:
		return
	case <-timer.C:
	case <-ctx.Done():
	}

	d.cancel()
	select {
	case <-d.done:
	case <-ctx.Done():
		d.log.Warn("effect dispatcher did not stop within the shutdown deadline",
			slog.String("workspace", d.ws.id.Short()))
	}
}

func (d *effectDispatcher) run() {
	defer close(d.done)

	d.recoverInterrupted()

	var lastSweep time.Time
	for {
		if d.stopping() {
			return
		}

		rec, effect, outcome, err := d.claim()
		switch {
		case err != nil:
			// A failure to read the outbox is a storage problem, not an
			// effect problem. Back off rather than spin: the alternative is a
			// goroutine burning a core against a degraded database.
			if d.fatal(err) {
				return
			}
			d.log.Error("could not claim an effect", slog.String("err", err.Error()))
			if !d.waitFor(time.Second) {
				return
			}
			continue
		case outcome == claimDeferred:
			continue
		case outcome == claimReady:
			d.dispatch(rec, effect)
			continue
		}

		if time.Since(lastSweep) >= d.sweepInterval() {
			lastSweep = time.Now()
			if err := d.sweep(); err != nil && !d.fatal(err) {
				d.log.Warn("could not sweep succeeded effects", slog.String("err", err.Error()))
			}
		}
		if !d.waitFor(d.untilDue()) {
			return
		}
	}
}

func (d *effectDispatcher) stopping() bool {
	select {
	case <-d.quit:
		return true
	case <-d.ctx.Done():
		return true
	default:
		return false
	}
}

// fatal reports whether an error means the database is gone. Shutdown closes
// the store, so a dispatcher that raced it should exit quietly rather than log
// a failure the user cannot act on.
func (d *effectDispatcher) fatal(err error) bool {
	return errors.Is(err, store.ErrClosed) || errors.Is(err, sql.ErrConnDone)
}

func (d *effectDispatcher) waitFor(wait time.Duration) bool {
	if wait < time.Millisecond {
		wait = time.Millisecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-d.quit:
		return false
	case <-d.ctx.Done():
		return false
	case <-d.wake:
		return true
	case <-timer.C:
		return true
	}
}

func (d *effectDispatcher) sweepInterval() time.Duration {
	if d.policy.RetainDone < effectSweepInterval {
		return d.policy.RetainDone
	}
	return effectSweepInterval
}

// recoverInterrupted returns rows left in EffectRunning by a crash to the
// pending queue.
//
// A row is claimed before its effect runs, so a process killed mid-Run leaves
// the row claimed by a dispatcher that no longer exists; without this it would
// sit there forever and the work would silently never happen. Re-running is
// safe for exactly one reason, and it is the reason DESIGN.md §7.6 states as a
// requirement rather than a hope: effects are idempotent, and the idem_key is
// there so that an external system can make them so on its side too.
//
// The attempt count is left alone. The row may have been claimed a microsecond
// before the kill and never run at all, and charging it a retry for the
// process dying would shorten the budget of the effect least at fault.
func (d *effectDispatcher) recoverInterrupted() {
	ctx, cancel := context.WithTimeout(d.ctx, 10*time.Second)
	defer cancel()

	var n int64
	err := d.ws.store.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE effect_outbox
			    SET state = ?, next_attempt = ?, last_error = ?
			  WHERE state = ?`,
			int(EffectPending), d.now(),
			"interrupted before completion; recovered on startup", int(EffectRunning))
		if err != nil {
			return err
		}
		n, err = res.RowsAffected()
		return err
	})
	if err != nil {
		if !d.fatal(err) {
			d.log.Error("could not recover interrupted effects", slog.String("err", err.Error()))
		}
		return
	}
	if n > 0 {
		d.log.Info("recovered interrupted effects",
			slog.Int64("count", n),
			slog.String("reason_code", "effect_interrupted"))
	}
}

type claimOutcome int

const (
	claimNone claimOutcome = iota
	claimReady
	// claimDeferred means a row was examined and pushed into the future
	// without running — an effect name this build does not know. The loop
	// tries again immediately, because the row behind it may well be runnable.
	claimDeferred
)

// claim moves the next due row to EffectRunning in its own transaction.
//
// The claim is a transaction of its own so that it is the only thing holding
// the write connection: the effect itself runs afterwards, with no transaction
// open. It is also what stops a second dispatcher — or this one after a
// restart — from picking up work already in flight, since a claimed row is no
// longer pending.
func (d *effectDispatcher) claim() (EffectRecord, Effect, claimOutcome, error) {
	var (
		rec     EffectRecord
		effect  Effect
		outcome claimOutcome
	)
	ctx, cancel := context.WithTimeout(d.ctx, 10*time.Second)
	defer cancel()

	err := d.ws.store.Write(ctx, func(tx *sql.Tx) error {
		var attempts int64
		err := tx.QueryRowContext(ctx,
			`SELECT id, effect, idem_key, payload, attempts
			   FROM effect_outbox
			  WHERE state = ? AND next_attempt <= ?
			  ORDER BY next_attempt, id
			  LIMIT 1`, int(EffectPending), d.now()).
			Scan(&rec.ID, &rec.Effect, &rec.IdemKey, &rec.Payload, &attempts)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			outcome = claimNone
			return nil
		case err != nil:
			return err
		}
		rec.Attempts = int(attempts)

		// An effect name this build does not register is deferred, never
		// dead-lettered. The row was queued by a newer build, and a downgrade
		// that destroyed the queued work would be the storage equivalent of
		// dropping a quarantined operation (DESIGN.md §10.2).
		e, known := d.ws.app.effectIndex[rec.Effect]
		if !known {
			outcome = claimDeferred
			_, err := tx.ExecContext(ctx,
				`UPDATE effect_outbox SET next_attempt = ?, last_error = ? WHERE id = ?`,
				d.now()+d.policy.MaxDelay.Milliseconds(),
				"no effect of this name is registered in this build", rec.ID)
			return err
		}
		effect = e

		if op, ok := opFromIdemKey(rec.IdemKey, rec.Effect); ok {
			rec.Op = loadOpHeader(tx, d.ws, op)
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE effect_outbox SET state = ? WHERE id = ?`,
			int(EffectRunning), rec.ID); err != nil {
			return err
		}
		outcome = claimReady
		return nil
	})
	if err != nil {
		return EffectRecord{}, nil, claimNone, fmt.Errorf("local: claim an effect: %w", err)
	}
	return rec, effect, outcome, nil
}

// dispatch runs one effect with no transaction open and records what happened.
func (d *effectDispatcher) dispatch(rec EffectRecord, effect Effect) {
	start := time.Now()
	runCtx, cancel := context.WithTimeout(d.ctx, d.policy.Timeout)
	err := runEffect(runCtx, effect, rec)
	cancel()

	// A cancellation we caused is not the effect's failure and must not
	// consume its retry budget. The row goes back to pending exactly as it
	// was, and the next start picks it up.
	if err != nil && d.ctx.Err() != nil {
		d.release(rec)
		return
	}

	if err == nil {
		d.succeeded(rec, time.Since(start))
		return
	}
	d.failed(rec, err)
}

// runEffect contains the blast radius of a third-party Run. A panicking effect
// is a bug in application code; taking the process down with it would lose
// every other workspace's unflushed work over one bad webhook.
func runEffect(ctx context.Context, effect Effect, rec EffectRecord) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("effect panicked: %v", r)
		}
	}()
	return effect.Run(ctx, rec)
}

// record wraps the outcome write. It deliberately does not use the
// dispatcher's context: that context is cancelled by shutdown, and an effect
// that already succeeded must have its success recorded or it will run a
// second time on the next start.
func (d *effectDispatcher) record(what string, fn func(context.Context, *sql.Tx) error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := d.ws.store.Write(ctx, func(tx *sql.Tx) error { return fn(ctx, tx) })
	if err != nil && !d.fatal(err) {
		d.log.Error("could not record an effect outcome",
			slog.String("outcome", what), slog.String("err", err.Error()))
	}
}

func (d *effectDispatcher) release(rec EffectRecord) {
	d.record("released", func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE effect_outbox SET state = ?, next_attempt = ?, last_error = ? WHERE id = ?`,
			int(EffectPending), d.now(), "cancelled by shutdown", rec.ID)
		return err
	})
}

func (d *effectDispatcher) succeeded(rec EffectRecord, took time.Duration) {
	d.record("done", func(ctx context.Context, tx *sql.Tx) error {
		// next_attempt doubles as the completion time. DESIGN.md §7.6's table
		// has no completed_at column and this milestone does not add one; the
		// column is meaningless once a row succeeds, and the sweep is the only
		// reader of it in that state.
		_, err := tx.ExecContext(ctx,
			`UPDATE effect_outbox SET state = ?, next_attempt = ?, last_error = NULL WHERE id = ?`,
			int(EffectDone), d.now(), rec.ID)
		return err
	})
	d.log.Debug("effect done",
		slog.String("effect", rec.Effect),
		slog.Int("attempts", rec.Attempts+1),
		slog.Duration("took", took))
}

func (d *effectDispatcher) failed(rec EffectRecord, runErr error) {
	attempts := rec.Attempts + 1
	dead := attempts >= d.policy.MaxAttempts

	state := EffectPending
	// backoff counts from zero and EffectPolicy documents BaseDelay as the
	// first retry delay, so the first failure waits BaseDelay rather than
	// twice it.
	next := d.now() + d.policy.backoff(attempts-1).Milliseconds()
	if dead {
		state = EffectDead
		next = d.now()
	}

	d.record("failed", func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE effect_outbox
			    SET state = ?, attempts = ?, next_attempt = ?, last_error = ?
			  WHERE id = ?`,
			int(state), attempts, next, runErr.Error(), rec.ID)
		return err
	})

	if !dead {
		d.log.Warn("effect failed, will retry",
			slog.String("effect", rec.Effect),
			slog.Int("attempts", attempts),
			slog.String("op_id", rec.Op.OpID.Short()),
			slog.String("err", runErr.Error()))
		return
	}

	// A dead letter is never silently discarded. UserVisible decides whether
	// the user is told or only the log is (DESIGN.md §7.6); both paths log,
	// because "the effect never ran" is not something diagnostics may omit.
	visible := false
	if e, known := d.ws.app.effectIndex[rec.Effect]; known {
		visible = e.UserVisible()
	}
	d.log.Error("effect dead-lettered",
		slog.String("effect", rec.Effect),
		slog.Int("attempts", attempts),
		slog.Bool("user_visible", visible),
		slog.String("op_id", rec.Op.OpID.Short()),
		slog.String("reason_code", "effect_dead_letter"),
		slog.String("err", runErr.Error()))
}

// sweep retires succeeded rows. They are kept for RetainDone rather than
// deleted on success because the queues panel and the diagnostics bundle both
// want to show that the work happened, not merely that nothing is pending.
func (d *effectDispatcher) sweep() error {
	ctx, cancel := context.WithTimeout(d.ctx, 10*time.Second)
	defer cancel()

	return d.ws.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`DELETE FROM effect_outbox WHERE state = ? AND next_attempt <= ?`,
			int(EffectDone), d.now()-d.policy.RetainDone.Milliseconds())
		return err
	})
}

// untilDue is how long to sleep before the earliest pending row comes due. It
// is capped by the sweep interval so that an idle workspace still retires its
// succeeded rows, and floored at a millisecond so a clock that does not move
// cannot turn the loop into a spin.
func (d *effectDispatcher) untilDue() time.Duration {
	ctx, cancel := context.WithTimeout(d.ctx, 5*time.Second)
	defer cancel()

	var next sql.NullInt64
	err := d.ws.store.Read().QueryRowContext(ctx,
		`SELECT MIN(next_attempt) FROM effect_outbox WHERE state = ?`,
		int(EffectPending)).Scan(&next)
	if err != nil || !next.Valid {
		return d.sweepInterval()
	}
	wait := time.Duration(next.Int64-d.now()) * time.Millisecond
	if wait > d.sweepInterval() {
		return d.sweepInterval()
	}
	return wait
}

// now is the application's clock, which tests and the simulator replace. Every
// timestamp in the outbox comes from here so that a virtual clock moves the
// backoff schedule with it.
func (d *effectDispatcher) now() int64 { return d.ws.app.now().UnixMilli() }
