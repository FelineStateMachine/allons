package sync_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	stdsync "sync"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	sync "github.com/FelineStateMachine/allons/local/sync"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// The limits of DESIGN.md §8.4 and §16.1, driven rather than asserted.
//
// Every test here makes the limit actually fire. That is deliberate and it is
// the difference between a test and a restatement: a test comparing a constant
// to itself passes on a build where the limit is never consulted, which is
// precisely the bug worth catching. So each one arranges the condition — too
// many sessions, a peer sending garbage, an apply slower than the wire — and
// asserts what the protocol does about it.

// ── the two ops-per-batch limits (docs/gate-a.md §7) ────────────────────────

// The receiver's transaction is bounded by MaxApplyBatch and the sender's frame
// by the frozen wire cap, and they are different numbers.
//
// Why this matters beyond tidiness: a transaction holds the single writer for its
// whole life (DESIGN.md §6), so its size is the ceiling on how long a local
// commit can be made to wait behind a peer's backlog (§19.1). gate-a §4.1
// measured 64 operations at 15 ms against 256 at 70 ms. The frame cannot change —
// 256 is frozen vocabulary — so the two had to stop being one constant before
// either could move.
//
// The other end of this is TestWriteOpsSplitsByBothCountAndBytes's "the wire cap
// is not the apply batch": there, two hundred operations go out in one frame.
// Here, the same two hundred arrive and are applied in chunks no larger than the
// apply batch.
func TestTheApplyTransactionIsSmallerThanTheWireFrame(t *testing.T) {
	t.Parallel()
	const ops = 200

	a, b := newPair(t, nil)

	var mu stdsync.Mutex
	var sizes []int
	b.log.beforeApply = func(envs []oplog.Envelope) {
		mu.Lock()
		sizes = append(sizes, len(envs))
		mu.Unlock()
	}

	for i := int64(1); i <= ops; i++ {
		a.emit(i)
	}
	connect(t, a, b)
	requireConverged(t, 20*time.Second, a.replica, b.replica)

	mu.Lock()
	defer mu.Unlock()

	total, largest := 0, 0
	for _, n := range sizes {
		total += n
		largest = max(largest, n)
	}
	if largest > sync.DefaultMaxApplyBatch {
		t.Errorf("a transaction covered %d operations, over the apply batch of %d",
			largest, sync.DefaultMaxApplyBatch)
	}
	if largest != sync.DefaultMaxApplyBatch {
		t.Errorf("the largest transaction was %d operations, so the apply batch never "+
			"engaged and this test proves nothing", largest)
	}
	if total < ops {
		t.Errorf("%d operations reached the store, want at least %d — chunking must not lose any",
			total, ops)
	}
}

// ── backpressure (DESIGN.md §8.4) ───────────────────────────────────────────

