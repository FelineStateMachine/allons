package local

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	stdsync "sync"
	"time"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/sync"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/transport/iroh"
)

// The App's network seam: one endpoint, keyed from keys/endpoint.key, shared by
// every workspace's engine.
//
// # One endpoint, several workspaces
//
// DESIGN.md §1's filesystem layout is explicit — "one DB per workspace, shared
// endpoint" — and §3.1 is equally explicit that a workspace owns "one sync
// engine". Those two facts together are the whole reason this file exists: N
// engines have to share one [transport.Transport], and `transport.Transport` has
// exactly one Accept. Two engines calling it would steal each other's inbound
// connections at random.
//
// So `local` owns the accept loop and each engine gets a [wsTransport]: a view
// that dials and mints tickets through the shared endpoint and receives inbound
// connections from the demultiplexer below. `sync` is unchanged and unaware —
// it sees an ordinary transport, which is what §2's `sync → transport` line is
// for.
//
// Routing an inbound connection is the hard half, and at v0.1.0 it is only
// *mostly* solvable; see [netKit.deliver] for exactly what it does and where it
// gives up. With one workspace — everything `AutoWorkspace` produces, and every
// application anybody has written against this release — there is nothing to
// decide.
//
// # Binding is lazy, and never happens during Open
//
// DESIGN.md §3.1: "Open never touches the network." The endpoint key is loaded
// during Open, because that is disk; the socket is bound on first use, which is
// App.Start under the default AutostartOn and the first dial or accept under
// AutostartOff. That is what makes `--offline` mode mean something and what lets
// a headless test open twenty Apps without twenty sockets.
//
// # A build without the native transport
//
// `local/transport/iroh` compiles either way and returns [iroh.ErrUnavailable]
// without the `iroh` build tag, so nothing here is conditional and the default
// `go build ./...` needs no Rust toolchain (DESIGN.md §15.2). What that costs is
// stated once, in [Workspace.Sync]: replication is *absent*, never fake. Nothing
// in this file substitutes a stub that accepts dials and delivers nothing —
// which would let a convergence test pass over a transport that does not
// transport, the exact failure Gate B exists to catch.

// endpointKeyFile is where the iroh endpoint's secret lives (DESIGN.md §9.1).
const endpointKeyFile = "endpoint.key"

// loadEndpointKey loads or creates keys/endpoint.key.
//
// It goes through [loadOrCreateKey], the same function the replica key uses, for
// two reasons. An iroh secret key *is* an ed25519 seed — the endpoint identity
// is its public half — so the file shape is identical. And §16.2's discipline
// (directory 0700, file 0600, atomic write, refuse a world-readable key) is
// worth having in exactly one place: a second copy of it is a second chance to
// get a private key's permissions wrong.
//
// The identity this file names is deliberately *not* a workspace identity
// (§9.1). Rotating it costs every ticket already shared and every row in the
// `endpoints` hint table, and nothing else — no membership, no signature on any
// operation, no history.
func loadEndpointKey(dataDir string) ([32]byte, error) {
	id, err := loadOrCreateKey(filepath.Join(dataDir, "keys", endpointKeyFile))
	if err != nil {
		return [32]byte{}, err
	}
	var secret [32]byte
	copy(secret[:], id.priv.Seed())
	return secret, nil
}

// bindRetry is how long a *transient* bind failure waits before another attempt.
//
// Transient means "the machine could not give us a socket just now": the port is
// held, the interface is down, the laptop is mid-sleep. Those come back, and an
// accept loop that gave up on the first one would leave a device permanently
// unreachable until the user restarted the application — while every dial kept
// working, which is the confusing half.
//
// A build with no native transport is *not* transient and is not retried; see
// [noTransport].
const bindRetry = 5 * time.Second

// inboundQueue is how many demultiplexed connections wait for one workspace's
// engine.
//
// Small, because the engine's accept loop drains it immediately and because
// DESIGN.md §8.4's real session ceiling is MaxPeerSessions, enforced in `sync`
// where a session is a concept. A deep queue here would only hold connections a
// peer is waiting on.
const inboundQueue = 4

