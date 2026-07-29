package localtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/bits"
	"slices"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// One test per row of DESIGN.md §13.2's fault table, and each one demonstrates
// that the fault actually changes delivery. A fault that is configurable but
// inert is worse than no fault at all: it makes a green suite mean less than it
// did before.

// ── Partition / heal ────────────────────────────────────────────────────────

func TestPartitionStopsDeliveryAndHealResumesIt(t *testing.T) {
	t.Parallel()

	p := newPair(t, 11)
	p.net.Partition(p.idA(), p.idB())

	sendUni(t, p.ab, []byte("ops while partitioned"))
	p.net.Run(minute)

	noUni(t, p.ba, "partitioned link")
	if p.net.Parked() == 0 {
		t.Fatal("nothing parked: a partition should hold reliable traffic, not discard it")
	}

	// The two lines DESIGN.md §13.1 says must be correct with nothing between
	// them.
	p.net.Heal(p.idA(), p.idB())
	if !p.net.RunUntilQuiescent(minute) {
		t.Fatalf("network did not settle after a heal\n%s", p.net.Diagnose(10))
	}

	if got := string(recvUni(t, p.ba)); got != "ops while partitioned" {
		t.Fatalf("after heal got %q", got)
	}
	if p.net.Parked() != 0 {
		t.Fatalf("%d packets still parked after a heal", p.net.Parked())
	}
}

func TestPartitionMakesDialUnreachable(t *testing.T) {
	t.Parallel()

	n := NewNet(12)
	a, b := n.Endpoint(), n.Endpoint()
	n.Name(a.EndpointID(), "alice")
	n.Name(b.EndpointID(), "bob")

	n.Partition(a.EndpointID(), b.EndpointID())
	if _, err := a.Dial(context.Background(), n.Addr(b.EndpointID())); !errors.Is(err, transport.ErrUnreachable) {
		t.Fatalf("dial across a partition returned %v, want ErrUnreachable", err)
	}

	n.Heal(a.EndpointID(), b.EndpointID())
	if _, err := a.Dial(context.Background(), n.Addr(b.EndpointID())); err != nil {
		t.Fatalf("dial after heal: %v", err)
	}
}

func TestOneWayPartitionIsOneWay(t *testing.T) {
	t.Parallel()

	p := newPair(t, 13)
	p.net.PartitionOneWay(p.idA(), p.idB())

	sendUni(t, p.ab, []byte("alice speaks"))
	sendUni(t, p.ba, []byte("bob speaks"))
	p.net.Run(minute)

	noUni(t, p.ba, "the severed direction")
	if got := string(recvUni(t, p.ab)); got != "bob speaks" {
		t.Fatalf("the surviving direction carried %q", got)
	}

	p.net.Heal(p.idA(), p.idB())
	p.net.RunUntilQuiescent(minute)
	if got := string(recvUni(t, p.ba)); got != "alice speaks" {
		t.Fatalf("after heal the severed direction carried %q", got)
	}
}

// ── Delayed delivery ────────────────────────────────────────────────────────

// DESIGN.md §13.2 asks for a latency distribution reaching minutes of virtual
// time. Minutes are the interesting case — they are longer than every timeout
// the session state machine has — and they cost nothing here, which is the
// entire argument for a simulated network.
func TestLatencyDelaysDeliveryByMinutes(t *testing.T) {
	t.Parallel()

	p := newPair(t, 14)
	p.net.SetLatency(p.idA(), p.idB(), 3*minute, 3*minute)

	sendUni(t, p.ab, []byte("slow"))
	p.net.Run(2 * minute)
	noUni(t, p.ba, "two minutes into a three-minute path")

	p.net.Run(2 * minute)
	if got := string(recvUni(t, p.ba)); got != "slow" {
		t.Fatalf("after four minutes got %q", got)
	}
}

func TestLatencyRangeIsDrawnFromTheSeed(t *testing.T) {
	t.Parallel()

	p := newPair(t, 15)
	p.net.SetLatency(p.idA(), p.idB(), 10*time.Millisecond, second)

	for i := range 40 {
		if err := p.ab.SendDatagram([]byte{byte(i)}); err != nil {
			t.Fatalf("datagram: %v", err)
		}
	}
	p.net.RunUntilQuiescent(minute)

	var at []time.Duration
	for _, e := range p.net.Trace() {
		if e.Kind == KindDatagram {
			at = append(at, e.At)
		}
	}
	if len(at) != 40 {
		t.Fatalf("got %d datagrams, want 40", len(at))
	}
	if slices.Min(at) == slices.Max(at) {
		t.Fatal("every datagram landed at the same instant; the range is not being drawn")
	}
}

