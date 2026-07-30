package sync_test

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// A minimal in-memory transport, written here rather than imported.
//
// The real simulator is localtest's Net, built against these same interfaces
// (DESIGN.md §13.2). This package must not import it: localtest imports `sync`
// to drive replicas, so the dependency would cycle the moment the harness grows
// a sync-aware helper. Two hundred lines of connected pipes is the price of
// that boundary, and it buys the thing DESIGN.md §2 is protecting — proof that
// the engine compiles and converges against the interfaces alone, with no
// implementation anywhere in its import graph.
//
// What it deliberately does not model: latency, reordering, partial writes,
// and flow control. Those belong to the simulator, which owns the fault matrix.
// What it does model is the one distinction the engine's correctness rests on:
// streams are independent, and datagrams can be dropped wholesale.

type memNet struct {
	mu        sync.Mutex
	endpoints map[transport.EndpointID]*memTransport

	// dropDatagrams turns the network's datagram service off entirely, which
	// is half of the fault DESIGN.md §8.2 promises costs latency and nothing
	// else.
	dropDatagrams atomic.Bool

	// mute makes every write succeed and deliver nothing, in both directions.
	//
	// It is how a test produces the one condition a reliable stream cannot
	// otherwise show: a peer that is still connected as far as the transport is
	// concerned and has stopped saying anything. That is what
	// DESIGN.md §16.1's SessionTimeout exists for, and a partition that broke
	// the pipes would be an entirely different fault.
	mute atomic.Bool
}

func newMemNet() *memNet {
	return &memNet{endpoints: make(map[transport.EndpointID]*memTransport)}
}

func (n *memNet) endpoint(name string) *memTransport {
	var id transport.EndpointID
	copy(id[:], name)

	t := &memTransport{
		net:      n,
		id:       id,
		incoming: make(chan transport.Conn, 8),
		closed:   make(chan struct{}),
	}
	n.mu.Lock()
	n.endpoints[id] = t
	n.mu.Unlock()
	return t
}

func (n *memNet) lookup(id transport.EndpointID) (*memTransport, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	t, ok := n.endpoints[id]
	return t, ok
}

type memTransport struct {
	net      *memNet
	id       transport.EndpointID
	incoming chan transport.Conn

	closeOnce sync.Once
	closed    chan struct{}
}

func (t *memTransport) EndpointID() transport.EndpointID { return t.id }

func (t *memTransport) Ticket(context.Context) (transport.Ticket, error) {
	return transport.Ticket(hex.EncodeToString(t.id[:])), nil
}

// ResolveTicket makes this transport a sync.TicketResolver: it parses the
// tickets it minted and nobody else's.
func (t *memTransport) ResolveTicket(_ context.Context, tk transport.Ticket) (transport.Addr, error) {
	raw, err := hex.DecodeString(string(tk))
	if err != nil || len(raw) != 32 {
		return transport.Addr{}, errors.New("memnet: not one of our tickets")
	}
	var id transport.EndpointID
	copy(id[:], raw)
	return transport.Addr{Endpoint: id}, nil
}

func (t *memTransport) Dial(ctx context.Context, addr transport.Addr) (transport.Conn, error) {
	peer, ok := t.net.lookup(addr.Endpoint)
	if !ok {
		return nil, transport.ErrUnreachable
	}
	ours, theirs := newConnPair(t.net, t.id, peer.id)
	select {
	case peer.incoming <- theirs:
		return ours, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-peer.closed:
		return nil, transport.ErrUnreachable
	}
}

func (t *memTransport) Accept(ctx context.Context) (transport.Conn, error) {
	select {
	case c := <-t.incoming:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.closed:
		return nil, transport.ErrClosed
	}
}

func (t *memTransport) Close(context.Context) error {
	t.closeOnce.Do(func() { close(t.closed) })
	return nil
}

// ── connections ─────────────────────────────────────────────────────────────

type memConn struct {
	net    *memNet
	local  transport.EndpointID
	remote transport.EndpointID
	peer   *memConn

	biIn  chan transport.Stream
	uniIn chan io.ReadCloser
	dgIn  chan []byte

	closeOnce sync.Once
	closed    chan struct{}

	// code is the close code this side was closed with, whichever end called
	// CloseWith. A real transport delivers it to the peer (DESIGN.md §8.3 —
	// "the UI can say *why*"), so the stub records it: a test asserting that a
	// peer was told CloseStrikeLimit rather than merely disconnected has nowhere
	// else to look.
	code atomic.Uint32
	// gotCode is closed when a code has been recorded, so a test can wait for
	// one instead of polling.
	gotCode  chan struct{}
	codeOnce sync.Once
	mu       sync.Mutex
	pipes    []*memPipe
}

func newConnPair(net *memNet, a, b transport.EndpointID) (*memConn, *memConn) {
	mk := func(local, remote transport.EndpointID) *memConn {
		return &memConn{
			net:     net,
			local:   local,
			remote:  remote,
			biIn:    make(chan transport.Stream, 8),
			uniIn:   make(chan io.ReadCloser, 64),
			dgIn:    make(chan []byte, 64),
			closed:  make(chan struct{}),
			gotCode: make(chan struct{}),
		}
	}
	x, y := mk(a, b), mk(b, a)
	x.peer, y.peer = y, x
	return x, y
}

func (c *memConn) Remote() transport.EndpointID { return c.remote }

func (c *memConn) track(ps ...*memPipe) {
	c.mu.Lock()
	c.pipes = append(c.pipes, ps...)
	c.mu.Unlock()
}

