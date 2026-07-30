package localtest

import (
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// endpoint is one [transport.Transport] on the simulated net.
type endpoint struct {
	net  *Net
	id   transport.EndpointID
	name string

	// skew is this endpoint's clock offset, read by [Net.NowAt] and fed to the
	// HLC source by the harness (DESIGN.md §13.2).
	skew time.Duration

	// offlineUntil is the virtual instant this endpoint returns to the network.
	offlineUntil time.Duration

	closed  bool
	inbound []*conn
	conns   []*conn
}

var _ transport.Transport = (*endpoint)(nil)

// EndpointID is this endpoint's identity.
func (e *endpoint) EndpointID() transport.EndpointID { return e.id }

// Ticket mints a shareable address. The simulator's ticket is just the endpoint
// identity in hex: it is opaque to everything but [ParseTicket], which is the
// contract [transport.Ticket] asks for.
func (e *endpoint) Ticket(ctx context.Context) (transport.Ticket, error) {
	e.net.mu.Lock()
	defer e.net.mu.Unlock()
	if e.closed {
		return "", transport.ErrClosed
	}
	return transport.Ticket("allons-sim:" + hex.EncodeToString(e.id[:])), nil
}

// ParseTicket recovers the address a ticket names.
func ParseTicket(t transport.Ticket) (transport.Addr, error) {
	const prefix = "allons-sim:"
	s := string(t)
	if len(s) <= len(prefix) || s[:len(prefix)] != prefix {
		return transport.Addr{}, fmt.Errorf("localtest: %q is not a simulator ticket", s)
	}
	raw, err := hex.DecodeString(s[len(prefix):])
	if err != nil || len(raw) != 32 {
		return transport.Addr{}, fmt.Errorf("localtest: malformed simulator ticket")
	}
	var id transport.EndpointID
	copy(id[:], raw)
	return transport.Addr{Endpoint: id}, nil
}

// ResolveTicket turns a ticket into a dialable address, which is what lets
// `(*sync.Engine).AddPeer` be exercised against the simulator as well as against
// the real transport (DESIGN.md §9.5, ROADMAP 0.1-e).
//
// Having both implementations answer this is the point: pairing is one call on
// the engine, and a simulator that could not resolve a ticket would leave that
// call testable only where the fault matrix is expensive.
func (e *endpoint) ResolveTicket(_ context.Context, t transport.Ticket) (transport.Addr, error) {
	return ParseTicket(t)
}

// Dial opens a connection to a peer.
//
// Establishment is synchronous, and deliberately so: Dial is the one call that
// reports reachability, and a Dial that only failed once the scheduler ran
// would force every test to guess how long to wait before believing
// [transport.ErrUnreachable]. Streams and bytes are scheduled; the handshake
// that decides whether the peer is there at all is not.
func (e *endpoint) Dial(ctx context.Context, addr transport.Addr) (transport.Conn, error) {
	n := e.net
	n.mu.Lock()
	defer n.mu.Unlock()

	if e.closed {
		return nil, transport.ErrClosed
	}
	peer := n.endpoints[addr.Endpoint]
	if peer == nil || peer.closed {
		return nil, transport.ErrUnreachable
	}
	// Both directions must be up. A one-way partition that let the dial through
	// would produce a connection whose replies are silently lost, which is a
	// state to reach by partitioning after connecting, not before.
	if !n.upLocked(e.id, peer.id) || !n.upLocked(peer.id, e.id) {
		return nil, transport.ErrUnreachable
	}

	local := &conn{net: n, local: e, remote: peer}
	accepted := &conn{net: n, local: peer, remote: e}
	local.peer, accepted.peer = accepted, local

	e.conns = append(e.conns, local)
	peer.conns = append(peer.conns, accepted)
	peer.inbound = append(peer.inbound, accepted)

	n.record(Event{Kind: KindDial, From: e.id, To: peer.id})
	n.broadcastLocked()
	return local, nil
}

// Accept returns the next inbound connection, blocking until one arrives or ctx
// is done.
func (e *endpoint) Accept(ctx context.Context) (transport.Conn, error) {
	n := e.net
	n.mu.Lock()
	for {
		if e.closed {
			n.mu.Unlock()
			return nil, transport.ErrClosed
		}
		if len(e.inbound) > 0 {
			c := e.inbound[0]
			e.inbound = e.inbound[1:]
			n.mu.Unlock()
			return c, nil
		}
		wake := n.waitLocked()
		n.mu.Unlock()
		select {
		case <-wake:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		n.mu.Lock()
	}
}

// Close shuts the endpoint down. Outstanding connections are closed.
func (e *endpoint) Close(ctx context.Context) error {
	n := e.net
	n.mu.Lock()
	defer n.mu.Unlock()
	if e.closed {
		return nil
	}
	e.closed = true
	for _, c := range e.conns {
		c.closeLocked(transport.CloseNormal, "endpoint closed")
	}
	e.inbound = nil
	n.record(Event{Kind: KindClose, From: e.id, Detail: "endpoint"})
	n.broadcastLocked()
	return nil
}
