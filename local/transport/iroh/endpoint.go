//go:build iroh

package iroh

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/FelineStateMachine/allons/internal/irohffi"
	"github.com/FelineStateMachine/allons/local/transport"
)

// The one structural fact that shapes this whole file: **every iroh-ffi call is
// blocking and none of them takes a context.**
//
// UniFFI renders an `async fn` as a foreign function that runs the future on
// iroh's tokio runtime and does not return until it resolves. There is no
// cancellation token to pass. So the [transport.Transport] and [transport.Conn]
// contracts — where every blocking method takes a ctx and must honour it — are
// satisfied by putting a goroutine in front of each blocking call and selecting
// on its result, the endpoint's closure, and ctx.Done.
//
// That is not ceremony. `sync`'s session loop relies on a cancelled context
// unblocking an Accept promptly (DESIGN.md §16.4 gives the whole shutdown a 10 s
// budget), and a bare FFI call would leave it parked until a peer happened to
// connect. Every goroutine below exists to make a ctx mean something.

const (
	// acceptQueue is how many completed inbound connections, and how many
	// accepted streams per connection, are held before the pump stops pulling
	// more.
	//
	// Small on purpose. A pump that buffered generously would hold stream
	// handles a caller never asked for, and QUIC's own concurrent-stream limit —
	// the mechanism DESIGN.md §8.4 uses to reset an abusive peer with
	// TooManyStreams — only applies pressure while we are *not* draining. The
	// queue exists so a caller between two Accept calls does not stall a peer,
	// not so it can ignore one.
	acceptQueue = 8

	// datagramQueue bounds undelivered datagrams. Datagrams are lossy by
	// contract (DESIGN.md §8.2), so a full queue drops the oldest rather than
	// applying backpressure: stalling a sender over a hint would be stalling it
	// over something that was never worth stalling for.
	datagramQueue = 64

	// handshakeWorkers is how many inbound QUIC handshakes complete at once.
	//
	// One would be simpler and is wrong: `Incoming.Accept` blocks until the peer
	// finishes its side, so a peer that connects and then goes quiet would hold
	// the entire accept loop for QUIC's handshake timeout. Four bounds that
	// damage to a quarter of accept capacity without turning an inbound
	// connection into an unbounded goroutine spawn. The real per-peer and global
	// session limits live in `sync` (DESIGN.md §8.4), which is the layer that
	// knows what a peer is.
	handshakeWorkers = 4
)

// endpoint is one iroh endpoint implementing [transport.Transport].
type endpoint struct {
	ep   *irohffi.Endpoint
	id   transport.EndpointID
	alpn []byte
	log  *slog.Logger

	// inbound carries connections that have completed their QUIC handshake.
	inbound chan *conn

	// closed is closed once, by Close, and is what makes every parked Accept and
	// Dial return [transport.ErrClosed] rather than waiting for a peer.
	closed    chan struct{}
	closeOnce sync.Once
	// pumps is every goroutine that holds the endpoint handle. Close waits for
	// them before releasing it, because the bindings panic on a call into an
	// object that has already been freed.
	pumps sync.WaitGroup
}

var _ transport.Transport = (*endpoint)(nil)

