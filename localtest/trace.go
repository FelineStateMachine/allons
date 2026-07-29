package localtest

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// The trace is half the value of the simulator.
//
// DESIGN.md §13.1 is explicit that "fingerprints differ" is the least useful
// sentence a harness could produce, and that a convergence failure is exactly
// the case where the developer has no intuition to fall back on. The failure
// output it specifies ends with an event tail:
//
//	last events: t=41.2 deliver alice→bob OPS(1) ok
//	             t=41.2 bob rejected op 7a21…  reason=below_epoch_floor
//	             t=40.0 heal(alice,bob)
//
// which is the difference between reading the diagnosis in ten seconds and
// bisecting for an hour. Everything the network does records a line here, and
// the harness above it appends its own — the trace is a shared log, not a
// private one.

// EventKind names what happened. It is a string so that a trace reads without a
// decoder ring and a test can assert on it directly.
type EventKind string

const (
	// Delivery and loss.
	KindDeliver      EventKind = "deliver"
	KindDuplicate    EventKind = "duplicate"
	KindDrop         EventKind = "drop"
	KindPark         EventKind = "park"
	KindResume       EventKind = "resume"
	KindOpen         EventKind = "open"
	KindDatagram     EventKind = "datagram"
	KindDatagramDrop EventKind = "datagram-drop"
	KindTooLarge     EventKind = "too-large"
	KindDial         EventKind = "dial"
	KindClose        EventKind = "close"

	// Link mutators (DESIGN.md §13.2's fault table).
	KindPartition        EventKind = "partition"
	KindPartitionOneWay  EventKind = "partition-one-way"
	KindHeal             EventKind = "heal"
	KindLatency          EventKind = "latency"
	KindDropRate         EventKind = "drop-rate"
	KindDuplicateRate    EventKind = "duplicate-rate"
	KindReorder          EventKind = "reorder-window"
	KindBandwidth        EventKind = "bandwidth"
	KindPath             EventKind = "path"
	KindCorrupt          EventKind = "corrupt"
	KindDatagramDropRate EventKind = "datagram-drop-rate"
	KindMTU              EventKind = "mtu"

	// Endpoint mutators.
	KindOffline EventKind = "offline"
	KindOnline  EventKind = "online"
	KindSkew    EventKind = "skew"
)

// Event is one line of the simulation's history.
type Event struct {
	// At is virtual time since the network was created.
	At time.Duration
	// Kind is what happened.
	Kind EventKind
	// From and To are the endpoints involved. To is zero for events about one
	// endpoint, and both are zero for network-wide settings.
	From, To transport.EndpointID
	// FromName and ToName are the readable labels set by [Net.Name], resolved
	// when the event was recorded so an Event prints without the Net.
	FromName, ToName string
	// Stream is the stream identifier, zero when the event is not about one.
	Stream uint64
	// Seq is the chunk's position in its stream. It is what makes out-of-order
	// delivery legible: the bytes a reader sees are always in order, so the
	// only place a reorder window is visible on a stream is here.
	Seq uint64
	// SeqSet distinguishes chunk zero from no chunk at all.
	SeqSet bool
	// Bytes is the payload size, zero when not applicable.
	Bytes int
	// Detail carries whatever else matters: a corruption description, a retry
	// schedule, a close reason.
	Detail string
}

// String renders one trace line, in the shape DESIGN.md §13.1's failure output
// prints.
func (e Event) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "t=%s %s", stamp(e.At), e.Kind)

	switch e.Kind {
	case KindPartition, KindPartitionOneWay, KindHeal, KindLatency, KindDropRate,
		KindDuplicateRate, KindReorder, KindBandwidth, KindPath, KindCorrupt:
		fmt.Fprintf(&b, "(%s,%s)", e.FromName, e.ToName)
	case KindOffline, KindOnline, KindSkew:
		fmt.Fprintf(&b, "(%s)", e.FromName)
	case KindDatagramDropRate, KindMTU:
		// Network-wide: no endpoints to name.
	default:
		if e.ToName != "" {
			fmt.Fprintf(&b, " %s→%s", e.FromName, e.ToName)
		} else if e.FromName != "" {
			fmt.Fprintf(&b, " %s", e.FromName)
		}
		if e.Stream != 0 {
			fmt.Fprintf(&b, " s%d", e.Stream)
		}
		if e.SeqSet {
			fmt.Fprintf(&b, "#%d", e.Seq)
		}
		if e.Bytes != 0 {
			fmt.Fprintf(&b, " %dB", e.Bytes)
		}
	}
	if e.Detail != "" {
		b.WriteString(" " + e.Detail)
	}
	return b.String()
}

