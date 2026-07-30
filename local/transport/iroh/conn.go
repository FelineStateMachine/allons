//go:build iroh

package iroh

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	"github.com/FelineStateMachine/allons/internal/irohffi"
	"github.com/FelineStateMachine/allons/local/transport"
)

// pathPoll is how often the path snapshot is resampled to maintain
// [transport.PathInfo.Migrations].
//
// Sampling under-reports: a path that opens and is replaced inside one interval
// counts once. Kind and RTT are read live and are exact; only the counter is
// sampled.
//
// LEFT FOR v0.1-f: iroh exposes a path-event callback, which is the exact answer,
// and taking it means implementing a foreign trait across the FFI and keeping a
// Rust-side watcher alive for the connection's lifetime. Deferred because "how
// many times did this connection migrate" is an inspector number
// (DESIGN.md §14.5), and an approximate one there is a mildly wrong diagnosis
// rather than a wrong decision — which stops being an acceptable trade at 0.1-f,
// where the inspector is the thing being built.
const pathPoll = time.Second

// conn is one authenticated, encrypted iroh connection.
type conn struct {
	ep   *endpoint
	raw  *irohffi.Connection
	log  *slog.Logger
	peer transport.EndpointID

	// closed is closed once, and is what unblocks every parked Accept and Recv
	// on this connection when the owner tears it down.
	closed    chan struct{}
	closeOnce sync.Once

	// Each pump is started on first use. A connection whose owner never accepts
	// unidirectional streams should not hold a goroutine — and, because a
	// blocking cgo call occupies an OS thread while parked, not a thread either.
	// Three pumps per connection against DESIGN.md §16.1's MaxPeerSessions of 32
	// is close to a hundred threads at the limit (docs/gate-b.md §5).
	biOnce, uniOnce, dgOnce sync.Once
	inBi                    chan *biStream
	inUni                   chan io.ReadCloser
	inDatagram              chan []byte

	mu sync.Mutex
	// selected is the id of the path last observed carrying data, and
	// migrations counts how many times that changed.
	selected   string
	migrations int
	pathOnce   sync.Once
}

var _ transport.Conn = (*conn)(nil)

func newConn(e *endpoint, raw *irohffi.Connection) *conn {
	c := &conn{
		ep:         e,
		raw:        raw,
		log:        e.log,
		closed:     make(chan struct{}),
		inBi:       make(chan *biStream, acceptQueue),
		inUni:      make(chan io.ReadCloser, acceptQueue),
		inDatagram: make(chan []byte, datagramQueue),
	}
	id := raw.RemoteId()
	copy(c.peer[:], id.ToBytes())
	return c
}

// Remote is the peer's endpoint.
func (c *conn) Remote() transport.EndpointID { return c.peer }