// "When full, we stop reading the stream."
//
// The alternative — read everything the peer sends and queue it — is what this
// test rules out, and it is not a hypothetical: it is what any implementation
// does by default, and its failure mode is a process killed by the allocator
// after a peer that has been offline for a month reconnects. So the assertion is
// that the number of operations held between the wire and the disk stops at the
// ceiling while the sender still has hundreds to send.
func TestBackpressureStopsReadingRatherThanBuffering(t *testing.T) {
	t.Parallel()
	const (
		ops     = 300
		ceiling = 32
	)

	a, b := newPair(t, func(o *sync.Options) {
		o.MaxInflightOps = ceiling
		// Small frames, so the ceiling is reached by accumulating frames rather
		// than by the single-batch exception that stops an oversized frame from
		// deadlocking.
		o.MaxOpsPerFrame = 8
	})

	release := make(chan struct{})
	var once stdsync.Once
	b.log.beforeApply = func([]oplog.Envelope) { <-release }

	for i := int64(1); i <= ops; i++ {
		a.emit(i)
	}
	connect(t, a, b)

	// While the applier is blocked, the reader must fill the queue and stop.
	eventually(t, 5*time.Second, "the inbound queue to reach its ceiling", func() bool {
		for _, p := range b.engine.Peers() {
			if p.InflightPeak >= ceiling {
				return true
			}
		}
		return false
	})

	// And having reached it, must not exceed it. Sampling over a window rather
	// than once, because the failure this guards against is a reader that keeps
	// going: it would show up as a peak that climbs towards 300.
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		for _, p := range b.engine.Peers() {
			if p.InflightPeak > ceiling {
				t.Fatalf("the session read %d operations ahead of a ceiling of %d, "+
					"so the peer's backlog is accumulating in this process",
					p.InflightPeak, ceiling)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Backpressure delays; it must not lose. Everything arrives once the disk
	// catches up.
	once.Do(func() { close(release) })
	requireConverged(t, 20*time.Second, a.replica, b.replica)
}

// DESIGN.md §16.1's PeerBytesPerHour, and §16.1a's rule about what it is allowed
// to mean: it delays an operation and never rejects one. That is what makes it
// safe as *local* configuration — two replicas with different throttles still
// converge, where two with different rejection thresholds would silently
// diverge.
func TestIngestThrottleDelaysWithoutRejecting(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, func(o *sync.Options) {
		// Five kilobytes a second with a millisecond of burst: enough to make a
		// handful of operations wait a visible fraction of a second, little
		// enough that the test does not.
		o.PeerBytesPerHour = 5000 * 3600
		o.ThrottleBurst = time.Millisecond
	})

	for i := int64(1); i <= 20; i++ {
		a.emit(i)
	}
	connect(t, a, b)

	// Delayed, and then complete. The order of these two assertions is the
	// claim: if convergence needed the throttle not to fire, the limit would be
	// rejecting rather than delaying.
	eventually(t, 10*time.Second, "the throttle to delay the peer's ingest", func() bool {
		for _, p := range b.engine.Peers() {
			if p.Throttled > 0 {
				return true
			}
		}
		return false
	})
	requireConverged(t, 20*time.Second, a.replica, b.replica)
}

// ACK is rate-limited to "at most every 2 s or every 64 ops" (DESIGN.md §8.3),
// and rate-limited is not the same as dropped: `peer_acks` is both "fully
// synchronized" in the UI (§14.1) and the compaction floor (§12.2), so an
// acknowledgement that never arrives is a floor that never advances.
func TestAcknowledgementIsCoalescedNotDropped(t *testing.T) {
	t.Parallel()
	const ops = 40

	t.Run("coalesced by time", func(t *testing.T) {
		t.Parallel()
		a, b := newPair(t, func(o *sync.Options) {
			o.AckInterval = 200 * time.Millisecond
			o.AckEveryOps = 1000 // out of reach, so only the interval applies
		})
		connect(t, a, b)

		// Forty separate commits, each its own batch on the wire, so an
		// unthrottled receiver would send forty acknowledgements.
		for i := int64(1); i <= ops; i++ {
			a.emit(i)
			a.engine.Committed(context.Background())
			time.Sleep(5 * time.Millisecond)
		}
		requireConverged(t, 10*time.Second, a.replica, b.replica)
		eventually(t, 10*time.Second, "the acknowledgement to reach alpha", func() bool {
			return a.log.ackedSeq(t, b.id, a.id) == ops
		})

		// The window was about 200 ms of commits at a 200 ms interval, so a
		// handful of acknowledgements is right and forty is the bug.
		if n := a.log.acks.Load(); n >= ops/2 {
			t.Errorf("alpha received %d acknowledgements for %d commits; "+
				"the interval is not coalescing them", n, ops)
		}
	})

	t.Run("sent early by operation count", func(t *testing.T) {
		t.Parallel()
		a, b := newPair(t, func(o *sync.Options) {
			// An interval long enough that nothing would arrive within the test
			// on time alone: what gets the acknowledgement out is the op count.
			o.AckInterval = time.Hour
			o.AckEveryOps = 4
		})
		for i := int64(1); i <= ops; i++ {
			a.emit(i)
		}
		connect(t, a, b)

		eventually(t, 10*time.Second, "an acknowledgement triggered by operation count", func() bool {
			return a.log.ackedSeq(t, b.id, a.id) >= ops
		})
	})
}

// ── sessions and streams (DESIGN.md §8.4) ───────────────────────────────────

// "Global: MaxPeerSessions (default 32); beyond that, accept-and-close with
// Busy."
//
// Accept-and-close, not refuse-to-accept, and that is the part worth testing: a
// dropped connection is indistinguishable from a network failure, and the peer
// would keep dialing at the network backoff forever. Being told means it can
// wait and means a user can be shown a reason.
func TestABusyEngineTellsAnExtraPeerWhy(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, func(o *sync.Options) { o.MaxPeerSessions = 1 })
	connect(t, a, b)
	requireConverged := func() {
		eventually(t, 5*time.Second, "the first session to be established", func() bool {
			for _, p := range b.engine.Peers() {
				if p.State == sync.PeerLive || p.State == sync.PeerCatchingUp {
					return true
				}
			}
			return false
		})
	}
	a.emit(1)
	a.engine.Committed(context.Background())
	requireConverged()

	// A second peer arrives while the only session slot is taken.
	third := b.tr.net.endpoint("charlie")
	conn, err := third.Dial(context.Background(), transport.Addr{Endpoint: b.tr.EndpointID()})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	code, closed := conn.(*memConn).closedWith(5 * time.Second)
	if !closed {
		t.Fatal("a connection past MaxPeerSessions was neither served nor closed")
	}
	if code != transport.CloseBusy {
		t.Errorf("close code = %d, want CloseBusy so the peer knows to wait", code)
	}
	if found, named := b.logs.warned("quota_exceeded"); !found || !named {
		t.Errorf("refusing a connection must be logged with a reason code and the offender "+
			"(found=%v identified=%v)", found, named)
	}
}