// stamp formats virtual time as seconds with millisecond resolution, which is
// what §13.1's `t=41.2` is showing.
func stamp(d time.Duration) string {
	return strconv.FormatFloat(d.Seconds(), 'f', 3, 64)
}

// record appends an event. Callers hold mu.
func (n *Net) record(e Event) {
	e.At = n.now
	e.FromName = n.nameOfLocked(e.From)
	e.ToName = n.nameOfLocked(e.To)

	if len(n.trace) >= maxTrace {
		// Drop the oldest half rather than one line at a time: the tail is the
		// diagnostic, and an O(n) shift per event would make a long run
		// quadratic in the thing it is meant to observe.
		half := len(n.trace) / 2
		n.trace = append(n.trace[:0], n.trace[half:]...)
		n.traceDropped += half
	}
	n.trace = append(n.trace, e)
}

func (n *Net) nameOfLocked(id transport.EndpointID) string {
	if id.IsZero() {
		return ""
	}
	if ep := n.endpoints[id]; ep != nil {
		return ep.name
	}
	return shortID(id)
}

func shortID(id transport.EndpointID) string {
	return fmt.Sprintf("%x", id[:4])
}

// Trace returns every event recorded so far, oldest first.
func (n *Net) Trace() []Event {
	n.mu.Lock()
	defer n.mu.Unlock()
	return append([]Event(nil), n.trace...)
}

// TraceTail renders the last k events, newest first, one per line.
//
// Newest first because that is the order DESIGN.md §13.1's failure output
// prints them in, and because the event that explains a failure is almost
// always the last one.
func (n *Net) TraceTail(k int) string {
	n.mu.Lock()
	defer n.mu.Unlock()

	if k > len(n.trace) {
		k = len(n.trace)
	}
	if k <= 0 {
		return ""
	}
	var b strings.Builder
	for i := len(n.trace) - 1; i >= len(n.trace)-k; i-- {
		b.WriteString(n.trace[i].String())
		b.WriteByte('\n')
	}
	return b.String()
}

// TraceLines returns every event rendered, oldest first. It is what a
// determinism assertion compares: two runs of one seed must produce identical
// text.
func (n *Net) TraceLines() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := make([]string, len(n.trace))
	for i, e := range n.trace {
		out[i] = e.String()
	}
	return out
}

// Diagnose renders the block a failing test should print: the reproduction
// handle, the scheduler's state, and the event tail (DESIGN.md §13.1).
func (n *Net) Diagnose(tail int) string {
	n.mu.Lock()
	quiescent := len(n.queue) == 0
	parked := len(n.parked)
	now := n.now
	dropped := n.traceDropped
	n.mu.Unlock()

	var b strings.Builder
	fmt.Fprintf(&b, "reproduce:  %s go test -run …\n\n", n.Reproduce())
	fmt.Fprintf(&b, "scheduler:  t=%s  %s", stamp(now), map[bool]string{true: "quiescent", false: "busy"}[quiescent])
	if parked > 0 {
		fmt.Fprintf(&b, ", %d packets parked against a down link", parked)
	}
	b.WriteString("\n\nlast events:\n")
	for _, line := range strings.Split(strings.TrimRight(n.TraceTail(tail), "\n"), "\n") {
		if line != "" {
			b.WriteString("  " + line + "\n")
		}
	}
	if dropped > 0 {
		fmt.Fprintf(&b, "  … %d earlier events dropped\n", dropped)
	}
	return b.String()
}

func pct(p float64) string { return strconv.FormatFloat(p*100, 'g', -1, 64) + "%" }

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

func closeDetail(code uint32, reason string) string {
	if reason == "" {
		return "code=" + strconv.FormatUint(uint64(code), 10)
	}
	return "code=" + strconv.FormatUint(uint64(code), 10) + " " + reason
}