func (c *memConn) OpenBi(ctx context.Context) (transport.Stream, error) {
	if c.isClosed() {
		return nil, transport.ErrClosed
	}
	out, in := newPipe(c.net), newPipe(c.net)
	c.track(out, in)
	c.peer.track(out, in)

	select {
	case c.peer.biIn <- &memStream{r: in, w: out}:
		return &memStream{r: out, w: in}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, transport.ErrClosed
	}
}

func (c *memConn) AcceptBi(ctx context.Context) (transport.Stream, error) {
	select {
	case s := <-c.biIn:
		return s, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, transport.ErrClosed
	}
}

func (c *memConn) OpenUni(ctx context.Context) (io.WriteCloser, error) {
	if c.isClosed() {
		return nil, transport.ErrClosed
	}
	p := newPipe(c.net)
	c.track(p)
	c.peer.track(p)

	select {
	case c.peer.uniIn <- &pipeReader{p: p}:
		return &pipeWriter{p: p}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, transport.ErrClosed
	}
}

func (c *memConn) AcceptUni(ctx context.Context) (io.ReadCloser, error) {
	select {
	case r := <-c.uniIn:
		return r, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, transport.ErrClosed
	}
}

// SendDatagram is best effort in both the interface's sense and the network's:
// when the net is dropping datagrams, or the peer's queue is full, it succeeds
// and delivers nothing. That is exactly the failure DESIGN.md §8.2 says must
// cost latency and no more.
func (c *memConn) SendDatagram(b []byte) error {
	if c.net.dropDatagrams.Load() || c.net.mute.Load() {
		return nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	select {
	case c.peer.dgIn <- cp:
	default:
	}
	return nil
}

func (c *memConn) RecvDatagram(ctx context.Context) ([]byte, error) {
	select {
	case b := <-c.dgIn:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.closed:
		return nil, transport.ErrClosed
	}
}

func (c *memConn) Path() transport.PathInfo {
	return transport.PathInfo{Kind: transport.PathDirect}
}

func (c *memConn) CloseWith(code uint32, _ string) error {
	c.note(code)
	c.peer.note(code)
	c.shutdown()
	c.peer.shutdown()
	return nil
}

// note records the close code once. Once, because the first reason is the real
// one: a session ejected on the strike limit and then torn down normally must
// not report itself as a normal close.
func (c *memConn) note(code uint32) {
	c.codeOnce.Do(func() {
		c.code.Store(code)
		close(c.gotCode)
	})
}

// closedWith waits for this connection to be closed and reports the code. It is
// the assertion surface for every "the peer was told why" test.
func (c *memConn) closedWith(within time.Duration) (uint32, bool) {
	select {
	case <-c.gotCode:
		return c.code.Load(), true
	case <-time.After(within):
		return 0, false
	}
}

func (c *memConn) shutdown() {
	c.closeOnce.Do(func() {
		close(c.closed)
		c.mu.Lock()
		pipes := c.pipes
		c.mu.Unlock()
		for _, p := range pipes {
			p.breakPipe()
		}
	})
}

func (c *memConn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// ── pipes ───────────────────────────────────────────────────────────────────

// memPipe is one direction of a stream. It buffers without bound, so a writer
// never blocks on a reader.
//
// That is a deliberate simplification and the one place this stub is not the
// real thing: genuine flow control is how DESIGN.md §8.4's backpressure reaches
// the sender, and it belongs to the simulator. Buffering here means a test
// deadlock is a bug in the engine's goroutine structure rather than an artefact
// of the harness, which is what a stub is for.
type memPipe struct {
	net    *memNet
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	wclose bool
	broken bool
}

func newPipe(n *memNet) *memPipe {
	p := &memPipe{net: n}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *memPipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 && !p.wclose && !p.broken {
		p.cond.Wait()
	}
	if len(p.buf) > 0 {
		n := copy(b, p.buf)
		p.buf = p.buf[n:]
		return n, nil
	}
	if p.broken {
		return 0, transport.ErrClosed
	}
	return 0, io.EOF
}

func (p *memPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.broken || p.wclose {
		return 0, transport.ErrClosed
	}
	if p.net.mute.Load() {
		// Accepted and dropped, which is what a dead path looks like from the
		// sending side: a write into a socket whose peer has stopped reading
		// succeeds for as long as the window allows.
		return len(b), nil
	}
	p.buf = append(p.buf, b...)
	p.cond.Broadcast()
	return len(b), nil
}

func (p *memPipe) closeWrite() {
	p.mu.Lock()
	p.wclose = true
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *memPipe) breakPipe() {
	p.mu.Lock()
	p.broken = true
	p.cond.Broadcast()
	p.mu.Unlock()
}

type memStream struct {
	r *memPipe
	w *memPipe
}

func (s *memStream) Read(b []byte) (int, error)  { return s.r.Read(b) }
func (s *memStream) Write(b []byte) (int, error) { return s.w.Write(b) }
func (s *memStream) CloseWrite() error           { s.w.closeWrite(); return nil }
func (s *memStream) Close() error {
	s.w.closeWrite()
	s.r.breakPipe()
	return nil
}

type pipeWriter struct{ p *memPipe }

func (w *pipeWriter) Write(b []byte) (int, error) { return w.p.Write(b) }
func (w *pipeWriter) Close() error                { w.p.closeWrite(); return nil }

type pipeReader struct{ p *memPipe }

func (r *pipeReader) Read(b []byte) (int, error) { return r.p.Read(b) }
func (r *pipeReader) Close() error               { r.p.breakPipe(); return nil }

var (
	_ transport.Transport = (*memTransport)(nil)
	_ transport.Conn      = (*memConn)(nil)
	_ transport.Stream    = (*memStream)(nil)
)
