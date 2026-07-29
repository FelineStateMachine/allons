// Package localtest is the simulation harness: replicas, faults, and the
// deterministic network they talk over.
//
// The network here is a [transport.Transport] backed by a virtual clock, a
// seeded RNG, and an event queue. Nothing in it sleeps, dials, or reads a wall
// clock, which is what DESIGN.md §2 means by "the entire replication engine is
// testable without CGO, without a network, and without iroh" — and what makes
// §13.2's fault matrix affordable enough to run every one of its rows on every
// commit.
package localtest

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
	"lukechampine.com/blake3"
)

// The scheduler rule, DESIGN.md §13.1, stated once because everything below
// depends on it:
//
//	Mutators change link state IMMEDIATELY on return and queue nothing.
//	Delivery, retries, and timers happen ONLY while the scheduler runs.
//
// That is what makes
//
//	net.Heal(alice, bob)
//	net.RunUntilQuiescent(time.Minute)
//
// correct with nothing between the lines. The tempting alternative — having
// Heal enqueue a "reconnect" event — turns every test into a guess about how
// much to drain, because the caller can no longer tell whether the link is up
// yet from anything it can observe. So mutators write link state under the lock
// and return; the only concession is a flag the scheduler notices on its next
// step, so that traffic parked against a down link resumes without the caller
// having to know it was parked.

const (
	// defaultLatency is what a link costs before anyone configures it. Fixed
	// rather than jittered so that a test which never calls SetLatency has a
	// trace it can read at a glance.
	defaultLatency = 10 * time.Millisecond

	// relayExtra is the surcharge on a relayed path (DESIGN.md §13.2: "sim path
	// type = relay, higher latency, no migration"). Relaying is the difference
	// between "working" and "working but every message pays a round trip
	// through Frankfurt", and §14.1 insists the two not be collapsed.
	relayExtra = 40 * time.Millisecond

	// defaultMTU bounds a datagram. Datagrams carry one Status hint (§8.2), so
	// this is generous; the point of the limit is that oversize returns
	// [transport.ErrTooLarge] rather than fragmenting.
	defaultMTU = 1200

	// retryMin and retryMax bound the retransmit backoff for stream data lost
	// to a link's drop rate. Streams are reliable, so loss costs latency, never
	// bytes. The ceiling is below §8.3's 30s anti-entropy interval on purpose:
	// a link that heals must not owe the caller a longer drain than the
	// protocol's own backstop would.
	retryMin = 10 * time.Millisecond
	retryMax = 2 * time.Second

	// maxTrace bounds retained history so a nightly long-run does not grow
	// without limit. The tail is the diagnostic (§13.1), so the head is what
	// gets dropped.
	maxTrace = 1 << 20
)

// simEpoch is the wall-clock origin virtual time is reported against. It is a
// constant so that [Net.Now] is a pure function of the events run, which is the
// whole point.
var simEpoch = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