// netKit is the App's endpoint and the demultiplexer in front of it.
//
// It is a separate type rather than fields on appImpl so that every reference to
// `transport` and `sync` stays in this file and replication.go, which keeps the
// dependency visible in one place rather than smeared across the lifecycle.
type netKit struct {
	app    *appImpl
	secret [32]byte

	mu     stdsync.Mutex
	tr     transport.Transport
	ctx    context.Context
	cancel context.CancelFunc
	closed bool
	// warned records that a bind failure has already been logged, so a retry
	// loop against a machine that will not give us a socket does not write a log
	// line every five seconds for the life of the process.
	warned bool
	// views are the workspaces currently replicating, keyed by workspace. A view
	// is registered when its engine starts and removed when it stops, so
	// membership of this map means "there is an accept loop that will read this".
	views map[WorkspaceID]*wsTransport

	wg stdsync.WaitGroup
}

func newNetKit(a *appImpl, secret [32]byte) *netKit {
	return &netKit{app: a, secret: secret, views: map[WorkspaceID]*wsTransport{}}
}

// noTransport reports whether an error means this *build* cannot open an
// endpoint, as opposed to this *machine* not having given us one.
//
// The distinction decides whether waiting is worth anything. A missing native
// transport is a property of the binary and will not change while it runs, so
// retrying is a busy loop with a log line attached; a refused bind is a property
// of the moment.
func noTransport(err error) bool { return errors.Is(err, iroh.ErrUnavailable) }

// endpoint returns the App's transport, binding it on first call.
//
// The lock is held across the bind deliberately: two workspaces starting at once
// must produce one endpoint, because two endpoints from one secret key would
// share an identity and neither ticket would reliably reach either socket.
func (k *netKit) endpoint(ctx context.Context) (transport.Transport, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return nil, ErrClosed
	}
	if k.tr != nil {
		return k.tr, nil
	}

	tr, err := k.bind(ctx)
	if err != nil {
		if !k.warned {
			k.warned = true
			if noTransport(err) {
				// Info, not Error: a default build having no networking is the
				// documented state of the default build, and logging it as a
				// failure would teach developers to ignore the level that
				// matters (DESIGN.md §15.2).
				k.app.log.Info("no native transport in this build, so replication is off",
					slog.String("action", "rebuild with -tags iroh to enable it"))
			} else {
				// No reason_code: DESIGN.md §14.2's codes name why an *operation*
				// was refused, and inventing one for a socket that would not bind
				// would put a value in that field which no rejection produced.
				k.app.log.Error("could not bind the sync endpoint",
					slog.String("err", err.Error()))
			}
		}
		return nil, err
	}
	k.warned = false
	k.tr = tr

	// Background, not the caller's context. The caller may be a request, a test
	// setup, or App.Start's own ctx, and an accept loop that died when startup
	// finished would leave the device dialable but unreachable — the failure that
	// looks like "the other device says it connected and this one saw nothing".
	k.ctx, k.cancel = context.WithCancel(context.Background())
	k.wg.Add(1)
	go func() {
		defer k.wg.Done()
		k.demux(k.ctx, tr)
	}()

	k.app.log.Info("sync endpoint bound",
		slog.String("endpoint", shortEndpoint(tr.EndpointID())),
		slog.String("alpn", k.app.cfg.ALPN))
	return tr, nil
}

// shortEndpoint is an endpoint identity in the abbreviated form every log line in
// the framework uses for an identifier (DESIGN.md §14.2). It exists because an
// array returned by a function cannot be sliced in place.
func shortEndpoint(id transport.EndpointID) string { return diag.ShortID(id[:]) }

