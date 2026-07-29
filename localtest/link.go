package localtest

import (
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// A link is one direction of the path between two endpoints, and every row of
// DESIGN.md §13.2's fault table is a field on it. Directions are separate
// objects so that [Net.PartitionOneWay] is a real state rather than a flag
// consulted in one place: a peer that can send but not hear is the asymmetry
// that breaks handshakes and heartbeats, and it has to be expressible.
type link struct {
	down bool

	minLatency time.Duration
	maxLatency time.Duration

	dropRate      float64
	duplicateRate float64
	reorderWindow time.Duration

	// bytesPerSecond is 0 for an uncapped link. The cap serialises each stream
	// independently — see pipe.send — because §8.2's promise is that a 400 MB
	// blob does not head-of-line-block an ACK, and a shared link clock would
	// quietly break exactly that.
	bytesPerSecond int64

	path       transport.PathKind
	migrations int

	corrupt CorruptMode
}

type linkKey struct {
	from transport.EndpointID
	to   transport.EndpointID
}

// linkLocked returns the directed link, creating it with defaults on first use.
// Links are created lazily so that a test with twenty endpoints does not pay
// for four hundred link structs it never touches.
func (n *Net) linkLocked(from, to transport.EndpointID) *link {
	k := linkKey{from, to}
	l := n.links[k]
	if l == nil {
		l = &link{
			minLatency: defaultLatency,
			maxLatency: defaultLatency,
			path:       transport.PathDirect,
		}
		n.links[k] = l
	}
	return l
}

// bothLocked applies fn to both directions. Every configuration mutator is
// symmetric — the asymmetric case has one explicit entry point,
// [Net.PartitionOneWay], so that asymmetry is always something a test asked for
// rather than something it forgot to mirror.
func (n *Net) bothLocked(a, b transport.EndpointID, fn func(*link)) {
	fn(n.linkLocked(a, b))
	fn(n.linkLocked(b, a))
}

// upLocked reports whether traffic can flow from one endpoint to another right
// now: the link must be up and neither endpoint offline or closed.
func (n *Net) upLocked(from, to transport.EndpointID) bool {
	src, dst := n.endpoints[from], n.endpoints[to]
	if src == nil || dst == nil || src.closed || dst.closed {
		return false
	}
	if src.offlineUntil > n.now || dst.offlineUntil > n.now {
		return false
	}
	return !n.linkLocked(from, to).down
}

// latencyLocked draws this link's one-way delay. RNG is consumed only when
// there is a range to draw from, so adding jitter to one link does not shift
// every other link's draws and invalidate an unrelated trace.
func (n *Net) latencyLocked(l *link) time.Duration {
	d := l.minLatency
	if l.maxLatency > l.minLatency {
		span := int64(l.maxLatency - l.minLatency)
		d += time.Duration(n.rng.Int64N(span + 1))
	}
	if l.path == transport.PathRelay {
		d += relayExtra
	}
	return d
}

// serialize converts a payload size into transmission time under the link's
// bandwidth cap.
func (l *link) serialize(nbytes int) time.Duration {
	if l.bytesPerSecond <= 0 || nbytes == 0 {
		return 0
	}
	return time.Duration(int64(nbytes) * int64(time.Second) / l.bytesPerSecond)
}

// ── mutators (DESIGN.md §13.1: immediate, nothing queued) ───────────────────

// Partition cuts the link in both directions. It takes effect immediately;
// nothing is queued.
func (n *Net) Partition(a, b transport.EndpointID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.down = true })
	n.dirty = true
	n.record(Event{Kind: KindPartition, From: a, To: b})
	n.broadcastLocked()
}

// PartitionOneWay cuts traffic from one endpoint to another and leaves the
// reverse direction alone.
//
// The one-way case is not a curiosity: it is what a NAT that stopped forwarding
// looks like, and it is the shape that makes a peer confidently believe it is
// synchronised while its writes go nowhere.
func (n *Net) PartitionOneWay(from, to transport.EndpointID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.linkLocked(from, to).down = true
	n.dirty = true
	n.record(Event{Kind: KindPartitionOneWay, From: from, To: to})
	n.broadcastLocked()
}

