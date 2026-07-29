package crdt

import (
	"database/sql"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// The permutation convergence test — DESIGN.md §13.3 calls this the single most
// valuable test in the framework, and the shape is its wording: generate N
// operations, apply them to K replicas in K independent random permutations
// with duplicates injected, and assert every replica ends identical.
//
// What makes it worth its runtime is that it is the only test here that can
// fail for a reason nobody thought of. Every other test in this package asserts
// a rule someone already knew to write down; this one asserts the conclusion
// those rules exist to reach, and it does not care which rule broke.

const (
	// convergeOps is large enough that concurrent writes to the same field, the
	// same element, and the same tombstone all occur many times over, and small
	// enough that K replicas × the permutations finish in a couple of seconds.
	convergeOps = 400
	// convergeReplicas is the K of "K independent permutations".
	convergeReplicas = 5
	// convergeEntities is deliberately small relative to convergeOps: sharing
	// entities is what produces conflicts, and a test where every operation
	// touches a different row proves nothing about merging.
	convergeEntities = 6
	// convergeElements likewise concentrates set operations onto few elements,
	// so concurrent add/remove on one element is common rather than rare.
	convergeElements = 4
)

// convergeSeeds are fixed so CI is reproducible and `-count=2` is meaningful.
// A failure names its seed in the subtest, so `-run 'Converge/seed_7'` replays
// exactly the sequence that broke.
var convergeSeeds = []uint64{1, 7, 42, 1337}

func TestPermutationConvergence(t *testing.T) {
	t.Parallel()

	for _, seed := range convergeSeeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			ops := generateOps(seed)

			var want string
			var wantOrder []int
			for k := 0; k < convergeReplicas; k++ {
				// Each replica sees its own delivery order, and one of them is
				// the authoring order — a mesh where every peer reordered
				// everything would miss the bug where only the natural order
				// works.
				order := deliveryOrder(seed, k, len(ops))

				db := openDB(t)
				for _, i := range order {
					deliver(t, db, ops[i])
				}
				got := dump(t, db)

				if k == 0 {
					want, wantOrder = got, order
					continue
				}
				if got != want {
					t.Fatalf("seed %d: replica %d diverged from replica 0\n"+
						"reproduce with: go test -run 'TestPermutationConvergence/seed_%d'\n"+
						"replica 0 order: %v\nreplica %d order: %v\n"+
						"replica 0 state:\n%s\nreplica %d state:\n%s",
						seed, k, seed, wantOrder, k, order, want, k, got)
				}
			}

			// A merge that dropped every write would converge perfectly on an
			// empty database, so the converged state is checked for substance
			// as well as agreement.
			assertNonTrivial(t, want, ops)
		})
	}
}

// TestIdempotenceUnderReplay is DESIGN.md §13.3's second property, asserted of
// the statements rather than of the system: every merge is replayed with the
// op-log gate bypassed, so what is under test is the WHERE clause and the
// conflict clause, not the content-hash primary key that would normally stop
// the second copy from arriving.
//
// The replay runs in a *different* order from the original, because the easy
// version of this property — replay in the same order — misses the case that
// matters: a redelivered operation arriving after several later merges have
// already landed on the same field.
func TestIdempotenceUnderReplay(t *testing.T) {
	t.Parallel()

	for _, seed := range convergeSeeds {
		t.Run(fmt.Sprintf("seed_%d", seed), func(t *testing.T) {
			t.Parallel()
			ops := generateOps(seed)

			db := openDB(t)
			for _, o := range ops {
				apply(t, db, o)
			}
			before := dump(t, db)

			for _, i := range deliveryOrder(seed, 3, len(ops)) {
				o := ops[i]
				// Counters are excluded by construction, not by exception.
				// [CounterAdd] accumulates unconditionally and says why: the
				// operation log's content-hash primary key means a reducer is
				// never entered twice for one operation (DESIGN.md §7.4 step
				// 2), so a replayed counter is not a case this layer sees.
				// TestCounterIsNotIdempotentAndThatIsCorrect pins that
				// boundary from the other side.
				if o.Kind == opCount {
					continue
				}
				apply(t, db, o)
			}
			if after := dump(t, db); after != before {
				t.Fatalf("seed %d: replay changed state\nbefore:\n%s\nafter:\n%s",
					seed, before, after)
			}
		})
	}
}

// TestAssociativity applies the same operations in three groupings — as one
// batch, as two halves, and as many small chunks — and asserts one result.
// Batching is not hypothetical: DESIGN.md §19.1 batches up to 256 operations
// per transaction during a sync burst, so the grouping really does vary in
// production.
func TestAssociativity(t *testing.T) {
	t.Parallel()

	ops := generateOps(convergeSeeds[0])
	groupings := [][]int{
		{len(ops)},
		{len(ops) / 2, len(ops) - len(ops)/2},
		{1, 7, 3, 64, 128, len(ops)},
	}

	var want string
	for gi, sizes := range groupings {
		db := openDB(t)
		applyInChunks(t, db, ops, sizes)
		got := dump(t, db)
		if gi == 0 {
			want = got
			continue
		}
		if got != want {
			t.Fatalf("grouping %v diverged\nwant:\n%s\ngot:\n%s", sizes, want, got)
		}
	}
}

