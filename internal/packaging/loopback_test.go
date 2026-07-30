package packaging

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/transport/iroh"
)

// These tests dial a fake transport rather than iroh, which is the point:
// DESIGN.md §15.2's check has to work for whatever satisfies `local/transport`,
// and it must be provable on a machine that cannot link the archive at all.
// iroh_test.go runs the same check over the real stack under `-tags iroh`; the two
// together mean a failure there is the transport's and not the probe's.
//
// The fake is also the only way to test the failures that matter. A real transport
// cannot be asked to corrupt a stream, ignore a cancellation, or hand both sides
// the same identity, and those are exactly the shapes a green loopback must not
// have.

func TestLoopbackDialsAndReportsThePath(t *testing.T) {
	t.Parallel()
	net := newFakeNet()
	dialer, accepter := net.endpoint(), net.endpoint()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	res, err := Loopback(ctx, dialer, accepter, transport.Addr{Endpoint: accepter.EndpointID()})
	if err != nil {
		t.Fatalf("loopback failed: %v", err)
	}
	if res.Path != transport.PathDirect {
		t.Errorf("path %v, want %v — the path must be read after the handshake, not before it",
			res.Path, transport.PathDirect)
	}
	if res.ProtocolVersion == 0 || res.MaxFrame == 0 {
		t.Errorf("the negotiation reported nothing: %+v", res)
	}
	if len(res.Features) == 0 {
		t.Error("HELLO ACK carried no features, so the negotiation did not round trip")
	}
	if res.Elapsed <= 0 {
		t.Error("elapsed time was not measured")
	}
	if res.Dialer == res.Accepter {
		t.Error("both endpoints were reported with the same identity")
	}
}

// A transport that hands both sides the same endpoint identity makes every
// channel binding trivially satisfiable, so a HELLO proof would verify against a
// connection it does not describe. The probe must refuse rather than report a
// green loopback.
func TestLoopbackRefusesIdenticalEndpoints(t *testing.T) {
	t.Parallel()
	net := newFakeNet()
	ep := net.endpoint()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_, err := Loopback(ctx, ep, ep, transport.Addr{Endpoint: ep.EndpointID()})
	if err == nil {
		t.Fatal("dialing an endpoint from itself reported success")
	}
	if StageOf(err) != StageProof {
		t.Errorf("stage %q, want %q: %v", StageOf(err), StageProof, err)
	}
}

// The stage a dial died at is what decides the remedy, so it has to survive to
// the caller.
func TestLoopbackNamesTheStageThatFailed(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		setup func(*fakeNet) (dialer, accepter *fakeEndpoint)
		want  string
	}{
		{
			name: "unreachable peer",
			setup: func(n *fakeNet) (*fakeEndpoint, *fakeEndpoint) {
				d, a := n.endpoint(), n.endpoint()
				d.dialErr = transport.ErrUnreachable
				return d, a
			},
			want: StageDial,
		},
		{
			// A native library that ignores cancellation is the reason the
			// timeout lives outside the exchange rather than inside it.
			name: "an accept that never returns",
			setup: func(n *fakeNet) (*fakeEndpoint, *fakeEndpoint) {
				d, a := n.endpoint(), n.endpoint()
				a.stall = true
				return d, a
			},
			want: StageTimeout,
		},
		{
			// The failure a byte echo would miss: the connection comes up, the
			// stream carries data, and what arrives is not what was sent.
			name: "a stream that corrupts what it carries",
			setup: func(n *fakeNet) (*fakeEndpoint, *fakeEndpoint) {
				d, a := n.endpoint(), n.endpoint()
				d.corrupt = true
				return d, a
			},
			want: StageHello,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			n := newFakeNet()
			dialer, accepter := tc.setup(n)

			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()

			_, err := Loopback(ctx, dialer, accepter, transport.Addr{Endpoint: accepter.EndpointID()})
			if err == nil {
				t.Fatal("expected a failure")
			}
			if got := StageOf(err); got != tc.want {
				t.Errorf("stage %q, want %q: %v", got, tc.want, err)
			}
		})
	}
}

// ── the registry seam ───────────────────────────────────────────────────────

