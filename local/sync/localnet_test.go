package sync_test

import (
	"context"
	"log/slog"
	"testing"
	"time"

	sync "github.com/FelineStateMachine/allons/local/sync"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/localtest"
)

// Two of these tests run against `localtest`'s simulator rather than the stub
// transport the rest of this package uses, because they need faults the stub does
// not model: latency, loss, a partition that heals, and a link that corrupts
// bytes in flight (DESIGN.md §13.2).
//
// The simulator's scheduler is driven from a pump goroutine rather than from the
// test body. That gives up the determinism its documentation promises — the
// engine's own timers run on the real clock and are not part of the simulated
// event order — and it is the honest trade for driving a *live* engine with it:
// the alternative is a scheduler that only advances while the test is not
// waiting for anything, which is exactly when a session needs it to advance.
// So these two assert convergence and ejection, which are outcomes, and never a
// trace or a count, which would be the thing the pump makes unreliable.

// simPair builds two replicas of one workspace on a simulated network, and starts
// the scheduler.
func simPair(t *testing.T, tune func(*sync.Options)) (*node, *node, *localtest.Net) {
	t.Helper()

	template, id := newWorkspaceTemplate(t)
	net := localtest.NewNet(localtest.SeedFromEnv())

	build := func(name string) *node {
		r := newReplica(t, template, id)
		tr := net.Endpoint()
		net.Name(tr.EndpointID(), name)
		logs := &recorder{}
		opts := sync.Options{
			Log:                 r.log,
			Transport:           tr,
			SigningKey:          r.key,
			Logger:              slog.New(logs),
			AntiEntropyInterval: 20 * time.Millisecond,
			HandshakeTimeout:    10 * time.Second,
			DialBackoff:         5 * time.Millisecond,
			MaxDialBackoff:      50 * time.Millisecond,
			RejectBackoff:       5 * time.Millisecond,
			MaxRejectBackoff:    50 * time.Millisecond,
			AckInterval:         20 * time.Millisecond,
		}
		if tune != nil {
			tune(&opts)
		}
		e, err := sync.New(opts)
		if err != nil {
			t.Fatalf("new engine: %v", err)
		}
		return &node{replica: r, engine: e, logs: logs, sim: tr}
	}

	a, b := build("alice"), build("bob")

	// The pump. Virtual time advances only while the scheduler runs
	// (DESIGN.md §13.1), and a live session needs it to advance while nobody is
	// looking, so something has to turn the handle.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			net.Run(2 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	a.start(t)
	b.start(t)
	if err := a.engine.AddPeerAddr(context.Background(), net.Addr(b.sim.EndpointID())); err != nil {
		t.Fatalf("add peer: %v", err)
	}
	return a, b, net
}

// The fault matrix over a live engine: latency, one-in-twenty loss, and a
// partition in the middle of a transfer that heals afterwards.
//
// The claim being checked is DESIGN.md §8.3's — anti-entropy is the correctness
// backstop, and everything else is an optimisation — so what the faults are for is
// to take the optimisations away. Pushes are lost, datagrams are dropped, and the
// timer is left to converge the system on its own.
func TestSessionsConvergeThroughLatencyLossAndAPartition(t *testing.T) {
	t.Parallel()
	a, b, net := simPair(t, nil)
	alice, bob := a.sim.EndpointID(), b.sim.EndpointID()

	net.SetLatency(alice, bob, 5*time.Millisecond, 25*time.Millisecond)
	net.SetDropRate(alice, bob, 0.05)
	net.SetDatagramDropRate(0.5)

	for i := int64(1); i <= 10; i++ {
		a.emit(i)
		b.emit(i * 1000)
	}
	a.engine.Committed(context.Background())
	b.engine.Committed(context.Background())

	// A partition in the middle of the transfer, long enough that whatever was in
	// flight is gone rather than merely late.
	net.Partition(alice, bob)
	for i := int64(11); i <= 20; i++ {
		a.emit(i)
	}
	time.Sleep(100 * time.Millisecond)
	net.Heal(alice, bob)

	requireConverged(t, 60*time.Second, a.replica, b.replica)
}

// A link that starts corrupting bytes mid-session ejects the peer on the strike
// limit (DESIGN.md §8.4).
//
// Worth saying plainly what this does and does not model. A real transport
// authenticates every frame, so corruption never reaches this layer as a
// malformed frame — it is dropped and retransmitted below us. What arrives here
// looking like garbage is therefore a peer *generating* garbage, and the
// simulator's corrupting link is the only way to produce one without hand-writing
// the frames (which TestTheStrikeLimitEjectsAndQuarantinesTheEndpoint does
// instead, precisely so that both routes are covered).
//
// Corruption starts after the session is established, not before, and the
// distinction is the interesting one: strikes are *per session* (§8.4), so a
// handshake that fails on its first bad frame can never accumulate three. What
// this drives is the case the limit was written for — a peer that was fine and
// then started sending nonsense.
func TestACorruptingLinkEjectsThePeer(t *testing.T) {
	t.Parallel()
	a, b, net := simPair(t, func(o *sync.Options) {
		// Long enough that the quarantine is still in force when it is asserted,
		// and long enough that no reconnection muddies the count.
		o.StrikeQuarantine = time.Hour
	})
	alice, bob := a.sim.EndpointID(), b.sim.EndpointID()

	a.emit(1)
	a.engine.Committed(context.Background())
	requireConverged(t, 60*time.Second, a.replica, b.replica)

	// Corrupt applies to both directions, so each side is about to see the other
	// as the one sending nonsense. That is realistic — a mangling path has no
	// preferred victim — and either side reaching the limit proves the same thing.
	net.Corrupt(alice, bob, localtest.CorruptBitflip)
	for i := int64(2); i <= 50; i++ {
		a.emit(i)
	}
	a.engine.Committed(context.Background())

	// Either side may be the one that reaches the limit first, and whichever does
	// stops dialing the other — so asserting on one side alone would be asserting
	// on a coin flip. What matters is that a link mangling every frame ends the
	// relationship rather than retrying forever.
	ejected := func(n *node, counterpart transport.EndpointID) bool {
		for _, p := range n.engine.Peers() {
			if p.Endpoint == counterpart &&
				p.Strikes >= sync.DefaultStrikeLimit && !p.QuarantinedUntil.IsZero() {
				return true
			}
		}
		return false
	}
	eventually(t, 60*time.Second, "a corrupting peer to be ejected and quarantined", func() bool {
		return ejected(b, alice) || ejected(a, bob)
	})

	// How much of the log got through is deliberately *not* asserted, and the
	// reason is worth recording because an earlier version of this test asserted
	// it and was wrong. A bitflip spoils one envelope and the rest of its batch is
	// perfectly good (§8.4: one bad operation costs that operation, not the
	// batch); a bitflip in a field tag can turn a field into one this build does
	// not know, which §10.1 requires be *skipped* so that additive protocol
	// changes work at all. Both are correct, and between them a whole batch can
	// legitimately survive a mangling link. What must not survive it is the
	// session.
}