// Net is the simulated network. Every endpoint in one test shares one.
//
// # The scheduler rule
//
// Mutators — [Net.Partition], [Net.Heal], [Net.Offline], [Net.SetLatency] and
// the rest — change state immediately on return and queue nothing. Delivery,
// retransmission, and timers happen only while [Net.Run] or
// [Net.RunUntilQuiescent] is executing. Nothing moves on the wire when the
// scheduler is not running (DESIGN.md §13.1).
//
// # Determinism
//
// Given the same seed and the same sequence of calls, two runs produce a
// byte-identical trace. Every decision the simulator makes — latency, loss,
// duplication, reorder jitter, corruption — is drawn from one seeded PCG
// generator consumed only by the scheduler, single-threaded, under one mutex.
// Ties in the event queue break on (scheduled time, monotonic sequence number)
// and never on insertion race; no map is ever iterated to reach a decision.
//
// The one thing Net cannot make deterministic is the caller: two goroutines
// racing to Write decide their own order. Drive the simulation from one
// goroutine and the trace is reproducible from the seed alone.
type Net struct {
	mu sync.Mutex

	seed uint64
	rng  *rand.Rand

	// now is virtual time since simEpoch. It only ever advances inside the
	// scheduler.
	now time.Duration

	// seq is the event queue's tie-break. Monotonic, assigned under mu, so two
	// events scheduled for the same instant run in the order they were created
	// rather than in whatever order the heap happens to hold them.
	seq   uint64
	queue eventQueue

	endpoints map[transport.EndpointID]*endpoint
	// order is the deterministic iteration order for endpoints. Ranging the map
	// would be a coin flip baked into the trace.
	order []*endpoint

	links map[linkKey]*link

	// parked holds traffic that met a down link. It is a slice, not a map, so
	// that re-arming after a heal happens in a fixed order.
	parked []*packet
	// dirty is set by every mutator and cleared by the scheduler, which is how
	// a heal resumes parked traffic without the mutator itself queueing
	// anything.
	dirty bool

	datagramDrop float64
	mtu          int
	nextStream   uint64

	trace        []Event
	traceDropped int

	// wake is closed and replaced whenever anything a blocked reader might be
	// waiting for changes. A channel rather than a sync.Cond because the
	// blocking sites take a context and must honour its cancellation.
	wake chan struct{}
}

// NewNet builds a simulated network. Every endpoint in one test shares one Net,
// because a fault is a property of the link between two endpoints and there is
// nowhere else for it to live.
//
// The seed is the reproduction handle: a failing test prints [Net.Reproduce]
// and `ALLONS_SEED=… go test -run …` replays it exactly (DESIGN.md §13.2).
func NewNet(seed uint64) *Net {
	return &Net{
		seed:      seed,
		rng:       rand.New(rand.NewPCG(seed, seed^0x9e3779b9)),
		endpoints: make(map[transport.EndpointID]*endpoint),
		links:     make(map[linkKey]*link),
		mtu:       defaultMTU,
		wake:      make(chan struct{}),
	}
}

// SeedFromEnv returns the seed named by ALLONS_SEED, or a fresh random one.
//
// It is the counterpart to [Net.Reproduce]: a test picks a random seed, prints
// it on failure, and the developer pastes it back (DESIGN.md §13.2).
func SeedFromEnv() uint64 {
	if s := os.Getenv("ALLONS_SEED"); s != "" {
		if v, err := strconv.ParseUint(s, 10, 64); err == nil {
			return v
		}
	}
	// rand.Uint64 from the global source, not time.Now: choosing a seed is the
	// one decision outside the simulation, and it should not look like a clock
	// read to anyone auditing this file for them.
	return rand.Uint64()
}

// Seed returns the seed this network was built with.
func (n *Net) Seed() uint64 { return n.seed }

// Reproduce returns the environment assignment that replays this run, in the
// form DESIGN.md §13.1's failure output prints it.
func (n *Net) Reproduce() string { return "ALLONS_SEED=" + strconv.FormatUint(n.seed, 10) }

// Now reports virtual time. It moves only while the scheduler runs.
func (n *Net) Now() time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	return simEpoch.Add(n.now)
}

// Elapsed reports virtual time since the network was created.
func (n *Net) Elapsed() time.Duration {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.now
}

// NowAt reports virtual time as one endpoint believes it to be, including any
// skew set by [Net.SetSkew].
//
// This is the injection point for DESIGN.md §13.2's clock-skew row: the harness
// feeds it to that replica's HLC source, so a peer whose clock is eight hours
// wrong exercises §7.2's causality rules rather than the machine's own clock.
func (n *Net) NowAt(id transport.EndpointID) time.Time {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ep := n.endpoints[id]; ep != nil {
		return simEpoch.Add(n.now + ep.skew)
	}
	return simEpoch.Add(n.now)
}

