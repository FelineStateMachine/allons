package crdt

import (
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
)

// TestWinsTieBreaks asserts the specific winner at each leg of DESIGN.md
// §7.3's tie-break, not merely that the two sides agree. "They agree" is
// satisfied by an order that is consistently wrong.
func TestWinsTieBreaks(t *testing.T) {
	t.Parallel()

	const lo, hi = local.HLC(10), local.HLC(20)

	cases := []struct {
		name string
		s    Stamp
		cur  Stamp
		want bool
	}{
		{
			name: "higher hlc wins regardless of replica",
			s:    Stamp{HLC: hi, Replica: rep(1), OpID: opID(1)},
			cur:  Stamp{HLC: lo, Replica: rep(9), OpID: opID(9)},
			want: true,
		},
		{
			name: "lower hlc loses regardless of replica",
			s:    Stamp{HLC: lo, Replica: rep(9), OpID: opID(9)},
			cur:  Stamp{HLC: hi, Replica: rep(1), OpID: opID(1)},
			want: false,
		},
		{
			name: "equal hlc, greater replica wins",
			s:    Stamp{HLC: hi, Replica: rep(9), OpID: opID(1)},
			cur:  Stamp{HLC: hi, Replica: rep(2), OpID: opID(9)},
			want: true,
		},
		{
			name: "equal hlc, lesser replica loses",
			s:    Stamp{HLC: hi, Replica: rep(2), OpID: opID(9)},
			cur:  Stamp{HLC: hi, Replica: rep(9), OpID: opID(1)},
			want: false,
		},
		{
			name: "equal hlc and replica, greater op id wins",
			s:    Stamp{HLC: hi, Replica: rep(5), OpID: opID(9)},
			cur:  Stamp{HLC: hi, Replica: rep(5), OpID: opID(2)},
			want: true,
		},
		{
			name: "equal hlc and replica, lesser op id loses",
			s:    Stamp{HLC: hi, Replica: rep(5), OpID: opID(2)},
			cur:  Stamp{HLC: hi, Replica: rep(5), OpID: opID(9)},
			want: false,
		},
		{
			name: "identical stamp does not win, which is what makes replay a no-op",
			s:    Stamp{HLC: hi, Replica: rep(5), OpID: opID(5)},
			cur:  Stamp{HLC: hi, Replica: rep(5), OpID: opID(5)},
			want: false,
		},
		{
			name: "any real write beats the never-written zero stamp",
			s:    Stamp{HLC: 1, Replica: rep(0), OpID: opID(0)},
			cur:  Stamp{},
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.s.Wins(tc.cur); got != tc.want {
				t.Fatalf("%s.Wins(%s) = %v, want %v", tc.s, tc.cur, got, tc.want)
			}
		})
	}
}

// TestWinsIsATotalOrder checks the property the SQL merge depends on: for any
// two distinct stamps exactly one wins. A pair where neither wins is a pair two
// peers can order differently, which is divergence no fixed-order test finds.
func TestWinsIsATotalOrder(t *testing.T) {
	t.Parallel()

	stamps := []Stamp{
		{},
		{HLC: 1, Replica: rep(1), OpID: opID(1)},
		{HLC: 1, Replica: rep(1), OpID: opID(2)},
		{HLC: 1, Replica: rep(2), OpID: opID(1)},
		{HLC: 2, Replica: rep(1), OpID: opID(1)},
		{HLC: 2, Replica: rep(2), OpID: opID(2)},
	}

	for _, a := range stamps {
		for _, b := range stamps {
			ab, ba := a.Wins(b), b.Wins(a)
			switch {
			case a == b && (ab || ba):
				t.Fatalf("%s beats itself", a)
			case a != b && ab == ba:
				t.Fatalf("%s vs %s: neither or both win (%v, %v)", a, b, ab, ba)
			}
		}
	}
}

