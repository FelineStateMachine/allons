package sync

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"
	stdsync "sync"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// Defaults for Options. They are the values DESIGN.md §8 and §16.1 name; a
// zero field means "the documented default" rather than "off", because a zero
// that meant off would turn a forgotten field into a silent loss of the
// correctness backstop.
const (
	// DefaultAntiEntropyInterval is the period between head re-exchanges
	// (DESIGN.md §8.3).
	DefaultAntiEntropyInterval = 30 * time.Second
	// DefaultAntiEntropyJitter is the fraction of the interval randomised, so
	// thirty devices waking from sleep together do not synchronise their
	// rounds into a thundering herd.
	DefaultAntiEntropyJitter = 0.4
	// DefaultHandshakeTimeout bounds a handshake (DESIGN.md §16.1).
	DefaultHandshakeTimeout = 10 * time.Second
	// DefaultDialBackoff is the first reconnect delay (DESIGN.md §8.3).
	DefaultDialBackoff = time.Second
	// DefaultMaxDialBackoff is the ceiling.
	DefaultMaxDialBackoff = 5 * time.Minute
	// DefaultMaxPeerSessions bounds concurrent sessions (DESIGN.md §8.4).
	DefaultMaxPeerSessions = 32
)

// Options configures an Engine.
type Options struct {
	// Log is the workspace side of replication. Required.
	Log Log
	// Transport is the network seam. Required, and an interface: this package
	// never sees an implementation (DESIGN.md §2).
	Transport transport.Transport
	// SigningKey is this replica's ed25519 key. It signs the HELLO proof over
	// the channel binding, and it must be the key named by
	// Descriptor.ReplicaID. Required.
	SigningKey ed25519.PrivateKey
	// Logger receives session logs with the stable attribute names of
	// DESIGN.md §14.2.
	Logger *slog.Logger
	// Now overrides the clock, for tests.
	Now func() time.Time
	// AntiEntropyInterval is how often a Live session re-exchanges heads.
	AntiEntropyInterval time.Duration
	// AntiEntropyJitter is the randomised fraction of that interval, 0 to 1.
	AntiEntropyJitter float64
	// HandshakeTimeout bounds a handshake.
	HandshakeTimeout time.Duration
	// MaxWantSpan chunks WANT ranges (DESIGN.md §8.3).
	MaxWantSpan uint64
	// MaxOpsPerBatch bounds one OPS frame (DESIGN.md §8.1).
	MaxOpsPerBatch int
	// MaxFrame is the frame ceiling we announce; the session uses the minimum
	// of the two.
	MaxFrame int
	// DialBackoff is the first reconnect delay.
	DialBackoff time.Duration
	// MaxDialBackoff is the reconnect ceiling.
	MaxDialBackoff time.Duration
	// MaxPeerSessions bounds concurrent sessions (DESIGN.md §8.4).
	MaxPeerSessions int
	// Features are the optional capabilities we offer (DESIGN.md §10.1).
	Features []string
	// DisablePush turns off the live push and the datagram hint, leaving only
	// anti-entropy.
	//
	// It exists for the fault matrix. DESIGN.md §8.3 claims that if every push
	// is lost and every datagram dropped, anti-entropy alone converges the
	// system; this flag is how that claim is asserted rather than believed.
	DisablePush bool
}

func (o *Options) withDefaults() {
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.AntiEntropyInterval <= 0 {
		o.AntiEntropyInterval = DefaultAntiEntropyInterval
	}
	if o.AntiEntropyJitter <= 0 || o.AntiEntropyJitter > 1 {
		o.AntiEntropyJitter = DefaultAntiEntropyJitter
	}
	if o.HandshakeTimeout <= 0 {
		o.HandshakeTimeout = DefaultHandshakeTimeout
	}
	if o.MaxWantSpan == 0 {
		o.MaxWantSpan = DefaultMaxWantSpan
	}
	if o.MaxOpsPerBatch <= 0 {
		o.MaxOpsPerBatch = wire.MaxOpsPerBatch
	}
	if o.MaxFrame <= 0 {
		o.MaxFrame = wire.MaxFrame
	}
	if o.DialBackoff <= 0 {
		o.DialBackoff = DefaultDialBackoff
	}
	if o.MaxDialBackoff <= 0 {
		o.MaxDialBackoff = DefaultMaxDialBackoff
	}
	if o.MaxPeerSessions <= 0 {
		o.MaxPeerSessions = DefaultMaxPeerSessions
	}
}

