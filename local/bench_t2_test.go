package local_test

// Gate A, T2 — the write-lock hold, measured as the wait it exists to bound.
//
// docs/gate-a.md §1 fixes T2 before any number was taken:
//
//	A full 256-operation batch must hold the writer connection for ≤ 100 ms, so
//	a local commit that queues behind one still returns inside the window that
//	reads as instant.
//
// The clause after the comma is the claim. The clause before it is a proxy for
// the claim, and everything already in bench_test.go measures the proxy.
//
// BenchmarkGateACatchUp and BenchmarkGateAProjectionsByBatch are single
// threaded. They apply a backlog with nobody else on the database and the
// "ms per batch" figures §7.1 and §7.3 quote are elapsed time divided by the
// number of batches — an estimate of how long an average transaction lasts.
// That is not the same quantity as how long a commit waits, and every way it
// differs flatters the result:
//
//   - An average hides the tail. T2 is a promise about the worst keystroke
//     during a catch-up, not the median one, and a mean over four thousand
//     batches would absorb a one-second stall without moving.
//   - The queue itself is never exercised. Writers serialize on store's own
//     mutex (local/store: `wmu`, and `SetMaxOpenConns(1)` beneath it), so the
//     handoff, the BEGIN IMMEDIATE that follows it, and any contention for the
//     WAL cost nothing at all in a run where only one goroutine ever writes.
//   - A commit does not wait for a whole batch. It arrives partway through one
//     and waits for the remainder, plus that batch's own commit, plus — with
//     projections on — the refresh that runs inside the same transaction. A
//     per-batch average neither includes that nor excludes it cleanly.
//
// So this file does the obvious thing the others do not. One goroutine runs a
// real catch-up through ApplyBatch; another issues single local commits against
// the same workspace at a steady interval and times each one from the caller's
// side; and what gets reported is the distribution rather than a mean. The max
// is the figure T2 is actually about. A mean would hide exactly the stall the
// threshold exists to bound, which is the reason this benchmark exists.
//
// Two ways a benchmark of this shape lies, and what is done about each:
//
//   - It can report tiny latencies because nothing was contending. If the
//     sampler outlived the catch-up, or started after it finished, or the two
//     goroutines held handles onto different databases, every sample would be
//     an uncontended commit and the run would look like a comfortable pass.
//     There is a handshake so the sampler is committing before the catch-up
//     begins, the overlap of each sample with the catch-up window is counted
//     rather than assumed, and after the run the operation log is queried for
//     rows from *both* authors — which is what proves it was one file.
//     Every one of those is a hard failure, not a warning.
//   - It can charge the sampler's own scheduling delay to the write lock. The
//     clock starts on the line before ws.Commit and stops on the line after,
//     so a tick that fires late, or a goroutine that waits for a P, costs the
//     sample nothing. What is measured is the call.
//
// One honest limitation, stated because it moves p50 and not the tail. The
// catch-up generates and signs its backlog in chunks of genChunk between
// ApplyBatch calls (bench_test.go says why), and during those gaps the database
// is idle and a local commit is uncontended. The share of the sampling window
// that was actually inside ApplyBatch is measured and reported for that reason,
// and a run where it collapses fails rather than reporting a flattering median.
//
// Run it the way the rest of the gate is run — never with -race:
//
//	go test ./local/ -run '^$' -bench 'GateAT2CommitLatency' -benchtime=1x -count=3 -gate.ops=1000000

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
)

