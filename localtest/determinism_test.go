package localtest

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// Determinism is the product.
//
// "Deterministic scheduler" is the kind of claim that is true on the day it is
// written and quietly false a month later, when someone ranges a map to pick a
// peer or reads a wall clock to break a tie. So it is asserted rather than
// stated: the same seed must produce a byte-identical trace, and two seeds must
// not. Without the second half the first is satisfied by a simulator that does
// nothing.

// determinismScenario exercises every source of randomness the simulator has —
// latency jitter, loss, duplication, reorder, corruption — across three
// endpoints and both stream directions, and returns the net for its trace.
func determinismScenario(t *testing.T, seed uint64) *Net {
	t.Helper()
	ctx := context.Background()

	n := NewNet(seed)
	a, b, c := n.Endpoint(), n.Endpoint(), n.Endpoint()
	n.Name(a.EndpointID(), "alice")
	n.Name(b.EndpointID(), "bob")
	n.Name(c.EndpointID(), "carol")

	n.SetLatency(a.EndpointID(), b.EndpointID(), 5*time.Millisecond, 80*time.Millisecond)
	n.SetDropRate(a.EndpointID(), b.EndpointID(), 0.2)
	n.SetDuplicateRate(a.EndpointID(), b.EndpointID(), 0.15)
	n.SetReorderWindow(a.EndpointID(), b.EndpointID(), 25*time.Millisecond)
	n.SetLatency(b.EndpointID(), c.EndpointID(), 1*time.Millisecond, 200*time.Millisecond)
	n.Corrupt(b.EndpointID(), c.EndpointID(), CorruptBitflip)

	ab, err := a.Dial(ctx, n.Addr(b.EndpointID()))
	if err != nil {
		t.Fatalf("dial a→b: %v", err)
	}
	if _, err := b.Accept(ctx); err != nil {
		t.Fatalf("accept at b: %v", err)
	}
	bc, err := b.Dial(ctx, n.Addr(c.EndpointID()))
	if err != nil {
		t.Fatalf("dial b→c: %v", err)
	}
	if _, err := c.Accept(ctx); err != nil {
		t.Fatalf("accept at c: %v", err)
	}

	for i := range 20 {
		sendUni(t, ab, fmt.Appendf(nil, "ops-%d", i))
		sendUni(t, bc, fmt.Appendf(nil, "relay-%d", i))
		if err := ab.SendDatagram([]byte{byte(i)}); err != nil {
			t.Fatalf("datagram: %v", err)
		}
		n.Run(20 * time.Millisecond)
	}

	n.Partition(a.EndpointID(), b.EndpointID())
	for i := range 5 {
		sendUni(t, ab, fmt.Appendf(nil, "stranded-%d", i))
	}
	n.Run(2 * second)

	n.Heal(a.EndpointID(), b.EndpointID())
	n.RunUntilQuiescent(2 * minute)
	return n
}

func TestSameSeedProducesIdenticalTrace(t *testing.T) {
	t.Parallel()

	const seed = 8813472
	first := strings.Join(determinismScenario(t, seed).TraceLines(), "\n")
	second := strings.Join(determinismScenario(t, seed).TraceLines(), "\n")

	if first != second {
		t.Fatalf("seed %d produced two different traces\n%s", seed, firstDifference(first, second))
	}
	if len(first) == 0 {
		t.Fatal("the scenario recorded nothing, so this asserts nothing")
	}
}

func TestDifferentSeedsDiverge(t *testing.T) {
	t.Parallel()

	a := strings.Join(determinismScenario(t, 1).TraceLines(), "\n")
	b := strings.Join(determinismScenario(t, 2).TraceLines(), "\n")
	if a == b {
		t.Fatal("two seeds produced the same trace; the RNG is not reaching the scheduler")
	}
}

// TestVirtualClockIsTheOnlyClock pins the property that makes the above
// reproducible at all: virtual time advances only inside the scheduler, and by
// exactly what it was asked for.
func TestVirtualClockIsTheOnlyClock(t *testing.T) {
	t.Parallel()

	n := NewNet(1)
	if got := n.Elapsed(); got != 0 {
		t.Fatalf("a fresh net is at t=%s, want t=0", got)
	}
	n.Run(90 * minute)
	if got := n.Elapsed(); got != 90*minute {
		t.Fatalf("Run(90m) left the clock at %s", got)
	}
	if got := n.Now().Sub(simEpoch); got != 90*minute {
		t.Fatalf("Now() reports %s past the epoch, want 90m", got)
	}
}

// TestMutatorsQueueNothing is DESIGN.md §13.1's scheduler rule, asserted
// directly: a mutator changes link state on return and schedules no work. If
// Heal queued a reconnect event, this is the test that would notice — and every
// test in the suite would otherwise become a guess about how much to drain.
func TestMutatorsQueueNothing(t *testing.T) {
	t.Parallel()

	p := newPair(t, 5)
	p.net.RunUntilQuiescent(minute)

	mutators := []struct {
		name string
		fn   func()
	}{
		{"Partition", func() { p.net.Partition(p.idA(), p.idB()) }},
		{"PartitionOneWay", func() { p.net.PartitionOneWay(p.idA(), p.idB()) }},
		{"Heal", func() { p.net.Heal(p.idA(), p.idB()) }},
		{"SetLatency", func() { p.net.SetLatency(p.idA(), p.idB(), 1*second, 2*second) }},
		{"SetDropRate", func() { p.net.SetDropRate(p.idA(), p.idB(), 0.5) }},
		{"SetDuplicateRate", func() { p.net.SetDuplicateRate(p.idA(), p.idB(), 0.5) }},
		{"SetReorderWindow", func() { p.net.SetReorderWindow(p.idA(), p.idB(), second) }},
		{"SetBandwidth", func() { p.net.SetBandwidth(p.idA(), p.idB(), 1024) }},
		{"SetDatagramDropRate", func() { p.net.SetDatagramDropRate(1) }},
		{"SetPath", func() { p.net.SetPath(p.idA(), p.idB(), transport.PathRelay) }},
		{"SetMTU", func() { p.net.SetMTU(512) }},
		{"Corrupt", func() { p.net.Corrupt(p.idA(), p.idB(), CorruptBitflip) }},
		{"SetSkew", func() { p.net.SetSkew(p.idA(), time.Hour) }},
	}
	for _, m := range mutators {
		before := p.net.Pending()
		beforeClock := p.net.Elapsed()
		m.fn()
		if after := p.net.Pending(); after != before {
			t.Errorf("%s queued %d event(s); mutators change state and queue nothing",
				m.name, after-before)
		}
		if after := p.net.Elapsed(); after != beforeClock {
			t.Errorf("%s advanced the clock to %s; only the scheduler may", m.name, after)
		}
	}
}

// firstDifference reports where two traces stop agreeing, because "traces
// differ" would be the same unhelpful sentence DESIGN.md §13.1 exists to
// prevent.
func firstDifference(a, b string) string {
	la, lb := strings.Split(a, "\n"), strings.Split(b, "\n")
	for i := range max(len(la), len(lb)) {
		x, y := "", ""
		if i < len(la) {
			x = la[i]
		}
		if i < len(lb) {
			y = lb[i]
		}
		if x != y {
			return fmt.Sprintf("first difference at line %d:\n  run 1: %s\n  run 2: %s", i+1, x, y)
		}
	}
	return "traces are equal line by line but differ as strings"
}
