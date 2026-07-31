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

	"github.com/FelineStateMachine/allons/local/diag"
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
	// DefaultRejectBackoff is the first delay after a peer *reached* us and
	// refused, or we refused it.
	//
	// DESIGN.md §8.3 asks for "separate budgets for dial failed (network) and
	// handshake rejected (semantic) — the latter backs off much harder and
	// surfaces to the user rather than retrying quietly". A refusal is a
	// statement about identity, versions, or schema, and none of those change
	// because a second has passed: retrying at the network budget's pace would
	// be thirty pointless handshakes a minute, each of them a log line that
	// buries the one that explains the problem.
	DefaultRejectBackoff = 30 * time.Second
	// DefaultMaxRejectBackoff is the semantic ceiling. An hour, against the
	// network budget's five minutes: an incompatible version is fixed by
	// installing an update, which is a human timescale, and the UI is already
	// telling the user so.
	DefaultMaxRejectBackoff = time.Hour
	// DefaultMaxPeerSessions bounds concurrent sessions (DESIGN.md §8.4).
	DefaultMaxPeerSessions = 32
	// DefaultMaxOpStreams is how many inbound operation streams one peer may
	// have open at once (DESIGN.md §8.4's "2 op").
	DefaultMaxOpStreams = 2
	// DefaultMaxInflightOps is the bounded inbound queue of DESIGN.md §8.4.
	// When it is full the session stops reading, so the pressure lands on the
	// sender's flow control rather than in this process's heap.
	DefaultMaxInflightOps = 1024
	// DefaultMaxApplyBatch is how many operations one apply transaction covers.
	//
	// Sixty-four, not the 256 of DESIGN.md §16.1's shipped default and *not*
	// wire.MaxOpsPerFrame, which is frozen. docs/gate-a.md §4.1 measured this
	// number: at 256 a transaction dirties more pages than the page cache holds,
	// so the pager spills mid-transaction, and 64 comes out both 16% faster and
	// holding the single write lock for 15 ms instead of 70 — which is how long a
	// keystroke can be made to wait behind a peer's backlog (DESIGN.md §19.1).
	// Both axes favour it, which is rare enough to act on.
	//
	// It is a measurement, so it belongs to whatever the numbers say next: gate-a
	// §5 records that an fsync-per-batch ACK would move the curve, and this
	// number moves with it. That is precisely why it must not share a constant
	// with a wire limit that cannot move at all.
	DefaultMaxApplyBatch = 64
	// DefaultAckInterval and DefaultAckEveryOps rate-limit acknowledgement:
	// DESIGN.md §8.3's "peers ACK their durable heads at most every 2 s or every
	// 64 ops".
	DefaultAckInterval = 2 * time.Second
	// DefaultAckEveryOps is the operation count that sends an ACK early.
	DefaultAckEveryOps = 64
	// DefaultPeerBytesPerHour is the receiver-side ingest rate limit, per
	// replica (DESIGN.md §16.1). It only ever *delays* — §16.1a's rule is that
	// anything which could reject or quarantine must be replicated policy, so a
	// throttle is safe to configure per device and a rejection threshold is not.
	DefaultPeerBytesPerHour int64 = 256 << 20
	// DefaultThrottleBurst is how much of the ingest budget may be spent at
	// once: one minute's worth.
	//
	// A bucket with no burst delays every frame, which turns a rate limit into
	// per-frame latency and makes the idle-then-active shape of a desktop
	// application permanently slow. A bucket with an hour of burst does not
	// limit anything until an hour of abuse has landed.
	DefaultThrottleBurst = time.Minute
	// DefaultSessionTimeout closes a session that has heard nothing from its
	// peer for this long (DESIGN.md §16.1's "30m without progress"). Anti-entropy
	// runs every 30 s, so silence for thirty minutes means the peer is gone
	// however healthy the socket looks.
	DefaultSessionTimeout = 30 * time.Minute
	// DefaultStreamIdleTimeout abandons an operation stream that has gone quiet
	// mid-transfer (DESIGN.md §16.1). Abandoning it is cheap and safe:
	// anti-entropy asks again, and a half-finished stream that nobody closes is
	// a goroutine and a buffer held for a peer that has stopped talking.
	DefaultStreamIdleTimeout = 60 * time.Second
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
	// MaxOpsPerFrame bounds one OPS frame we *send* (DESIGN.md §8.1). It cannot
	// exceed wire.MaxOpsPerFrame, which is frozen: a larger frame is one every
	// shipped peer refuses.
	//
	// It is not the size of an apply transaction. That is MaxApplyBatch, and the
	// two are separate on purpose — see wire.MaxOpsPerFrame.
	MaxOpsPerFrame int
	// MaxApplyBatch bounds how many operations go to Log.Apply in one call, and
	// therefore how long one transaction holds the single writer
	// (DESIGN.md §6, §19.1). Default DefaultMaxApplyBatch, which docs/gate-a.md
	// §4.1 measured.
	MaxApplyBatch int
	// MaxInflightOps bounds operations read from the wire but not yet durable
	// (DESIGN.md §8.4). Reaching it stops the reader, so the sender feels it.
	MaxInflightOps int
	// MaxOpStreams bounds concurrent inbound operation streams per peer
	// (DESIGN.md §8.4). Excess streams are reset.
	MaxOpStreams int
	// AckInterval and AckEveryOps rate-limit ACK (DESIGN.md §8.3). An ACK is
	// never dropped, only coalesced: it is what feeds the compaction floor of
	// §12, so one that never arrives would stall a floor rather than merely a
	// progress bar.
	AckInterval time.Duration
	// AckEveryOps sends an ACK early once this many operations are durable.
	AckEveryOps int
	// PeerBytesPerHour throttles inbound bytes per remote replica
	// (DESIGN.md §16.1). Negative disables it; zero means the default.
	PeerBytesPerHour int64
	// ThrottleBurst is how much of PeerBytesPerHour may be spent at once.
	ThrottleBurst time.Duration
	// SessionTimeout closes a session that has heard nothing for this long
	// (DESIGN.md §16.1).
	SessionTimeout time.Duration
	// StreamIdleTimeout abandons an inbound operation stream that has gone
	// quiet (DESIGN.md §16.1).
	StreamIdleTimeout time.Duration
	// StrikeLimit is how many strikes end a session (DESIGN.md §8.4).
	StrikeLimit int
	// PersistentStrikeLimit is how many strikes across sessions block an
	// endpoint until a user clears it.
	PersistentStrikeLimit int
	// StrikeQuarantine is how long an ejected endpoint is refused.
	StrikeQuarantine time.Duration
	// MaxFrame is the frame ceiling we announce; the session uses the minimum
	// of the two.
	MaxFrame int
	// DialBackoff is the first reconnect delay after a *network* failure.
	DialBackoff time.Duration
	// MaxDialBackoff is the network ceiling.
	MaxDialBackoff time.Duration
	// RejectBackoff is the first reconnect delay after a *semantic* refusal —
	// a bad proof, an incompatible version, a schema hash mismatch. It is much
	// harder than the network budget and surfaces to the user rather than
	// retrying quietly (DESIGN.md §8.3).
	RejectBackoff time.Duration
	// MaxRejectBackoff is the semantic ceiling.
	MaxRejectBackoff time.Duration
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
	if o.MaxOpsPerFrame <= 0 || o.MaxOpsPerFrame > wire.MaxOpsPerFrame {
		// Clamped rather than reported, because the frozen cap is not an
		// application's decision to get wrong: a frame over it is refused by
		// every peer, so honouring a larger request would produce a workspace
		// that never converges and no error anywhere.
		o.MaxOpsPerFrame = wire.MaxOpsPerFrame
	}
	if o.MaxApplyBatch <= 0 {
		o.MaxApplyBatch = DefaultMaxApplyBatch
	}
	if o.MaxInflightOps <= 0 {
		o.MaxInflightOps = DefaultMaxInflightOps
	}
	if o.MaxOpStreams <= 0 {
		o.MaxOpStreams = DefaultMaxOpStreams
	}
	if o.AckInterval <= 0 {
		o.AckInterval = DefaultAckInterval
	}
	if o.AckEveryOps <= 0 {
		o.AckEveryOps = DefaultAckEveryOps
	}
	if o.PeerBytesPerHour == 0 {
		o.PeerBytesPerHour = DefaultPeerBytesPerHour
	}
	if o.ThrottleBurst <= 0 {
		o.ThrottleBurst = DefaultThrottleBurst
	}
	if o.SessionTimeout <= 0 {
		o.SessionTimeout = DefaultSessionTimeout
	}
	if o.StreamIdleTimeout <= 0 {
		o.StreamIdleTimeout = DefaultStreamIdleTimeout
	}
	if o.StrikeLimit <= 0 {
		o.StrikeLimit = DefaultStrikeLimit
	}
	if o.PersistentStrikeLimit <= 0 {
		o.PersistentStrikeLimit = DefaultPersistentStrikeLimit
	}
	if o.StrikeQuarantine <= 0 {
		o.StrikeQuarantine = DefaultStrikeQuarantine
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
	if o.RejectBackoff <= 0 {
		o.RejectBackoff = DefaultRejectBackoff
	}
	if o.MaxRejectBackoff <= 0 {
		o.MaxRejectBackoff = DefaultMaxRejectBackoff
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
// LEFT FOR whoever owns the transport interface: this method belongs on
// transport.Transport itself, and moving it is a change to that interface's API
// rather than to this package's.
//
// As of 0.1-e all three implementations satisfy it — iroh, localtest's simulator,
// and this package's test stub — so the shape has the two independent witnesses
// the promotion was waiting for. What still argues for the assertion is that
// AddPeer is not the only way to reach a peer: AddPeerAddr exists for a transport
// whose tickets this build cannot parse, and folding ResolveTicket into the
// interface would make that case a compile error instead of a reported one. Until
// somebody needs it there, an engine given a transport that cannot resolve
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

func (p *peer) status(endpoint transport.EndpointID) PeerStatus {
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

	// strikes is per-endpoint misbehaviour accounting (DESIGN.md §8.4). It lives
	// on the engine rather than on a session because its whole purpose is to
	// outlive one: three strikes end a session, and ten across sessions mean the
	// reconnect loop *is* the abuse.
	strikes *strikeLedger

	mu       stdsync.Mutex
	started  bool
	closed   bool
	paused   bool
	resumed  chan struct{}
	peers    map[transport.EndpointID]*peer
	sessions map[transport.EndpointID]*session
	// throttles are ingest rate limits keyed by *replica*, not by endpoint, as
	// DESIGN.md §16.1 specifies: one device reachable at several endpoints
	// (§9.1) gets one budget, not one per network profile.
	throttles map[oplog.ReplicaID]*throttle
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
		// zstd is the one frozen feature this build must not advertise.
		//
		// Advertising it tells the peer "you may send me compressed frames", and
		// DESIGN.md §8.4 requires any decompressor to be bounded by an absolute
		// output cap *and* a 100:1 ratio cap enforced by a limited reader. There
		// is no decompressor here at all, so an advertisement would be a promise
		// to decode something we would have to refuse — which is the one shape
		// §10.1's additive-features rule does not survive, because a feature's
		// absence behaviour is defined and its *false presence* is not.
		if f == wire.FeatureZstd {
			return nil, errors.New("sync: this build cannot advertise " + wire.FeatureZstd +
				" — frame compression needs the output and ratio caps of DESIGN.md §8.4, " +
				"and no decompressor is wired yet (see docs/deferred.md)")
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
		strikes: newStrikeLedger(opts.StrikeLimit, opts.PersistentStrikeLimit,
			opts.StrikeQuarantine, opts.Now, opts.Log, opts.Logger),
		resumed:   make(chan struct{}),
		peers:     make(map[transport.EndpointID]*peer),
		sessions:  make(map[transport.EndpointID]*session),
		throttles: make(map[oplog.ReplicaID]*throttle),
	}, nil
}

// throttleFor returns the ingest budget for one replica, creating it on first
// contact.
func (e *Engine) throttleFor(replica oplog.ReplicaID) *throttle {
	if e.opts.PeerBytesPerHour < 0 {
		return nil
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	t, ok := e.throttles[replica]
	if !ok {
		t = newThrottle(e.opts.PeerBytesPerHour, e.opts.ThrottleBurst, e.now)
		e.throttles[replica] = t
	}
	return t
}

// throttleDelay reports how long one replica's ingest has been delayed in total,
// or zero if it has no budget.
func (e *Engine) throttleDelay(replica oplog.ReplicaID) time.Duration {
	if replica == (oplog.ReplicaID{}) {
		return 0
	}
	e.mu.Lock()
	t := e.throttles[replica]
	e.mu.Unlock()
	return t.delayed()
}

// Unblock forgives an endpoint's strikes: the user action DESIGN.md §8.4's
// persistent block requires.
//
// It is deliberately a separate call rather than a timeout. A quarantine expires
// because a fault is usually transient; a block does not, because ten strikes
// across separate sessions is not a fault, and a block that cleared itself would
// leave the reconnect loop free to keep costing us handshakes forever.
func (e *Engine) Unblock(endpoint transport.EndpointID) {
	e.mu.Lock()
	// The engine's own context when it is running, so that clearing a block
	// during shutdown is cancelled with everything else rather than holding the
	// quit open on a write. Background before Start, because there is no engine
	// context yet and a user may unblock a peer before replication begins.
	ctx := e.ctx
	p := e.peers[endpoint]
	e.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	e.strikes.clear(ctx, endpoint)
	if p != nil {
		p.set(PeerIdle, "")
	}
	e.log.Info("peer unblocked by request", slog.String("endpoint", shortEndpoint(endpoint)))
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
	e.mu.Unlock()

	// The durable strike ledger, before anything can be dialed or accepted
	// (DESIGN.md §8.4). Reading it here rather than in New keeps New's promise
	// that it touches neither the network nor the log, and reading it before the
	// loops start is what stops a blocked peer from slipping through the gap
	// between "accepting" and "we know who is blocked".
	if err := e.strikes.load(ctx); err != nil {
		return err
	}

	// Re-checked, because the lock was given up across the read above. Two Starts
	// racing both read the ledger, which is idempotent and cheap; only one of them
	// may start the loops, which is what this decides.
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
		st := en.p.status(en.id)
		if en.s != nil {
			// The path is read from the live connection, so "working, but every
			// message pays a relay round trip" is visible as itself rather than
			// as a healthy dot (DESIGN.md §14.1).
			st.Path = en.s.conn.Path()
			st.Inflight, st.InflightPeak = en.s.inflight.stats()
		}
		// The throttle is read from the engine's own map rather than from the
		// session, because a session assigns its throttle during the handshake and
		// this method runs at any time — reading the field would be a race, and
		// the map is where the budget actually lives anyway: it is per replica,
		// shared by every session to that device (DESIGN.md §16.1).
		st.Throttled = e.throttleDelay(st.Replica)
		st.Strikes, st.QuarantinedUntil, st.Blocked = e.strikes.state(en.id)
		out = append(out, st)
	}
	return out
}

// shortEndpoint is an endpoint identity in the shortened form DESIGN.md §14.2
// uses for every identifier in a log line.
func shortEndpoint(id transport.EndpointID) string { return diag.ShortID(id[:]) }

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
// The backoff is exponential with full jitter, and there are two budgets, as
// DESIGN.md §8.3 requires: a gentle one for "could not reach it", and a much
// harder one for "reached it and one of us refused". They are separate because
// the two failures have different remedies and different costs. A peer that is
// simply asleep will be back, and retrying every few seconds costs one dial. A
// peer running an incompatible version will refuse identically every time, and
// retrying at that pace buries the one log line that explains why in a hundred
// that do not — while the user, who is the only one who can fix it, is looking
// at a UI that says nothing is wrong.
func (e *Engine) peerLoop(ctx context.Context, p *peer) {
	dialBackoff, rejectBackoff := e.opts.DialBackoff, e.opts.RejectBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		if !e.waitResumed(ctx) {
			return
		}

		// A quarantined or blocked endpoint is not dialed at all
		// (DESIGN.md §8.4). Dialing one and being closed on would spend a
		// handshake to learn what the ledger already knows.
		if ok, why := e.strikes.admit(p.addr.Endpoint); !ok {
			p.set(PeerEjected, why)
			if !sleep(ctx, fullJitter(rejectBackoff)) {
				return
			}
			rejectBackoff = nextBackoff(rejectBackoff, e.opts.MaxRejectBackoff)
			continue
		}

		p.set(PeerDialing, "")
		conn, err := e.tr.Dial(ctx, p.addr)
		if err != nil {
			p.set(PeerBackoff, err.Error())
			if !sleep(ctx, fullJitter(dialBackoff)) {
				return
			}
			dialBackoff = nextBackoff(dialBackoff, e.opts.MaxDialBackoff)
			continue
		}
		// Reaching the peer resets the network budget and nothing else. A
		// refusal we can reach every time is still a refusal.
		dialBackoff = e.opts.DialBackoff

		err = e.serve(ctx, conn, p, true)
		if err == nil || ctx.Err() != nil {
			// A session that ran and ended cleanly resets both budgets: the
			// handshake succeeded, which is what §8.3 says clears them.
			rejectBackoff = e.opts.RejectBackoff
			continue
		}
		var refusal *handshakeRefusal
		if errors.As(err, &refusal) {
			p.set(PeerIncompatible, refusal.reason)
			if !sleep(ctx, fullJitter(rejectBackoff)) {
				return
			}
			rejectBackoff = nextBackoff(rejectBackoff, e.opts.MaxRejectBackoff)
			continue
		}
		p.set(PeerBackoff, err.Error())
		if !sleep(ctx, fullJitter(dialBackoff)) {
			return
		}
		dialBackoff = nextBackoff(dialBackoff, e.opts.MaxDialBackoff)
	}
}

// handshakeRefusal is a session that ended because one side would not agree,
// rather than because the network failed. The distinction drives which backoff
// budget applies and which of DESIGN.md §14.1's states the UI shows, and it has
// to be carried in the error because by the time peerLoop sees it the session is
// gone.
type handshakeRefusal struct {
	code   uint32
	reason string
}

func (r *handshakeRefusal) Error() string { return "sync: " + r.reason }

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

		admitted, why := e.strikes.admit(conn.Remote())

		switch {
		case paused:
			_ = conn.CloseWith(transport.CloseNormal, "replication paused")
			continue
		case !admitted:
			// The quarantine of DESIGN.md §8.4, enforced on the way in. Told
			// rather than dropped: a peer that knows it is quarantined can stop
			// dialing, and a user reading the other device's UI sees a reason
			// instead of a timeout.
			p.set(PeerEjected, why)
			e.log.Warn("refused a quarantined endpoint",
				slog.String("endpoint", shortEndpoint(conn.Remote())),
				slog.String(diag.AttrReasonCode, string(diag.ReasonQuotaExceeded)),
				slog.String("reason", why))
			_ = conn.CloseWith(transport.CloseStrikeLimit, why)
			continue
		case full:
			// Accept and close with Busy rather than refusing to accept:
			// the peer learns why (DESIGN.md §8.4).
			e.log.Warn("refused a connection: too many sessions",
				slog.String("endpoint", shortEndpoint(conn.Remote())),
				slog.String(diag.AttrReasonCode, string(diag.ReasonQuotaExceeded)),
				slog.Int("sessions", e.opts.MaxPeerSessions))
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

	// Per-session strike accounting starts at zero; the endpoint's across-session
	// total does not (DESIGN.md §8.4).
	e.strikes.beginSession(remote)

	s := &session{
		e:        e,
		peer:     p,
		conn:     conn,
		ctrl:     ctrl,
		maxFrame: e.opts.MaxFrame,
		outbox:   make(chan wire.Frame, 64),
		kick:     make(chan struct{}, 1),
		pushKick: make(chan struct{}, 1),
		inbound:  make(chan opBatch, 1),
		ackDue:   make(chan struct{}, 1),
		inflight: newInflightGate(e.opts.MaxInflightOps),
		progress: e.now(),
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