// bind creates the transport: the injected one if there is one, otherwise the
// real iroh endpoint keyed from keys/endpoint.key.
func (k *netKit) bind(ctx context.Context) (transport.Transport, error) {
	cfg := k.app.cfg.Sync
	if cfg.Endpoint != nil {
		tr, err := cfg.Endpoint(ctx)
		if err != nil {
			return nil, err
		}
		if tr == nil {
			// A seam that hands back (nil, nil) would produce an engine whose
			// every call panics, three layers from the mistake.
			return nil, errors.New("local: Config.Sync.Endpoint returned no transport and no error")
		}
		return tr, nil
	}
	return iroh.New(ctx, iroh.Options{
		ALPN:         k.app.cfg.ALPN,
		SecretKey:    k.secret,
		BindAddr:     cfg.BindAddr,
		RelayURL:     cfg.RelayURL,
		DisableRelay: cfg.DisableRelay,
		Logger:       k.app.log.With(slog.String("component", "transport")),
	})
}

// bound returns the endpoint if one is bound, and nil otherwise. It is what
// Status reads: an unbound endpoint is diag.Offline by measurement rather than
// by construction.
func (k *netKit) bound() transport.Transport {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.tr
}

// register marks a workspace as replicating, so the demultiplexer can deliver to
// it. Called by the engine's start, not by the workspace's open: a registered
// view is a promise that something is reading it.
func (k *netKit) register(id WorkspaceID, v *wsTransport) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.views[id] = v
}

func (k *netKit) unregister(id WorkspaceID) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.views, id)
}

// replicating lists the registered views.
func (k *netKit) replicating() []*wsTransport {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]*wsTransport, 0, len(k.views))
	for _, v := range k.views {
		out = append(out, v)
	}
	return out
}

// demux is the App's accept loop. It is the loop DESIGN.md §16.4 means by "stop
// the sync engine's accept loop": there is one, it belongs to the App because
// the endpoint does, and each engine's own Accept reads what this hands it.
func (k *netKit) demux(ctx context.Context, tr transport.Transport) {
	for {
		conn, err := tr.Accept(ctx)
		if err != nil {
			// Accept fails once, at close. Anything else is the endpoint dying,
			// and a loop that retried would spin on a dead handle.
			return
		}
		if ctx.Err() != nil {
			_ = conn.CloseWith(transport.CloseNormal, "shutting down")
			return
		}
		k.deliver(conn)
	}
}

// deliver routes one inbound connection to a workspace's engine.
//
// With one workspace replicating there is nothing to decide, and that is the
// only case any application at v0.1.0 produces. With several, the routing
// question has no complete answer at this layer and the honest thing is to say
// so rather than to guess:
//
// The workspace an inbound connection is *for* is named in its HELLO, and HELLO
// is read by the engine's own handshake, after the control stream is open
// (DESIGN.md §8.1, §8.3). Peeking at it here would mean reimplementing the
// handshake above the engine that owns it, and handing the connection to the
// wrong engine is worse than refusing it: the wrong engine refuses the HELLO as
// "another workspace", which is a *semantic* refusal, so the dialer backs off on
// §8.3's hard budget and shows the user "incompatible" for a peer that is
// perfectly compatible.
//
// So: one candidate wins outright; several candidates are narrowed by which
// engine already knows the endpoint, which covers the case that actually arises
// (a peer we were handed a ticket for); and a connection nobody can claim is
// refused with a reason that names the limitation. The proper fix is a
// workspace-scoped ALPN or a demultiplexing handshake, and both are 0.2.0's,
// where membership decides who may connect at all — see docs/deferred.md.
func (k *netKit) deliver(conn transport.Conn) {
	views := k.replicating()
	remote := conn.Remote()

	switch len(views) {
	case 0:
		// Reached us with nothing to replicate: the App is shutting down, or
		// every workspace's engine is stopped. Told rather than dropped, so the
		// dialer's backoff starts now instead of at a timeout (DESIGN.md §8.3).
		k.refuse(conn, transport.CloseBusy, "no workspace on this device is replicating")
		return
	case 1:
		views[0].offer(conn)
		return
	}

	var match []*wsTransport
	for _, v := range views {
		if v.knows(remote) {
			match = append(match, v)
		}
	}
	if len(match) == 1 {
		match[0].offer(conn)
		return
	}
	k.app.log.Warn("refused an inbound connection: cannot tell which workspace it is for",
		slog.String("endpoint", shortEndpoint(remote)),
		slog.Int("replicating", len(views)),
		slog.Int("candidates", len(match)))
	// CloseBusy rather than CloseNotAMember, and the code is the honest part: this
	// is a transient condition, not a statement about the peer. Add it to a
	// workspace, or stop replicating the other one, and the next dial succeeds. It
	// also lands on the dialer's *network* backoff rather than §8.3's semantic one,
	// because no HELLO was refused — nothing was read at all — so the peer keeps
	// retrying gently instead of being told for an hour that it is incompatible.
	k.refuse(conn, transport.CloseBusy,
		"this device replicates several workspaces and cannot tell which one you want; "+
			"workspace-scoped connections arrive at v0.2.0")
}