// "Per-peer: max 1 control + 2 op … concurrent stream. Excess ⇒ stream reset."
//
// Driven by a hand-written peer, because an engine cannot be made to do this: it
// opens one stream per batch run and closes it when the run ends. Serving the
// excess would be worse than refusing — every concurrent stream is another batch
// competing for the store's one writer, so a peer that opened fifty would turn
// its own catch-up into contention.
func TestExcessOperationStreamsAreReset(t *testing.T) {
	t.Parallel()
	const allowed = 2

	_, b := newPair(t, func(o *sync.Options) { o.MaxOpStreams = allowed })
	b.start(t)

	peer := dialRaw(t, b.tr.net.endpoint("hostile"), b, "hostile")
	peer.handshake()

	// Each stream stays open: the batch says More, so the engine keeps reading
	// and the stream keeps counting. The envelope is deliberately garbage — this
	// test is about stream accounting, and a garbage envelope costs its sender a
	// strike and nothing else (which is why the strike limit is raised out of the
	// way below).
	var open []io.WriteCloser
	for range allowed {
		open = append(open, peer.opStream([]byte("not an envelope")))
	}
	t.Cleanup(func() {
		for _, w := range open {
			_ = w.Close()
		}
	})

	// One more than the ceiling. The engine resets it rather than queueing it.
	excess := peer.opStream([]byte("not an envelope"))
	t.Cleanup(func() { _ = excess.Close() })

	eventually(t, 5*time.Second, "the excess stream to be reset", func() bool {
		_, err := excess.Write([]byte{0})
		return err != nil
	})
	if found, named := b.logs.warned("quota_exceeded"); !found || !named {
		t.Errorf("resetting a stream past the ceiling must be logged with a reason code "+
			"and the peer (found=%v identified=%v)", found, named)
	}
}