// TicketResolver is implemented by a transport that can parse the tickets it
// mints.
//
// transport.Transport mints tickets and deliberately does not parse them: a
// ticket is opaque, and only the transport that produced one knows its shape
// (DESIGN.md §9.5). AddPeer therefore asks the transport it was given.
//
// LEFT FOR v0.1-d: this method belongs on transport.Transport itself, and moves
// there when the iroh implementation lands and there is a second implementation
// to keep honest. Until then an engine given a transport that cannot resolve
// tickets reports it rather than guessing at a format.
type TicketResolver interface {
	// ResolveTicket turns a ticket into a dialable address.
	ResolveTicket(ctx context.Context, t transport.Ticket) (transport.Addr, error)
}

// peer is one known counterpart and its status.
type peer struct {
	addr transport.Addr

	mu       stdsync.Mutex
	replica  oplog.ReplicaID
	state    PeerState
	reason   string
	lastAck  time.Time
	acked    map[oplog.ReplicaID]uint64
	degraded bool
	sess     *session
}

func (p *peer) set(state PeerState, reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state, p.reason = state, reason
}

func (p *peer) identify(replica oplog.ReplicaID, degraded bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.replica, p.degraded = replica, degraded
}

func (p *peer) recordAck(durable []Head, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.acked == nil {
		p.acked = make(map[oplog.ReplicaID]uint64, len(durable))
	}
	for _, h := range durable {
		if h.Contiguous > p.acked[h.Replica] {
			p.acked[h.Replica] = h.Contiguous
		}
	}
	p.lastAck = at
}

func (p *peer) attach(s *session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sess = s
}

func (p *peer) status(endpoint transport.EndpointID, path transport.PathInfo) PeerStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	acked := make(map[oplog.ReplicaID]uint64, len(p.acked))
	for k, v := range p.acked {
		acked[k] = v
	}
	return PeerStatus{
		Endpoint: endpoint,
		Replica:  p.replica,
		State:    p.state,
		Reason:   p.reason,
		Path:     path,
		LastAck:  p.lastAck,
		Acked:    acked,
		Degraded: p.degraded,
	}
}

// Engine replicates one workspace with every peer it knows about.
//
// It is DESIGN.md §3.6's surface. Everything it does is either anti-entropy —
// the correctness backstop — or an optimisation layered on top of it, and the
// separation is deliberate enough to be visible in the code: Pause stops both,
// SyncNow forces the former, and a local commit only accelerates the latter.
type Engine struct {
	opts     Options
	lg       Log
	tr       transport.Transport
	log      *slog.Logger
	now      func() time.Time
	features []string

	ctx    context.Context
	cancel context.CancelFunc
	wg     stdsync.WaitGroup

	mu       stdsync.Mutex
	started  bool
	closed   bool
	paused   bool
	resumed  chan struct{}
	peers    map[transport.EndpointID]*peer
	sessions map[transport.EndpointID]*session
}

