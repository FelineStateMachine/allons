package local

import (
	"sync"
	"time"
)

// Clock is a hybrid logical clock (DESIGN.md §7.2). It is the only source of
// ordering the framework trusts: wall time supplies rough agreement with human
// expectations, and the counter supplies a total order when wall time does not
// move or moves backwards.
//
// The persisted reading matters as much as the algorithm. A machine whose
// clock jumps backwards across a restart would otherwise re-issue readings it
// has already used, and every LWW comparison against them would silently lose.
type Clock struct {
	mu       sync.Mutex
	lastWall uint64
	counter  uint16
	now      func() time.Time
}

// NewClock builds a clock seeded from a previously persisted reading. Pass the
// zero HLC on a fresh workspace. now may be nil, meaning time.Now.
func NewClock(last HLC, now func() time.Time) *Clock {
	if now == nil {
		now = time.Now
	}
	return &Clock{lastWall: last.Wall(), counter: last.Counter(), now: now}
}

// Now returns the next reading. It never returns a value less than or equal to
// one it has already returned.
func (c *Clock) Now() HLC {
	c.mu.Lock()
	defer c.mu.Unlock()

	wall := uint64(c.now().UnixMilli())
	if wall > c.lastWall {
		c.lastWall, c.counter = wall, 0
	} else {
		// Wall time did not advance — or went backwards. Either way the
		// counter carries the ordering, which is the entire reason an HLC has
		// one.
		c.counter++
	}
	return PackHLC(c.lastWall, c.counter)
}

// Observe folds a reading from an accepted inbound operation into this clock,
// so that anything we author afterwards sorts above what we have seen. Called
// on every accepted operation, never on a rejected one — otherwise a peer with
// a broken clock could drag ours forward by sending garbage.
func (c *Clock) Observe(remote HLC) {
	c.mu.Lock()
	defer c.mu.Unlock()

	physical := uint64(c.now().UnixMilli())
	wall := max(physical, remote.Wall())
	wall = max(wall, c.lastWall)

	switch {
	case wall == c.lastWall && wall == remote.Wall():
		c.counter = max(c.counter, remote.Counter()) + 1
	case wall == c.lastWall:
		c.counter++
	case wall == remote.Wall():
		c.counter = remote.Counter() + 1
	default:
		c.counter = 0
	}
	c.lastWall = wall
}

// Last returns the current reading without advancing it. This is what gets
// persisted on every commit so a restart cannot regress.
func (c *Clock) Last() HLC {
	c.mu.Lock()
	defer c.mu.Unlock()
	return PackHLC(c.lastWall, c.counter)
}

// Skew reports how far this clock's wall component has been dragged ahead of
// physical time by an inbound operation. Beyond Limits.MaxClockSkewWarn it is
// surfaced in diagnostics rather than rejected: refusing skewed operations
// would let one bad clock permanently partition a workspace, while flagging
// them makes the actual problem visible (DESIGN.md §7.2).
func (c *Clock) Skew() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	physical := uint64(c.now().UnixMilli())
	if c.lastWall <= physical {
		return 0
	}
	return time.Duration(c.lastWall-physical) * time.Millisecond
}