// New binds an iroh endpoint.
//
// ctx bounds nothing here, and saying so is better than implying otherwise:
// binding is a single blocking FFI call. It is fast when Discovery is off, and
// with it on it reaches the network to publish an address — which is the reason
// Discovery defaults to off (see [Options.Discovery]).
func New(ctx context.Context, opts Options) (transport.Transport, error) {
	alpn, err := opts.alpnBytes()
	if err != nil {
		return nil, err
	}

	ffi := irohffi.EndpointOptions{Alpns: &[][]byte{alpn}}

	// The preset installs iroh's crypto provider; without one, bind fails. It
	// also decides whether relays and discovery are configured at all, so the
	// choice is made from Options rather than left at iroh's default — a
	// framework that reached n0's production infrastructure because nobody
	// picked would be making a network decision on the author's behalf.
	preset := irohffi.PresetMinimal()
	switch {
	case opts.Discovery && opts.DisableRelay:
		preset = irohffi.PresetN0DisableRelay()
	case opts.Discovery:
		preset = irohffi.PresetN0()
	}
	ffi.Preset = &preset

	if opts.BindAddr != "" {
		ffi.BindAddr = &opts.BindAddr
	}
	if opts.SecretKey != ([32]byte{}) {
		key := opts.SecretKey[:]
		ffi.SecretKey = &key
	}
	// Relay configuration is layered after the preset so it always wins. An
	// explicit URL beats DisableRelay being false; DisableRelay beats a preset
	// that would have configured relays.
	switch {
	case opts.DisableRelay:
		mode := irohffi.RelayModeDisabled()
		ffi.RelayMode = &mode
	case opts.RelayURL != "":
		mode, err := irohffi.RelayModeCustomFromUrls([]string{opts.RelayURL})
		if err != nil {
			return nil, err
		}
		ffi.RelayMode = &mode
	}

	ep, err := irohffi.EndpointBind(ffi)
	if err != nil {
		return nil, err
	}

	e := &endpoint{
		ep:      ep,
		alpn:    alpn,
		log:     opts.logger(),
		inbound: make(chan *conn, acceptQueue),
		closed:  make(chan struct{}),
	}
	id := ep.Id()
	copy(e.id[:], id.ToBytes())

	// Handing the accept loop to a goroutine before New returns is what makes a
	// simultaneous dial work at all: DESIGN.md §8.3 has both sides send HELLO at
	// once, so both sides must already be accepting when either dials.
	incoming := make(chan *irohffi.Incoming)
	e.pumps.Add(1 + handshakeWorkers)
	go e.acceptPump(incoming)
	for range handshakeWorkers {
		go e.handshakePump(incoming)
	}
	return e, nil
}

// EndpointID is this endpoint's identity. It is not a replica identity: iroh
// authenticates the connection, HELLO authenticates the replica
// (DESIGN.md §9.1).
func (e *endpoint) EndpointID() transport.EndpointID { return e.id }

// acceptPump pulls inbound connection attempts off iroh's queue. AcceptNext
// returns nothing once the endpoint is closed, which is what ends the loop and
// then, by closing the channel, the handshake workers.
func (e *endpoint) acceptPump(out chan<- *irohffi.Incoming) {
	defer e.pumps.Done()
	defer close(out)
	for {
		next := e.ep.AcceptNext()
		if next == nil || *next == nil {
			return
		}
		select {
		case out <- *next:
		case <-e.closed:
			// Refusing rather than dropping tells the dialer immediately, so its
			// backoff starts now instead of at a timeout (DESIGN.md §8.3).
			_ = (*next).Refuse()
			return
		}
	}
}

// handshakePump completes the server side of the QUIC handshake and publishes
// the connection.
func (e *endpoint) handshakePump(in <-chan *irohffi.Incoming) {
	defer e.pumps.Done()
	for inc := range in {
		c, err := e.accept(inc)
		inc.Destroy()
		if err != nil {
			// Nobody is waiting on this error: the peer never reached Accept, so
			// there is no caller to return it to. Logging it is the difference
			// between a diagnosable "the handshake failed, here is why" and the
			// report DESIGN.md §15.2 exists to prevent — one device says it
			// dialed and the other saw nothing.
			e.log.Warn("inbound iroh connection failed before it could be accepted",
				slog.String("err", detail(err)))
			continue
		}
		select {
		case e.inbound <- c:
		case <-e.closed:
			_ = c.CloseWith(transport.CloseNormal, "endpoint closing")
			return
		}
	}
}