// New builds an engine. It touches neither the network nor the log.
func New(opts Options) (*Engine, error) {
	// Advertising a feature string that is not in the frozen set is refused here
	// because the wire will not refuse it. Features negotiate by intersection
	// (DESIGN.md §10.1), so `blobz` matches nothing, no peer complains, and the
	// symptom is a feature that quietly never turns on — indistinguishable from
	// every peer being too old. An unknown string is far more likely a typo than
	// a feature from the future, and a feature from the future belongs in
	// wire.Features first.
	//
	// Checked before the wiring below because it is a statement about a literal
	// list, not about anything this engine is connected to.
	for _, f := range opts.Features {
		if !slices.Contains(wire.Features, f) {
			return nil, fmt.Errorf("sync: %q is not a known feature; this build knows %s",
				f, strings.Join(wire.Features, ", "))
		}
	}
	if opts.Log == nil {
		return nil, errors.New("sync: Options.Log is required")
	}
	if opts.Transport == nil {
		return nil, errors.New("sync: Options.Transport is required")
	}
	if len(opts.SigningKey) != ed25519.PrivateKeySize {
		return nil, errors.New("sync: Options.SigningKey must be this replica's ed25519 key — " +
			"the HELLO proof is what ties workspace identity to the connection (DESIGN.md §8.1)")
	}
	opts.withDefaults()

	return &Engine{
		opts:     opts,
		lg:       opts.Log,
		tr:       opts.Transport,
		log:      opts.Logger,
		now:      opts.Now,
		features: append([]string(nil), opts.Features...),
		resumed:  make(chan struct{}),
		peers:    make(map[transport.EndpointID]*peer),
		sessions: make(map[transport.EndpointID]*session),
	}, nil
}

// Start begins accepting inbound connections and dialing known peers.
func (e *Engine) Start(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return errors.New("sync: engine is closed")
	}
	if e.started {
		e.mu.Unlock()
		return nil
	}
	e.started = true
	e.ctx, e.cancel = context.WithCancel(ctx)
	close(e.resumed) // nothing is paused at start
	peers := make([]*peer, 0, len(e.peers))
	for _, p := range e.peers {
		peers = append(peers, p)
	}
	e.mu.Unlock()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.acceptLoop(e.ctx)
	}()
	for _, p := range peers {
		e.startPeerLoop(p)
	}
	return nil
}

// Close stops every session and every loop.
func (e *Engine) Close(ctx context.Context) error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	cancel := e.cancel
	e.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	done := make(chan struct{})
	go func() { e.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		// A desktop application that hangs on quit is worse than one that
		// leaves a socket to the kernel (DESIGN.md §16.4).
		return ctx.Err()
	}
}

// AddPeer registers a peer from a ticket and starts trying to reach it
// (DESIGN.md §3.6).
func (e *Engine) AddPeer(ctx context.Context, ticket transport.Ticket) error {
	r, ok := e.tr.(TicketResolver)
	if !ok {
		return errors.New("sync: this transport cannot resolve its own tickets; " +
			"pass the address to AddPeerAddr instead")
	}
	addr, err := r.ResolveTicket(ctx, ticket)
	if err != nil {
		return fmt.Errorf("sync: resolve ticket: %w", err)
	}
	return e.AddPeerAddr(ctx, addr)
}

// AddPeerAddr registers a peer by address. It is what AddPeer resolves to, and
// what a transport whose tickets this build cannot parse is reached through.
func (e *Engine) AddPeerAddr(_ context.Context, addr transport.Addr) error {
	if addr.Endpoint.IsZero() {
		return errors.New("sync: peer address has no endpoint")
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return errors.New("sync: engine is closed")
	}
	p, known := e.peers[addr.Endpoint]
	if !known {
		p = &peer{addr: addr, state: PeerIdle}
		e.peers[addr.Endpoint] = p
	}
	started := e.started
	e.mu.Unlock()

	if known {
		return nil
	}
	if started {
		e.startPeerLoop(p)
	}
	return nil
}

// RetirePeer removes a device from the workspace (DESIGN.md §3.6).
//
// LEFT FOR v0.2.0: retirement is an `auth.retire` operation, and there is no
// `auth` package until v0.2.0. Emitting a membership operation from here before
// the conflict rules of §9.3 exist would create history that a later build has
// to interpret without a specification for it.
func (e *Engine) RetirePeer(_ context.Context, replica oplog.ReplicaID) error {
	return fmt.Errorf("sync: retiring %s needs replicated membership, which arrives at v0.2.0",
		replica.Short())
}

// Pause stops replication: every session is closed and no new one is opened.
//
// It closes sessions rather than merely muting them because "paused" has to
// mean something a user can verify. A pause that kept applying inbound
// operations would be a switch that does not do what its label says, which is
// worse than not having it.
func (e *Engine) Pause() {
	e.mu.Lock()
	if e.paused || e.closed {
		e.mu.Unlock()
		return
	}
	e.paused = true
	e.resumed = make(chan struct{})
	sessions := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		sessions = append(sessions, s)
	}
	e.mu.Unlock()

	for _, s := range sessions {
		_ = s.conn.CloseWith(transport.CloseNormal, "replication paused")
	}
	e.log.Info("replication paused")
}

