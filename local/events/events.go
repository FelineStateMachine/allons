// Package events is the change-notification bus that sits between a committed
// transaction and the WebView.
//
// Its whole reason to exist is coalescing. A remote sync burst applies
// thousands of operations in a few hundred milliseconds; forwarding one DOM
// event per operation would turn a background catch-up into a UI freeze. So
// publishes are merged per topic and delivered on a trailing-edge debounce
// with a hard ceiling (DESIGN.md §11.3).
//
// The bus imports nothing outside the standard library, and in particular not
// the local package that owns it — local depends on this, never the reverse.
package events

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Event is one coalesced change notification, as delivered to a subscriber and
// to the bound emitter.
//
// Detail is shared by every recipient of a single Event. Treat it as read-only:
// mutating it would corrupt what the other subscribers see.
type Event struct {
	// Topic is the change topic, e.g. "local:notes-changed".
	Topic string
	// Detail is the payload that crosses to the WebView.
	Detail Detail
}

// Detail is the payload shape the bridge JS expects verbatim (DESIGN.md
// §11.3). The field names and the omitempty behaviour are part of the wire
// contract with /_allons/bridge.js, not an implementation detail.
type Detail struct {
	// Workspace scopes the event. The bridge drops events for a workspace
	// that is not the visible one, so a background workspace ingesting a
	// large catch-up never thrashes the UI.
	Workspace string `json:"workspace,omitempty"`
	// Entities lists the rows that changed.
	Entities []string `json:"entities,omitempty"`
	// Fields lists the fields that changed, for conditional refresh.
	Fields []string `json:"fields,omitempty"`
	// Origin identifies the mutation that caused this change, when there is
	// exactly one. Nil means "no single origin", which the bridge reads as
	// "dispatch" — see the merge rules on Publish.
	Origin *Origin `json:"origin,omitempty"`
}

// Origin identifies the replica and HTTP request that caused a change, so the
// window that made the mutation can suppress its own echo (DESIGN.md §11.3).
type Origin struct {
	// Replica is the device that authored the operation.
	Replica string `json:"replica,omitempty"`
	// Request is the X-Allons-Request id of the mutation, which is what the
	// bridge matches against the response's X-Allons-Echo verdict.
	Request string `json:"request,omitempty"`
}

// Default coalescing parameters (DESIGN.md §11.3). The debounce is short
// enough that a single local mutation still feels immediate, and the ceiling
// is what keeps a sustained remote burst from starving the UI of updates
// entirely — without it, a stream of operations arriving every 79 ms would
// reset the trailing edge forever.
const (
	DefaultDebounce = 80 * time.Millisecond
	DefaultMaxHold  = 500 * time.Millisecond
	DefaultBuffer   = 64
)

// idleInterval is how long the dispatch loop parks when nothing is pending.
// It is not a deadline for anything; Publish, Flush, and Close all wake the
// loop directly.
const idleInterval = time.Hour

// Options configures a Bus. The zero value is valid and gives the defaults
// from DESIGN.md §11.3.
type Options struct {
	// Debounce is the trailing-edge window per topic. Non-positive means
	// DefaultDebounce.
	Debounce time.Duration
	// MaxHold caps how long a topic can be held back by a sustained stream
	// of publishes. Non-positive means DefaultMaxHold.
	MaxHold time.Duration
	// Buffer is the per-subscriber channel capacity. Non-positive means
	// DefaultBuffer.
	Buffer int
	// Now is the clock. Tests inject one so coalescing can be driven
	// deterministically rather than by sleeping. Nil means time.Now.
	Now func() time.Time
}

// Bus coalesces change notifications and fans them out to Go subscribers and
// to the Wails runtime.
//
// The zero value is not usable; call NewBus.
type Bus struct {
	debounce time.Duration
	maxHold  time.Duration
	buffer   int
	now      func() time.Time

	// mu guards the coalescing window only, so a slow subscriber cannot
	// hold up a Publish on the commit path.
	mu      sync.Mutex
	pending map[coalesceKey]*pendingEvent
	closed  bool

	// subMu is held for reading during fan-out, which is what makes closing
	// a subscriber channel in Unsubscribe safe against a concurrent send.
	subMu sync.RWMutex
	subs  map[*subscriber]struct{}

	emitMu sync.RWMutex
	emit   func(topic string, detail Detail)

	dropped atomic.Uint64

	kick    chan struct{}
	flushCh chan chan struct{}
	stopCh  chan struct{}
	done    chan struct{}
	once    sync.Once
}

// coalesceKey is the coalescing unit. Workspace is part of it because merging
// two workspaces' changes into one event would either leak a background
// workspace's activity into the visible UI or, worse, get the whole merged
// event filtered out by the bridge's workspace check.
type coalesceKey struct {
	topic     string
	workspace string
}

type pendingEvent struct {
	topic     string
	workspace string
	entities  map[string]struct{}
	fields    map[string]struct{}
	origin    *Origin
	originSet bool
	// conflicted records that two different origins have already been
	// merged, so a third publish carrying one of them cannot resurrect it.
	conflicted bool

	first time.Time // for MaxHold
	last  time.Time // for Debounce
}