// Pending reports how many events are scheduled but not yet run. Zero means
// quiescent.
//
// It is also how a test asserts the scheduler rule: a mutator must leave this
// number unchanged, because a mutator that queued anything would be a mutator
// whose effect the caller cannot see until it drains (DESIGN.md §13.1).
func (n *Net) Pending() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.queue)
}

// Parked reports how many reliable packets are waiting for a link to come back.
func (n *Net) Parked() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.parked)
}

// Endpoint returns a fresh endpoint on this net.
//
// Its [transport.EndpointID] is derived from the seed and the endpoint's index,
// so identities are stable across runs and a trace from one run names the same
// peers as a trace from the next.
func (n *Net) Endpoint() transport.Transport {
	n.mu.Lock()
	defer n.mu.Unlock()

	idx := len(n.order)
	ep := &endpoint{
		net:  n,
		id:   deriveEndpointID(n.seed, idx),
		name: fmt.Sprintf("ep%d", idx),
	}
	n.endpoints[ep.id] = ep
	n.order = append(n.order, ep)
	return ep
}

// Name gives an endpoint a readable label for the trace. "alice" reads; a
// 32-byte hex identifier does not, and DESIGN.md §13.1's failure output is
// written in names.
func (n *Net) Name(id transport.EndpointID, name string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ep := n.endpoints[id]; ep != nil {
		ep.name = name
	}
}

// Addr returns the address of an endpoint on this net, for [transport.Transport.Dial].
func (n *Net) Addr(id transport.EndpointID) transport.Addr {
	return transport.Addr{Endpoint: id}
}

// deriveEndpointID makes an endpoint identity a pure function of (seed, index).
// A random identity would leak into every trace comparison and make the
// determinism test assert nothing.
func deriveEndpointID(seed uint64, idx int) transport.EndpointID {
	var in [24]byte
	copy(in[:8], "allonsEP")
	binary.LittleEndian.PutUint64(in[8:16], seed)
	binary.LittleEndian.PutUint64(in[16:24], uint64(idx))
	return transport.EndpointID(blake3.Sum256(in[:]))
}

// ── the event queue ─────────────────────────────────────────────────────────

// event is one thing the scheduler will do at one instant of virtual time.
type event struct {
	at   time.Duration
	seq  uint64
	kind string
	run  func()
}

// eventQueue is a binary heap ordered by (at, seq).
//
// Hand-rolled rather than container/heap because the ordering is the
// determinism contract and it should be readable in one screen: ties break on a
// monotonic sequence number assigned at insert, never on heap geometry.
type eventQueue []event

func (q eventQueue) less(i, j int) bool {
	if q[i].at != q[j].at {
		return q[i].at < q[j].at
	}
	return q[i].seq < q[j].seq
}

func (q *eventQueue) push(e event) {
	*q = append(*q, e)
	i := len(*q) - 1
	for i > 0 {
		parent := (i - 1) / 2
		if !q.less(i, parent) {
			break
		}
		(*q)[i], (*q)[parent] = (*q)[parent], (*q)[i]
		i = parent
	}
}

func (q eventQueue) peek() (event, bool) {
	if len(q) == 0 {
		return event{}, false
	}
	return q[0], true
}

func (q *eventQueue) pop() event {
	old := *q
	top := old[0]
	last := len(old) - 1
	old[0] = old[last]
	old[last] = event{}
	*q = old[:last]

	i, size := 0, last
	for {
		l, r, smallest := 2*i+1, 2*i+2, i
		if l < size && q.less(l, smallest) {
			smallest = l
		}
		if r < size && q.less(r, smallest) {
			smallest = r
		}
		if smallest == i {
			break
		}
		(*q)[i], (*q)[smallest] = (*q)[smallest], (*q)[i]
		i = smallest
	}
	return top
}