// The whole reason the registry exists is that iroh is not here yet, so the two
// behaviours that matter are: with a provider registered the check dials, and
// without one it reports unavailable instead of failing.
//
// Not parallel: it installs a provider into a process-wide registry.
func TestLoopbackCheckFollowsTheRegistry(t *testing.T) {
	ctx := context.Background()

	// Without the `iroh` build tag there is no built-in provider either, so the
	// check must report the absence rather than dial nothing.
	if !iroh.Available() {
		if c := loopbackCheck(ctx, Options{}, "", ""); c.State != Unavailable {
			t.Fatalf("with no provider the check is %v, want %v: %+v", c.State, Unavailable, c)
		} else if !strings.Contains(c.Cause, "no native transport in this build") {
			t.Errorf("the cause does not say the build has no transport: %q", c.Cause)
		}
	}

	unregister := Register(&fakeProvider{net: newFakeNet()})
	defer unregister()

	if _, ok := Native(); !ok {
		t.Fatal("Register did not make the provider visible")
	}
	c := loopbackCheck(ctx, Options{}, "v1.2.3", "")
	if c.State != Pass {
		t.Fatalf("the check is %v with a working provider: %+v", c.State, c)
	}
	// A registered provider's own version wins over the manifest's pin.
	for _, want := range []string{"fake", "v0", "path direct"} {
		if !strings.Contains(c.Detail, want) {
			t.Errorf("the detail omits %q: %q", want, c.Detail)
		}
	}

	unregister()
	if _, ok := Native(); ok && !iroh.Available() {
		t.Error("unregistering left the provider behind, so the next test inherits it")
	}
}

// A provider whose endpoints will not open must fail rather than be reported as
// "no native transport": one is a broken build and the other is a build without
// one, and conflating them sends the developer to the wrong place.
func TestLoopbackCheckFailsWhenTheProviderCannotOpen(t *testing.T) {
	unregister := Register(&fakeProvider{net: newFakeNet(), openErr: errors.New("no UDP socket")})
	defer unregister()

	c := loopbackCheck(context.Background(), Options{}, "", "")
	if c.State != Fail {
		t.Fatalf("state %v, want %v: %+v", c.State, Fail, c)
	}
	if c.Cause == "" || c.Action == "" {
		t.Errorf("a failure without a cause or a fix: %+v", c)
	}
}

// ── a transport that satisfies the interface and nothing more ───────────────

// fakeNet is the smallest thing Loopback can dial over: in-process endpoints,
// bidirectional streams over net.Pipe, and switches for the three failures the
// probe has to distinguish. It models neither datagrams nor unidirectional
// streams, because the probe uses neither, and a fake that pretended to would be
// asserting something nobody checks.
type fakeNet struct {
	mu   sync.Mutex
	eps  map[transport.EndpointID]*fakeEndpoint
	next byte
}

func newFakeNet() *fakeNet {
	return &fakeNet{eps: make(map[transport.EndpointID]*fakeEndpoint)}
}

func (n *fakeNet) endpoint() *fakeEndpoint {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.next++
	var id transport.EndpointID
	id[0] = n.next
	ep := &fakeEndpoint{net: n, id: id, inbound: make(chan *fakeConn, 4)}
	n.eps[id] = ep
	return ep
}

func (n *fakeNet) lookup(id transport.EndpointID) (*fakeEndpoint, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ep, ok := n.eps[id]
	return ep, ok
}

type fakeEndpoint struct {
	net     *fakeNet
	id      transport.EndpointID
	inbound chan *fakeConn

	// dialErr makes Dial fail, the shape of an unreachable peer.
	dialErr error
	// stall makes Accept block forever, including past the context — the shape
	// of a native library that ignores cancellation.
	stall bool
	// corrupt flips a byte on everything this endpoint reads, the shape of a
	// transport that connects and does not deliver what was sent.
	corrupt bool
}

func (e *fakeEndpoint) EndpointID() transport.EndpointID { return e.id }

func (e *fakeEndpoint) Ticket(context.Context) (transport.Ticket, error) {
	return transport.Ticket(hex.EncodeToString(e.id[:])), nil
}