func applyInChunks(t testing.TB, db *sql.DB, ops []op, sizes []int) {
	t.Helper()
	i := 0
	for _, size := range sizes {
		end := min(i+size, len(ops))
		tx, err := db.Begin()
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		for _, o := range ops[i:end] {
			deliver(t, tx, o)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		i = end
		if i == len(ops) {
			return
		}
	}
	for _, o := range ops[i:] {
		deliver(t, db, o)
	}
}

// ── operation generation ────────────────────────────────────────────────────

// generateOps builds a causally plausible operation set: HLCs advance with
// authoring order, a remove observes only tags authored before it, and
// deliberate HLC ties between *different* replicas exercise the tie-break.
//
// It never produces two operations sharing an HLC and a replica, because §7.2's
// clock cannot — see [Stamp.Wins]. Generating that pair would be testing a
// state the system does not have, and it is the one pair the two-leg SQL
// comparison cannot order.
func generateOps(seed uint64) []op {
	rnd := rand.New(rand.NewPCG(seed, seed^0x9e3779b9))

	replicas := make([]local.ReplicaID, convergeReplicas)
	for i := range replicas {
		replicas[i] = rep(byte(i + 1))
	}

	type hlcRep struct {
		h local.HLC
		r int
	}
	used := make(map[hlcRep]bool, convergeOps)

	// addedTags records, per (entity, element), the tags authored so far. A
	// remove observes a prefix of them, which is exactly what an observed-remove
	// set means: the remover can only name what it has seen.
	type slot struct {
		entity  byte
		element string
	}
	addedTags := make(map[slot][]local.ID)

	ops := make([]op, 0, convergeOps)
	h := local.HLC(1 << 20)
	var nextTag uint16

	for i := 0; i < convergeOps; i++ {
		ri := rnd.IntN(len(replicas))

		// A quarter of the operations reuse the previous reading, which is what
		// two devices writing in the same millisecond looks like. The reading
		// advances instead if this replica has already spent it.
		if i > 0 && rnd.IntN(4) == 0 && !used[hlcRep{h, ri}] {
			// keep h
		} else {
			h += local.HLC(1 + rnd.IntN(3))
			for used[hlcRep{h, ri}] {
				h++
			}
		}
		used[hlcRep{h, ri}] = true

		e := byte(rnd.IntN(convergeEntities) + 1)
		// Op ids must be distinct, since the op-log gate keys on them and two
		// operations sharing one would look like a redelivery.
		st := Stamp{HLC: h, Replica: replicas[ri], OpID: uniqueOpID(i)}
		o := op{Entity: entity(e), Stamp: st}

		switch rnd.IntN(10) {
		case 0, 1, 2:
			o.Kind = opSetTitle
			o.Text = fmt.Sprintf("title-%d", i)
		case 3, 4:
			o.Kind = opSetBody
			o.Text = fmt.Sprintf("body-%d", i)
		case 5:
			o.Kind = opTombstone
			o.Deleted = rnd.IntN(2) == 0
		case 6:
			o.Kind = opCount
			o.Delta = int64(rnd.IntN(11) - 5)
			if o.Delta == 0 {
				o.Delta = 1
			}
		case 7, 8:
			o.Kind = opSetAdd
			o.Element = fmt.Sprintf("el-%d", rnd.IntN(convergeElements))
			nextTag++
			o.Tag = tag(nextTag)
			k := slot{e, o.Element}
			addedTags[k] = append(addedTags[k], o.Tag)
		default:
			o.Kind = opSetRemove
			o.Element = fmt.Sprintf("el-%d", rnd.IntN(convergeElements))
			seen := addedTags[slot{e, o.Element}]
			if len(seen) == 0 {
				// Nothing observed yet, so there is nothing this remove could
				// name. Authoring it as a title write keeps the operation count
				// fixed across seeds.
				o.Kind = opSetTitle
				o.Text = fmt.Sprintf("title-%d", i)
				break
			}
			// Observe a random prefix — a device that has not caught up sees
			// fewer tags than one that has, and both must converge.
			n := 1 + rnd.IntN(len(seen))
			o.Tags = append([]local.ID(nil), seen[:n]...)
		}

		ops = append(ops, o)
	}
	return ops
}

// deliveryOrder returns one replica's view of the operation stream: a shuffle
// with duplicates injected, since a peer may forward an operation this replica
// already has and DESIGN.md §7.1 makes that free rather than an error.
//
// Replica 0 receives the authoring order, undisturbed apart from duplicates.
func deliveryOrder(seed uint64, replica, n int) []int {
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}

	rnd := rand.New(rand.NewPCG(seed*1000+uint64(replica)+1, 0xdeadbeef))
	if replica > 0 {
		rnd.Shuffle(n, func(i, j int) { order[i], order[j] = order[j], order[i] })
	}

	// Roughly one delivery in eight is a duplicate, landing at an arbitrary
	// later point rather than immediately after the original — an immediate
	// repeat is the easy case and would not exercise a redelivery that arrives
	// after several intervening merges.
	dupes := n / 8
	for d := 0; d < dupes; d++ {
		src := rnd.IntN(len(order))
		at := rnd.IntN(len(order) + 1)
		order = append(order, 0)
		copy(order[at+1:], order[at:])
		order[at] = order[src]
	}
	return order
}

// assertNonTrivial guards against the failure mode where every merge silently
// drops its write: a database in which nothing landed converges perfectly.
func assertNonTrivial(t testing.TB, state string, ops []op) {
	t.Helper()
	if len(state) < 100 {
		t.Fatalf("converged state is implausibly small for %d operations:\n%s", len(ops), state)
	}
	for _, want := range []string{"title-", "body-", "el-"} {
		if !strings.Contains(state, want) {
			t.Fatalf("converged state contains no %q; the merges are dropping writes:\n%s",
				want, state)
		}
	}
}
