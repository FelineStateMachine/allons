package localtest

import (
	"fmt"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// packetKind distinguishes the three things that cross a link.
type packetKind int

const (
	// pktOpen is the notification that a stream exists. It travels the link
	// like everything else, so a stream opened during a partition does not
	// appear at the peer until the partition heals — which is what makes
	// "nothing delivers while partitioned" mean what it says.
	pktOpen packetKind = iota
	// pktData is a chunk of stream bytes.
	pktData
	// pktDatagram is an unreliable hint (DESIGN.md §8.2).
	pktDatagram
)

// packet is one unit in flight. Reliable kinds (open, data) park when the link
// is down and retransmit when they are lost; datagrams do neither.
type packet struct {
	kind     packetKind
	from, to transport.EndpointID

	pipe    *pipe // pktOpen, pktData
	dst     *conn // pktOpen, pktDatagram: the receiving side
	seq     uint64
	payload []byte
	fin     bool

	openBi  *biStream  // pktOpen, bidirectional
	openUni *uniReader // pktOpen, unidirectional
}

func (p *packet) streamID() uint64 {
	if p.pipe != nil {
		return p.pipe.id
	}
	return 0
}

func (p *packet) reliable() bool { return p.kind != pktDatagram }

// transmitLocked puts a packet on the wire: it decides loss, then latency,
// then duplication, in that order, drawing every decision from the one seeded
// generator.
//
// The order is the contract. A packet that is lost consumes exactly one draw
// and no more, so adding jitter to a link does not shift the loss decisions on
// every other link and invalidate an unrelated seed's trace.
func (n *Net) transmitLocked(pk *packet, attempt int) {
	if !n.upLocked(pk.from, pk.to) {
		n.blockLocked(pk)
		return
	}
	l := n.linkLocked(pk.from, pk.to)

	// The global datagram rate is decided first and separately from the link's
	// drop rate, so that SetDatagramDropRate(1.0) is exactly "no hints ever
	// arrive" regardless of how the links are configured — the whole-suite
	// switch DESIGN.md §8.2 names.
	if pk.kind == pktDatagram && n.datagramDrop > 0 && n.rng.Float64() < n.datagramDrop {
		n.record(Event{Kind: KindDatagramDrop, From: pk.from, To: pk.to,
			Bytes: len(pk.payload), Detail: "datagram drop rate"})
		return
	}

	if l.dropRate > 0 && n.rng.Float64() < l.dropRate {
		if !pk.reliable() {
			n.record(Event{Kind: KindDatagramDrop, From: pk.from, To: pk.to,
				Bytes: len(pk.payload), Detail: "link drop"})
			return
		}
		// Streams are reliable, so loss costs latency and never bytes
		// (DESIGN.md §8.2). Full-jitter exponential backoff, the shape §8.3
		// specifies for dial retries, because a lossy link should not
		// synchronise its retransmissions.
		back := retryMin << min(attempt, 12)
		back = min(back, retryMax)
		delay := time.Duration(1 + n.rng.Int64N(int64(back)))
		n.record(Event{Kind: KindDrop, From: pk.from, To: pk.to, Stream: pk.streamID(),
			Seq: pk.seq, SeqSet: pk.kind == pktData,
			Bytes: len(pk.payload), Detail: fmt.Sprintf("retry %d in %s", attempt+1, delay)})
		n.at(delay, "retransmit", func() { n.transmitLocked(pk, attempt+1) })
		return
	}

	n.scheduleArrival(pk, l, false)

	// ReplayAll is the deliberate duplication mode of DESIGN.md §13.2 — every
	// packet twice, no probability involved — and it sits alongside the
	// probabilistic rate rather than replacing it.
	if l.corrupt == CorruptReplayAll || (l.duplicateRate > 0 && n.rng.Float64() < l.duplicateRate) {
		copyPk := *pk
		copyPk.payload = append([]byte(nil), pk.payload...)
		n.scheduleArrival(&copyPk, l, true)
	}
}

// scheduleArrival computes when this packet lands. Serialisation for stream
// data was already paid on the pipe's own clock (see pipe.send), so only
// datagrams pay it here.
func (n *Net) scheduleArrival(pk *packet, l *link, dup bool) {
	delay := n.latencyLocked(l)
	if pk.kind == pktDatagram {
		delay += l.serialize(len(pk.payload))
	}
	if l.reorderWindow > 0 {
		delay += time.Duration(n.rng.Int64N(int64(l.reorderWindow) + 1))
	}
	n.at(delay, "arrive", func() { n.arriveLocked(pk, dup) })
}

// arriveLocked delivers a packet, or discovers that the link went down while it
// was in flight.
func (n *Net) arriveLocked(pk *packet, dup bool) {
	if !n.upLocked(pk.from, pk.to) {
		if !pk.reliable() {
			n.record(Event{Kind: KindDatagramDrop, From: pk.from, To: pk.to,
				Bytes: len(pk.payload), Detail: "link down in flight"})
			return
		}
		n.blockLocked(pk)
		return
	}

	l := n.linkLocked(pk.from, pk.to)

	// Corruption reaches payloads, not the notification that a stream exists.
	// A mutated open packet would consume a draw and mean nothing, and would
	// put "oversize +12" on a trace line describing a stream with no bytes in
	// it yet.
	payload, mutation := pk.payload, ""
	if pk.kind != pktOpen {
		payload, mutation = n.applyCorruption(l.corrupt, pk.payload)
	}

	detail := mutation
	if dup {
		detail = joinDetail("duplicate", detail)
	}

	switch pk.kind {
	case pktOpen:
		if pk.dst == nil || pk.dst.closed {
			return
		}
		if pk.openBi != nil {
			pk.dst.inBi = append(pk.dst.inBi, pk.openBi)
		} else if pk.openUni != nil {
			pk.dst.inUni = append(pk.dst.inUni, pk.openUni)
		}
		n.record(Event{Kind: KindOpen, From: pk.from, To: pk.to, Stream: pk.streamID(), Detail: detail})

	case pktData:
		accepted := pk.pipe.deliverLocked(chunk{seq: pk.seq, payload: payload, fin: pk.fin})
		kind := KindDeliver
		if !accepted {
			// A redelivered chunk is discarded by reassembly exactly as QUIC
			// would discard it. It is worth a trace line and nothing else.
			kind = KindDuplicate
		}
		n.record(Event{Kind: kind, From: pk.from, To: pk.to, Stream: pk.streamID(),
			Seq: pk.seq, SeqSet: true, Bytes: len(payload), Detail: detail})

	case pktDatagram:
		if pk.dst == nil || pk.dst.closed {
			return
		}
		pk.dst.pushDatagramLocked(payload)
		n.record(Event{Kind: KindDatagram, From: pk.from, To: pk.to,
			Bytes: len(payload), Detail: detail})
	}
}

// blockLocked parks reliable traffic against a down link. It is not a drop: the
// bytes are still owed, and the scheduler re-offers them the first step after a
// mutator brings the link back (see Net.rearmLocked).
func (n *Net) blockLocked(pk *packet) {
	n.parked = append(n.parked, pk)
	n.record(Event{Kind: KindPark, From: pk.from, To: pk.to, Stream: pk.streamID(),
		Seq: pk.seq, SeqSet: pk.kind == pktData, Bytes: len(pk.payload)})
}

func joinDetail(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return a + " " + b
	}
}