func (e *endpoint) accept(inc *irohffi.Incoming) (*conn, error) {
	accepting, err := inc.Accept()
	if err != nil {
		return nil, err
	}
	defer accepting.Destroy()

	raw, err := accepting.Connect()
	if err != nil {
		return nil, err
	}

	// The ALPN is checked even though iroh's TLS handshake already enforces it,
	// because the cost of being wrong is silent and permanent: two applications
	// sharing an ALPN would offer each other operations neither can interpret
	// (DESIGN.md §8.1), and the symptom would be quarantined operations rather
	// than a connection error.
	if got := string(raw.Alpn()); got != string(e.alpn) {
		_ = raw.Close(int64(transport.CloseNotAMember), []byte("alpn mismatch"))
		return nil, errWrongALPN{got: got, want: string(e.alpn)}
	}
	return newConn(e, raw), nil
}

// Ticket mints a shareable address for this endpoint, as an invitation carries
// it (DESIGN.md §9.5).
func (e *endpoint) Ticket(ctx context.Context) (transport.Ticket, error) {
	select {
	case <-e.closed:
		return "", transport.ErrClosed
	default:
	}
	addr := e.ep.Addr()
	defer addr.Destroy()

	t, err := irohffi.EndpointTicketFromAddr(addr)
	if err != nil {
		return "", fmt.Errorf("transport/iroh: mint a ticket: %s", detail(err))
	}
	defer t.Destroy()
	return transport.Ticket(t.String()), nil
}

// ParseTicket recovers the address a ticket names. It is the inverse of
// [transport.Transport.Ticket] and lives here rather than on the interface
// because pairing has a ticket before it has an endpoint (DESIGN.md §9.5).
func ParseTicket(t transport.Ticket) (transport.Addr, error) {
	parsed, err := irohffi.EndpointTicketFromString(string(t))
	if err != nil {
		// Through detail, because the raw binding error's Error() is the string
		// "IrohError" and nothing else (docs/gate-b.md §4.3b). This is the one
		// place it was still leaking: Gate B's check 2 mutated a ticket on purpose
		// and the failure it produced read `sync: resolve ticket: IrohError`, which
		// names neither the ticket nor what was wrong with it.
		return transport.Addr{}, fmt.Errorf(
			"transport/iroh: that is not a valid iroh ticket: %s", detail(err))
	}
	defer parsed.Destroy()

	addr := parsed.EndpointAddr()
	defer addr.Destroy()

	var out transport.Addr
	copy(out.Endpoint[:], addr.Id().ToBytes())
	if relay := addr.RelayUrl(); relay != nil {
		out.Relay = *relay
	}
	out.Direct = addr.DirectAddresses()
	return out, nil
}

// ResolveTicket turns a ticket into a dialable address, which is what makes
// `(*sync.Engine).AddPeer` work against this transport: an engine asks the
// transport it was given to parse a ticket, because only the transport that
// minted one knows its shape (DESIGN.md §9.5).
//
// It is a method as well as [ParseTicket] being a function, and both spellings
// earn their keep. Pairing has a ticket *before* it has an endpoint — the CLI
// decodes an offer it may never dial — so the package-level function has to
// exist. The method is what a caller holding only a [transport.Transport] can
// reach, and without it `AddPeer` fails at run time on the one path pairing
// depends on, with an error about ticket resolution rather than anything a user
// did (ROADMAP 0.1-e).
func (e *endpoint) ResolveTicket(_ context.Context, t transport.Ticket) (transport.Addr, error) {
	return ParseTicket(t)
}

// Available reports whether this build can open an endpoint.
func Available() bool { return true }

