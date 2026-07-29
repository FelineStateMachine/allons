package sync_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/oplog"
	sync "github.com/FelineStateMachine/allons/local/sync"
)

// The interval every test runs the anti-entropy timer at. Short enough that a
// test asserting "converges without any push" finishes, long enough that the
// rounds are still rounds rather than a busy loop.
const testInterval = 15 * time.Millisecond

type node struct {
	*replica
	tr     *memTransport
	engine *sync.Engine
}

// newPair builds two replicas of one workspace, wired through an in-memory
// network, with the first dialing the second.
func newPair(t *testing.T, tune func(o *sync.Options)) (*node, *node) {
	t.Helper()

	template, id := newWorkspaceTemplate(t)
	net := newMemNet()

	build := func(name string) *node {
		r := newReplica(t, template, id)
		tr := net.endpoint(name)
		opts := sync.Options{
			Log:                 r.log,
			Transport:           tr,
			SigningKey:          r.key,
			Logger:              slog.New(slog.NewTextHandler(io.Discard, nil)),
			AntiEntropyInterval: testInterval,
			HandshakeTimeout:    5 * time.Second,
			DialBackoff:         5 * time.Millisecond,
			MaxDialBackoff:      50 * time.Millisecond,
		}
		if tune != nil {
			tune(&opts)
		}
		e, err := sync.New(opts)
		if err != nil {
			t.Fatalf("new engine: %v", err)
		}
		return &node{replica: r, tr: tr, engine: e}
	}

	a, b := build("alpha"), build("bravo")
	return a, b
}

func (n *node) start(t *testing.T) {
	t.Helper()
	if err := n.engine.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := n.engine.Close(ctx); err != nil {
			t.Errorf("close engine: %v", err)
		}
	})
}

// connect points a at b and starts both.
func connect(t *testing.T, a, b *node) {
	t.Helper()
	a.start(t)
	b.start(t)

	ticket, err := b.tr.Ticket(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.engine.AddPeer(context.Background(), ticket); err != nil {
		t.Fatalf("add peer: %v", err)
	}
}

// eventually polls until cond holds. Convergence is eventual by definition, so
// every assertion about it is a poll with a deadline; what varies between tests
// is only what is allowed to happen in the meantime.
func eventually(t *testing.T, within time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", within, what)
}

// requireConverged asserts that two replicas hold the same materialized state,
// and that the state is not the empty one — a merge that dropped every write
// would converge perfectly on nothing.
func requireConverged(t *testing.T, within time.Duration, a, b *replica) {
	t.Helper()
	eventually(t, within, "the two replicas to converge", func() bool {
		return a.fingerprint() == b.fingerprint()
	})
	if a.fingerprint() == emptyFingerprint(t, a) {
		t.Fatal("the replicas agree on an empty state, which proves nothing")
	}
}

// emptyFingerprint is what a workspace with no operations hashes to.
func emptyFingerprint(t *testing.T, r *replica) [32]byte {
	t.Helper()
	template, id := newWorkspaceTemplate(t)
	return newReplica(t, template, id).fingerprint()
}

// ── convergence ─────────────────────────────────────────────────────────────

func TestTwoEnginesConvergeOnAFreshWorkspace(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, nil)
	connect(t, a, b)

	for i := int64(1); i <= 3; i++ {
		a.emit(i)
		b.emit(i * 10)
	}
	a.engine.Committed(context.Background())
	b.engine.Committed(context.Background())

	requireConverged(t, 5*time.Second, a.replica, b.replica)

	// Each side must hold the other's operations, not merely agree about its
	// own: a fingerprint match with both counters at zero would also pass.
	heads := a.heads()
	if h, ok := heads[b.id]; !ok || h.Contiguous != 3 {
		t.Errorf("alpha holds %v of bravo's operations, want 3", heads[b.id].Contiguous)
	}
}

func TestLateJoinerCatchesUpFromZero(t *testing.T) {
	t.Parallel()
	// A deliberately tiny span, so twenty-five operations arrive as five
	// chunked ranges rather than one. The chunking rule is unit-tested; this
	// proves the chunks reassemble into the same state (DESIGN.md §8.3).
	a, b := newPair(t, func(o *sync.Options) { o.MaxWantSpan = 5 })

	// Everything is authored before the second replica has ever connected, so
	// the whole history has to arrive through CatchingUp rather than through a
	// push (DESIGN.md §8.3).
	for i := int64(1); i <= 25; i++ {
		a.emit(i)
	}
	if h := a.heads()[a.id]; h.Contiguous != 25 {
		t.Fatalf("alpha's own head is %d, want 25", h.Contiguous)
	}
	if b.heads()[a.id].Contiguous != 0 {
		t.Fatal("bravo must start knowing nothing about alpha")
	}

	connect(t, a, b)
	requireConverged(t, 5*time.Second, a.replica, b.replica)

	if h := b.heads()[a.id]; h.Contiguous != 25 {
		t.Errorf("bravo caught up to %d of 25", h.Contiguous)
	}
}