func (e *fakeEndpoint) Dial(ctx context.Context, addr transport.Addr) (transport.Conn, error) {
	if e.dialErr != nil {
		return nil, e.dialErr
	}
	peer, ok := e.net.lookup(addr.Endpoint)
	if !ok {
		return nil, transport.ErrUnreachable
	}
	out, in := newFakeConnPair(e.id, peer.id)
	out.corrupt = e.corrupt
	in.corrupt = peer.corrupt
	select {
	case peer.inbound <- in:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return out, nil
}

func (e *fakeEndpoint) Accept(ctx context.Context) (transport.Conn, error) {
	if e.stall {
		<-make(chan struct{})
	}
	select {
	case c := <-e.inbound:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (e *fakeEndpoint) Close(context.Context) error { return nil }

type fakeConn struct {
	local   transport.EndpointID
	remote  transport.EndpointID
	peer    *fakeConn
	streams chan transport.Stream
	path    transport.PathInfo
	corrupt bool
}

func newFakeConnPair(a, b transport.EndpointID) (*fakeConn, *fakeConn) {
	path := transport.PathInfo{Kind: transport.PathDirect, RTT: 250 * time.Microsecond}
	ca := &fakeConn{local: a, remote: b, streams: make(chan transport.Stream, 4), path: path}
	cb := &fakeConn{local: b, remote: a, streams: make(chan transport.Stream, 4), path: path}
	ca.peer, cb.peer = cb, ca
	return ca, cb
}

func (c *fakeConn) Remote() transport.EndpointID { return c.remote }

func (c *fakeConn) OpenBi(ctx context.Context) (transport.Stream, error) {
	mine, theirs := net.Pipe()
	select {
	case c.peer.streams <- c.peer.wrap(theirs):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return c.wrap(mine), nil
}

func (c *fakeConn) AcceptBi(ctx context.Context) (transport.Stream, error) {
	select {
	case s := <-c.streams:
		return s, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// wrap applies this connection's corruption, if any, to a stream it hands out.
func (c *fakeConn) wrap(conn net.Conn) transport.Stream {
	if c.corrupt {
		return corruptStream{pipeStream{conn}}
	}
	return pipeStream{conn}
}

func (c *fakeConn) OpenUni(context.Context) (io.WriteCloser, error) {
	return nil, errors.New("fake transport: unidirectional streams are not modelled")
}

func (c *fakeConn) AcceptUni(context.Context) (io.ReadCloser, error) {
	return nil, errors.New("fake transport: unidirectional streams are not modelled")
}

func (c *fakeConn) SendDatagram([]byte) error {
	return errors.New("fake transport: datagrams are not modelled")
}

func (c *fakeConn) RecvDatagram(ctx context.Context) ([]byte, error) {
	return nil, errors.New("fake transport: datagrams are not modelled")
}

func (c *fakeConn) Path() transport.PathInfo       { return c.path }
func (c *fakeConn) CloseWith(uint32, string) error { return nil }

// pipeStream adapts net.Pipe to transport.Stream. CloseWrite is a no-op: the
// probe never half-closes, and pretending to model it would hide the fact that
// this fake does not.
type pipeStream struct{ net.Conn }

func (pipeStream) CloseWrite() error { return nil }

// corruptStream flips one bit in everything it reads, which is the failure mode
// framing exists to catch and the one an echo test passes.
type corruptStream struct{ pipeStream }

func (s corruptStream) Read(b []byte) (int, error) {
	n, err := s.pipeStream.Read(b)
	if n > 0 {
		b[n-1] ^= 0xff
	}
	return n, err
}

// fakeProvider registers the fake transport, which is how the registry seam
// itself gets exercised before iroh exists to fill it.
type fakeProvider struct {
	net     *fakeNet
	openErr error
}

func (p *fakeProvider) Name() string    { return "fake" }
func (p *fakeProvider) Version() string { return "v0" }

func (p *fakeProvider) Endpoint(context.Context) (transport.Transport, error) {
	if p.openErr != nil {
		return nil, p.openErr
	}
	return p.net.endpoint(), nil
}

func (p *fakeProvider) Addr(_ context.Context, t transport.Transport) (transport.Addr, error) {
	return transport.Addr{Endpoint: t.EndpointID()}, nil
}
