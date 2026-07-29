package events

import (
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"
)

// testClock is a manually advanced clock. Coalescing is a function of time, so
// driving it by hand is the only way to assert on it without sleeping and
// without flakes.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *testClock {
	return &testClock{t: time.Date(2026, 2, 11, 9, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// collect drains ch until the bus closes it, and returns everything it saw.
// The goroutine keeps the channel empty, so a test that is not specifically
// about dropping never trips the drop path.
func collect(ch <-chan Event) (*[]Event, *sync.WaitGroup) {
	var (
		mu   sync.Mutex
		got  []Event
		wg   sync.WaitGroup
		outp = &got
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for ev := range ch {
			mu.Lock()
			*outp = append(*outp, ev)
			mu.Unlock()
		}
	}()
	return outp, &wg
}

func TestCoalescesFiveThousandPublishes(t *testing.T) {
	t.Parallel()

	// Real clock and real defaults: this is the DESIGN.md §11.3 claim itself
	// — a remote burst produces a handful of DOM events, not one per op.
	b := NewBus(Options{})
	ch, unsub := b.Subscribe("local:notes-changed")
	defer unsub()
	got, wg := collect(ch)

	const n = 5000
	want := make(map[string]bool, n)
	for i := range n {
		id := fmt.Sprintf("01H8%04d", i)
		want[id] = true
		b.Publish("local:notes-changed", Detail{
			Workspace: "acme",
			Entities:  []string{id},
			Fields:    []string{"title"},
		})
	}
	b.Flush()
	b.Close()
	wg.Wait()

	if len(*got) == 0 {
		t.Fatal("no events delivered")
	}
	if len(*got) > 9 {
		t.Fatalf("coalescing failed: %d events for %d publishes, want single digits", len(*got), n)
	}

	// Coalescing may drop events, but it must never drop information.
	union := make(map[string]bool, n)
	for _, ev := range *got {
		if ev.Detail.Workspace != "acme" {
			t.Fatalf("workspace = %q, want acme", ev.Detail.Workspace)
		}
		for _, e := range ev.Detail.Entities {
			union[e] = true
		}
	}
	if len(union) != n {
		t.Fatalf("entity union has %d ids, want %d", len(union), n)
	}
	for id := range want {
		if !union[id] {
			t.Fatalf("entity %s lost in coalescing", id)
		}
	}
}

func TestFlushDeliversUnionSortedAndDeduplicated(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	ch, unsub := b.Subscribe("local:notes-changed")
	defer unsub()

	b.Publish("local:notes-changed", Detail{Entities: []string{"b", "a"}, Fields: []string{"tags", "title"}})
	b.Publish("local:notes-changed", Detail{Entities: []string{"a", "c"}, Fields: []string{"title"}})
	b.Publish("local:notes-changed", Detail{Entities: []string{"c"}, Fields: []string{"body"}})
	b.Flush()

	ev := recv(t, ch)
	assertStrings(t, "entities", ev.Detail.Entities, []string{"a", "b", "c"})
	assertStrings(t, "fields", ev.Detail.Fields, []string{"body", "tags", "title"})
	assertEmpty(t, ch)
}

func TestTopicsDoNotCoalesceTogether(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	all, unsub := b.Subscribe("")
	defer unsub()

	b.Publish("local:notes-changed", Detail{Entities: []string{"n1"}})
	b.Publish("local:tags-changed", Detail{Entities: []string{"t1"}})
	b.Flush()

	// take sorts by topic, so notes precedes tags.
	first := recv(t, all)
	second := recv(t, all)
	if first.Topic != "local:notes-changed" || second.Topic != "local:tags-changed" {
		t.Fatalf("topics = %q, %q", first.Topic, second.Topic)
	}
	assertStrings(t, "notes entities", first.Detail.Entities, []string{"n1"})
	assertStrings(t, "tags entities", second.Detail.Entities, []string{"t1"})
	assertEmpty(t, all)
}

func TestSubscribeFiltersByTopic(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	notes, unsubNotes := b.Subscribe("local:notes-changed")
	defer unsubNotes()

	b.Publish("local:tags-changed", Detail{Entities: []string{"t1"}})
	b.Flush()
	assertEmpty(t, notes)

	b.Publish("local:notes-changed", Detail{Entities: []string{"n1"}})
	b.Flush()
	if ev := recv(t, notes); ev.Topic != "local:notes-changed" {
		t.Fatalf("topic = %q", ev.Topic)
	}
}

func TestWorkspacesDoNotCoalesceTogether(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	ch, unsub := b.Subscribe("local:notes-changed")
	defer unsub()

	b.Publish("local:notes-changed", Detail{Workspace: "acme", Entities: []string{"a1"}})
	b.Publish("local:notes-changed", Detail{Workspace: "beta", Entities: []string{"b1"}})
	b.Publish("local:notes-changed", Detail{Workspace: "acme", Entities: []string{"a2"}})
	b.Flush()

	first := recv(t, ch)
	second := recv(t, ch)
	if first.Detail.Workspace != "acme" || second.Detail.Workspace != "beta" {
		t.Fatalf("workspaces = %q, %q", first.Detail.Workspace, second.Detail.Workspace)
	}
	assertStrings(t, "acme entities", first.Detail.Entities, []string{"a1", "a2"})
	assertStrings(t, "beta entities", second.Detail.Entities, []string{"b1"})
	assertEmpty(t, ch)
}

func TestOriginKeptWhenIdentical(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	ch, unsub := b.Subscribe("local:notes-changed")
	defer unsub()

	o := &Origin{Replica: "alice", Request: "req_9f4c"}
	b.Publish("local:notes-changed", Detail{Entities: []string{"n1"}, Origin: o})
	b.Publish("local:notes-changed", Detail{Entities: []string{"n2"}, Origin: &Origin{Replica: "alice", Request: "req_9f4c"}})
	b.Flush()

	ev := recv(t, ch)
	if ev.Detail.Origin == nil {
		t.Fatal("origin dropped, but both publishes agreed on it")
	}
	if *ev.Detail.Origin != *o {
		t.Fatalf("origin = %+v, want %+v", *ev.Detail.Origin, *o)
	}
}

func TestOriginDroppedWhenConflicting(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		a, c *Origin
	}{
		{"different request", &Origin{Replica: "alice", Request: "req_1"}, &Origin{Replica: "alice", Request: "req_2"}},
		{"different replica", &Origin{Replica: "alice", Request: "req_1"}, &Origin{Replica: "bob", Request: "req_1"}},
		// The case that matters most: a remote change merged with a local
		// one. Keeping the local origin would suppress the refresh and the
		// remote change would never appear.
		{"local then remote", &Origin{Replica: "alice", Request: "req_1"}, nil},
		{"remote then local", nil, &Origin{Replica: "alice", Request: "req_1"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := newClock()
			b := NewBus(Options{Now: c.Now})
			defer b.Close()

			ch, unsub := b.Subscribe("local:notes-changed")
			defer unsub()

			b.Publish("local:notes-changed", Detail{Entities: []string{"n1"}, Origin: tc.a})
			b.Publish("local:notes-changed", Detail{Entities: []string{"n2"}, Origin: tc.c})
			b.Flush()

			if ev := recv(t, ch); ev.Detail.Origin != nil {
				t.Fatalf("origin = %+v, want nil for a merged event with no single origin", *ev.Detail.Origin)
			}
		})
	}
}

func TestConflictedOriginIsNotResurrected(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	ch, unsub := b.Subscribe("local:notes-changed")
	defer unsub()

	o := &Origin{Replica: "alice", Request: "req_1"}
	b.Publish("local:notes-changed", Detail{Origin: o})
	b.Publish("local:notes-changed", Detail{Origin: &Origin{Replica: "bob", Request: "req_2"}})
	b.Publish("local:notes-changed", Detail{Origin: o})
	b.Flush()

	if ev := recv(t, ch); ev.Detail.Origin != nil {
		t.Fatalf("origin = %+v, want nil once two origins have been merged", *ev.Detail.Origin)
	}
}

func TestDebounceCoalescesUntilTrailingEdge(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Debounce: 80 * time.Millisecond, MaxHold: 500 * time.Millisecond, Now: c.Now})
	defer b.Close()

	ch, unsub := b.Subscribe("local:notes-changed")
	defer unsub()

	// Publishes 40 ms apart keep resetting the trailing edge, so nothing is
	// due until the sequence stops.
	for i := range 5 {
		b.Publish("local:notes-changed", Detail{Entities: []string{fmt.Sprintf("n%d", i)}})
		c.Advance(40 * time.Millisecond)
	}
	assertEmpty(t, ch)

	c.Advance(80 * time.Millisecond)
	b.Flush()
	ev := recv(t, ch)
	assertStrings(t, "entities", ev.Detail.Entities, []string{"n0", "n1", "n2", "n3", "n4"})
}