// Resume restarts replication after Pause.
func (e *Engine) Resume() {
	e.mu.Lock()
	if !e.paused || e.closed {
		e.mu.Unlock()
		return
	}
	e.paused = false
	close(e.resumed)
	e.mu.Unlock()
	e.log.Info("replication resumed")
}

// SyncNow forces an anti-entropy round on every session (DESIGN.md §3.6).
//
// It is the same round the timer performs, not a special path. A manual sync
// that did something the periodic one did not would be a second implementation
// of convergence, and the one users press would be the one nobody tested.
func (e *Engine) SyncNow(_ context.Context) error {
	e.mu.Lock()
	sessions := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		sessions = append(sessions, s)
	}
	e.mu.Unlock()

	for _, s := range sessions {
		s.syncNow()
	}
	return nil
}

// Committed tells the engine that this replica has authored new operations, so
// they can be pushed without waiting for the anti-entropy timer.
//
// It is an optimisation and is safe to skip, drop, or lose: everything it sends
// is re-derived by the next anti-entropy round (DESIGN.md §8.3).
func (e *Engine) Committed(context.Context) {
	e.mu.Lock()
	paused := e.paused
	sessions := make([]*session, 0, len(e.sessions))
	for _, s := range e.sessions {
		sessions = append(sessions, s)
	}
	e.mu.Unlock()
	if paused {
		return
	}
	for _, s := range sessions {
		s.notifyPush()
	}
}

// Heads reports how much of each replica's sequence this workspace holds
// contiguously (DESIGN.md §3.6).
func (e *Engine) Heads(ctx context.Context) (map[oplog.ReplicaID]uint64, error) {
	heads, err := e.lg.Heads(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[oplog.ReplicaID]uint64, len(heads))
	for _, h := range heads {
		out[h.Replica] = h.Contiguous
	}
	return out, nil
}

// Peers reports every known peer and its state (DESIGN.md §3.6, §14.1).
func (e *Engine) Peers() []PeerStatus {
	e.mu.Lock()
	type entry struct {
		id transport.EndpointID
		p  *peer
		s  *session
	}
	entries := make([]entry, 0, len(e.peers))
	for id, p := range e.peers {
		entries = append(entries, entry{id: id, p: p, s: e.sessions[id]})
	}
	e.mu.Unlock()

	out := make([]PeerStatus, 0, len(entries))
	for _, en := range entries {
		var path transport.PathInfo
		if en.s != nil {
			path = en.s.conn.Path()
		}
		out = append(out, en.p.status(en.id, path))
	}
	return out
}

// ── loops ───────────────────────────────────────────────────────────────────

func (e *Engine) startPeerLoop(p *peer) {
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		e.peerLoop(e.ctx, p)
	}()
}

// peerLoop dials one peer, runs the session, and backs off when either fails.
//
// The backoff is exponential with full jitter (DESIGN.md §8.3). Two budgets are
// named there — a gentle one for "could not reach" and a much harder one for
// "reached it and it refused us" — and separating them is v0.1-d's work; what
// is here already refuses to hammer a peer that is simply away.
func (e *Engine) peerLoop(ctx context.Context, p *peer) {
	backoff := e.opts.DialBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		if !e.waitResumed(ctx) {
			return
		}

		p.set(PeerDialing, "")
		conn, err := e.tr.Dial(ctx, p.addr)
		if err != nil {
			p.set(PeerBackoff, err.Error())
			if !sleep(ctx, fullJitter(backoff)) {
				return
			}
			backoff = nextBackoff(backoff, e.opts.MaxDialBackoff)
			continue
		}
		backoff = e.opts.DialBackoff

		if err := e.serve(ctx, conn, p, true); err != nil && ctx.Err() == nil {
			p.set(PeerBackoff, err.Error())
			if !sleep(ctx, fullJitter(backoff)) {
				return
			}
			backoff = nextBackoff(backoff, e.opts.MaxDialBackoff)
		}
	}
}

