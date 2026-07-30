// Package sync is the replication engine: one session per peer, a handshake
// that exchanges heads, catch-up by range, live push, and the anti-entropy
// timer that is the whole thing's correctness backstop.
//
// The dependency that defines this package is the one it does *not* have.
// DESIGN.md §2 calls `sync → transport` the critical line: this package
// depends on the interfaces in local/transport and never on an implementation,
// which is what makes the fault matrix in §13 affordable — every partition,
// every reorder, every peer offline for a year is a few lines of in-memory
// bookkeeping instead of an integration environment. It does not import
// `local` either, for the plainer reason that `local` imports it; the workspace
// side of replication arrives through the Log interface below.
//
// The property to hold on to while reading: **anti-entropy is the correctness
// backstop and pushes are the optimisation** (DESIGN.md §8.3). Every Live
// session re-exchanges heads on a timer and re-derives what it is missing. If
// every push is lost and every datagram dropped, that timer alone converges the
// system. The push path exists so a keystroke on one device appears on another
// in milliseconds rather than in up to one anti-entropy interval — it is
// latency, never correctness, and the code is arranged so that deleting it
// would slow the system down without breaking it.
package sync

import (
	"context"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// Head is how much of one replica's operation sequence a workspace holds.
//
// Contiguous and Max are kept apart deliberately (DESIGN.md §8.3). Contiguous
// is a promise — every operation up to it is present — and is the only one
// that goes on the wire, because a peer that believed a gap was filled would
// stop offering the operation that fills it. Max is the frontier, and it exists
// so the UI can say "3 of 200 operations behind" rather than just "behind".
type Head struct {
	// Replica is the authoring replica.
	Replica oplog.ReplicaID
	// Contiguous is the highest gapless sequence number held.
	Contiguous uint64
	// Max is the highest sequence number held, gaps or not.
	Max uint64
}

// Descriptor is everything HELLO announces about a workspace that does not
// change during a session (DESIGN.md §8.1, §10).
type Descriptor struct {
	// WorkspaceID is the workspace being replicated. A peer announcing a
	// different one is not a peer, whatever else it proves.
	WorkspaceID oplog.WorkspaceID
	// ReplicaID is this device's operation-signing public key.
	ReplicaID oplog.ReplicaID
	// EpochID is the compaction epoch we author under (DESIGN.md §12.1).
	EpochID [32]byte
	// SchemaVersion is the application schema version this build reduces.
	SchemaVersion uint32
	// SchemaMinReadable is the oldest schema version its reducers read.
	SchemaMinReadable uint32
	// SchemaHash pins the generated code. A mismatch at equal SchemaVersion
	// means a tampered or hand-edited build, and two of those never converge
	// (DESIGN.md §10.2).
	SchemaHash [32]byte
	// MembershipCert is our capability, sent so a cold peer can authorize us
	// without a third party (DESIGN.md §8.1).
	MembershipCert []byte
}

// ApplyReport is what one batch did, in the terms the protocol has to react to.
//
// It exists because "the batch succeeded" and "every operation in the batch was
// acceptable" are different facts, and only the second one is a statement about
// the peer. A batch of two hundred operations containing one bad signature must
// apply the other hundred and ninety-nine (DESIGN.md §8.4), and must also cost
// the sender a strike — so the store has to be able to say both things at once.
type ApplyReport struct {
	// Applied is how many operations were reduced.
	Applied int
	// AlreadyApplied is how many were already held. Duplicate delivery is free
	// (DESIGN.md §7.1) and is the normal case for overlapping catch-up, not a
	// fault of anybody's.
	AlreadyApplied int
	// Quarantined is how many were verified and stored without being reduced:
	// an unknown kind, or a schema version above what a reducer declares
	// readable (DESIGN.md §10.2). These are *not* a strike. Quarantine is the
	// mixed-version mesh working as designed.
	Quarantined int
	// Rejected holds one stable reason code per operation refused and not
	// stored, in input order (DESIGN.md §14.2's codes: "bad_signature",
	// "unauthorized", …). The engine maps them onto strike reasons.
	//
	// It is a list of codes rather than a count because the reasons are not
	// interchangeable: a bad signature is a strike, and a payload this build
	// cannot read is not.
	Rejected []string
}

// Log is the workspace side of replication: everything the engine needs from
// the operation log, and nothing about how it is stored.
//
// It is an interface because `sync` must not import `local` — `local` imports
// `sync` (DESIGN.md §2) — but the shape is not an artefact of that constraint.
// Naming exactly these five operations is what keeps the engine honest: it can
// read ranges, apply batches, and read heads, and it has no way to write a row,
// skip the reducer, or decide that an operation it just relayed was fine.
type Log interface {
	// Descriptor returns what HELLO announces.
	Descriptor(ctx context.Context) (Descriptor, error)

	// Heads returns what this workspace holds, per replica.
	Heads(ctx context.Context) ([]Head, error)

	// Range returns up to limit operations authored by replica with sequence
	// numbers in [fromSeq, toSeq], in ascending sequence order. Absent
	// sequence numbers are simply absent: a hole is not an error, because the
	// point of asking is that somebody has the operations and we do not.
	Range(ctx context.Context, replica oplog.ReplicaID, fromSeq, toSeq uint64, limit int) ([]oplog.Envelope, error)

	// Apply reduces a batch of inbound operations and returns only once they
	// are durable, reporting what happened to each one.
	//
	// "Returns only once durable" is the contract the whole ACK story rests
	// on: the engine sends ACK after this returns and never before, because
	// ACK means fsynced rather than received (DESIGN.md §8.2). An
	// implementation that returned after an in-memory write would produce a
	// perfectly working system whose compaction floor at v0.5.0 deletes
	// operations no peer actually holds.
	//
	// LEFT FOR v0.5.0, and it is the sharp edge of that contract: DESIGN.md §6
	// runs SQLite with synchronous=NORMAL, under which a WAL commit survives a
	// process crash but is not fsynced until a checkpoint. An ACK therefore
	// promises "committed", which is strictly weaker than "on the platter"
	// after a power cut. Nothing before v0.5.0 depends on the difference; the
	// compaction floor there does, and it needs either synchronous=FULL on this
	// path or a checkpoint before the ACK. The fix belongs to whoever owns the
	// store, not to this interface — see docs/deferred.md.
	//
	// Duplicates and out-of-order batches are the caller's normal case, not an
	// error: op_id is a content hash and the reducers are idempotent
	// (DESIGN.md §7.1). A single malformed or unauthorized operation is also
	// not an error — refusing the batch over one bad envelope would hand any
	// member a cheap denial of service (DESIGN.md §8.4). Such an operation is
	// reported in the ApplyReport instead, which is what strike accounting
	// reads. Only a failure of the store itself is returned as an error, and it
	// ends the session.
	Apply(ctx context.Context, envelopes []oplog.Envelope) (ApplyReport, error)

	// RecordAck stores what a peer told us it holds durably. It feeds "fully
	// synchronized" in the UI and the compaction floor in DESIGN.md §12.
	RecordAck(ctx context.Context, peer oplog.ReplicaID, durable []Head) error
}
