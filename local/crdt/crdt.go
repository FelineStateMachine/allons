// Package crdt holds the merge rules for the four replicated types in
// DESIGN.md §7.3 — last-writer-wins register, observed-remove set, PN-counter,
// and tombstone — in the two forms the rest of the framework needs them.
//
// The first form is [Stamp] and its comparisons: the register merge decision as
// a pure function, so the rule is written down and tested once instead of being
// re-derived by hand in every generated reducer.
//
// The second form is the SQL those merges compile to. Reducers are generated
// code a developer reads and steps through in a debugger, never a table-driven
// interpreter (DESIGN.md §5.3), so this package does not execute merges. It
// builds the statement text at generate time and the emitted reducer contains a
// literal string. Nothing here touches a database or reflects over a struct.
//
// Every statement these builders produce is idempotent, commutative, and
// associative, which is what convergence means for these four types. The
// permutation property test in DESIGN.md §13.3 is the check that the claim
// holds; it lives in this package's tests and drives real statements through a
// real SQLite database.
//
// Per DESIGN.md §2 this package imports stdlib and the identifier types from
// local, and nothing else in the framework.
package crdt

import (
	"bytes"
	"fmt"

	"github.com/FelineStateMachine/allons/local"
)

// Stamp is the (hlc, replica, op) triple that orders two writes to the same
// field. It is the tie-break column of DESIGN.md §7.3 as a value.
//
// The zero Stamp is the never-written field: DESIGN.md §6.2 stores "no writer
// has ever set this column" as `<col>_hlc = 0`, which sorts below every real
// clock, so the first genuine write from any replica wins against it rather
// than losing to a value nobody chose.
type Stamp struct {
	// HLC is the writer's hybrid logical clock reading (DESIGN.md §7.2).
	HLC local.HLC
	// Replica is the operation-signing key of the device that wrote it.
	Replica local.ReplicaID
	// OpID is the content hash of the operation that carried the write.
	OpID local.OpID
}

// IsZero reports whether this is the never-written stamp.
func (s Stamp) IsZero() bool { return s == Stamp{} }

// String renders the stamp for diagnostics and test failures. It is not a
// wire or storage format.
func (s Stamp) String() string {
	return fmt.Sprintf("%s/%s/%s", s.HLC, s.Replica.Short(), s.OpID.Short())
}

// Wins reports whether s should replace cur, applying DESIGN.md §7.3's order:
// higher HLC, then the lexicographically greater replica id, then the greater
// op id.
//
// It is strict. A stamp does not beat itself, so an operation that has already
// landed loses to its own record and a redelivery is a genuine no-op — see
// [RegisterUpdate], whose WHERE clause is this comparison and which touches no
// rows the second time. Strictness does not change the *state* a replica
// converges to, since the only stamp that can tie an operation is its own; what
// it buys is that a peer forwarding a duplicate costs nothing rather than a
// rewrite, a WAL page, and a change notification.
//
// # Why the op-id leg is here, and why the SQL not having it is not a gap
//
// [RegisterUpdate] compares two legs, not three: DESIGN.md §6.2 gives each
// register a `<col>_hlc` and a `<col>_rep` and no per-column op id. The third
// leg decides only when two operations share both an HLC and a replica, so the
// two forms agree on every input that can occur, and disagree on none — the
// SQL is the same order restricted to its reachable domain, not a lossy
// approximation of it. Three properties close that domain:
//
//   - Within a process, [local.Clock.Now] advances the counter whenever wall
//     time does not, so one replica cannot issue one reading twice (§7.2). The
//     bound is exact: the counter is 16 bits, so a frozen millisecond yields
//     65536 distinct readings before it wraps, and each reading is consumed by
//     one durable SQLite transaction. TestClockNeverRepeatsAReading pins it.
//   - Across a restart, the commit path persists `last_hlc` inside the same
//     SQLite transaction as the operation it stamps, so no crash can leave an
//     operation durable with its reading unpersisted, and a machine whose clock
//     jumped backwards resumes from the persisted counter rather than from wall
//     time (§7.2).
//   - Across a restore, `allons export`/import mints a *new* replica identity
//     precisely so a reissued reading cannot collide with the original
//     replica's history; two machines sharing a `replica_id` is named in §16.2
//     as the one thing that genuinely corrupts a workspace, and §7.1's signed,
//     gapless per-replica `seq` is what makes the sharing detectable.
//
// The leg is nonetheless computed rather than left to fall through as "neither
// wins", because a partial order is not something a convergence argument
// survives: two peers receiving the pair in opposite orders would each keep a
// different value, and no test applying operations in a fixed order would ever
// show it. Making the order total costs one comparison and removes the case
// from the argument entirely.
func (s Stamp) Wins(cur Stamp) bool {
	if s.HLC != cur.HLC {
		return s.HLC > cur.HLC
	}
	if s.Replica != cur.Replica {
		return bytes.Compare(s.Replica[:], cur.Replica[:]) > 0
	}
	return bytes.Compare(s.OpID[:], cur.OpID[:]) > 0
}

// WinsTombstone is [Stamp.Wins] with DESIGN.md §7.3's exception: on an exact
// HLC tie a delete beats a non-delete, because `deleted=1` sorts above `0`.
// The replica id breaks a tie between two writes that agree on both.
//
// The flag values are arguments rather than fields because the ordering key is
// (hlc, deleted, replica) — the boolean sits *between* the two identity legs,
// so it cannot be folded into Stamp without changing what Stamp means for the
// other three types.
func (s Stamp) WinsTombstone(cur Stamp, incoming, current bool) bool {
	if s.HLC != cur.HLC {
		return s.HLC > cur.HLC
	}
	if incoming != current {
		return incoming
	}
	if s.Replica != cur.Replica {
		return bytes.Compare(s.Replica[:], cur.Replica[:]) > 0
	}
	return bytes.Compare(s.OpID[:], cur.OpID[:]) > 0
}