func (e *Engine) acceptLoop(ctx context.Context) {
	for {
		conn, err := e.tr.Accept(ctx)
		if err != nil {
			return
		}
		if ctx.Err() != nil {
			_ = conn.CloseWith(transport.CloseNormal, "shutting down")
			return
		}

		e.mu.Lock()
		paused := e.paused
		full := len(e.sessions) >= e.opts.MaxPeerSessions
		p, known := e.peers[conn.Remote()]
		if !known {
			p = &peer{addr: transport.Addr{Endpoint: conn.Remote()}, state: PeerIdle}
			e.peers[conn.Remote()] = p
		}
		e.mu.Unlock()

		switch {
		case paused:
			_ = conn.CloseWith(transport.CloseNormal, "replication paused")
			continue
		case full:
			// Accept and close with Busy rather than refusing to accept:
			// the peer learns why (DESIGN.md §8.4).
			_ = conn.CloseWith(transport.CloseBusy, "too many peer sessions")
			continue
		}

		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			_ = e.serve(ctx, conn, p, false)
		}()
	}
}

// serve runs one session over an established connection, whichever side opened
// it. The dialer opens the control stream and the accepter takes it, which is
// the only asymmetry between the two roles (DESIGN.md §8.2).
func (e *Engine) serve(ctx context.Context, conn transport.Conn, p *peer, dial bool) error {
	remote := conn.Remote()

	e.mu.Lock()
	if _, busy := e.sessions[remote]; busy {
		e.mu.Unlock()
		// One session per peer. Two connections between the same pair happen
		// whenever both sides dial at once; keeping both would double every
		// transfer and make Peers() report one device twice.
		_ = conn.CloseWith(transport.CloseBusy, "already connected")
		return nil
	}
	e.mu.Unlock()

	ctrl, err := e.control(ctx, conn, dial)
	if err != nil {
		return err
	}

	s := &session{
		e:        e,
		peer:     p,
		conn:     conn,
		ctrl:     ctrl,
		maxFrame: e.opts.MaxFrame,
		outbox:   make(chan wire.Frame, 64),
		kick:     make(chan struct{}, 1),
		pushKick: make(chan struct{}, 1),
	}

	e.mu.Lock()
	e.sessions[remote] = s
	e.mu.Unlock()
	p.attach(s)

	defer func() {
		e.mu.Lock()
		if e.sessions[remote] == s {
			delete(e.sessions, remote)
		}
		e.mu.Unlock()
		p.attach(nil)
	}()

	return s.run(ctx)
}

// control opens or accepts the single bidirectional control stream, bounded by
// the handshake timeout so a peer that connects and says nothing does not hold
// a goroutine forever.
func (e *Engine) control(ctx context.Context, conn transport.Conn, dial bool) (transport.Stream, error) {
	hctx, cancel := context.WithTimeout(ctx, e.opts.HandshakeTimeout)
	defer cancel()
	if dial {
		return conn.OpenBi(hctx)
	}
	return conn.AcceptBi(hctx)
}

func (e *Engine) waitResumed(ctx context.Context) bool {
	for {
		e.mu.Lock()
		paused, ch := e.paused, e.resumed
		e.mu.Unlock()
		if !paused {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-ch:
		}
	}
}

// antiEntropyDelay is the interval with jitter applied (DESIGN.md §8.3).
func (e *Engine) antiEntropyDelay() time.Duration {
	iv := e.opts.AntiEntropyInterval
	j := e.opts.AntiEntropyJitter
	spread := float64(iv) * j
	return time.Duration(float64(iv) - spread/2 + rand.Float64()*spread)
}

// fullJitter spreads a backoff over [0, d). Full jitter rather than a fixed
// delay because the failure that made every device back off is usually the
// failure that will make every device retry at once.
func fullJitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(d)) + 1)
}

func nextBackoff(d, max time.Duration) time.Duration {
	d *= 2
	if d > max {
		d = max
	}
	return d
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