// Heal restores the link in both directions. It takes effect immediately and
// queues nothing: traffic parked while the link was down resumes on the
// scheduler's next step, so
//
//	net.Heal(a, b)
//	net.RunUntilQuiescent(time.Minute)
//
// is correct with nothing between the lines (DESIGN.md §13.1).
func (n *Net) Heal(a, b transport.EndpointID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.down = false })
	n.dirty = true
	n.record(Event{Kind: KindHeal, From: a, To: b})
	n.broadcastLocked()
}

// SetLatency sets the one-way delay range on both directions. Delivery draws
// uniformly from [min, max]; equal bounds mean a fixed delay.
//
// DESIGN.md §13.2 wants this to reach minutes of virtual time, and it does —
// virtual minutes cost nothing, which is the entire argument for the simulator.
func (n *Net) SetLatency(a, b transport.EndpointID, minLat, maxLat time.Duration) {
	if maxLat < minLat {
		minLat, maxLat = maxLat, minLat
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.minLatency, l.maxLatency = minLat, maxLat })
	n.dirty = true
	n.record(Event{Kind: KindLatency, From: a, To: b, Detail: minLat.String() + ".." + maxLat.String()})
}

// SetDropRate sets the probability that a transmission is lost, on both
// directions.
//
// Stream data lost this way is retransmitted after a backoff, because streams
// are reliable: loss on a stream costs latency, never bytes. Datagrams are not
// retransmitted — see [Net.SetDatagramDropRate].
func (n *Net) SetDropRate(a, b transport.EndpointID, p float64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.dropRate = p })
	n.dirty = true
	n.record(Event{Kind: KindDropRate, From: a, To: b, Detail: pct(p)})
}

// SetDuplicateRate sets the probability that a transmission is delivered twice,
// on both directions.
//
// A duplicated stream chunk is discarded by the receiver's reassembly, exactly
// as QUIC would discard it, and shows up only in the trace. A duplicated
// datagram reaches the application twice, which DESIGN.md §7.1 makes free
// rather than an error.
func (n *Net) SetDuplicateRate(a, b transport.EndpointID, p float64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.duplicateRate = p })
	n.dirty = true
	n.record(Event{Kind: KindDuplicateRate, From: a, To: b, Detail: pct(p)})
}

// SetReorderWindow lets a delivery slip up to d later than it otherwise would,
// on both directions.
//
// Within one stream this is invisible to the application and visible in the
// trace: reassembly restores order, so a late chunk stalls the ones behind it
// rather than corrupting the byte stream. Across streams and across datagrams
// it is visible directly, which is the case that matters — ops arrive on their
// own unidirectional streams (§8.2), so "out of order" means between batches.
func (n *Net) SetReorderWindow(a, b transport.EndpointID, d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.reorderWindow = d })
	n.dirty = true
	n.record(Event{Kind: KindReorder, From: a, To: b, Detail: d.String()})
}

// SetBandwidth caps throughput on both directions. Zero or negative means
// uncapped.
//
// The cap serialises each stream against its own clock rather than a shared
// link clock. That is deliberate: §8.2's guarantee is that a 400 MB attachment
// cannot head-of-line-block an ACK, and a simulator whose bandwidth model
// queued every stream behind one cursor would satisfy the interface while
// destroying the property.
func (n *Net) SetBandwidth(a, b transport.EndpointID, bytesPerSecond int64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.bytesPerSecond = bytesPerSecond })
	n.dirty = true
	n.record(Event{Kind: KindBandwidth, From: a, To: b, Detail: itoa(bytesPerSecond) + "B/s"})
}

// SetDatagramDropRate sets the probability that any datagram, on any link, is
// lost. It is global because DESIGN.md §8.2 names the suite variant it exists
// for: `TestConvergenceWithAllDatagramsDropped` runs the whole fault matrix
// with datagrams disabled, and that is one switch, not one per link.
//
// Setting it to 1.0 must leave the system converging. Datagrams carry one
// thing, a hint that a head moved, so losing every one of them costs at most an
// anti-entropy interval and nothing else.
func (n *Net) SetDatagramDropRate(p float64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.datagramDrop = p
	n.record(Event{Kind: KindDatagramDropRate, Detail: pct(p)})
}

