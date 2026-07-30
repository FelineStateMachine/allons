package sync

import (
	"context"
	stdsync "sync"
	"time"
)

// Backpressure, DESIGN.md §8.4.
//
// Two mechanisms live here and they answer different questions.
//
// The **inflight gate** answers "how much unapplied work may this process be
// holding". §8.4 says inbound operations go to a bounded channel of 1 024 and
// that when it is full *we stop reading the stream*, so the transport's own flow
// control carries the pressure back to the sender. The last clause is the whole
// design: the alternative — read everything and queue it — moves a peer's
// backlog into our heap, where it is unbounded and invisible, and the first
// symptom is the process being killed rather than a transfer being slow.
//
// The **byte throttle** answers "how fast may this peer feed us at all".
// §16.1's PeerBytesPerHour is a receiver-side rate limit per replica, and
// §16.1a is explicit about what that is allowed to mean: it *delays* an
// operation and never rejects one, which is why it may be local configuration
// while anything that could quarantine must be replicated policy. Two replicas
// with different throttles converge; two with different rejection rules do not.

// inflightGate bounds how many operations have been read from the wire and not
// yet made durable.
//
// It counts operations rather than frames or bytes because that is the unit
// §8.4 states, and because it is the unit the cost is in: an operation's cost is
// a reducer call, and a thousand small ones are the same amount of work whatever
// they weigh.
type inflightGate struct {
	cap int

	mu   stdsync.Mutex
	cond *stdsync.Cond
	held int
	// peak is the high-water mark, kept for the diagnostic in PeerStatus: "this
	// session hit its ceiling" is the difference between a slow peer and a slow
	// disk.
	peak int
}

func newInflightGate(capacity int) *inflightGate {
	g := &inflightGate{cap: max(capacity, 1)}
	g.cond = stdsync.NewCond(&g.mu)
	return g
}

// acquire blocks until n operations fit, then charges them. It reports false if
// ctx ended first.
//
// A batch larger than the whole budget is admitted when nothing else is held.
// Without that exception a peer sending a legal frame bigger than a
// small configured ceiling would wedge forever, waiting for room that cannot
// exist — a limit that deadlocks rather than throttles is worse than no limit,
// and the ceiling's job is to bound *accumulation*, not to veto one frame.
func (g *inflightGate) acquire(ctx context.Context, n int) bool {
	if n <= 0 {
		return true
	}
	stop := context.AfterFunc(ctx, func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.cond.Broadcast()
	})
	defer stop()

	g.mu.Lock()
	defer g.mu.Unlock()
	for {
		if ctx.Err() != nil {
			return false
		}
		if g.held == 0 || g.held+n <= g.cap {
			g.held += n
			g.peak = max(g.peak, g.held)
			return true
		}
		g.cond.Wait()
	}
}

// release returns n operations' worth of budget.
func (g *inflightGate) release(n int) {
	if n <= 0 {
		return
	}
	g.mu.Lock()
	g.held -= max(0, n)
	if g.held < 0 {
		g.held = 0
	}
	g.mu.Unlock()
	g.cond.Broadcast()
}

// stats reports the current and peak charge.
func (g *inflightGate) stats() (held, peak int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.held, g.peak
}

// throttle is a token bucket over received bytes: DESIGN.md §16.1's
// PeerBytesPerHour, enforced on the receiving side.
type throttle struct {
	// rate is bytes per second, derived from the per-hour figure because that is
	// the unit the accounting is done in.
	rate     float64
	capacity float64
	now      func() time.Time

	mu     stdsync.Mutex
	tokens float64
	last   time.Time
	// waited accumulates how long this throttle has delayed the peer, which is
	// what makes the limit visible in PeerStatus rather than merely felt.
	waited time.Duration
}

// newThrottle builds a bucket at bytesPerHour with burst worth of it spendable
// at once. A non-positive rate means unlimited, reported as a nil throttle so
// the hot path is a nil check rather than a branch on a sentinel.
func newThrottle(bytesPerHour int64, burst time.Duration, now func() time.Time) *throttle {
	if bytesPerHour <= 0 {
		return nil
	}
	rate := float64(bytesPerHour) / time.Hour.Seconds()
	capacity := rate * burst.Seconds()
	if capacity <= 0 {
		capacity = rate
	}
	return &throttle{
		rate:     rate,
		capacity: capacity,
		now:      now,
		tokens:   capacity,
		last:     now(),
	}
}

// take charges n bytes and returns how long the caller must wait before it may
// treat them as received.
//
// It returns a duration rather than sleeping so the caller keeps ownership of
// cancellation, and so a test can observe the delay the limit demands instead of
// inferring it from wall time.
func (t *throttle) take(n int) time.Duration {
	if t == nil || n <= 0 {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()

	now := t.now()
	if elapsed := now.Sub(t.last); elapsed > 0 {
		t.tokens = min(t.capacity, t.tokens+elapsed.Seconds()*t.rate)
		t.last = now
	}
	t.tokens -= float64(n)
	if t.tokens >= 0 {
		return 0
	}
	// The debt is paid by waiting, never by refusing: §16.1a's rule is that a
	// local limit may delay an operation and may not reject one, because a
	// rejection that differs between replicas is a partition by configuration.
	wait := time.Duration(-t.tokens / t.rate * float64(time.Second))
	t.waited += wait
	return wait
}

// delayed reports how long this throttle has held the peer up in total.
func (t *throttle) delayed() time.Duration {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.waited
}
