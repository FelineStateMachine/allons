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
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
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
// Naming exactly these operations is what keeps the engine honest: it can read
// ranges, apply batches, read heads, ask whether a peer is a member, and keep a
// strike ledger, and it has no way to write a row, skip the reducer, or decide
// that an operation it just relayed was fine.
//
// The last three arrived at v0.2.0 and each one is a question `sync` cannot
// answer for itself. Membership is a fact about the operation log; the durable
// strike ledger is a row in `peer_strikes`. Both were previously either absent
// or in memory only, and both are here rather than reached for directly because
// this package must not see SQL — an engine that could write a row could write
// one the reducers never saw.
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

	// AdmitPeer asks the replicated membership whether a peer may hold a
	// session at all (DESIGN.md §9.2).
	//
	// It is here rather than in `sync` because the answer is a fact about the
	// operation log, and this package deliberately cannot read one. What `sync`
	// does for itself is the half that needs no log — the certificate in HELLO
	// is decoded, its signature checked against the key it names as issuer, and
	// its workspace compared with ours, all in negotiate, before this is called.
	// What that half cannot establish is whether the issuer ever held the
	// authority it exercised, because that is a question about membership as of
	// an HLC and membership lives in `local`.
	//
	// An error means the store could not be read, and is not the peer's fault:
	// the session ends on the network budget rather than the semantic one and
	// nobody is struck. A refusal is a statement about the peer, and carries a
	// Reason a user can read.
	AdmitPeer(ctx context.Context, peer PeerIdentity) (Admission, error)

	// LoadPeerStrikes returns the durable half of DESIGN.md §8.4's strike
	// ledger: what each endpoint has accumulated across sessions, and whether it
	// is blocked.
	//
	// The engine reads this once, at Start, and holds it in memory thereafter.
	// A ledger that had to be re-read per decision would put a query on the
	// accept path, which is the path a peer flooding us controls.
	LoadPeerStrikes(ctx context.Context) ([]PeerStrike, error)

	// SavePeerStrike persists one endpoint's record.
	//
	// A record with no strikes, no block and no quarantine means "forget this
	// endpoint": it is what Engine.Unblock produces, and an implementation is
	// expected to delete the row rather than store a row that says nothing. The
	// alternative — a separate Forget method — would be a second way to spell
	// the same state and therefore a second way for the two to disagree.
	SavePeerStrike(ctx context.Context, rec PeerStrike) error
}

// PeerIdentity is what a handshake has established about the far side by the
// time membership is asked about, and nothing more.
//
// The three fields are the three identities DESIGN.md §9.1 keeps apart, and
// they are kept apart here for the reason §9.1 gives: Replica is proved by the
// HELLO proof and is what membership is about; Endpoint is where the connection
// came from and is what a strike or a quarantine is keyed by; Cert is a claim
// the peer makes about itself, which is worth exactly what its signature and
// the log say it is.
type PeerIdentity struct {
	// Replica is the peer's operation-signing key, proved by the HELLO proof
	// over the channel binding (DESIGN.md §8.1).
	Replica oplog.ReplicaID
	// Endpoint is the transport identity the connection arrived on.
	Endpoint transport.EndpointID
	// Cert is the capability the peer presented, verbatim. It has already been
	// decoded, signature-checked and matched to this workspace by the time this
	// is handed over; it travels on so the workspace can record or display the
	// bytes the issuer actually signed rather than a re-encoding of them.
	Cert []byte
}

// Admission is the workspace's answer about one peer.
type Admission struct {
	// Admitted reports whether the session may proceed.
	Admitted bool
	// Role is what the log says the peer holds, for the log line and the peers
	// panel. Empty when refused, and never an authorization input: an operation
	// is authorized at its own HLC on the apply path, not by whatever role a
	// handshake happened to observe.
	Role string
	// Reason explains a refusal in words a user can read (DESIGN.md §14.1's
	// rule that "cannot reach it" and "refused it" must never render the same).
	Reason string
}

// PeerStrike is one endpoint's durable misbehaviour record (DESIGN.md §8.4,
// `peer_strikes`).
//
// The per-session count of §8.4's "3 strikes" is deliberately absent. It exists
// to end a conversation that has gone wrong, and a conversation does not survive
// a restart, so persisting it would carry a fault forward as if it were an
// attack. What survives is what is meant to: the across-sessions total, the
// block it leads to, and the quarantine that is still running.
type PeerStrike struct {
	// Endpoint is the transport identity the record is about.
	Endpoint transport.EndpointID
	// Strikes is the across-sessions total.
	Strikes int
	// Blocked reports that the persistent limit was reached and only a user can
	// clear it.
	Blocked bool
	// QuarantinedUntil is when a strike-limit ejection expires, zero when none
	// is running.
	QuarantinedUntil time.Time
	// LastReason is the §8.4 reason for the most recent strike, for the peers
	// panel.
	LastReason string
	// LastStrikeAt is when it was earned.
	LastStrikeAt time.Time
}