func TestMaxHoldFlushesUnderSustainedLoad(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Debounce: 80 * time.Millisecond, MaxHold: 500 * time.Millisecond, Now: c.Now})
	defer b.Close()

	ch, unsub := b.Subscribe("local:notes-changed")
	defer unsub()

	// Never idle for a full debounce, so only the ceiling can release this.
	for i := range 20 {
		b.Publish("local:notes-changed", Detail{Entities: []string{fmt.Sprintf("n%d", i)}})
		c.Advance(40 * time.Millisecond)
	}

	// take(false) delivers everything at or past its deadline; the ceiling
	// (first + 500ms) is long past.
	b.deliver(b.take(false))

	ev := recv(t, ch)
	if len(ev.Detail.Entities) == 0 {
		t.Fatal("hard flush produced an empty event")
	}
}

func TestBindEmitterReceivesCoalescedEvents(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	// Published before any emitter exists: the WebView had not loaded, so
	// there was nothing to tell and nothing is buffered for it.
	b.Publish("local:notes-changed", Detail{Entities: []string{"before"}})
	b.Flush()

	var (
		mu   sync.Mutex
		seen []string
	)
	b.BindEmitter(func(topic string, d Detail) {
		mu.Lock()
		seen = append(seen, topic+":"+d.Entities[0])
		mu.Unlock()
	})

	b.Publish("local:notes-changed", Detail{Entities: []string{"after"}})
	b.Flush()

	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 1 || seen[0] != "local:notes-changed:after" {
		t.Fatalf("emitter saw %v, want only the event published after binding", seen)
	}
}

