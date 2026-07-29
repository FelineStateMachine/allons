package localtest

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// Shared scaffolding for the network tests. Every test here drives the
// scheduler from one goroutine, which is not a convenience: it is what makes
// the trace a function of the seed alone. The simulator decides delivery order;
// two test goroutines racing to Write would decide their own, and no seed can
// reproduce that.

// pair is two connected endpoints and the net they share.
type pair struct {
	net  *Net
	a, b transport.Transport
	// ab is alice's connection to bob; ba is the one bob accepted.
	ab, ba transport.Conn
}

func newPair(t *testing.T, seed uint64) *pair {
	t.Helper()
	n := NewNet(seed)
	a, b := n.Endpoint(), n.Endpoint()
	n.Name(a.EndpointID(), "alice")
	n.Name(b.EndpointID(), "bob")

	ctx := context.Background()
	ab, err := a.Dial(ctx, n.Addr(b.EndpointID()))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ba, err := b.Accept(ctx)
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	return &pair{net: n, a: a, b: b, ab: ab, ba: ba}
}

func (p *pair) idA() transport.EndpointID { return p.a.EndpointID() }
func (p *pair) idB() transport.EndpointID { return p.b.EndpointID() }

// pollCtx is an already-cancelled context, which turns a blocking Accept or
// RecvDatagram into a non-blocking poll.
//
// The alternative — a context with a wall-clock timeout — would put real time
// back into a harness whose entire point is not having any, and would make
// "nothing arrived" mean "nothing arrived within 50ms of an overloaded CI box".
func pollCtx() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// sendUni opens a unidirectional stream, writes, and half-closes it — the shape
// an operation batch takes (DESIGN.md §8.2).
func sendUni(t *testing.T, c transport.Conn, payload []byte) io.WriteCloser {
	t.Helper()
	w, err := c.OpenUni(context.Background())
	if err != nil {
		t.Fatalf("open uni: %v", err)
	}
	if _, err := w.Write(payload); err != nil {
		t.Fatalf("write uni: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close uni: %v", err)
	}
	return w
}

// recvUni accepts the next unidirectional stream and reads it to EOF. It must
// only be called after the scheduler has delivered everything, since ReadAll
// blocks until the writer's half-close arrives.
func recvUni(t *testing.T, c transport.Conn) []byte {
	t.Helper()
	r, err := c.AcceptUni(pollCtx())
	if err != nil {
		t.Fatalf("accept uni: %v", err)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read uni: %v", err)
	}
	return b
}

// noUni asserts that no unidirectional stream is waiting to be accepted.
func noUni(t *testing.T, c transport.Conn, why string) {
	t.Helper()
	if _, err := c.AcceptUni(pollCtx()); err == nil {
		t.Fatalf("%s: a stream arrived that should not have", why)
	}
}

// drainDatagrams collects every datagram already delivered, without blocking.
func drainDatagrams(t *testing.T, c transport.Conn) [][]byte {
	t.Helper()
	var out [][]byte
	for {
		b, err := c.RecvDatagram(pollCtx())
		if err != nil {
			return out
		}
		out = append(out, b)
	}
}

// countKind counts trace events of one kind.
func countKind(n *Net, k EventKind) int {
	c := 0
	for _, e := range n.Trace() {
		if e.Kind == k {
			c++
		}
	}
	return c
}

// eventsOn returns the trace events of one kind for one stream, in the order
// they happened.
func eventsOn(n *Net, k EventKind, stream uint64) []Event {
	var out []Event
	for _, e := range n.Trace() {
		if e.Kind == k && e.Stream == stream {
			out = append(out, e)
		}
	}
	return out
}

const (
	// second and minute exist only to keep the fault tables in these tests
	// narrow enough to read.
	second = time.Second
	minute = time.Minute
)