// SetPath sets how the link is carried, on both directions. A relay path costs
// an extra round trip and never migrates (DESIGN.md §13.2).
func (n *Net) SetPath(a, b transport.EndpointID, kind transport.PathKind) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) {
		// A migration is a path that changed under a live connection — the
		// thing §14.1 wants surfaced, because a connection that keeps migrating
		// is a connection whose latency is about to be blamed on the database.
		// Moving *to* a relay is a fallback, not a migration, so only the
		// promotion counts.
		if l.path != kind && kind == transport.PathDirect {
			l.migrations++
		}
		l.path = kind
	})
	n.dirty = true
	n.record(Event{Kind: KindPath, From: a, To: b, Detail: kind.String()})
}

// RelayOnly forces the link onto a relay, which is DESIGN.md §13.1's
// `RelayOnly` expressed between two endpoints.
func (n *Net) RelayOnly(a, b transport.EndpointID) {
	n.SetPath(a, b, transport.PathRelay)
}

// SetMTU sets the largest datagram the network will carry. A larger one returns
// [transport.ErrTooLarge] rather than fragmenting, because a datagram is a hint
// and the caller's correct response to an oversize hint is to drop it.
func (n *Net) SetMTU(bytes int) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.mtu = bytes
	n.record(Event{Kind: KindMTU, Detail: itoa(int64(bytes))})
}

// Corrupt makes the link mutate the bytes it carries, in both directions.
//
// This is DESIGN.md §13.2's last row and it feeds §13.4's `FuzzFrameDecode`:
// what it proves is that the receiver verifies rather than trusts. A decoder
// that survives a bitflip by accident is not the same as one that rejects it.
func (n *Net) Corrupt(a, b transport.EndpointID, mode CorruptMode) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.bothLocked(a, b, func(l *link) { l.corrupt = mode })
	n.dirty = true
	n.record(Event{Kind: KindCorrupt, From: a, To: b, Detail: mode.String()})
}

// Offline takes an endpoint off the network for d of virtual time. Every link
// to and from it is down until then, and traffic aimed at it parks rather than
// failing.
//
// DESIGN.md §13.2 asks for `Offline(r, 120*24*time.Hour)`, and 120 days here
// costs no wall-clock time: the mutator sets the window and returns, and a
// scheduler with nothing else queued jumps straight to the endpoint's return
// rather than ticking towards it.
func (n *Net) Offline(id transport.EndpointID, d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	ep := n.endpoints[id]
	if ep == nil {
		return
	}
	ep.offlineUntil = n.now + d
	n.dirty = true
	n.record(Event{Kind: KindOffline, From: id, Detail: d.String()})

	// The one timer a mutator arms, and it is not a deferred effect: the
	// endpoint's return is a function of virtual time that the mutator has
	// already committed to. Without it a scheduler with an empty queue would
	// leap past the moment the peer came back and leave its traffic parked.
	at := ep.offlineUntil
	n.at(d, "online", func() {
		// A second Offline that extends the window leaves this timer stale, and
		// a stale timer must not announce a return that is not happening.
		if ep.offlineUntil == at {
			n.record(Event{Kind: KindOnline, From: id})
			n.dirty = true
		}
	})
	n.broadcastLocked()
}

// Online brings an endpoint back before its offline window expires.
func (n *Net) Online(id transport.EndpointID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ep := n.endpoints[id]; ep != nil {
		ep.offlineUntil = 0
		n.dirty = true
		n.record(Event{Kind: KindOnline, From: id})
		n.broadcastLocked()
	}
}

// SetSkew offsets one endpoint's clock, as read by [Net.NowAt].
//
// The simulator does not use it for scheduling — a peer with a wrong clock does
// not thereby receive packets sooner. It is the value the harness injects into
// that replica's HLC source (DESIGN.md §13.2), which is where a skewed clock
// actually does damage.
func (n *Net) SetSkew(id transport.EndpointID, d time.Duration) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ep := n.endpoints[id]; ep != nil {
		ep.skew = d
		n.record(Event{Kind: KindSkew, From: id, Detail: d.String()})
	}
}