type subscriber struct {
	topic  string // "" subscribes to every topic
	ch     chan Event
	closed bool // guarded by Bus.subMu
}

// NewBus starts a bus. The caller must Close it; DESIGN.md §16.4 puts that
// flush between the transport shutdown and the WAL checkpoint.
func NewBus(opts Options) *Bus {
	b := &Bus{
		debounce: opts.Debounce,
		maxHold:  opts.MaxHold,
		buffer:   opts.Buffer,
		now:      opts.Now,
		pending:  make(map[coalesceKey]*pendingEvent),
		subs:     make(map[*subscriber]struct{}),
		kick:     make(chan struct{}, 1),
		flushCh:  make(chan chan struct{}),
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
	}
	if b.debounce <= 0 {
		b.debounce = DefaultDebounce
	}
	if b.maxHold <= 0 {
		b.maxHold = DefaultMaxHold
	}
	if b.buffer <= 0 {
		b.buffer = DefaultBuffer
	}
	if b.now == nil {
		b.now = time.Now
	}
	// A ceiling below the debounce would defeat the debounce entirely, so
	// treat it as the ceiling the caller must have meant.
	if b.maxHold < b.debounce {
		b.maxHold = b.debounce
	}
	go b.run()
	return b
}

// Publish records a change. It never blocks on a subscriber and never emits
// synchronously: the event joins the coalescing window for its (topic,
// workspace) and is delivered when the window closes.
//
// Merging is a union of Entities and Fields, de-duplicated and sorted so that
// what a subscriber sees does not depend on map iteration order.
//
// Origin is dropped when two publishes disagree about it. A merged event has
// no single origin, and claiming one would let the bridge suppress the echo
// for a change the response never rendered — the user would be left looking at
// data that silently did not update. A redundant refresh is the cheaper
// mistake (DESIGN.md §11.3), so the tie always goes to dropping Origin.
//
// Publish after Close is a no-op.
func (b *Bus) Publish(topic string, d Detail) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	now := b.now()
	k := coalesceKey{topic: topic, workspace: d.Workspace}
	p := b.pending[k]
	if p == nil {
		p = &pendingEvent{topic: topic, workspace: d.Workspace, first: now}
		b.pending[k] = p
	}
	p.last = now
	p.merge(d)
	b.mu.Unlock()

	// Buffered depth 1: the loop only needs to know that the window changed,
	// not how many times.
	select {
	case b.kick <- struct{}{}:
	default:
	}
}

// Subscribe returns a channel of events for one topic, or for every topic when
// topic is "". The returned function unsubscribes and closes the channel; it
// is safe to call any number of times, and from any goroutine.
//
// The channel is buffered (Options.Buffer). A subscriber that falls behind has
// events dropped rather than back-pressuring the bus — a stalled UI must never
// stall replication. Dropped counts those losses.
//
// Subscribing to a closed bus returns an already-closed channel.
func (b *Bus) Subscribe(topic string) (<-chan Event, func()) {
	s := &subscriber{topic: topic, ch: make(chan Event, b.buffer)}

	b.mu.Lock()
	closed := b.closed
	b.mu.Unlock()
	if closed {
		close(s.ch)
		s.closed = true
		return s.ch, func() {}
	}

	b.subMu.Lock()
	b.subs[s] = struct{}{}
	b.subMu.Unlock()

	return s.ch, func() { b.drop(s) }
}

func (b *Bus) drop(s *subscriber) {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	delete(b.subs, s)
	close(s.ch)
}

// BindEmitter installs the function that pushes an event to the Wails runtime.
// The Wails adapter calls this from the startup callback, once the WebView
// context exists (DESIGN.md §11.3).
//
// Nothing is replayed on bind. Events that already went out before the WebView
// loaded described a UI that did not exist yet, and re-firing them would only
// trigger refreshes of fragments the initial page render already produced.
// Passing nil detaches the emitter.
func (b *Bus) BindEmitter(fn func(topic string, detail Detail)) {
	b.emitMu.Lock()
	b.emit = fn
	b.emitMu.Unlock()
}

// Flush delivers everything currently pending, without waiting for the
// debounce, and returns once delivery has happened. Anything published before
// the call is included.
//
// This is what makes the bus testable without sleeping, and it is what
// App.Close calls so a mutation committed microseconds before quit still
// reaches the UI.
func (b *Bus) Flush() {
	ack := make(chan struct{})
	select {
	case b.flushCh <- ack:
		<-ack
	case <-b.done:
		// Already stopped, and Close flushed on the way out.
	}
}

// Close flushes, stops the dispatch loop, and closes every subscriber channel
// so a `for range` over one terminates. It is idempotent, and safe to call
// concurrently with Publish.
func (b *Bus) Close() {
	b.once.Do(func() {
		// Marked closed before the final flush so that a publish racing
		// shutdown is refused rather than half-delivered.
		b.mu.Lock()
		b.closed = true
		b.mu.Unlock()

		close(b.stopCh)
		<-b.done

		b.subMu.Lock()
		for s := range b.subs {
			s.closed = true
			close(s.ch)
			delete(b.subs, s)
		}
		b.subMu.Unlock()
	})
}