// at schedules fn to run after delay of virtual time. Callers hold mu.
func (n *Net) at(delay time.Duration, kind string, fn func()) {
	if delay < 0 {
		delay = 0
	}
	n.seq++
	n.queue.push(event{at: n.now + delay, seq: n.seq, kind: kind, run: fn})
}

// ── running the scheduler ───────────────────────────────────────────────────

// Run advances the virtual clock by until, running everything scheduled within
// that window, and returns the number of events it ran.
//
// The clock ends at exactly start+until whether or not the queue emptied, so a
// caller can advance 120 days past an offline peer in constant wall time: with
// nothing queued the scheduler jumps straight to the deadline rather than
// ticking towards it.
func (n *Net) Run(until time.Duration) int {
	n.mu.Lock()
	defer n.mu.Unlock()

	// Virtual time is monotonic. A negative window runs whatever is already due
	// rather than rewinding, because a clock that can go backwards makes every
	// timestamp in the trace a lie.
	until = max(until, 0)
	deadline := n.now + until
	ran := 0
	for {
		if n.dirty {
			n.rearmLocked()
		}
		e, ok := n.queue.peek()
		if !ok || e.at > deadline {
			break
		}
		n.queue.pop()
		n.now = e.at
		e.run()
		ran++
	}
	n.now = deadline
	n.broadcastLocked()
	return ran
}

// RunUntilQuiescent runs until the network has nothing left to do, and reports
// whether it got there within max of virtual time.
//
// Quiescent means the event queue is empty: nothing is in flight and no timer
// is armed. Traffic parked against a partitioned link does not count as busy —
// a partitioned network genuinely is settled, and pretending otherwise would
// make [Drain]-style helpers hang on exactly the scenario they exist to test.
// A link that is still retransmitting does count, so a fully lossy link makes
// this return false at the deadline rather than spinning forever.
func (n *Net) RunUntilQuiescent(max time.Duration) bool {
	n.mu.Lock()
	defer n.mu.Unlock()

	if max < 0 {
		max = 0
	}
	deadline := n.now + max
	for {
		if n.dirty {
			n.rearmLocked()
		}
		e, ok := n.queue.peek()
		if !ok {
			n.broadcastLocked()
			return true
		}
		if e.at > deadline {
			n.now = deadline
			n.broadcastLocked()
			return false
		}
		n.queue.pop()
		n.now = e.at
		e.run()
	}
}

// rearmIfDirty is the scheduler's side of the mutator rule: a mutator flips a
// flag and returns, and the next scheduler step re-offers everything parked
// against a link that has since come up. The mutator queues nothing, so its
// effect is observable the instant it returns, and no traffic is stranded.
func (n *Net) rearmLocked() {
	n.dirty = false
	if len(n.parked) == 0 {
		return
	}
	// Detached before iterating, because transmitLocked may park a packet again
	// and appending to the slice being ranged over is how a re-arm quietly
	// loses traffic. Order is preserved: these are all scheduled at the same
	// instant, so their sequence numbers are what breaks the tie.
	items := n.parked
	n.parked = nil
	for _, p := range items {
		if !n.upLocked(p.from, p.to) {
			n.parked = append(n.parked, p)
			continue
		}
		n.record(Event{Kind: KindResume, From: p.from, To: p.to, Stream: p.streamID(),
			Seq: p.seq, SeqSet: p.kind == pktData, Bytes: len(p.payload)})
		n.transmitLocked(p, 0)
	}
}

// ── waiting ─────────────────────────────────────────────────────────────────

// waitLocked returns a channel closed by the next state change. The caller
// releases mu, selects on it alongside its context, and re-checks.
func (n *Net) waitLocked() chan struct{} { return n.wake }

// broadcastLocked wakes every blocked reader. Closing and replacing a channel
// rather than signalling a sync.Cond, so the blocking sites can select on a
// context at the same time.
func (n *Net) broadcastLocked() {
	close(n.wake)
	n.wake = make(chan struct{})
}
