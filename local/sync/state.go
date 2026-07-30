package sync

import (
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
)

// PeerState is where one peer sits in the session state machine of
// DESIGN.md §8.3.
//
// The states are kept distinct for the same reason DESIGN.md §14.1 keeps the
// five status dimensions distinct: "cannot reach the peer" and "reached the
// peer and it refused us" are different problems with different fixes, and a
// UI that renders both as a grey dot teaches the user to ignore it.
type PeerState int

const (
	// PeerIdle is a known peer with no connection and no attempt in flight.
	PeerIdle PeerState = iota
	// PeerDialing is an attempt in flight.
	PeerDialing
	// PeerHandshaking has a connection and is exchanging HELLO.
	PeerHandshaking
	// PeerCatchingUp is exchanging WANT and OPS to close a head gap.
	PeerCatchingUp
	// PeerLive has converged heads and is streaming new operations.
	PeerLive
	// PeerDraining is flushing ACKs before the session closes.
	PeerDraining
	// PeerBackoff is waiting before another dial. Network backoff is gentle;
	// a rejected handshake backs off much harder and surfaces to the user
	// rather than retrying quietly (DESIGN.md §8.3).
	PeerBackoff
	// PeerIncompatible reached the peer and could not agree a version. No
	// operations flow, and the reason is shown rather than retried away.
	PeerIncompatible
	// PeerEjected is a peer we closed on: revoked membership, or the strike
	// limit of DESIGN.md §8.4.
	PeerEjected
)

func (s PeerState) String() string {
	switch s {
	case PeerDialing:
		return "dialing"
	case PeerHandshaking:
		return "handshaking"
	case PeerCatchingUp:
		return "catching-up"
	case PeerLive:
		return "live"
	case PeerDraining:
		return "draining"
	case PeerBackoff:
		return "backoff"
	case PeerIncompatible:
		return "incompatible"
	case PeerEjected:
		return "ejected"
	default:
		return "idle"
	}
}

// PeerStatus is one peer's slice of the diagnostic model (DESIGN.md §14.1).
type PeerStatus struct {
	// Endpoint is the transport-level identity of the far side. It is not the
	// replica identity: an endpoint key can rotate without touching
	// membership, and one replica may be reachable at several endpoints
	// (DESIGN.md §9.1).
	Endpoint transport.EndpointID
	// Replica is the peer's operation-signing key, known once HELLO has been
	// verified and zero before that.
	Replica oplog.ReplicaID
	// State is where this peer sits in the session state machine.
	State PeerState
	// Reason explains a non-progressing state in words a user can read.
	Reason string
	// Path is how the connection is currently carried. "Working" and "working
	// but every message pays a relay round trip" are different facts
	// (DESIGN.md §14.1).
	Path transport.PathInfo
	// LastAck is when this peer last told us what it holds durably. A peer
	// that is connected but has not ACKed in an hour is not synchronized,
	// however green the connection looks.
	LastAck time.Time
	// Acked is what the peer last reported as durable, per replica. This is
	// what "fully synchronized" is computed from, and it is a claim about
	// *known* peer heads (DESIGN.md §14.1).
	Acked map[oplog.ReplicaID]uint64
	// Degraded reports that the peer's schema version is ahead of ours, so we
	// are storing its operations unapplied and forwarding them without
	// interpreting them (DESIGN.md §10.2).
	Degraded bool

	// Strikes is how many protocol violations this endpoint has accumulated
	// across sessions (DESIGN.md §8.4).
	Strikes int
	// QuarantinedUntil is when a strike-limit ejection expires, zero when the
	// endpoint is not quarantined.
	QuarantinedUntil time.Time
	// Blocked reports that the endpoint reached the across-sessions strike limit
	// and will not be dialed or accepted until a user clears it. It is separate
	// from a quarantine because only one of the two ends on its own.
	Blocked bool

	// Inflight is how many operations have been read from this peer and are not
	// yet durable, and InflightPeak the session's high-water mark
	// (DESIGN.md §8.4's bounded queue). A peak at the ceiling says the session
	// was reading faster than the disk could apply — which is backpressure
	// working, not a fault, and is the difference between diagnosing a slow peer
	// and a slow disk.
	Inflight     int
	InflightPeak int
	// Throttled is how long this peer's ingest has been delayed in total by
	// PeerBytesPerHour (DESIGN.md §16.1). It is a delay and never a rejection
	// (§16.1a), so a non-zero value here is a rate limit doing its job rather
	// than data being lost.
	Throttled time.Duration
}