// TestWinsTombstoneDeleteWinsTheTie is DESIGN.md §7.3's one exception: on an
// exact HLC tie a delete beats a non-delete, and only then does the replica id
// decide.
func TestWinsTombstoneDeleteWinsTheTie(t *testing.T) {
	t.Parallel()

	const h = local.HLC(7)

	cases := []struct {
		name              string
		s, cur            Stamp
		incoming, current bool
		want              bool
	}{
		{
			// The lesser replica id would lose an ordinary LWW tie. The delete
			// flag outranks it, so this is the case that separates
			// WinsTombstone from Wins.
			name:     "delete beats restore on an exact hlc tie even from a lesser replica",
			s:        Stamp{HLC: h, Replica: rep(1)},
			cur:      Stamp{HLC: h, Replica: rep(9)},
			incoming: true, current: false,
			want: true,
		},
		{
			name:     "restore loses to delete on an exact hlc tie even from a greater replica",
			s:        Stamp{HLC: h, Replica: rep(9)},
			cur:      Stamp{HLC: h, Replica: rep(1)},
			incoming: false, current: true,
			want: false,
		},
		{
			name:     "a later restore still beats an earlier delete",
			s:        Stamp{HLC: h + 1, Replica: rep(1)},
			cur:      Stamp{HLC: h, Replica: rep(9)},
			incoming: false, current: true,
			want: true,
		},
		{
			name:     "same flag falls through to the replica id",
			s:        Stamp{HLC: h, Replica: rep(9)},
			cur:      Stamp{HLC: h, Replica: rep(1)},
			incoming: true, current: true,
			want: true,
		},
		{
			name:     "same flag, lesser replica loses",
			s:        Stamp{HLC: h, Replica: rep(1)},
			cur:      Stamp{HLC: h, Replica: rep(9)},
			incoming: true, current: true,
			want: false,
		},
		{
			name:     "identical in every leg does not win",
			s:        Stamp{HLC: h, Replica: rep(1), OpID: opID(1)},
			cur:      Stamp{HLC: h, Replica: rep(1), OpID: opID(1)},
			incoming: true, current: true,
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.s.WinsTombstone(tc.cur, tc.incoming, tc.current)
			if got != tc.want {
				t.Fatalf("%s.WinsTombstone(%s, %v, %v) = %v, want %v",
					tc.s, tc.cur, tc.incoming, tc.current, got, tc.want)
			}
		})
	}
}

// TestClockNeverRepeatsAReading pins the property [Stamp.Wins]'s op-id argument
// rests on: one replica cannot issue the same HLC twice, so two operations
// sharing an HLC *and* a replica — the only case where the pure comparison and
// the two-leg SQL comparison could differ — cannot arise.
//
// The wall clock is frozen, which is the adversarial case: with no physical
// movement the 16-bit counter is the only thing separating readings. It
// separates exactly 65536 of them before wrapping, and that is the honest bound
// — reaching it would take 65536 commits inside one millisecond, each one a
// durable SQLite transaction (DESIGN.md §7.2).
func TestClockNeverRepeatsAReading(t *testing.T) {
	t.Parallel()

	frozen := time.UnixMilli(1_700_000_000_000)
	c := local.NewClock(0, func() time.Time { return frozen })

	const readingsPerFrozenMilli = 1 << 16

	seen := make(map[local.HLC]struct{}, readingsPerFrozenMilli)
	prev := local.HLC(0)
	for i := 0; i < readingsPerFrozenMilli; i++ {
		h := c.Now()
		if h <= prev {
			t.Fatalf("reading %d: %d did not advance past %d", i, h, prev)
		}
		if _, dup := seen[h]; dup {
			t.Fatalf("reading %d: %d repeats", i, h)
		}
		seen[h] = struct{}{}
		prev = h
	}
	if got := len(seen); got != readingsPerFrozenMilli {
		t.Fatalf("got %d distinct readings in one frozen millisecond, want %d",
			got, readingsPerFrozenMilli)
	}
}

// TestClockSurvivesABackwardsJump is the restart half of the same argument: a
// clock reseeded from a persisted reading resumes above it, so a machine whose
// wall clock moved backwards cannot reissue readings it has already spent.
// The commit path persists that reading inside the operation's own transaction,
// so the seed is always at least as new as the last durable operation.
func TestClockSurvivesABackwardsJump(t *testing.T) {
	t.Parallel()

	persisted := local.PackHLC(1_700_000_000_000, 41)
	// Physical time is an hour behind what the persisted reading claims, which
	// is what an NTP correction or a dual-boot looks like.
	behind := time.UnixMilli(1_700_000_000_000 - 3_600_000)

	c := local.NewClock(persisted, func() time.Time { return behind })
	for i := 0; i < 8; i++ {
		if h := c.Now(); h <= persisted {
			t.Fatalf("reading %d regressed: %d <= persisted %d", i, h, persisted)
		}
	}
}
