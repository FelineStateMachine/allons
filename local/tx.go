package local

import (
	"context"
	"database/sql"
)

// Tx is one open transaction. Everything a command does — validation reads,
// mutations through generated repositories, change notifications — happens
// against it, and either all of it lands or none of it does.
//
// Methods on repositories obtained with In(tx) take no ctx: the transaction
// already carries one, and accepting a second invites passing a different
// context than the transaction is running under. tx.Context() is there when a
// call downstream needs it.
type Tx struct {
	ctx     context.Context
	sqlTx   *sql.Tx
	ws      *workspaceImpl
	notices []notice
	// hlc is the clock reading assigned to every operation this transaction
	// emits. One reading per transaction, so a multi-model command is a single
	// point in logical time rather than a smear across several.
	hlc HLC

	// emitted counts the operations this transaction has appended, which is
	// what gives each one its position within the transaction. Two operations
	// sharing a transaction share an HLC, so the sequence number is what keeps
	// their order total.
	emitted uint64

	// applied counts the operations this transaction reduced, remote ones
	// included. State-derived projections key on it: a transaction that reduced
	// nothing has nothing to maintain, and refreshing one anyway would recompute
	// the whole projection for a read (DESIGN.md §7.5).
	applied int

	// touched is what this transaction's reducers reported writing. It is the
	// only source a state-derived projection's refresh reads: notices above are
	// the UI's change feed, and they are populated by generated repositories on
	// the local path only, which is precisely why they could not serve this
	// purpose.
	touched []EntityRef

	// touchedAll records that some reducer reported it could not enumerate what
	// it wrote. One such operation makes the whole transaction's refresh a full
	// recompute, which is the safe direction: refreshing only the rows we happen
	// to know about would leave the rest stale, and a projection that is
	// silently behind is worse than one that was expensive to maintain.
	touchedAll bool
}

type notice struct {
	topic    string
	entities []EntityRef
}

// Context returns the transaction's context.
func (tx *Tx) Context() context.Context { return tx.ctx }

// Read returns a query-only handle scoped to this transaction, so a validation
// read observes this transaction's own uncommitted writes.
func (tx *Tx) Read() ReadTx { return tx.sqlTx }

// Workspace returns the workspace this transaction belongs to.
func (tx *Tx) Workspace() *Workspace { return tx.ws.pub }

// HLC returns the clock reading assigned to this transaction's operations.
func (tx *Tx) HLC() HLC { return tx.hlc }

// Notify records a change event to publish after the transaction commits.
// Publishing after commit rather than during is what guarantees a fragment
// that refreshes on the event reads committed state.
//
// Generated repositories call this for you; hand-written commands that mutate
// through the framework rarely need it.
func (tx *Tx) Notify(topic string, entities ...EntityRef) {
	tx.notices = append(tx.notices, notice{topic: topic, entities: entities})
}

// record folds one reducer's report of what it wrote into the transaction's.
//
// A single report of "I did not enumerate" makes the whole transaction's
// refresh a full recompute and stays that way: once one operation's rows are
// unknown, the set the projections would otherwise be handed is incomplete, and
// an incomplete set is the one input that turns a refresh into silent staleness.
func (tx *Tx) record(t Touched) {
	if !t.known {
		tx.touchedAll = true
		return
	}
	tx.touched = append(tx.touched, t.rows...)
}

// ── the generated-code surface ──────────────────────────────────────────────
//
// Everything below is called by code that `allons generate` emits. It is
// public because generated code lives in the application's own module and so
// cannot import an internal package — not because applications should call it.
// Reaching for these by hand bypasses the typed repositories that exist to
// make the wrong thing not compile.

// Exec runs a write statement inside the transaction.
//
// Used by generated code. Not part of the author-facing API: authors mutate
// through generated repositories, whose read handles have no Exec at all
// (DESIGN.md §3.2a). A write issued here that does not also append an
// operation makes this replica diverge silently.
func (tx *Tx) Exec(query string, args ...any) (sql.Result, error) {
	return tx.sqlTx.ExecContext(tx.ctx, query, args...)
}

// Query runs a read statement inside the transaction.
//
// Used by generated code.
func (tx *Tx) Query(query string, args ...any) (*sql.Rows, error) {
	return tx.sqlTx.QueryContext(tx.ctx, query, args...)
}

// QueryRow runs a single-row read inside the transaction.
//
// Used by generated code.
func (tx *Tx) QueryRow(query string, args ...any) *sql.Row {
	return tx.sqlTx.QueryRowContext(tx.ctx, query, args...)
}

// WorkspaceID returns the workspace scope every generated statement binds as
// its first parameter.
//
// Used by generated code.
func (tx *Tx) WorkspaceID() WorkspaceID { return tx.ws.id }

// ReplicaID returns this device's operation-signing identity, which is the
// tie-break stored alongside every LWW field.
//
// Used by generated code.
func (tx *Tx) ReplicaID() ReplicaID { return tx.ws.replicaID }