// Dial opens a connection to a peer.
//
// The FFI call cannot be cancelled, so a cancelled ctx returns immediately and
// leaves a goroutine to clean up whatever the attempt eventually produces. That
// is the honest arrangement: the alternative is either ignoring ctx, which makes
// shutdown hang on a peer that will never answer, or abandoning a connection
// object and leaking it in Rust.
func (e *endpoint) Dial(ctx context.Context, addr transport.Addr) (transport.Conn, error) {
	select {
	case <-e.closed:
		return nil, transport.ErrClosed
	default:
	}

	id, err := irohffi.EndpointIdFromBytes(addr.Endpoint[:])
	if err != nil {
		return nil, err
	}
	var relay *string
	if addr.Relay != "" {
		relay = &addr.Relay
	}
	target := irohffi.NewEndpointAddr(id, relay, addr.Direct)
	// The address clones the identity, so this handle is finished with here.
	id.Destroy()

	type result struct {
		conn *irohffi.Connection
		err  error
	}
	done := make(chan result, 1)
	go func() {
		c, err := e.ep.Connect(target, e.alpn)
		// The release belongs to the goroutine that owns the last use, not to a
		// defer in Dial. A cancelled ctx returns from Dial while this call is
		// still running, and a `defer target.Destroy()` up there would free the
		// address out from under it — which the bindings answer with a panic, not
		// an error. Found by TestDialHonoursContextCancellation.
		target.Destroy()
		done <- result{c, err}
	}()

	discard := func() {
		go func() {
			if r := <-done; r.conn != nil {
				_ = r.conn.Close(int64(transport.CloseNormal), []byte("dial abandoned"))
				r.conn.Destroy()
			}
		}()
	}

	select {
	case r := <-done:
		if r.err != nil {
			return nil, unreachable(addr, r.err)
		}
		return newConn(e, r.conn), nil
	case <-ctx.Done():
		discard()
		return nil, ctx.Err()
	case <-e.closed:
		discard()
		return nil, transport.ErrClosed
	}
}

// Accept returns the next inbound connection.
func (e *endpoint) Accept(ctx context.Context) (transport.Conn, error) {
	select {
	case c := <-e.inbound:
		return c, nil
	case <-e.closed:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Close shuts the endpoint down. Outstanding connections are closed.
//
// iroh's close is a *graceful* one, so peers see a clean shutdown rather than a
// timeout — which is what DESIGN.md §16.4 asks for and the reason this is not
// simply dropping a socket. Graceful means it does work: it closes live
// connections and then this waits for every pump to leave a blocking FFI call.
// Measured on loopback at 100–600 µs, including with an abandoned dial still in
// flight toward an address that never answers (docs/gate-b.md §4.6).
//
// It is bounded by ctx anyway. Those measurements are of two endpoints on one
// machine with at most one connection; §16.4 gives the entire shutdown sequence
// 10 s across 32 peer sessions, and a graceful goodbye is not worth all of it. A
// caller that runs out of time gets the ctx error and may hard-close: an app that
// hangs on quit is worse than one that skips saying goodbye.
func (e *endpoint) Close(ctx context.Context) error {
	first := false
	e.closeOnce.Do(func() {
		first = true
		close(e.closed)
	})
	if !first {
		return nil
	}

	// The handle is released only after every pump has left, because a call into a
	// freed FFI object panics rather than erroring — and that has to happen on
	// this goroutine, not after a ctx timeout, or the release races the pump it
	// was waiting for.
	done := make(chan error, 1)
	go func() {
		err := e.ep.Close()
		e.pumps.Wait()
		e.ep.Destroy()
		done <- err
	}()

	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = fmt.Errorf("transport/iroh: the endpoint did not finish closing: %w", ctx.Err())
	}

	// Drain what the handshake workers had already completed, so a connection
	// accepted microseconds before Close does not sit open with no owner.
	for {
		select {
		case c := <-e.inbound:
			_ = c.CloseWith(transport.CloseNormal, "endpoint closed")
		default:
			return err
		}
	}
}

// errWrongALPN is its own type so the ALPN check has something to report other
// than a formatted string, and so a test can assert the connection was refused
// for this reason rather than any reason.
type errWrongALPN struct{ got, want string }

func (e errWrongALPN) Error() string {
	return "transport/iroh: peer negotiated ALPN " + e.got + ", this endpoint speaks " + e.want
}