// The claim in DESIGN.md §8.3: "if every push is lost and every datagram
// dropped, anti-entropy alone converges the system." This is that claim
// asserted rather than believed — no push path, no datagram service, and the
// only thing left running is the timer.
func TestAntiEntropyConvergesWithEveryPushDropped(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, func(o *sync.Options) { o.DisablePush = true })
	connect(t, a, b)
	a.tr.net.dropDatagrams.Store(true)

	for i := int64(1); i <= 4; i++ {
		a.emit(i)
		b.emit(i * 100)
	}
	// Committed is called and does nothing: with DisablePush the engine has no
	// path from a local commit to the wire at all.
	a.engine.Committed(context.Background())
	b.engine.Committed(context.Background())

	requireConverged(t, 10*time.Second, a.replica, b.replica)
}

// Duplicate delivery is free because op_id is a content hash (DESIGN.md §7.1).
// Forcing round after round of anti-entropy re-delivers operations both sides
// already hold; the fingerprint must not move.
func TestDuplicateDeliveryChangesNothing(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, nil)
	connect(t, a, b)

	a.emit(7)
	b.emit(11)
	a.engine.Committed(context.Background())
	b.engine.Committed(context.Background())
	requireConverged(t, 5*time.Second, a.replica, b.replica)

	settled := a.fingerprint()
	for range 5 {
		if err := a.engine.SyncNow(context.Background()); err != nil {
			t.Fatalf("SyncNow: %v", err)
		}
		if err := b.engine.SyncNow(context.Background()); err != nil {
			t.Fatalf("SyncNow: %v", err)
		}
		a.engine.Committed(context.Background())
		b.engine.Committed(context.Background())
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(3 * testInterval)

	if got := a.fingerprint(); got != settled {
		t.Errorf("alpha's state moved under redelivery: %s != %s",
			local.FingerprintHex(got), local.FingerprintHex(settled))
	}
	if got := b.fingerprint(); got != settled {
		t.Errorf("bravo's state moved under redelivery: %s != %s",
			local.FingerprintHex(got), local.FingerprintHex(settled))
	}
}

// Batches arriving in the wrong order are the normal case for a mesh where two
// peers serve overlapping WANTs. This exercises the apply path the session
// feeds, with the batches reversed.
func TestOutOfOrderOpsBatchesConverge(t *testing.T) {
	t.Parallel()
	template, id := newWorkspaceTemplate(t)
	author := newReplica(t, template, id)
	inOrder := newReplica(t, template, id)
	reversed := newReplica(t, template, id)

	for i := int64(1); i <= 6; i++ {
		author.emit(i)
	}

	ctx := context.Background()
	var batches [][]oplog.Envelope
	for from := uint64(1); from <= 5; from += 2 {
		envs, err := author.log.Range(ctx, author.id, from, from+1, 16)
		if err != nil {
			t.Fatal(err)
		}
		batches = append(batches, envs)
	}

	for _, b := range batches {
		if err := inOrder.log.Apply(ctx, b); err != nil {
			t.Fatal(err)
		}
	}
	for i := len(batches) - 1; i >= 0; i-- {
		if err := reversed.log.Apply(ctx, batches[i]); err != nil {
			t.Fatal(err)
		}
	}

	if inOrder.fingerprint() != reversed.fingerprint() {
		t.Fatalf("delivery order changed the state:\n in order %s\n reversed %s",
			local.FingerprintHex(inOrder.fingerprint()),
			local.FingerprintHex(reversed.fingerprint()))
	}
	if inOrder.fingerprint() != author.fingerprint() {
		t.Error("neither replica reached the author's state")
	}
}

// A hole in a sequence holds contiguous_seq back while max_seq advances, which
// is what lets the UI say "3 of 200 operations behind" rather than just
// "behind" (DESIGN.md §8.3).
func TestGapHoldsContiguousBackWhileMaxAdvances(t *testing.T) {
	t.Parallel()
	template, id := newWorkspaceTemplate(t)
	author := newReplica(t, template, id)
	receiver := newReplica(t, template, id)

	for i := int64(1); i <= 4; i++ {
		author.emit(i)
	}

	ctx := context.Background()
	deliver := func(seq uint64) {
		t.Helper()
		envs, err := author.log.Range(ctx, author.id, seq, seq, 1)
		if err != nil || len(envs) != 1 {
			t.Fatalf("read seq %d: %v", seq, err)
		}
		if err := receiver.log.Apply(ctx, envs); err != nil {
			t.Fatal(err)
		}
	}

	deliver(1)
	deliver(2)
	deliver(4) // the hole is 3

	h := receiver.heads()[author.id]
	if h.Contiguous != 2 {
		t.Errorf("contiguous_seq = %d, want 2 — a gap must not be promised as held", h.Contiguous)
	}
	if h.Max != 4 {
		t.Errorf("max_seq = %d, want 4 — the frontier is what tells the UI how far behind it is", h.Max)
	}
}