func (k *netKit) refuse(conn transport.Conn, code uint32, reason string) {
	_ = conn.CloseWith(code, reason)
}

// close stops the accept loop and closes the endpoint.
//
// DESIGN.md §16.4's order is "stop the sync engine's accept loop … then
// transport.Close (iroh graceful shutdown so peers see a clean close rather than
// a timeout)", and that is what the two steps below are. The engines are already
// stopped by the time this runs — see appImpl.stopReplication — because an engine
// whose transport vanished mid-session would report a network failure for what
// was actually a clean quit.
func (k *netKit) close(ctx context.Context) error {
	k.mu.Lock()
	if k.closed {
		k.mu.Unlock()
		return nil
	}
	k.closed = true
	tr, cancel := k.tr, k.cancel
	k.tr, k.cancel = nil, nil
	k.views = map[WorkspaceID]*wsTransport{}
	k.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if tr == nil {
		return nil
	}
	err := tr.Close(ctx)

	// Bounded, like everything else in shutdown: a demux goroutine parked in a
	// transport that will not return is not worth hanging the quit for
	// (DESIGN.md §16.4).
	done := make(chan struct{})
	go func() { k.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
	return err
}

// ── the per-workspace view ──────────────────────────────────────────────────

// wsTransport is one workspace's view of the App's endpoint.
//
// Everything outbound delegates. Inbound arrives from the demultiplexer. Close
// closes the *view* and never the endpoint, because the endpoint outlives any
// one workspace — leaving a workspace must not take the network down for the
// others (DESIGN.md §3.1's LeaveWorkspace).
type wsTransport struct {
	app *appImpl
	ws  *workspaceImpl

	inbound chan transport.Conn
	closed  chan struct{}
	once    stdsync.Once
}

var _ transport.Transport = (*wsTransport)(nil)
var _ sync.TicketResolver = (*wsTransport)(nil)

func newWSTransport(a *appImpl, w *workspaceImpl) *wsTransport {
	return &wsTransport{
		app:     a,
		ws:      w,
		inbound: make(chan transport.Conn, inboundQueue),
		closed:  make(chan struct{}),
	}
}

// EndpointID is the shared endpoint's identity, or the zero identity before one
// is bound.
//
// Zero is safe because `sync` reads this in exactly one place — the session's
// channel binding — and a session cannot exist before the endpoint that carries
// it. Returning a *derived* identity instead, computed from the secret key
// without binding, would be a guess about how the transport derives its own.
func (t *wsTransport) EndpointID() transport.EndpointID {
	if tr := t.app.net.bound(); tr != nil {
		return tr.EndpointID()
	}
	return transport.EndpointID{}
}

// Ticket mints a shareable address for the shared endpoint. It is what a pairing
// offer carries (DESIGN.md §9.5), and it binds the endpoint if nothing has yet:
// asking for a ticket is asking to be reachable.
func (t *wsTransport) Ticket(ctx context.Context) (transport.Ticket, error) {
	tr, err := t.app.net.endpoint(ctx)
	if err != nil {
		return "", err
	}
	return tr.Ticket(ctx)
}

func (t *wsTransport) Dial(ctx context.Context, addr transport.Addr) (transport.Conn, error) {
	tr, err := t.app.net.endpoint(ctx)
	if err != nil {
		return nil, err
	}
	return tr.Dial(ctx, addr)
}

// Accept returns the next inbound connection the demultiplexer routed here.
//
// It waits for the endpoint rather than failing when there is not one yet, which
// is the contract [transport.Transport] asks for — "blocks until one arrives or
// ctx is done" — and matters because `sync`'s accept loop exits for good on an
// error. A machine that could not give us a socket this second should not cost
// this device its ability to be reached for the rest of the session. A build with
// no native transport is the one failure that *is* permanent, and is returned.
func (t *wsTransport) Accept(ctx context.Context) (transport.Conn, error) {
	if err := t.await(ctx); err != nil {
		return nil, err
	}
	select {
	case conn := <-t.inbound:
		return conn, nil
	case <-t.closed:
		return nil, transport.ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// await blocks until the shared endpoint is bound.
func (t *wsTransport) await(ctx context.Context) error {
	for {
		_, err := t.app.net.endpoint(ctx)
		switch {
		case err == nil:
			return nil
		case noTransport(err):
			return err
		case errors.Is(err, ErrClosed):
			return transport.ErrClosed
		}
		timer := time.NewTimer(bindRetry)
		select {
		case <-timer.C:
		case <-t.closed:
			timer.Stop()
			return transport.ErrClosed
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
}

// ResolveTicket parses a ticket through the transport that mints them, which is
// the only thing that can (DESIGN.md §9.5). It is what makes
// (*sync.Engine).AddPeer — and therefore pairing.Redeem — reachable from an
// application.
func (t *wsTransport) ResolveTicket(ctx context.Context, ticket transport.Ticket) (transport.Addr, error) {
	tr, err := t.app.net.endpoint(ctx)
	if err != nil {
		return transport.Addr{}, err
	}
	r, ok := tr.(sync.TicketResolver)
	if !ok {
		return transport.Addr{}, fmt.Errorf("local: this transport cannot parse its own tickets; "+
			"pass the address to AddPeerAddr instead (%T)", tr)
	}
	return r.ResolveTicket(ctx, ticket)
}

// Close closes this workspace's view. The App's endpoint is untouched.
func (t *wsTransport) Close(context.Context) error {
	t.once.Do(func() {
		close(t.closed)
		t.app.net.unregister(t.ws.id)
	})
	return nil
}

// offer hands a connection to this workspace's engine, or refuses it if the
// engine is not draining fast enough.
//
// Refusing beats blocking: this runs on the App's single accept loop, so a
// workspace whose engine stalled would stop every other workspace from being
// reached. The peer is told, so its backoff starts immediately.
func (t *wsTransport) offer(conn transport.Conn) {
	select {
	case t.inbound <- conn:
		return
	case <-t.closed:
		t.app.net.refuse(conn, transport.CloseBusy, "this workspace has stopped replicating")
		return
	default:
	}
	t.app.log.Warn("refused an inbound connection: the workspace's accept queue is full",
		slog.String("workspace", t.ws.id.Short()),
		slog.String("endpoint", shortEndpoint(conn.Remote())),
		slog.String(diag.AttrReasonCode, string(diag.ReasonQuotaExceeded)))
	t.app.net.refuse(conn, transport.CloseBusy, "too many connections at once")
}

// knows reports whether this workspace's engine already counts the endpoint as a
// peer. It is the tie-break in [netKit.deliver], and it reads the engine's own
// peer list rather than a second copy of it — a duplicate that drifted would
// route connections to the workspace that used to know the peer.
func (t *wsTransport) knows(id transport.EndpointID) bool {
	e := t.ws.repl.engine
	if e == nil {
		return false
	}
	for _, p := range e.Peers() {
		if p.Endpoint == id {
			return true
		}
	}
	return false
}