// ── Reordering ──────────────────────────────────────────────────────────────

func TestReorderWindowDeliversDatagramsOutOfOrder(t *testing.T) {
	t.Parallel()

	send := func(window time.Duration) []byte {
		p := newPair(t, 16)
		p.net.SetReorderWindow(p.idA(), p.idB(), window)
		for i := range 24 {
			if err := p.ab.SendDatagram([]byte{byte(i)}); err != nil {
				t.Fatalf("datagram: %v", err)
			}
		}
		p.net.RunUntilQuiescent(minute)
		var got []byte
		for _, d := range drainDatagrams(t, p.ba) {
			got = append(got, d[0])
		}
		return got
	}

	ordered := send(0)
	if !slices.IsSorted(ordered) {
		t.Fatalf("with no reorder window datagrams arrived out of order: %v", ordered)
	}
	shuffled := send(500 * time.Millisecond)
	if len(shuffled) != len(ordered) {
		t.Fatalf("reordering lost datagrams: %d vs %d", len(shuffled), len(ordered))
	}
	if slices.IsSorted(shuffled) {
		t.Fatalf("a 500ms reorder window changed nothing: %v", shuffled)
	}
}

// A reorder window must not corrupt a stream. Bytes come out in the order they
// went in — reassembly is what a QUIC stream is for — and the reordering is
// visible only in the trace. Both halves matter: the first is the guarantee the
// sync engine relies on, the second is proof the fault was actually applied.
func TestReorderWindowKeepsStreamBytesInOrder(t *testing.T) {
	t.Parallel()

	p := newPair(t, 17)
	p.net.SetReorderWindow(p.idA(), p.idB(), 500*time.Millisecond)

	w, err := p.ab.OpenUni(context.Background())
	if err != nil {
		t.Fatalf("open uni: %v", err)
	}
	var want []byte
	for i := range 24 {
		chunk := fmt.Appendf(nil, "<%02d>", i)
		if _, err := w.Write(chunk); err != nil {
			t.Fatalf("write: %v", err)
		}
		want = append(want, chunk...)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	p.net.RunUntilQuiescent(minute)

	if got := recvUni(t, p.ba); !bytes.Equal(got, want) {
		t.Fatalf("stream bytes were reordered\n got: %s\nwant: %s", got, want)
	}

	// Stream 1 is the only stream in this test.
	var seqs []uint64
	for _, e := range eventsOn(p.net, KindDeliver, 1) {
		seqs = append(seqs, e.Seq)
	}
	if slices.IsSorted(seqs) {
		t.Fatalf("no chunk was delivered out of order, so the window did nothing: %v", seqs)
	}
}

// ── Duplicates ──────────────────────────────────────────────────────────────

func TestDuplicateRateDuplicatesDatagrams(t *testing.T) {
	t.Parallel()

	p := newPair(t, 18)
	p.net.SetDuplicateRate(p.idA(), p.idB(), 1.0)

	for i := range 3 {
		if err := p.ab.SendDatagram([]byte{byte(i)}); err != nil {
			t.Fatalf("datagram: %v", err)
		}
	}
	p.net.RunUntilQuiescent(minute)

	got := drainDatagrams(t, p.ba)
	if len(got) != 6 {
		t.Fatalf("got %d datagrams from 3 sends at a 1.0 duplication rate, want 6", len(got))
	}
}

// A duplicated stream chunk is discarded by reassembly, exactly as QUIC would
// discard it. The application sees the bytes once; the trace sees the
// redelivery. Anything else would make DESIGN.md §7.1's "duplicate delivery is
// free" a property of the reducer alone rather than of the whole path.
func TestDuplicatedStreamChunksAreDiscarded(t *testing.T) {
	t.Parallel()

	p := newPair(t, 19)
	p.net.SetDuplicateRate(p.idA(), p.idB(), 1.0)

	sendUni(t, p.ab, []byte("once"))
	p.net.RunUntilQuiescent(minute)

	if got := string(recvUni(t, p.ba)); got != "once" {
		t.Fatalf("duplication reached the reader: %q", got)
	}
	if n := countKind(p.net, KindDuplicate); n == 0 {
		t.Fatal("no redelivery recorded, so the duplication rate did nothing")
	}
}

func TestReplayAllDeliversEveryDatagramTwice(t *testing.T) {
	t.Parallel()

	p := newPair(t, 20)
	p.net.Corrupt(p.idA(), p.idB(), CorruptReplayAll)

	for i := range 4 {
		if err := p.ab.SendDatagram([]byte{byte(i)}); err != nil {
			t.Fatalf("datagram: %v", err)
		}
	}
	p.net.RunUntilQuiescent(minute)

	got := drainDatagrams(t, p.ba)
	if len(got) != 8 {
		t.Fatalf("ReplayAll delivered %d of 4 datagrams, want 8", len(got))
	}
}

// ── Dropped datagram hints ──────────────────────────────────────────────────

// DESIGN.md §8.2 names `TestConvergenceWithAllDatagramsDropped` explicitly:
// datagrams carry one thing, a hint that a head moved, so losing every one of
// them costs latency and nothing else. This is that property at the transport
// layer — every hint gone, every stream still flowing.
func TestAllDatagramsDroppedWhileStreamsStillFlow(t *testing.T) {
	t.Parallel()

	p := newPair(t, 21)
	p.net.SetDatagramDropRate(1.0)

	for i := range 25 {
		if err := p.ab.SendDatagram([]byte{byte(i)}); err != nil {
			t.Fatalf("datagram: %v", err)
		}
	}
	sendUni(t, p.ab, []byte("ops batch"))
	sendUni(t, p.ba, []byte("ack"))
	if !p.net.RunUntilQuiescent(minute) {
		t.Fatalf("did not settle\n%s", p.net.Diagnose(10))
	}

	if got := drainDatagrams(t, p.ba); len(got) != 0 {
		t.Fatalf("%d datagrams survived a 1.0 drop rate", len(got))
	}
	if got := string(recvUni(t, p.ba)); got != "ops batch" {
		t.Fatalf("stream a→b carried %q", got)
	}
	if got := string(recvUni(t, p.ab)); got != "ack" {
		t.Fatalf("stream b→a carried %q", got)
	}
	if n := countKind(p.net, KindDatagramDrop); n != 25 {
		t.Fatalf("recorded %d datagram drops, want 25", n)
	}
}

func TestOversizeDatagramIsTooLarge(t *testing.T) {
	t.Parallel()

	p := newPair(t, 22)
	p.net.SetMTU(64)

	if err := p.ab.SendDatagram(make([]byte, 64)); err != nil {
		t.Fatalf("a datagram exactly at the MTU was rejected: %v", err)
	}
	err := p.ab.SendDatagram(make([]byte, 65))
	if !errors.Is(err, transport.ErrTooLarge) {
		t.Fatalf("one byte over the MTU returned %v, want ErrTooLarge", err)
	}

	p.net.RunUntilQuiescent(minute)
	if got := drainDatagrams(t, p.ba); len(got) != 1 {
		t.Fatalf("got %d datagrams; the oversize one must not have been fragmented", len(got))
	}
}

// ── Drop rate on streams ────────────────────────────────────────────────────

// Streams are reliable, so loss costs latency and never bytes. A simulator that
// dropped stream data outright would be modelling a protocol nobody is
// building.
func TestStreamLossRetransmitsRatherThanLosingBytes(t *testing.T) {
	t.Parallel()

	p := newPair(t, 23)
	p.net.SetDropRate(p.idA(), p.idB(), 0.7)

	sendUni(t, p.ab, []byte("survives seventy percent loss"))
	if !p.net.RunUntilQuiescent(2 * minute) {
		t.Fatalf("did not settle\n%s", p.net.Diagnose(15))
	}

	if got := string(recvUni(t, p.ba)); got != "survives seventy percent loss" {
		t.Fatalf("got %q", got)
	}
	if n := countKind(p.net, KindDrop); n == 0 {
		t.Fatal("a 0.7 drop rate lost nothing, so the fault is inert")
	}
}

// RunUntilQuiescent must report failure rather than spin: a link that never
// stops retransmitting is never quiescent, and a harness that hung here would
// hang in CI with no output at all.
func TestRunUntilQuiescentReturnsFalseOnABusyLink(t *testing.T) {
	t.Parallel()

	p := newPair(t, 24)
	p.net.SetDropRate(p.idA(), p.idB(), 1.0)
	sendUni(t, p.ab, []byte("never arrives"))

	if p.net.RunUntilQuiescent(30 * second) {
		t.Fatal("reported quiescent while a link was still retransmitting")
	}
	if p.net.Pending() == 0 {
		t.Fatal("nothing left scheduled, so the link was not in fact busy")
	}
	if got := p.net.Elapsed(); got != 30*second {
		t.Fatalf("clock stopped at %s, want the full deadline", got)
	}
	noUni(t, p.ba, "a fully lossy link")
}

// A partition is not busy. The network genuinely has nothing left to do, and
// treating parked traffic as work would make every partition test hang on the
// drain it was written to perform.
func TestPartitionIsQuiescent(t *testing.T) {
	t.Parallel()

	p := newPair(t, 25)
	p.net.Partition(p.idA(), p.idB())
	sendUni(t, p.ab, []byte("parked"))

	if !p.net.RunUntilQuiescent(30 * second) {
		t.Fatalf("a partitioned network reported busy\n%s", p.net.Diagnose(10))
	}
	if p.net.Parked() == 0 {
		t.Fatal("expected the traffic to be parked rather than dropped")
	}
}

// ── Long-offline peers ──────────────────────────────────────────────────────

// DESIGN.md §13.2's `Offline(r, 120*24*time.Hour)`. The assertion that matters
// is not that it converges but that it is free: a harness which ticked towards
// 120 days would make the row unusable and the fault matrix unaffordable.
func TestOfflineFor120DaysCostsNoWallClockTime(t *testing.T) {
	t.Parallel()

	const offline = 120 * 24 * time.Hour

	p := newPair(t, 26)
	p.net.Offline(p.idB(), offline)
	sendUni(t, p.ab, []byte("waiting for a laptop to open"))

	p.net.Run(time.Hour)
	noUni(t, p.ba, "a peer that has been offline for an hour")
	if p.net.Parked() == 0 {
		t.Fatal("traffic for an offline peer should park")
	}

	start := time.Now() // wall clock, and only to prove the virtual one is free
	p.net.Run(offline)
	if !p.net.RunUntilQuiescent(minute) {
		t.Fatalf("did not settle after the peer returned\n%s", p.net.Diagnose(10))
	}
	if wall := time.Since(start); wall > 2*time.Second {
		t.Fatalf("120 virtual days cost %s of wall time", wall)
	}

	if got := string(recvUni(t, p.ba)); got != "waiting for a laptop to open" {
		t.Fatalf("after the peer returned, got %q", got)
	}
	if got := p.net.Elapsed(); got < offline {
		t.Fatalf("virtual clock only reached %s", got)
	}
}

// ── Clock skew ──────────────────────────────────────────────────────────────

// Skew is a per-endpoint offset the harness injects into that replica's HLC
// source (DESIGN.md §13.2). It deliberately does not change scheduling: a peer
// with a wrong clock does not thereby receive packets sooner, and modelling it
// that way would test the simulator instead of §7.2.
func TestClockSkewIsPerEndpointAndDoesNotMoveTheNetwork(t *testing.T) {
	t.Parallel()

	p := newPair(t, 27)
	p.net.SetSkew(p.idA(), -8*time.Hour)
	p.net.SetSkew(p.idB(), 3*time.Hour)
	p.net.Run(minute)

	base := p.net.Now()
	if got := p.net.NowAt(p.idA()).Sub(base); got != -8*time.Hour {
		t.Fatalf("alice's clock is %s from the network's, want -8h", got)
	}
	if got := p.net.NowAt(p.idB()).Sub(base); got != 3*time.Hour {
		t.Fatalf("bob's clock is %s from the network's, want 3h", got)
	}

	sendUni(t, p.ab, []byte("skew is not latency"))
	p.net.RunUntilQuiescent(minute)
	if got := string(recvUni(t, p.ba)); got != "skew is not latency" {
		t.Fatalf("got %q", got)
	}
}

// ── Relay-only paths ────────────────────────────────────────────────────────

func TestRelayOnlyCostsMoreAndDoesNotMigrate(t *testing.T) {
	t.Parallel()

	p := newPair(t, 28)

	direct := p.ab.Path()
	if direct.Kind != transport.PathDirect {
		t.Fatalf("a fresh link is %s, want direct", direct.Kind)
	}

	p.net.RelayOnly(p.idA(), p.idB())
	relayed := p.ab.Path()
	if relayed.Kind != transport.PathRelay {
		t.Fatalf("after RelayOnly the path is %s", relayed.Kind)
	}
	if relayed.RTT <= direct.RTT {
		t.Fatalf("a relayed path reports RTT %s, no worse than direct's %s", relayed.RTT, direct.RTT)
	}
	if relayed.Migrations != 0 {
		t.Fatalf("falling back to a relay counted as %d migration(s)", relayed.Migrations)
	}

	sendUni(t, p.ab, []byte("relayed"))
	p.net.Run(defaultLatency + relayExtra - time.Millisecond)
	noUni(t, p.ba, "before the relay surcharge has been paid")
	p.net.Run(2 * time.Millisecond)
	if got := string(recvUni(t, p.ba)); got != "relayed" {
		t.Fatalf("got %q", got)
	}

	// Promotion to a direct path is the migration §14.1 wants surfaced.
	p.net.SetPath(p.idA(), p.idB(), transport.PathDirect)
	if got := p.ab.Path().Migrations; got != 1 {
		t.Fatalf("promotion to direct counted %d migrations, want 1", got)
	}
}

// ── Bandwidth cap ───────────────────────────────────────────────────────────

func TestBandwidthCapDelaysLargeTransfers(t *testing.T) {
	t.Parallel()

	p := newPair(t, 29)
	p.net.SetBandwidth(p.idA(), p.idB(), 1000) // bytes per second

	sendUni(t, p.ab, make([]byte, 5000)) // five seconds of wire time
	p.net.Run(3 * second)

	// The stream itself is announced immediately — opening one costs no
	// bandwidth, and a peer that could not see the stream until its payload
	// landed would have no way to apply backpressure. What the cap delays is
	// the bytes.
	r, err := p.ba.AcceptUni(pollCtx())
	if err != nil {
		t.Fatalf("the stream was not announced: %v", err)
	}
	if got := Buffered(r); got != 0 {
		t.Fatalf("%d bytes arrived three seconds into a five-second transfer", got)
	}

	if !p.net.RunUntilQuiescent(minute) {
		t.Fatalf("did not settle\n%s", p.net.Diagnose(10))
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if len(got) != 5000 {
		t.Fatalf("received %d bytes of 5000", len(got))
	}
}

// ── Corruption ──────────────────────────────────────────────────────────────

// Each mode must produce the mutation it claims. This is what feeds
// DESIGN.md §13.4's `FuzzFrameDecode`: a corrupting link is only worth having
// if the corruption is real, since the point is to prove the receiver verifies
// rather than trusts.
func TestCorruptionModesProduceTheirMutation(t *testing.T) {
	t.Parallel()

	original := bytes.Repeat([]byte("frame"), 20)

	corrupted := func(seed uint64, mode CorruptMode) []byte {
		p := newPair(t, seed)
		p.net.Corrupt(p.idA(), p.idB(), mode)
		if err := p.ab.SendDatagram(original); err != nil {
			t.Fatalf("%s: send: %v", mode, err)
		}
		p.net.RunUntilQuiescent(minute)
		got := drainDatagrams(t, p.ba)
		if len(got) == 0 {
			t.Fatalf("%s: nothing arrived", mode)
		}
		return got[0]
	}

	t.Run("bitflip", func(t *testing.T) {
		got := corrupted(30, CorruptBitflip)
		if len(got) != len(original) {
			t.Fatalf("bitflip changed the length: %d vs %d", len(got), len(original))
		}
		diff := 0
		for i := range got {
			diff += bits.OnesCount8(got[i] ^ original[i])
		}
		if diff != 1 {
			t.Fatalf("bitflip changed %d bits, want exactly 1", diff)
		}
	})

	t.Run("truncate", func(t *testing.T) {
		got := corrupted(31, CorruptTruncate)
		if len(got) >= len(original) {
			t.Fatalf("truncate returned %d bytes of %d", len(got), len(original))
		}
		if !bytes.HasPrefix(original, got) {
			t.Fatal("truncate changed the surviving bytes as well as the length")
		}
	})

	t.Run("oversize", func(t *testing.T) {
		got := corrupted(32, CorruptOversize)
		if len(got) <= len(original) {
			t.Fatalf("oversize returned %d bytes of %d", len(got), len(original))
		}
		if !bytes.HasPrefix(got, original) {
			t.Fatal("oversize rewrote the original bytes instead of appending to them")
		}
	})

	t.Run("replay", func(t *testing.T) {
		p := newPair(t, 33)
		p.net.Corrupt(p.idA(), p.idB(), CorruptReplayAll)
		if err := p.ab.SendDatagram(original); err != nil {
			t.Fatalf("send: %v", err)
		}
		p.net.RunUntilQuiescent(minute)
		got := drainDatagrams(t, p.ba)
		if len(got) != 2 {
			t.Fatalf("replay delivered %d copies, want 2", len(got))
		}
		if !bytes.Equal(got[0], original) || !bytes.Equal(got[1], original) {
			t.Fatal("replay altered the bytes; it should only repeat them")
		}
	})
}

func TestCorruptionReachesStreamsToo(t *testing.T) {
	t.Parallel()

	p := newPair(t, 34)
	p.net.Corrupt(p.idA(), p.idB(), CorruptBitflip)

	sent := bytes.Repeat([]byte("envelope"), 32)
	sendUni(t, p.ab, sent)
	p.net.RunUntilQuiescent(minute)

	if got := recvUni(t, p.ba); bytes.Equal(got, sent) {
		t.Fatal("a corrupting link delivered the stream intact")
	}
}
