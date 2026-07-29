// Package transport is the network seam.
//
// It exists so that the replication engine can be developed, tested, and
// debugged without a network, without CGO, and without iroh. `sync` depends on
// the interfaces below and never on an implementation, which is what makes the
// fault matrix in DESIGN.md §13 affordable: every partition, every reorder,
// every long-offline peer is a few lines of in-memory bookkeeping rather than
// an integration environment.
//
// At v0.0.x there is exactly one implementation, the deterministic simulator in
// localtest. The iroh one arrives at v0.1.0 and is the only package in the
// whole framework permitted to import the iroh bindings (DESIGN.md §2). If that
// dependency ever regresses, nothing above this interface has to change — which
// is the point of Gate B having a named fallback.
package transport

import (
	"context"
	"errors"
	"io"
	"time"
)

// EndpointID identifies a network endpoint. It is deliberately *not* a replica
// identity: iroh authenticates the connection, while HELLO's proof over the
// channel binding authenticates the replica (DESIGN.md §9.1).
//
// Keeping them apart is what lets an endpoint key rotate without touching
// membership, lets one replica be reachable at several endpoints, and stops a
// stolen endpoint key from granting workspace write access.
type EndpointID [32]byte

// IsZero reports whether this is the unset endpoint.
func (e EndpointID) IsZero() bool { return e == EndpointID{} }

// Addr is where to reach a peer: an endpoint plus whatever hints the transport
// can use to get there. The hints are advisory — a transport that can reach the
// endpoint without them must do so.
type Addr struct {
	Endpoint EndpointID
	// Relay is the relay URL to fall back to when no direct path exists.
	Relay string
	// Direct are candidate host:port addresses to try first.
	Direct []string
}

// Ticket is a shareable address for one endpoint, as an invitation carries it
// (DESIGN.md §9.5). It is opaque: only the transport that minted it parses it.
type Ticket string

// PathKind distinguishes how a connection is currently carried, which is the
// difference between "working" and "working but every message pays a relay
// round trip" — a distinction the UI must not collapse (DESIGN.md §14.1).
type PathKind int

const (
	// PathNone means no path is established.
	PathNone PathKind = iota
	// PathRelay means traffic is going through a relay.
	PathRelay
	// PathDirect means a direct path was established, usually after hole
	// punching.
	PathDirect
)

func (p PathKind) String() string {
	switch p {
	case PathRelay:
		return "relay"
	case PathDirect:
		return "direct"
	default:
		return "none"
	}
}

// PathInfo describes the current route to a peer.
type PathInfo struct {
	Kind PathKind
	// RTT is the last measured round trip, zero when unknown.
	RTT time.Duration
	// Migrations counts how many times the path changed under this
	// connection. A connection that keeps migrating is a connection whose
	// latency is about to be blamed on the database.
	Migrations int
}

// Transport is an endpoint: it dials out, accepts in, and closes.
//
// This is the whole surface `sync` is allowed to know about. Anything richer —
// hole punching, relay selection, address discovery — is an implementation
// detail below it, because those are exactly the things that differ between a
// simulator and a real network.
type Transport interface {
	// EndpointID is this endpoint's identity.
	EndpointID() EndpointID

	// Ticket mints a shareable address for this endpoint.
	Ticket(ctx context.Context) (Ticket, error)

	// Dial opens a connection to a peer.
	Dial(ctx context.Context, addr Addr) (Conn, error)

	// Accept returns the next inbound connection. It blocks until one arrives
	// or ctx is done.
	Accept(ctx context.Context) (Conn, error)

	// Close shuts the endpoint down. Outstanding connections are closed.
	Close(ctx context.Context) error
}

// Conn is one authenticated, encrypted connection to a peer.
//
// Streams are independently flow-controlled, which is not a detail: it is why a
// 400 MB attachment transfer cannot head-of-line-block an ACK (DESIGN.md §8.2).
// A transport that multiplexed everything onto one ordered stream would satisfy
// this interface and quietly break that property, so an implementation must
// provide genuine independence.
type Conn interface {
	// Remote is the peer's endpoint.
	Remote() EndpointID

	// OpenBi opens a bidirectional stream. The control stream and each blob
	// transfer use one.
	OpenBi(ctx context.Context) (Stream, error)

	// OpenUni opens a unidirectional stream. Operation batches use these,
	// because the sender never needs a reply on that stream — durability is
	// confirmed out of band by ACK on the control stream, which is the correct
	// decoupling: ACK means fsynced, not received (DESIGN.md §8.2).
	OpenUni(ctx context.Context) (io.WriteCloser, error)

	// AcceptBi returns the next inbound bidirectional stream.
	AcceptBi(ctx context.Context) (Stream, error)

	// AcceptUni returns the next inbound unidirectional stream.
	AcceptUni(ctx context.Context) (io.ReadCloser, error)

	// SendDatagram sends an unreliable, unordered message. Datagrams carry
	// exactly one thing — a hint that a head moved — so dropping every one of
	// them costs latency and nothing else (DESIGN.md §8.2). Returns
	// ErrTooLarge rather than fragmenting.
	SendDatagram(b []byte) error

	// RecvDatagram returns the next datagram.
	RecvDatagram(ctx context.Context) ([]byte, error)

	// Path reports how this connection is currently carried.
	Path() PathInfo

	// CloseWith closes the connection with a code and a reason, so the peer
	// can say *why* it was dropped rather than showing a timeout (DESIGN.md
	// §8.3).
	CloseWith(code uint32, reason string) error
}

// Stream is a bidirectional byte stream.
type Stream interface {
	io.ReadWriteCloser
	// CloseWrite half-closes, signalling end of data while still reading.
	CloseWrite() error
}

var (
	// ErrTooLarge means a datagram exceeded the path's limit. Datagrams are
	// hints, so the caller's correct response is to drop it, not to retry.
	ErrTooLarge = errors.New("transport: datagram too large")

	// ErrClosed means the endpoint or connection is closed.
	ErrClosed = errors.New("transport: closed")

	// ErrUnreachable means the peer could not be reached. It is distinct from
	// a refusal: unreachable is a network condition that backs off gently,
	// while a rejected handshake is semantic and backs off hard and visibly
	// (DESIGN.md §8.3).
	ErrUnreachable = errors.New("transport: peer unreachable")
)

// CloseCode values, so both sides agree on why a connection ended. These are
// wire vocabulary: a peer that does not recognise a code still shows the
// reason string, but the code is what diagnostics group by.
const (
	CloseNormal uint32 = iota
	CloseUpgradeRequiredRemote
	CloseUpgradeRequiredLocal
	CloseSchemaHashMismatch
	CloseNotAMember
	CloseBadProof
	CloseTooManyStreams
	CloseBusy
	CloseStrikeLimit
	CloseEpochFork
)
