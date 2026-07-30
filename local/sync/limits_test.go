package sync

import (
	"context"
	"testing"
	"time"
)

// The two primitives DESIGN.md §8.4's backpressure is built from, tested where
// their boundaries are: what happens exactly at the ceiling, and what happens to
// something bigger than the ceiling.

// The gate's whole purpose is to stop admitting work. Asserting that it *blocks*
// is therefore the test — a gate that counted correctly and never blocked would
// satisfy every assertion about its arithmetic and none about its job.
func TestInflightGateStopsAdmittingAtTheCeiling(t *testing.T) {
	g := newInflightGate(10)
	ctx := context.Background()

	if !g.acquire(ctx, 6) {
		t.Fatal("the first batch was refused with the gate empty")
	}
	if !g.acquire(ctx, 4) {
		t.Fatal("a batch that exactly fills the gate was refused")
	}
	if held, peak := g.stats(); held != 10 || peak != 10 {
		t.Fatalf("held=%d peak=%d, want the gate full at 10", held, peak)
	}

	// The eleventh operation has nowhere to go, so whoever is reading the wire
	// parks here and the sender's flow control does the rest.
	admitted := make(chan bool, 1)
	go func() { admitted <- g.acquire(ctx, 1) }()
	select {
	case <-admitted:
		t.Fatal("the gate admitted an operation past its ceiling")
	case <-time.After(20 * time.Millisecond):
	}

	// A batch becoming durable is what makes room, and nothing else does.
	g.release(4)
	select {
	case ok := <-admitted:
		if !ok {
			t.Fatal("the waiter was refused rather than admitted after room appeared")
		}
	case <-time.After(time.Second):
		t.Fatal("releasing a batch did not wake the waiting reader")
	}
}

// A batch larger than the whole ceiling must still get through when nothing else
// is held. Without the exception the limit does not throttle, it deadlocks — and
// a peer sending one legal frame bigger than a small configured ceiling would
// wait forever for room that cannot exist.
func TestInflightGateAdmitsABatchBiggerThanItself(t *testing.T) {
	g := newInflightGate(4)
	if !g.acquire(context.Background(), 100) {
		t.Fatal("an oversized batch was not admitted into an empty gate")
	}
	if held, _ := g.stats(); held != 100 {
		t.Fatalf("held=%d, want the whole batch charged", held)
	}
}

// A cancelled context must not leave a reader parked in the gate, or a closing
// session hangs on a peer that has stopped acknowledging.
func TestInflightGateReleasesWaitersOnCancellation(t *testing.T) {
	g := newInflightGate(1)
	if !g.acquire(context.Background(), 1) {
		t.Fatal("the gate refused its first operation")
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan bool, 1)
	go func() { done <- g.acquire(ctx, 1) }()
	cancel()

	select {
	case ok := <-done:
		if ok {
			t.Fatal("a cancelled acquire reported success")
		}
	case <-time.After(time.Second):
		t.Fatal("cancelling the context left a reader parked in the gate")
	}
}

// clock is a hand-wound clock, so a rate limit measured in bytes per hour can be
// driven to its limit in a test that takes no time at all.
type clock struct{ at time.Time }

func (c *clock) now() time.Time      { return c.at }
func (c *clock) add(d time.Duration) { c.at = c.at.Add(d) }

// DESIGN.md §16.1a's rule, asserted: PeerBytesPerHour *delays* and never
// rejects. There is no error return to test — the shape of `take` is the
// guarantee — so what this drives is that the delay is proportional to the debt
// and that the budget comes back with time.
func TestThrottleDelaysInProportionToTheDebt(t *testing.T) {
	c := &clock{at: time.Unix(1, 0)}
	// 3 600 000 bytes per hour is 1 000 bytes a second, and one second of burst.
	th := newThrottle(3_600_000, time.Second, c.now)

	if wait := th.take(1000); wait != 0 {
		t.Fatalf("spending exactly the burst waited %s, want none", wait)
	}
	// Twice the burst again, with an empty bucket: two seconds of debt.
	if wait := th.take(2000); wait < 1900*time.Millisecond || wait > 2100*time.Millisecond {
		t.Fatalf("wait for 2000 bytes of debt = %s, want about 2s", wait)
	}
	if th.delayed() == 0 {
		t.Error("a throttle that has delayed a peer must report it, or the limit is invisible")
	}

	// Waiting refills. A bucket that did not would turn a rate limit into a
	// one-time allowance and stall the session permanently.
	c.add(10 * time.Second)
	if wait := th.take(500); wait != 0 {
		t.Fatalf("after ten idle seconds a 500-byte frame waited %s", wait)
	}
}

// The burst is capped, or a peer that stayed quiet for a month could spend a
// month's budget in one frame — which is the abuse the ceiling exists to bound
// rather than merely to postpone.
func TestThrottleDoesNotAccumulateAnUnboundedBurst(t *testing.T) {
	c := &clock{at: time.Unix(1, 0)}
	th := newThrottle(3_600_000, time.Second, c.now) // 1000 B/s, 1000 B burst

	c.add(time.Hour)
	if wait := th.take(1000); wait != 0 {
		t.Fatalf("one burst's worth waited %s after an idle hour", wait)
	}
	if wait := th.take(1000); wait == 0 {
		t.Fatal("an idle hour bought more than one burst, so the ceiling does not hold")
	}
}

// A zero or negative rate is unlimited, reported as a nil throttle so the hot
// path is a nil check. Nil must be safe to call: the alternative is a branch at
// every call site, and the one that gets forgotten is the one that panics on a
// peer's data.
func TestAnUnlimitedThrottleIsNilAndSafe(t *testing.T) {
	if th := newThrottle(0, time.Minute, time.Now); th != nil {
		t.Fatal("a zero rate should be unlimited")
	}
	var th *throttle
	if wait := th.take(1 << 20); wait != 0 {
		t.Errorf("a nil throttle delayed a megabyte by %s", wait)
	}
	if th.delayed() != 0 {
		t.Error("a nil throttle reported a delay")
	}
}