// DESIGN.md §16.1's SessionTimeout: "30m without progress".
//
// The two halves are equally important and only one is obvious. A session
// carrying traffic must never be killed by its own timeout — this test runs one
// for several times the timeout first — and a session whose peer has gone silent
// must not be held open, because it costs a slot out of MaxPeerSessions and makes
// Peers() report a device as reachable when it is not, which is exactly the
// collapse of two distinct states DESIGN.md §14.1 forbids.
func TestASilentPeerTimesOutAndAnActiveOneDoesNot(t *testing.T) {
	t.Parallel()
	const timeout = 150 * time.Millisecond

	a, b := newPair(t, func(o *sync.Options) { o.SessionTimeout = timeout })
	connect(t, a, b)
	a.emit(1)
	a.engine.Committed(context.Background())
	requireConverged(t, 5*time.Second, a.replica, b.replica)

	// Several timeouts' worth of ordinary traffic: anti-entropy alone is enough
	// to keep the session alive, and if it were not, every idle workspace would
	// disconnect every thirty minutes.
	time.Sleep(4 * timeout)
	live := false
	for _, p := range b.engine.Peers() {
		live = live || p.State == sync.PeerLive
	}
	if !live {
		t.Fatal("a session carrying anti-entropy traffic was timed out")
	}

	// Now the path goes quiet without breaking: writes succeed and arrive
	// nowhere, which is what a dead route looks like from inside.
	b.tr.net.mute.Store(true)
	eventually(t, 5*time.Second, "the silent session to be closed", func() bool {
		for _, p := range b.engine.Peers() {
			if p.State == sync.PeerLive || p.State == sync.PeerCatchingUp {
				return false
			}
		}
		return true
	})
}

// ── strikes (DESIGN.md §8.4) ────────────────────────────────────────────────

// malformedFrame is a frame with an honest length prefix and a body that cannot
// decode: field 1 with wire type 0, where the frame's oneof requires a
// length-delimited body.
//
// The length prefix is honest on purpose. That is what leaves the reader aligned
// on the next frame, so a session can accumulate three strikes rather than being
// torn down by the first — which is what makes DESIGN.md §8.4's per-session limit
// a limit on a session at all.
func malformedFrame() []byte {
	body := []byte{0x08, 0x01}
	out := make([]byte, 4+len(body))
	binary.BigEndian.PutUint32(out[:4], uint32(len(body)))
	copy(out[4:], body)
	return out
}

// "3 strikes ⇒ close + 15 min quarantine of that EndpointId."
func TestTheStrikeLimitEjectsAndQuarantinesTheEndpoint(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, func(o *sync.Options) {
		o.StrikeQuarantine = time.Hour // long enough to still be in force below
	})
	b.start(t)

	hostile := b.tr.net.endpoint("hostile")
	conn, err := hostile.Dial(context.Background(), transport.Addr{Endpoint: b.tr.EndpointID()})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	ctrl, err := conn.OpenBi(context.Background())
	if err != nil {
		t.Fatalf("open control stream: %v", err)
	}
	for range sync.DefaultStrikeLimit {
		if _, err := ctrl.Write(malformedFrame()); err != nil {
			break
		}
	}

	code, closed := conn.(*memConn).closedWith(5 * time.Second)
	if !closed {
		t.Fatal("a peer sending malformed frames was never closed on")
	}
	if code != transport.CloseStrikeLimit {
		t.Errorf("close code = %d, want CloseStrikeLimit", code)
	}
	if found, _ := b.logs.warned("malformed_frame"); !found {
		t.Error("a strike must be logged at WARN with its reason code")
	}

	eventually(t, 5*time.Second, "the endpoint to be quarantined", func() bool {
		for _, p := range b.engine.Peers() {
			if p.Endpoint == hostile.EndpointID() {
				return p.Strikes >= sync.DefaultStrikeLimit && !p.QuarantinedUntil.IsZero()
			}
		}
		return false
	})

	// The quarantine is enforced on the way in, not merely recorded: dialing
	// again is refused with a reason rather than served.
	again, err := hostile.Dial(context.Background(), transport.Addr{Endpoint: b.tr.EndpointID()})
	if err != nil {
		t.Fatalf("second dial: %v", err)
	}
	code, closed = again.(*memConn).closedWith(5 * time.Second)
	if !closed || code != transport.CloseStrikeLimit {
		t.Errorf("a quarantined endpoint was admitted (closed=%v code=%d)", closed, code)
	}
}