// ── ACK means fsynced ───────────────────────────────────────────────────────

// DESIGN.md §8.2: ACK means fsynced, not received. Holding the batch inside
// Apply must hold the ACK with it — an ACK that raced ahead of durability would
// make the compaction floor at v0.5.0 delete operations no peer holds, and
// nothing would notice until the data was gone.
func TestAckOnlyAfterDurability(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, nil)

	release := make(chan struct{})
	b.log.beforeApply = func() { <-release }

	for i := int64(1); i <= 3; i++ {
		a.emit(i)
	}
	connect(t, a, b)
	a.engine.Committed(context.Background())

	// Long enough for several anti-entropy rounds and every push: if an ACK
	// were going to arrive early, it has had every chance.
	time.Sleep(10 * testInterval)
	if got := a.log.ackedSeq(t, b.id, a.id); got != 0 {
		t.Fatalf("bravo acknowledged %d operations while its apply was still blocked", got)
	}

	close(release)
	eventually(t, 5*time.Second, "the acknowledgement to follow durability", func() bool {
		return a.log.ackedSeq(t, b.id, a.id) == 3
	})
	requireConverged(t, 5*time.Second, a.replica, b.replica)
}

// ── control ─────────────────────────────────────────────────────────────────

// Pause has to mean something a user can verify: it closes the sessions rather
// than muting them, so nothing arrives while it is on.
func TestPauseStopsReplicationAndResumeRestartsIt(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, nil)
	connect(t, a, b)

	a.emit(1)
	a.engine.Committed(context.Background())
	requireConverged(t, 5*time.Second, a.replica, b.replica)
	before := b.fingerprint()

	a.engine.Pause()
	eventually(t, 5*time.Second, "the session to close", func() bool {
		for _, p := range b.engine.Peers() {
			if p.State == sync.PeerLive || p.State == sync.PeerCatchingUp {
				return false
			}
		}
		return true
	})

	a.emit(2)
	a.engine.Committed(context.Background())
	if err := a.engine.SyncNow(context.Background()); err != nil {
		t.Fatalf("SyncNow: %v", err)
	}
	time.Sleep(10 * testInterval)
	if b.fingerprint() != before {
		t.Fatal("bravo moved while replication was paused")
	}

	a.engine.Resume()
	requireConverged(t, 5*time.Second, a.replica, b.replica)
}

// A session that ends says why, so the peer shows a reason rather than a
// timeout (DESIGN.md §8.3).
func TestByeClosesCleanly(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, nil)
	connect(t, a, b)

	a.emit(1)
	a.engine.Committed(context.Background())
	requireConverged(t, 5*time.Second, a.replica, b.replica)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.engine.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}

	eventually(t, 5*time.Second, "bravo to see the session end", func() bool {
		peers := b.engine.Peers()
		if len(peers) == 0 {
			return false
		}
		for _, p := range peers {
			if p.State != sync.PeerIdle {
				return false
			}
		}
		return true
	})

	// The peer is remembered, with the identity the handshake established. A
	// device that has gone away is not a device that was never there.
	peers := b.engine.Peers()
	if peers[0].Replica != a.id {
		t.Errorf("bravo forgot which replica it was talking to")
	}
	if peers[0].LastAck.IsZero() {
		t.Error("bravo never recorded an acknowledgement from alpha")
	}
}

func TestPeersAndHeadsReportTheSession(t *testing.T) {
	t.Parallel()
	a, b := newPair(t, nil)
	connect(t, a, b)

	a.emit(1)
	b.emit(2)
	a.engine.Committed(context.Background())
	b.engine.Committed(context.Background())
	requireConverged(t, 5*time.Second, a.replica, b.replica)

	eventually(t, 5*time.Second, "alpha to report bravo as live", func() bool {
		for _, p := range a.engine.Peers() {
			if p.State == sync.PeerLive && p.Replica == b.id && p.Acked[a.id] >= 1 {
				return true
			}
		}
		return false
	})

	heads, err := a.engine.Heads(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if heads[a.id] != 1 || heads[b.id] != 1 {
		t.Errorf("Heads() = %v, want one operation from each replica", heads)
	}
}

// RetirePeer is named by DESIGN.md §3.6 and cannot be implemented before
// replicated membership exists. It must say so rather than silently doing
// nothing, which is the failure mode of a stub that returns nil.
func TestRetirePeerReportsThatMembershipIsNotHereYet(t *testing.T) {
	t.Parallel()
	a, _ := newPair(t, nil)
	err := a.engine.RetirePeer(context.Background(), oplog.ReplicaID{})
	if err == nil {
		t.Fatal("RetirePeer must not pretend to have retired anything")
	}
}