func TestUnsubscribeIsIdempotent(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})
	defer b.Close()

	ch, unsub := b.Subscribe("local:notes-changed")
	unsub()
	unsub()
	unsub()

	if _, ok := <-ch; ok {
		t.Fatal("channel still open after unsubscribe")
	}

	// The bus must survive publishing to a topic nobody listens to.
	b.Publish("local:notes-changed", Detail{Entities: []string{"n1"}})
	b.Flush()
}

func TestUnsubscribeDuringDelivery(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Buffer: 1, Now: c.Now})
	defer b.Close()

	var wg sync.WaitGroup
	for range 8 {
		_, unsub := b.Subscribe("local:notes-changed")
		wg.Add(1)
		go func() {
			defer wg.Done()
			unsub()
			unsub()
		}()
	}
	for range 50 {
		b.Publish("local:notes-changed", Detail{Entities: []string{"n1"}})
		b.Flush()
	}
	wg.Wait()
}

func TestSlowSubscriberIsDroppedNotBlocking(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Buffer: 1, Now: c.Now})
	defer b.Close()

	slow, unsubSlow := b.Subscribe("local:notes-changed")
	defer unsubSlow()
	fast, unsubFast := b.Subscribe("local:notes-changed")
	defer unsubFast()

	// Flush returns only after delivery, so draining `fast` in this goroutine
	// between publishes is deterministic — no timing assumptions anywhere.
	const n = 20
	for i := range n {
		b.Publish("local:notes-changed", Detail{Entities: []string{fmt.Sprintf("n%d", i)}})
		b.Flush() // never reading `slow`, so its buffer of 1 fills at once

		// The whole point: the slow subscriber costs the fast one nothing.
		ev := recv(t, fast)
		assertStrings(t, "fast entities", ev.Detail.Entities, []string{fmt.Sprintf("n%d", i)})
	}

	if got := b.Dropped(); got != n-1 {
		t.Fatalf("Dropped() = %d, want %d", got, n-1)
	}
	if len(slow) != 1 {
		t.Fatalf("slow subscriber buffered %d events, want 1", len(slow))
	}
}