// "10 strikes across sessions ⇒ persistent block requiring user action."
//
// The second limit exists because the first one resets. A peer that earns three
// strikes, waits out its quarantine and comes back for three more is not having
// bad luck, and without a cumulative count the reconnection loop *is* the abuse —
// forever, at whatever rate the quarantine allows.
func TestRepeatedStrikesBlockAnEndpointUntilAUserClearsIt(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, func(o *sync.Options) {
		// A quarantine short enough that the hostile peer can come back, which is
		// the whole scenario: the block must not depend on the quarantine being
		// long.
		o.StrikeQuarantine = 10 * time.Millisecond
	})
	b.start(t)

	hostile := b.tr.net.endpoint("hostile")
	addr := transport.Addr{Endpoint: b.tr.EndpointID()}

	// Enough sessions to pass the cumulative limit, each one earning the
	// per-session maximum.
	rounds := sync.DefaultPersistentStrikeLimit/sync.DefaultStrikeLimit + 1
	for range rounds {
		conn, err := hostile.Dial(context.Background(), addr)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		ctrl, err := conn.OpenBi(context.Background())
		if err != nil {
			t.Fatalf("open control stream: %v", err)
		}
		for range sync.DefaultStrikeLimit {
			if _, err := ctrl.Write(malformedFrame()); err != nil {
				break
			}
		}
		if _, closed := conn.(*memConn).closedWith(5 * time.Second); !closed {
			t.Fatal("a session that reached the strike limit was not closed")
		}
		// Out of quarantine before the next round, so the block below is the
		// cumulative count doing the work.
		time.Sleep(20 * time.Millisecond)
	}

	eventually(t, 5*time.Second, "the endpoint to be blocked", func() bool {
		for _, p := range b.engine.Peers() {
			if p.Endpoint == hostile.EndpointID() {
				return p.Blocked
			}
		}
		return false
	})

	// A block does not expire — that is what separates it from a quarantine — so
	// clearing it has to be something a user does.
	b.engine.Unblock(hostile.EndpointID())
	for _, p := range b.engine.Peers() {
		if p.Endpoint == hostile.EndpointID() {
			if p.Blocked {
				t.Error("Unblock left the endpoint blocked")
			}
			if p.Strikes != 0 {
				t.Errorf("Unblock left %d strikes, so the peer is one violation from "+
					"being blocked again", p.Strikes)
			}
		}
	}
}

// A hello on an established session is a frame the state machine has no place
// for, and renegotiation is the cheapest way to make a peer redo the expensive
// part of a session — so it is a strike rather than a shrug.
//
// The frame is a *valid* hello, which is the point: a decoder-level check would
// pass it, and only the state machine can know it does not belong. The strike
// limit is one here, so a single violation is enough to show what the limit does
// with it.
func TestASecondHelloOnALiveSessionIsAStrike(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, func(o *sync.Options) { o.StrikeLimit = 1 })
	b.start(t)

	peer := dialRaw(t, b.tr.net.endpoint("confused"), b, "confused")
	peer.handshake()

	hello, _ := peer.hello()
	peer.write(wire.Of(hello))

	code, closed := peer.closedWith(5 * time.Second)
	if !closed {
		t.Fatal("a second hello on a live session was accepted in silence")
	}
	if code != transport.CloseStrikeLimit {
		t.Errorf("close code = %d, want CloseStrikeLimit", code)
	}
	if found, named := b.logs.warned("malformed_frame"); !found || !named {
		t.Errorf("the strike must name the peer and its reason code "+
			"(found=%v identified=%v)", found, named)
	}
}