const (
	// t2Interval is the mean gap between one local commit returning and the next
	// being issued. It stands in for a person typing: fast enough that a stall
	// anywhere in the catch-up is very likely to be sampled, slow enough that
	// the sampler is not itself a second catch-up competing for the writer.
	//
	// The gap is measured from the previous commit's *return* and is jittered
	// around this figure rather than being a ticker, and both of those are
	// corrections for a bias that showed up the first time this was run with a
	// plain time.Ticker. A ticker that fires during a long commit leaves the
	// tick pending, so the next commit is issued the instant the previous one
	// releases the writer — which is the one moment in the whole run when the
	// queue is provably empty. Half the samples came back at 400 µs and the
	// median read as though there were no contention at all. Waiting after the
	// return removes that, and the jitter keeps arrivals from phase-locking to
	// the catch-up's own batch cadence, which is the same bias wearing a period.
	t2Interval = 25 * time.Millisecond

	// t2Budget is T2's ceiling, quoted from docs/gate-a.md §1. Nothing here
	// fails on it — grading is the owner's job and a shared machine would fail
	// it for the wrong reason — but the count of samples above it is the single
	// most useful line this benchmark prints.
	t2Budget = 100 * time.Millisecond

	// t2MinSamples is the point below which the distribution stops meaning
	// anything: a p99 over nine samples is the max wearing a different name.
	t2MinSamples = 20

	// t2MinWindowIntervals is how many sampling intervals the catch-up must
	// span before its window is worth sampling at all. Below this the catch-up
	// finished so quickly that the answer is about -gate.ops rather than about
	// contention.
	t2MinWindowIntervals = 20
)

// t2Sample is one local commit: when the caller started waiting, and how long
// it waited. The start time is kept because whether a sample overlapped the
// catch-up is the thing that has to be checked rather than assumed.
type t2Sample struct {
	start time.Time
	wait  time.Duration
}

// t2Result is one run: the catch-up that was running, and every local commit
// issued while it was.
type t2Result struct {
	catch      runResult
	window     time.Duration // wall clock across the whole catch-up, generation included
	waits      []time.Duration
	concurrent int   // samples that began inside the catch-up window
	overBudget int   // samples above t2Budget
	remoteOps  int64 // rows in the log authored by the absent peer
	localOps   int64 // rows in the log authored by this replica
}

// t2CommitOnce is the local write being timed: one note, in one transaction of
// its own, through the generated repository rather than through raw SQL.
//
// It goes through notes.In(tx).Create so that the commit costs what a real one
// costs — an operation signed and appended, a reducer run, and (when they are
// on) the projection refresh that shares the transaction. A commit that only
// touched schema_meta would measure the mutex and call it a keystroke.
func t2CommitOnce(ctx context.Context, ws *local.Workspace, n int, replica *local.ReplicaID) (t2Sample, error) {
	// The clock brackets the call and nothing else. Anything before this line —
	// the timer firing late, this goroutine waiting for a processor — is the
	// sampler's cost, not the write lock's, and charging it to the lock is the
	// specific way this measurement would overstate itself.
	start := time.Now()
	err := ws.Commit(ctx, func(tx *local.Tx) error {
		if replica != nil {
			*replica = tx.ReplicaID()
		}
		_, err := notes.In(tx).Create(
			notes.SetTitle(fmt.Sprintf("local commit %d", n)),
			notes.AddTags("inbox"),
		)
		return err
	})
	return t2Sample{start: start, wait: time.Since(start)}, err
}

// t2Gap is the wait before the next local commit: uniform over half to one and
// a half of t2Interval, so the sampler's arrivals are not a periodic signal
// beating against the catch-up's batch period.
func t2Gap(rng *rand.Rand) time.Duration {
	return t2Interval/2 + time.Duration(rng.Int64N(int64(t2Interval)))
}