func TestCloseIsIdempotentAndFlushes(t *testing.T) {
	t.Parallel()

	c := newClock()
	b := NewBus(Options{Now: c.Now})

	ch, unsub := b.Subscribe("")
	defer unsub()
	got, wg := collect(ch)

	b.Publish("local:notes-changed", Detail{Entities: []string{"n1"}})
	b.Close()
	b.Close()
	b.Close()
	wg.Wait()

	if len(*got) != 1 {
		t.Fatalf("got %d events, want the pending one flushed by Close", len(*got))
	}

	// Everything is a no-op afterwards rather than a panic; shutdown races
	// should produce quiet, not crashes.
	b.Publish("local:notes-changed", Detail{Entities: []string{"n2"}})
	b.Flush()
	after, unsubAfter := b.Subscribe("")
	defer unsubAfter()
	if _, ok := <-after; ok {
		t.Fatal("Subscribe on a closed bus returned an open channel")
	}
}

func TestConcurrentPublishSubscribeClose(t *testing.T) {
	t.Parallel()

	b := NewBus(Options{Debounce: time.Millisecond, MaxHold: 2 * time.Millisecond, Buffer: 4})

	var wg sync.WaitGroup
	for w := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				b.Publish(fmt.Sprintf("local:t%d-changed", i%3), Detail{
					Workspace: fmt.Sprintf("ws%d", w%2),
					Entities:  []string{fmt.Sprintf("e%d", i)},
					Origin:    &Origin{Replica: "alice", Request: fmt.Sprintf("req_%d", i)},
				})
			}
		}()
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				ch, unsub := b.Subscribe("")
				select {
				case <-ch:
				default:
				}
				unsub()
				unsub()
			}
		}()
	}
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				b.Flush()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		b.Close()
	}()

	wg.Wait()
	b.Close()
}

func TestDetailJSONMatchesBridgeContract(t *testing.T) {
	t.Parallel()

	// The bridge JS reads detail.workspace, detail.entities, detail.fields,
	// and detail.origin.request verbatim (DESIGN.md §11.3).
	d := Detail{
		Workspace: "acme",
		Entities:  []string{"01H8"},
		Fields:    []string{"title", "tags"},
		Origin:    &Origin{Replica: "alice", Request: "req_9f4c"},
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"workspace":"acme","entities":["01H8"],"fields":["title","tags"],"origin":{"replica":"alice","request":"req_9f4c"}}`
	if string(b) != want {
		t.Fatalf("json = %s\nwant  %s", b, want)
	}

	// An empty detail must not emit nulls; the bridge tests truthiness.
	b, err = json.Marshal(Detail{})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "{}" {
		t.Fatalf("empty detail json = %s, want {}", b)
	}
}

func TestOptionsDefaults(t *testing.T) {
	t.Parallel()

	b := NewBus(Options{})
	defer b.Close()

	if b.debounce != DefaultDebounce || b.maxHold != DefaultMaxHold || b.buffer != DefaultBuffer {
		t.Fatalf("defaults = %v/%v/%d", b.debounce, b.maxHold, b.buffer)
	}

	// A ceiling below the trailing edge would make the debounce meaningless.
	c := NewBus(Options{Debounce: 200 * time.Millisecond, MaxHold: 10 * time.Millisecond})
	defer c.Close()
	if c.maxHold != 200*time.Millisecond {
		t.Fatalf("maxHold = %v, want it raised to the debounce", c.maxHold)
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

func recv(t *testing.T, ch <-chan Event) Event {
	t.Helper()
	select {
	case ev, ok := <-ch:
		if !ok {
			t.Fatal("channel closed while waiting for an event")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for an event")
		return Event{}
	}
}

func assertEmpty(t *testing.T, ch <-chan Event) {
	t.Helper()
	select {
	case ev := <-ch:
		t.Fatalf("unexpected event %q %+v", ev.Topic, ev.Detail)
	default:
	}
}

func assertStrings(t *testing.T, what string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s = %v, want %v", what, got, want)
	}
	for i := range got {
		if got[i] != want[i] {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	}
}