// A handshake nobody can verify is refused with a reason and a strike, not left
// to time out. §8.3's whole argument for HELLO_ACK carrying a code is that the UI
// must be able to say *why*, and a peer that is told nothing retries forever.
func TestAnUnverifiableHelloIsRefusedWithAReason(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, nil)
	b.start(t)

	peer := dialRaw(t, b.tr.net.endpoint("liar"), b, "liar")
	hello, _ := peer.hello()
	// A binding this peer never signed: the shape a replay or a man in the middle
	// produces, since it can copy a binding but not a signature over its own.
	hello.ChannelBinding = bytes.Repeat([]byte{0xab}, 32)
	peer.write(wire.Of(hello))

	ack, ok := read[*wire.HelloAck](peer)
	if !ok {
		t.Fatal("the engine closed without saying why")
	}
	if ack.Accepted {
		t.Fatal("a hello whose proof covers nothing was accepted")
	}
	if ack.Code != transport.CloseBadProof {
		t.Errorf("code = %d, want CloseBadProof", ack.Code)
	}
	if ack.Reason == "" {
		t.Error("a refusal with no reason leaves the UI showing a timeout")
	}
	// The refusal reaches the wire before the strike reaches the log — the peer is
	// told first, deliberately — so this is a poll rather than a read.
	eventually(t, 5*time.Second, "the strike to be logged", func() bool {
		found, _ := b.logs.warned("bad_signature")
		return found
	})
}

// The other half of the same guarantee: a compliant peer completes the handshake,
// and the engine's own session proof verifies against the transcript the peer
// derived independently.
//
// rawPeer.handshake asserts that, which makes this test the check that the nonce
// work of §8.1 did not close the replay hole by breaking the honest path — the
// failure mode of every hardening change.
func TestACompliantPeerCompletesTheNoncedHandshake(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, nil)
	b.start(t)

	peer := dialRaw(t, b.tr.net.endpoint("honest"), b, "honest")
	peer.handshake()

	eventually(t, 5*time.Second, "the engine to report the session", func() bool {
		for _, p := range b.engine.Peers() {
			if p.State == sync.PeerLive || p.State == sync.PeerCatchingUp {
				return true
			}
		}
		return false
	})
}

// A peer that completes HELLO and then forges the session proof is refused.
//
// This is the replayer's exact position, and it is the one case the rest of the
// suite leaves open. `TestAReplayedHandshakeIsRefused` proves the *primitive* is
// sound — a proof over one nonce does not verify against another — and
// rawpeer.handshake proves the honest path works. Neither exercises the engine's
// own verification of the peer's `HelloAck.SessionProof`, so deleting that check
// would leave the whole suite green while restoring the hole §8.1's nonce exists
// to close.
//
// The HELLO here is entirely legitimate and its proof verifies. Everything a
// replayer captured off the wire is legitimate too; what it cannot produce is a
// signature over a transcript containing a nonce it has never seen.
func TestAForgedSessionProofIsRefused(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, nil)
	b.start(t)

	peer := dialRaw(t, b.tr.net.endpoint("forger"), b, "forger")

	hello, binding := peer.hello()
	peer.write(wire.Of(hello))

	peerHello, ok := read[*wire.Hello](peer)
	if !ok {
		t.Fatal("the engine did not send a hello")
	}

	// The transcript the engine will derive, then a proof over a *different* one.
	// Signing the wrong transcript with the right key is what a replay amounts to:
	// the signature is genuine, the thing it covers is stale.
	stale := rawSessionBinding(peer.localEP, peer.peerEP, binding, [32]byte{0xcd})
	real := rawSessionBinding(peer.localEP, peer.peerEP, binding, [32]byte(peerHello.ChannelBinding))
	if stale == real {
		t.Fatal("the stale and live transcripts are identical, so this test proves nothing")
	}

	peer.write(wire.Of(&wire.HelloAck{
		Accepted:        true,
		ProtocolVersion: wire.Version,
		MaxFrame:        wire.MaxFrame,
		SessionProof:    rawSign(peer.key, wire.DomainSession, stale),
	}))

	// The session must not come up. Whether the engine closes the connection or
	// refuses the session, what must never happen is a peer reaching Live on a
	// proof that covers a nonce it never saw.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, p := range b.engine.Peers() {
			if p.State == sync.PeerLive {
				t.Fatal("a peer reached Live with a session proof over a stale transcript — " +
					"the engine is not verifying HelloAck.SessionProof, and a recorded " +
					"handshake can be replayed against this endpoint pair")
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
}