// t2Run drives one catch-up and samples local commits against it.
//
// The catch-up runs on the calling goroutine deliberately: catchUp reports
// failures with tb.Fatalf, and FailNow from a goroutine that is not the test's
// does not stop the test. The sampler therefore carries its error back rather
// than raising it, and every check on the result happens here, in the open.
func t2Run(b *testing.B, ws *local.Workspace, dir string, author peer, ops int) t2Result {
	b.Helper()
	ctx := context.Background()

	// One processor cannot run two goroutines at once, and a sampler that only
	// gets scheduled when the catch-up yields is measuring the Go runtime.
	if p := runtime.GOMAXPROCS(0); p < 2 {
		b.Fatalf("GOMAXPROCS=%d: there is no contention to measure with a single processor", p)
	}

	var (
		ready   = make(chan error, 1)
		stop    = make(chan struct{})
		done    = make(chan struct{})
		samples []t2Sample
		sampErr error
		replica local.ReplicaID
	)

	go func() {
		defer close(done)

		// One commit before the catch-up is allowed to start. It is not
		// recorded — it pays for whatever the first write on a fresh database
		// costs — and it is the handshake that makes "the local writer had not
		// begun yet" impossible rather than unlikely.
		if _, err := t2CommitOnce(ctx, ws, 0, &replica); err != nil {
			ready <- err
			return
		}
		ready <- nil

		// Seeded, so two runs of the same configuration issue their commits on
		// the same schedule and are compared on one arrival process rather than
		// on two samples of one.
		rng := rand.New(rand.NewPCG(0x7432, 0x7432))
		gap := time.NewTimer(t2Gap(rng))
		defer gap.Stop()
		for n := 1; ; n++ {
			select {
			case <-stop:
				return
			case <-gap.C:
			}
			s, err := t2CommitOnce(ctx, ws, n, nil)
			if err != nil {
				sampErr = err
				return
			}
			samples = append(samples, s)
			gap.Reset(t2Gap(rng))
		}
	}()

	if err := <-ready; err != nil {
		close(stop)
		<-done
		b.Fatalf("the local writer could not commit at all: %v", err)
	}

	catchStart := time.Now()
	res := t2Result{catch: catchUp(b, ws, dir, newWorkload(ws, author), ops)}
	catchEnd := time.Now()

	close(stop)
	<-done

	// samples and sampErr are written by the goroutine and read here. The close
	// of done and the receive above are the happens-before edge; nothing reads
	// them before it.
	if sampErr != nil {
		b.Fatalf("a local commit failed %d samples in: %v", len(samples), sampErr)
	}

	res.window = catchEnd.Sub(catchStart)
	res.waits = make([]time.Duration, 0, len(samples))
	for _, s := range samples {
		res.waits = append(res.waits, s.wait)
		if !s.start.Before(catchStart) && s.start.Before(catchEnd) {
			res.concurrent++
		}
		if s.wait > t2Budget {
			res.overBudget++
		}
	}
	slices.Sort(res.waits)

	res.remoteOps = t2CountOps(b, ws, author.pub[:])
	res.localOps = t2CountOps(b, ws, replica)

	t2Check(b, res, ops)
	return res
}

// t2Check is where a run that measured nothing is turned into a failure rather
// than into a number. Each of these has a plausible way of happening quietly,
// and each would show up as a comfortable pass.
func t2Check(b *testing.B, r t2Result, ops int) {
	b.Helper()

	if want := t2MinWindowIntervals * t2Interval; r.window < want {
		b.Fatalf("the catch-up lasted %s, fewer than %d sampling intervals of %s — "+
			"there is no window here to queue behind; raise -gate.ops",
			r.window.Round(time.Millisecond), t2MinWindowIntervals, t2Interval)
	}
	if len(r.waits) == 0 {
		b.Fatalf("no local commit was issued during a %s catch-up — the sampler never ran",
			r.window.Round(time.Millisecond))
	}
	if r.concurrent < t2MinSamples {
		b.Fatalf("only %d of %d local commits began inside the %s catch-up window — "+
			"this is a measurement of an idle database, not of contention",
			r.concurrent, len(r.waits), r.window.Round(time.Millisecond))
	}

	// Both goroutines must have been writing to one file. Two handles onto two
	// databases would contend for nothing, and every sample would be honest
	// about a question nobody asked.
	if r.remoteOps != int64(ops) {
		b.Fatalf("the log holds %d operations from the absent peer, want %d — "+
			"the catch-up did not land where it was looked for", r.remoteOps, ops)
	}
	if r.localOps < int64(len(r.waits)) {
		b.Fatalf("the log holds %d operations from this replica against %d sampled commits — "+
			"the local writer is not on the same database as the catch-up",
			r.localOps, len(r.waits))
	}

	// The share of the window that was actually inside ApplyBatch. The rest is
	// the catch-up building and signing its next chunk, during which a local
	// commit contends with nothing. A little of that is expected; a lot means
	// the median below is measuring an idle database.
	if share := t2ApplyShare(r); share < 0.5 {
		b.Fatalf("only %.0f%% of the %s sampling window was spent inside ApplyBatch — "+
			"most of these samples had nothing to queue behind",
			100*share, r.window.Round(time.Millisecond))
	}
}

// t2ApplyShare is how much of the sampling window the catch-up spent holding
// (or about to hold) the writer, as against generating its next chunk.
func t2ApplyShare(r t2Result) float64 {
	if r.window <= 0 {
		return 0
	}
	return float64(r.catch.Elapsed) / float64(r.window)
}