// OpenBi opens a bidirectional stream. The control stream and each blob transfer
// use one (DESIGN.md §8.2).
func (c *conn) OpenBi(ctx context.Context) (transport.Stream, error) {
	type result struct {
		s   *irohffi.BiStream
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := c.raw.OpenBi()
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, broken("open bidirectional stream", r.err)
		}
		return newBiStream(r.s), nil
	case <-c.closed:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// OpenUni opens a unidirectional stream. Operation batches use these, because the
// sender never needs a reply on that stream — durability is confirmed out of band
// by ACK on the control stream, which is the correct decoupling: ACK means
// fsynced, not received (DESIGN.md §8.2).
func (c *conn) OpenUni(ctx context.Context) (io.WriteCloser, error) {
	type result struct {
		s   *irohffi.SendStream
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := c.raw.OpenUni()
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			return nil, broken("open unidirectional stream", r.err)
		}
		return &sendStream{send: r.s}, nil
	case <-c.closed:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// AcceptBi returns the next inbound bidirectional stream.
func (c *conn) AcceptBi(ctx context.Context) (transport.Stream, error) {
	c.biOnce.Do(func() { go c.biPump() })
	select {
	case s := <-c.inBi:
		return s, nil
	case <-c.closed:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// AcceptUni returns the next inbound unidirectional stream.
func (c *conn) AcceptUni(ctx context.Context) (io.ReadCloser, error) {
	c.uniOnce.Do(func() { go c.uniPump() })
	select {
	case s := <-c.inUni:
		return s, nil
	case <-c.closed:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *conn) biPump() {
	for {
		s, err := c.raw.AcceptBi()
		if err != nil {
			c.pumpEnded("bidirectional stream", err)
			return
		}
		select {
		case c.inBi <- newBiStream(s):
		case <-c.closed:
			return
		}
	}
}

func (c *conn) uniPump() {
	for {
		s, err := c.raw.AcceptUni()
		if err != nil {
			c.pumpEnded("unidirectional stream", err)
			return
		}
		select {
		case c.inUni <- &recvStream{recv: s}:
		case <-c.closed:
			return
		}
	}
}

// pumpEnded records why a pump stopped. A connection going away is the ordinary
// end of a session and says nothing; anything else is worth a line, because the
// caller's next Accept returns [transport.ErrClosed] either way and would
// otherwise erase the distinction between "the peer left" and "something broke".
func (c *conn) pumpEnded(what string, err error) {
	if !gone(err) {
		c.log.Warn("iroh stream accept loop stopped",
			slog.String("stream", what), slog.String("err", detail(err)))
	}
	c.markClosed()
}

// SendDatagram sends an unreliable, unordered message.
//
// The size is checked against the live path limit rather than left to iroh,
// because [transport.ErrTooLarge] is a contract: the caller's correct response is
// to drop the hint, and it can only take that branch if the refusal is
// distinguishable from a connection failure (DESIGN.md §8.2).
func (c *conn) SendDatagram(b []byte) error {
	select {
	case <-c.closed:
		return transport.ErrClosed
	default:
	}

	// A nil limit means this connection carries no datagrams at all. The
	// effective limit is then zero, so every datagram is too large, and the
	// caller's correct action — drop it — is exactly the same.
	limit := c.raw.MaxDatagramSize()
	if limit == nil || uint64(len(b)) > *limit {
		return transport.ErrTooLarge
	}

	// The non-waiting send is the right one: a datagram that cannot leave now is
	// a hint that has expired, and waiting for send-buffer space would apply
	// backpressure over something DESIGN.md §8.2 promises costs at most one
	// anti-entropy interval of latency when it is lost.
	if err := c.raw.SendDatagram(b); err != nil {
		if gone(err) {
			c.markClosed()
			return transport.ErrClosed
		}
		c.log.Debug("iroh datagram dropped", slog.String("err", detail(err)))
		return nil
	}
	return nil
}

// RecvDatagram returns the next datagram.
func (c *conn) RecvDatagram(ctx context.Context) ([]byte, error) {
	c.dgOnce.Do(func() { go c.datagramPump() })
	select {
	case b := <-c.inDatagram:
		return b, nil
	case <-c.closed:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (c *conn) datagramPump() {
	for {
		b, err := c.raw.ReadDatagram()
		if err != nil {
			if !gone(err) {
				c.log.Warn("iroh datagram receive loop stopped",
					slog.String("err", detail(err)))
			}
			c.markClosed()
			return
		}
		select {
		case c.inDatagram <- b:
		default:
			// Full queue: drop the oldest and keep the newest. A head-position
			// hint is only useful if it is current, so the newest is the one
			// worth having (DESIGN.md §8.2).
			select {
			case <-c.inDatagram:
			default:
			}
			select {
			case c.inDatagram <- b:
			case <-c.closed:
				return
			}
		}
	}
}

// Path reports how this connection is currently carried, which is the difference
// between "working" and "working but every message pays a relay round trip" — a
// distinction the UI must not collapse (DESIGN.md §14.1).
func (c *conn) Path() transport.PathInfo {
	// The poller exists only to keep the migration count honest between calls; a
	// caller that polls Path itself gets the same number without it.
	c.pathOnce.Do(func() { go c.pathPump() })
	return c.observe(c.raw.Paths())
}

// PathAddr reports the remote transport address of the path currently carrying
// c: `ip:port` for a direct path, the relay URL for a relayed one. ok is false
// for a connection this package did not create and for one with no selected
// path.
//
// [transport.PathInfo] deliberately does not carry an address. Nothing above the
// transport may make a routing decision, and DESIGN.md §14.1 asks the UI for the
// *kind* of path rather than for a socket — so the interface is right and this is
// not a gap in it.
//
// It exists because "direct" and "direct over the LAN" are different claims, and
// only the second one is Gate B's check 2. A host with a VPN or an overlay
// interface satisfies [transport.PathDirect] over a tunnel exactly as well as it
// does over the local subnet (docs/gate-b.md §1, criterion 2h). Naming the
// address is the only way to tell those apart, so this is a diagnostic and a
// check's instrument, not part of the transport contract.
func PathAddr(c transport.Conn) (addr string, ok bool) {
	ic, is := c.(*conn)
	if !is {
		return "", false
	}
	for _, p := range ic.raw.Paths() {
		if p.IsSelected {
			return p.RemoteAddr, true
		}
	}
	return "", false
}

func (c *conn) pathPump() {
	t := time.NewTicker(pathPoll)
	defer t.Stop()
	for {
		select {
		case <-t.C:
			c.observe(c.raw.Paths())
		case <-c.closed:
			return
		}
	}
}

// observe folds a path snapshot into the connection's view and returns it.
func (c *conn) observe(paths []irohffi.PathSnapshot) transport.PathInfo {
	var selected *irohffi.PathSnapshot
	for i := range paths {
		if paths[i].IsSelected {
			selected = &paths[i]
			break
		}
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if selected == nil {
		return transport.PathInfo{Kind: transport.PathNone, Migrations: c.migrations}
	}
	if c.selected != "" && c.selected != selected.Id {
		c.migrations++
	}
	c.selected = selected.Id

	// Not-IP is reported as relay rather than direct, and the asymmetry is the
	// point: over-reporting "direct" tells the user their latency is as good as
	// it gets when it is not, which is exactly the collapse DESIGN.md §14.1
	// forbids. Under-reporting is a pessimistic diagnosis of a working link.
	kind := transport.PathRelay
	if selected.IsIp {
		kind = transport.PathDirect
	}
	return transport.PathInfo{
		Kind:       kind,
		RTT:        time.Duration(selected.RttMs) * time.Millisecond,
		Migrations: c.migrations,
	}
}

// CloseWith closes the connection with a code and a reason, so the peer can say
// why it was dropped rather than showing a timeout (DESIGN.md §8.3).
func (c *conn) CloseWith(code uint32, reason string) error {
	c.markClosed()
	// The code goes on the wire as a QUIC application error code, which is what
	// makes a rejected handshake legible to the other side instead of arriving as
	// a closed socket. The reason travels with it.
	err := c.raw.Close(int64(code), []byte(reason))
	if err != nil && gone(err) {
		// Already gone is the outcome CloseWith wanted.
		return nil
	}
	return err
}

// markClosed unblocks everything parked on this connection. It does not release
// the FFI handle: a pump may still be inside a blocking call that holds it, and
// calling into a freed object panics rather than erroring. The bindings install a
// finalizer, so the handle is released once no goroutine can reach it — later
// than an explicit free, and without the crash.
func (c *conn) markClosed() {
	c.closeOnce.Do(func() { close(c.closed) })
}