// Dropped returns the total number of per-subscriber deliveries abandoned
// because that subscriber's buffer was full. It is a diagnostic counter: a
// non-zero value means some consumer is not keeping up, not that data was lost
// — the durable state is in SQLite, and the next event re-triggers the refresh.
func (b *Bus) Dropped() uint64 { return b.dropped.Load() }

// ── dispatch ────────────────────────────────────────────────────────────────

// run is the only goroutine that delivers, which is what gives subscribers a
// stable event order without a lock around the emitter.
func (b *Bus) run() {
	defer close(b.done)

	t := time.NewTimer(idleInterval)
	defer t.Stop()

	for {
		t.Reset(b.untilNextDeadline())
		select {
		case <-b.kick:
			// A publish changed the window; recompute the deadline.
		case <-t.C:
			b.deliver(b.take(false))
		case ack := <-b.flushCh:
			b.deliver(b.take(true))
			close(ack)
		case <-b.stopCh:
			b.deliver(b.take(true))
			return
		}
	}
}

// untilNextDeadline is how long the loop may park before some pending topic is
// due. Zero means something is due now.
func (b *Bus) untilNextDeadline() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return idleInterval
	}
	now := b.now()
	next := time.Duration(-1)
	for _, p := range b.pending {
		d := p.deadline(b.debounce, b.maxHold).Sub(now)
		if d < 0 {
			d = 0
		}
		if next < 0 || d < next {
			next = d
		}
	}
	return next
}

// take removes and materialises the pending events that are due, or all of
// them when all is set.
func (b *Bus) take(all bool) []Event {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.pending) == 0 {
		return nil
	}
	now := b.now()
	out := make([]Event, 0, len(b.pending))
	for k, p := range b.pending {
		if !all && p.deadline(b.debounce, b.maxHold).After(now) {
			continue
		}
		out = append(out, p.event())
		delete(b.pending, k)
	}
	// Map order is not an order. Sorting keeps a multi-topic flush
	// reproducible, which is the difference between a test that fails and a
	// test that fails sometimes.
	sort.Slice(out, func(i, j int) bool {
		if out[i].Topic != out[j].Topic {
			return out[i].Topic < out[j].Topic
		}
		return out[i].Detail.Workspace < out[j].Detail.Workspace
	})
	return out
}

func (b *Bus) deliver(evs []Event) {
	if len(evs) == 0 {
		return
	}

	b.subMu.RLock()
	for _, ev := range evs {
		for s := range b.subs {
			if s.topic != "" && s.topic != ev.Topic {
				continue
			}
			select {
			case s.ch <- ev:
			default:
				b.dropped.Add(1)
			}
		}
	}
	b.subMu.RUnlock()

	b.emitMu.RLock()
	emit := b.emit
	b.emitMu.RUnlock()
	if emit == nil {
		return
	}
	for _, ev := range evs {
		emit(ev.Topic, ev.Detail)
	}
}

// ── coalescing ──────────────────────────────────────────────────────────────

func (p *pendingEvent) merge(d Detail) {
	p.entities = addAll(p.entities, d.Entities)
	p.fields = addAll(p.fields, d.Fields)

	if !p.originSet {
		p.originSet = true
		p.origin = cloneOrigin(d.Origin)
		return
	}
	if p.conflicted {
		return
	}
	if !sameOrigin(p.origin, d.Origin) {
		p.origin = nil
		p.conflicted = true
	}
}

// deadline is the earlier of the trailing edge and the hard ceiling.
func (p *pendingEvent) deadline(debounce, maxHold time.Duration) time.Time {
	trailing := p.last.Add(debounce)
	ceiling := p.first.Add(maxHold)
	if ceiling.Before(trailing) {
		return ceiling
	}
	return trailing
}

func (p *pendingEvent) event() Event {
	return Event{
		Topic: p.topic,
		Detail: Detail{
			Workspace: p.workspace,
			Entities:  sortedKeys(p.entities),
			Fields:    sortedKeys(p.fields),
			Origin:    cloneOrigin(p.origin),
		},
	}
}

func addAll(set map[string]struct{}, vs []string) map[string]struct{} {
	for _, v := range vs {
		if v == "" {
			continue
		}
		if set == nil {
			set = make(map[string]struct{}, len(vs))
		}
		set[v] = struct{}{}
	}
	return set
}

// sortedKeys returns nil rather than an empty slice, so the omitempty tags in
// Detail keep absent sets out of the JSON entirely.
func sortedKeys(set map[string]struct{}) []string {
	if len(set) == 0 {
		return nil
	}
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func cloneOrigin(o *Origin) *Origin {
	if o == nil {
		return nil
	}
	c := *o
	return &c
}

// sameOrigin compares by value. A nil origin (a remote change) is not the same
// as any local origin, which is exactly the case that must not be suppressed.
func sameOrigin(a, b *Origin) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return *a == *b
	}
}
