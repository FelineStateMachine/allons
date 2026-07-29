package local

import (
	"context"
	"fmt"
	"time"
)

// An operation applies on *every* replica. An effect hung naively off a
// reducer therefore fires once per device in the mesh — which is fine for
// reindexing and catastrophic for sending email (DESIGN.md §7.6).
//
// So effects are local-only, never replicated, never part of the fingerprint,
// and dispatched from a durable outbox written in the same SQLite transaction
// as the state change. That closes the window between "committed" and "will
// fire" without a second store to keep consistent.

// EffectScope decides which replicas run an effect. Choosing wrongly is not a
// performance problem, it is a correctness one, which is why there is no
// default: an effect declares its scope explicitly.
type EffectScope int

const (
	// OnLocalCommit runs only on the replica that authored the operation.
	// This is the right scope for anything that reaches the outside world —
	// an email, a webhook, a payment — because every other replica will apply
	// the same operation and must not repeat it.
	OnLocalCommit EffectScope = iota

	// OnAnyApply runs on every replica that applies the operation. This is the
	// right scope for local-only work: prefetching a blob, reindexing for
	// search, raising a desktop notification. Each device needs its own.
	OnAnyApply
)

func (s EffectScope) String() string {
	switch s {
	case OnLocalCommit:
		return "on_local_commit"
	case OnAnyApply:
		return "on_any_apply"
	default:
		return fmt.Sprintf("EffectScope(%d)", int(s))
	}
}

// Effect is work triggered by an operation but not part of it.
type Effect interface {
	// Name identifies the effect in the outbox. It is stable: the outbox may
	// hold rows written by a previous run of the application.
	Name() string

	// Scope decides which replicas run it.
	Scope() EffectScope

	// UserVisible splits the dead-letter policy, and the split matters
	// (DESIGN.md §7.6). An exhausted OnLocalCommit effect is usually
	// consequential and silent — the invite email never sent, and the user
	// believes it did. An exhausted OnAnyApply effect is usually background
	// noise that will retry on the next apply. True means a persistent,
	// dismissible notification carrying a retry action; false means
	// diagnostics only.
	UserVisible() bool

	// Run performs the work. It is retried, so it must be idempotent —
	// EffectRecord.IdemKey is provided for external systems that can
	// deduplicate on it.
	Run(ctx context.Context, e EffectRecord) error
}

// EffectRecord is one queued piece of work.
type EffectRecord struct {
	// ID is the outbox row.
	ID int64
	// Effect is the effect's name.
	Effect string
	// IdemKey is stable for the same operation and effect — usually the
	// operation id concatenated with the effect name. Hand it to any external
	// system that can deduplicate, and a retry after a partial failure
	// produces one outcome rather than two.
	IdemKey []byte
	// Payload is whatever the effect queued for itself.
	Payload []byte
	// Attempts counts prior tries, so an effect can behave differently on a
	// retry without keeping its own state.
	Attempts int
	// Op is the operation that triggered this, when there was one.
	Op OpHeader
}

// EffectState is an outbox row's position in its lifecycle.
type EffectState int

const (
	// EffectPending is queued and waiting for its next attempt.
	EffectPending EffectState = iota
	// EffectRunning has been claimed by the dispatcher.
	EffectRunning
	// EffectDone succeeded and is retained briefly for diagnostics.
	EffectDone
	// EffectDead exhausted its retries. It is never silently discarded —
	// UserVisible decides whether the user is told or only the log is.
	EffectDead
)

func (s EffectState) String() string {
	switch s {
	case EffectPending:
		return "pending"
	case EffectRunning:
		return "running"
	case EffectDone:
		return "done"
	case EffectDead:
		return "dead"
	default:
		return fmt.Sprintf("EffectState(%d)", int(s))
	}
}

// Effects is the generated registry.
type Effects []Effect

// NewEffects validates a registry, rejecting a duplicate name. Two effects
// sharing a name would collide on the outbox's (effect, idem_key) uniqueness
// and silently drop one of them.
func NewEffects(es ...Effect) (Effects, error) {
	seen := map[string]Effect{}
	for _, e := range es {
		name := e.Name()
		if name == "" {
			return nil, fmt.Errorf("local: effect %T has an empty name", e)
		}
		if prev, dup := seen[name]; dup {
			return nil, fmt.Errorf(
				"local: two effects are named %q (%T and %T) — the name is half of the "+
					"outbox's uniqueness key, so one of them would never run", name, prev, e)
		}
		seen[name] = e
	}
	return append(Effects(nil), es...), nil
}

// MustEffects is NewEffects for generated code.
//
// Used by generated code.
func MustEffects(es ...Effect) Effects {
	out, err := NewEffects(es...)
	if err != nil {
		panic(err)
	}
	return out
}

// EffectPolicy bounds retries. Effects reach the outside world, so the
// defaults are patient rather than eager: a webhook endpoint that is down for
// ten minutes should not exhaust an effect's budget.
type EffectPolicy struct {
	// MaxAttempts before the row is dead-lettered. Zero means the default.
	MaxAttempts int
	// BaseDelay is the first retry delay; each subsequent one doubles.
	BaseDelay time.Duration
	// MaxDelay caps the backoff.
	MaxDelay time.Duration
	// Timeout bounds one Run.
	Timeout time.Duration
	// RetainDone is how long a succeeded row stays for diagnostics before the
	// dispatcher sweeps it.
	RetainDone time.Duration
}

// DefaultEffectPolicy is what an application gets without saying anything.
func DefaultEffectPolicy() EffectPolicy {
	return EffectPolicy{
		MaxAttempts: 12,
		BaseDelay:   time.Second,
		MaxDelay:    10 * time.Minute,
		Timeout:     30 * time.Second,
		RetainDone:  24 * time.Hour,
	}
}

func (p EffectPolicy) withDefaults() EffectPolicy {
	d := DefaultEffectPolicy()
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = d.MaxAttempts
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = d.BaseDelay
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = d.MaxDelay
	}
	if p.Timeout <= 0 {
		p.Timeout = d.Timeout
	}
	if p.RetainDone <= 0 {
		p.RetainDone = d.RetainDone
	}
	return p
}

// backoff returns how long to wait before attempt n, counting from zero.
// Doubling from BaseDelay, capped at MaxDelay.
func (p EffectPolicy) backoff(attempt int) time.Duration {
	d := p.BaseDelay
	for range attempt {
		d *= 2
		if d >= p.MaxDelay {
			return p.MaxDelay
		}
	}
	return d
}

// Queue schedules an effect to run after this transaction commits.
//
// The row is written inside the caller's transaction, which is the whole
// point: there is no window in which the state change is durable and the
// effect is not queued. A process killed between the two finds the work
// waiting when it restarts.
//
// Used by generated code and by hand-written commands that trigger effects.
func (tx *Tx) Queue(effect string, idemKey, payload []byte) error {
	return tx.ws.queueEffect(tx, effect, idemKey, payload)
}