// t2CountOps counts one author's rows in this workspace's log. It is the check
// that the sampler and the catch-up were writing to the same file, which is
// otherwise an assumption resting on a pointer being passed around correctly.
func t2CountOps(b *testing.B, ws *local.Workspace, replica any) int64 {
	b.Helper()
	var n int64
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM ops WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), replica).Scan(&n)
	if err != nil {
		b.Fatalf("count the operations in the log: %v", err)
	}
	return n
}

// t2Quantile is nearest-rank on a sorted slice: no interpolation, so every
// figure printed is a latency that actually happened rather than an average of
// two that did. At the tail that distinction is the whole point.
func t2Quantile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	i := int(math.Ceil(q*float64(len(sorted)))) - 1
	return sorted[min(max(i, 0), len(sorted)-1)]
}

func t2Mean(d []time.Duration) time.Duration {
	if len(d) == 0 {
		return 0
	}
	var total time.Duration
	for _, v := range d {
		total += v
	}
	return total / time.Duration(len(d))
}

func t2Millis(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }

// t2Report prints the distribution and puts the two figures a threshold cares
// about — p99 and max — on the benchmark line itself.
func t2Report(b *testing.B, label string, r t2Result) {
	b.Helper()
	b.ReportMetric(t2Millis(t2Quantile(r.waits, 0.99)), "p99-ms")
	b.ReportMetric(t2Millis(r.waits[len(r.waits)-1]), "max-ms")
	b.ReportMetric(float64(len(r.waits)), "samples")
	b.ReportMetric(0, "ns/op") // the per-iteration figure is meaningless here

	b.Logf("%s: %d local commits sampled during a %s catch-up of %d ops (%.0f ops/s); "+
		"%d began inside the window, %.0f%% of which was inside ApplyBatch",
		label, len(r.waits), r.window.Round(time.Millisecond), r.catch.Ops, r.catch.opsPerSec(),
		r.concurrent, 100*t2ApplyShare(r))
	b.Logf("  local commit wait: p50 %s | p90 %s | p99 %s | max %s  (min %s, mean %s)",
		t2Quantile(r.waits, 0.50).Round(100*time.Microsecond),
		t2Quantile(r.waits, 0.90).Round(100*time.Microsecond),
		t2Quantile(r.waits, 0.99).Round(100*time.Microsecond),
		r.waits[len(r.waits)-1].Round(100*time.Microsecond),
		r.waits[0].Round(100*time.Microsecond),
		t2Mean(r.waits).Round(100*time.Microsecond))
	b.Logf("  above T2's %s: %d of %d (%.1f%%)  [reported, not graded]",
		t2Budget, r.overBudget, len(r.waits),
		100*float64(r.overBudget)/float64(len(r.waits)))
}

// BenchmarkGateAT2CommitLatency measures T2 as the sentence states it: how long
// a local commit waits when it is issued while a remote catch-up is running.
//
// The dimensions match the rest of the gate. Batch size is 64 and 256 because
// those are the two the receiver actually chooses between — sync.MaxApplyBatch
// is 64 and Limits.MaxOpsPerBatch is 256 (docs/gate-a.md §7.1, §7.3) — and the
// argument for the smaller one is entirely a claim about this number, so it is
// the one thing that ought to be measured rather than divided out.
//
// Projections are the important axis. §7.3's refresh runs inside the applying
// transaction, so it is lock hold in the most literal sense, and the shipped
// fixture has a projection where a workspace with none is a fiction. The
// projections=off column is kept only so the difference between them is
// visible; projections=on is the case the threshold is about.
func BenchmarkGateAT2CommitLatency(b *testing.B) {
	for _, withProjections := range []bool{false, true} {
		for _, size := range []int{64, 256} {
			label := fmt.Sprintf("batch=%d/projections=%s", size, onOff(withProjections))
			b.Run(label, func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					ws, dir := openGateWorkspace(b, size, withProjections)
					b.StartTimer()

					r := t2Run(b, ws, dir, newPeer(b), *gateOps)

					b.StopTimer()
					t2Report(b, label, r)
					b.StartTimer()
				}
			})
		}
	}
}
