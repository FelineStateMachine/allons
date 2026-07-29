package localtest

import (
	"context"
	"io"

	"github.com/FelineStateMachine/allons/local/transport"
)

// datagramQueue bounds how many undelivered hints a connection holds. Datagrams
// are lossy by contract (DESIGN.md §8.2), so a full queue drops the oldest
// rather than applying backpressure — backpressure on a hint would be a way to
// stall the sender with something that was never worth stalling for.
const datagramQueue = 64

// conn is one side of a simulated connection.
type conn struct {
	net           *Net
	local, remote *endpoint
	peer          *conn

	closed bool

	inBi  []*biStream
	inUni []*uniReader
	dgIn  [][]byte

	// pipes are every stream direction this side owns, so a close can tear them
	// all down and unblock whoever is reading them.
	pipes []*pipe
}

var _ transport.Conn = (*conn)(nil)

// Remote is the peer's endpoint.
func (c *conn) Remote() transport.EndpointID { return c.remote.id }

// OpenBi opens a bidirectional stream. The control stream and each blob
// transfer use one (DESIGN.md §8.2).
func (c *conn) OpenBi(ctx context.Context) (transport.Stream, error) {
	n := c.net
	n.mu.Lock()
	defer n.mu.Unlock()
	if c.closed || c.peer == nil || c.peer.closed {
		return nil, transport.ErrClosed
	}

	id := n.nextStreamID()
	out := n.newPipe(id, c, c.peer)
	in := n.newPipe(id, c.peer, c)

	mine := &biStream{w: out, r: in}
	theirs := &biStream{w: in, r: out}

	n.sendOpen(&packet{
		kind: pktOpen, from: c.local.id, to: c.remote.id,
		pipe: out, dst: c.peer, openBi: theirs,
	})
	return mine, nil
}

// OpenUni opens a unidirectional stream. Operation batches use these, because
// the sender never needs a reply on that stream — durability is confirmed out
// of band by ACK on the control stream (DESIGN.md §8.2).
func (c *conn) OpenUni(ctx context.Context) (io.WriteCloser, error) {
	n := c.net
	n.mu.Lock()
	defer n.mu.Unlock()
	if c.closed || c.peer == nil || c.peer.closed {
		return nil, transport.ErrClosed
	}

	id := n.nextStreamID()
	out := n.newPipe(id, c, c.peer)

	n.sendOpen(&packet{
		kind: pktOpen, from: c.local.id, to: c.remote.id,
		pipe: out, dst: c.peer, openUni: &uniReader{p: out},
	})
	return &uniWriter{p: out}, nil
}

// AcceptBi returns the next inbound bidirectional stream.
func (c *conn) AcceptBi(ctx context.Context) (transport.Stream, error) {
	n := c.net
	n.mu.Lock()
	for {
		if c.closed {
			n.mu.Unlock()
			return nil, transport.ErrClosed
		}
		if len(c.inBi) > 0 {
			s := c.inBi[0]
			c.inBi = c.inBi[1:]
			n.mu.Unlock()
			return s, nil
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

// AcceptUni returns the next inbound unidirectional stream.
func (c *conn) AcceptUni(ctx context.Context) (io.ReadCloser, error) {
	n := c.net
	n.mu.Lock()
	for {
		if c.closed {
			n.mu.Unlock()
			return nil, transport.ErrClosed
		}
		if len(c.inUni) > 0 {
			s := c.inUni[0]
			c.inUni = c.inUni[1:]
			n.mu.Unlock()
			return s, nil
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

// SendDatagram sends an unreliable, unordered message. It returns
// [transport.ErrTooLarge] rather than fragmenting, because a datagram carries
// exactly one hint and an oversize hint is one to abandon, not to split
// (DESIGN.md §8.2).
func (c *conn) SendDatagram(b []byte) error {
	n := c.net
	n.mu.Lock()
	defer n.mu.Unlock()
	if c.closed || c.peer == nil || c.peer.closed {
		return transport.ErrClosed
	}
	if len(b) > n.mtu {
		n.record(Event{Kind: KindTooLarge, From: c.local.id, To: c.remote.id, Bytes: len(b)})
		return transport.ErrTooLarge
	}
	// Unlike a stream chunk, a datagram that meets a down link evaporates. It
	// is never parked and never retransmitted; that is the entire difference.
	if !n.upLocked(c.local.id, c.remote.id) {
		n.record(Event{Kind: KindDatagramDrop, From: c.local.id, To: c.remote.id,
			Bytes: len(b), Detail: "link down"})
		return nil
	}
	n.transmitLocked(&packet{
		kind: pktDatagram, from: c.local.id, to: c.remote.id,
		dst: c.peer, payload: append([]byte(nil), b...),
	}, 0)
	return nil
}

// RecvDatagram returns the next datagram.
func (c *conn) RecvDatagram(ctx context.Context) ([]byte, error) {
	n := c.net
	n.mu.Lock()
	for {
		if len(c.dgIn) > 0 {
			b := c.dgIn[0]
			c.dgIn = c.dgIn[1:]
			n.mu.Unlock()
			return b, nil
		}
		if c.closed {
			n.mu.Unlock()
			return nil, transport.ErrClosed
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

func (c *conn) pushDatagramLocked(b []byte) {
	if len(c.dgIn) >= datagramQueue {
		c.dgIn = c.dgIn[1:]
		c.net.record(Event{Kind: KindDatagramDrop, From: c.remote.id, To: c.local.id,
			Detail: "receive queue full"})
	}
	c.dgIn = append(c.dgIn, b)
}

// Path reports how this connection is currently carried.
func (c *conn) Path() transport.PathInfo {
	n := c.net
	n.mu.Lock()
	defer n.mu.Unlock()
	l := n.linkLocked(c.local.id, c.remote.id)
	if !n.upLocked(c.local.id, c.remote.id) {
		return transport.PathInfo{Kind: transport.PathNone, Migrations: l.migrations}
	}
	// RTT is the round trip a caller would measure: two one-way delays at the
	// midpoint of the configured range, plus the relay surcharge on both legs.
	one := (l.minLatency + l.maxLatency) / 2
	if l.path == transport.PathRelay {
		one += relayExtra
	}
	return transport.PathInfo{Kind: l.path, RTT: 2 * one, Migrations: l.migrations}
}

// CloseWith closes the connection with a code and a reason, so the peer can say
// why it was dropped rather than showing a timeout (DESIGN.md §8.3). The reason
// lands in the trace, which is where a test goes looking for it.
func (c *conn) CloseWith(code uint32, reason string) error {
	n := c.net
	n.mu.Lock()
	defer n.mu.Unlock()
	c.closeLocked(code, reason)
	n.broadcastLocked()
	return nil
}

func (c *conn) closeLocked(code uint32, reason string) {
	if c.closed {
		return
	}
	c.closed = true
	for _, p := range c.pipes {
		p.dead = true
	}
	c.net.record(Event{Kind: KindClose, From: c.local.id, To: c.remote.id,
		Detail: closeDetail(code, reason)})
	if c.peer != nil && !c.peer.closed {
		c.peer.closed = true
		for _, p := range c.peer.pipes {
			p.dead = true
		}
	}
}

func (n *Net) nextStreamID() uint64 {
	n.nextStream++
	return n.nextStream
}

// sendOpen puts a stream-open notification on the wire. Callers hold mu.
func (n *Net) sendOpen(pk *packet) {
	n.transmitLocked(pk, 0)
}
