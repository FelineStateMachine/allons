package local_test

// Gate A — DESIGN.md §18 phase 2 and ROADMAP 0.0.4.
//
// This file is a gate, not a metric. The question it exists to answer is
// whether a million-operation catch-up completes in a usable time against the
// single writer connection of DESIGN.md §6, because every milestone after
// 0.0.4 assumes the current storage design and finding out at 0.5.0 costs
// everything built on top of it.
//
// The threshold is declared before the measurement, in docs/gate-a.md, so that
// the number cannot be graded against itself.
//
// Three things about the method matter more than the numbers:
//
//   - It runs against the real generated notes reducer and a real on-disk
//     SQLite file. A synthetic reducer would measure the pipeline around the
//     reducer, and `:memory:` would measure everything except the WAL, which is
//     the half the gate is about.
//   - Every operation is distinct and signed by a peer that is not this
//     replica, so the whole of DESIGN.md §7.4 runs: duplicate check, signature
//     verification, decode, merge, log append, projections. A workload of
//     repeated operations would return AlreadyApplied and report a throughput
//     that measures a primary-key lookup.
//   - The component breakdown is differential rather than instrumented — the
//     same envelopes are run through deliberately shortened pipelines and the
//     differences attributed. That is weaker than a profiler and stronger than
//     a guess, and it does not require the apply path to carry timing code.

import (
	"context"
	"crypto/ed25519"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// gateOps is how many operations a catch-up run applies.
//
// The default is deliberately not a million. A gate measurement that makes the
// ordinary suite take ten minutes gets deleted by somebody in a month, so the
// full run is opt-in: `-gate.ops=1000000`.
var gateOps = flag.Int("gate.ops", 50_000,
	"operations per Gate A catch-up run; the gate itself is -gate.ops=1000000")

// gateBatchSizes is the curve. 1 is the pre-batch behaviour — one transaction
// per operation, which is what Workspace.Apply does — and 256 is
// Limits.MaxOpsPerBatch from DESIGN.md §16.1. The two in between are there so
// that the default can be justified or shown to be wrong rather than assumed.
var gateBatchSizes = []int{1, 16, 64, 256}

// genChunk is how many envelopes are built and signed before a run applies
// them. Bounding it is what keeps peak memory a property of the chunk rather
// than of gate.ops: a million envelopes held at once is roughly 400 MB of
// signatures and payloads, and the memory figure this file reports would then
// be measuring the test harness.
const genChunk = 8192

// ── the replica under test ──────────────────────────────────────────────────

// gateConfig opens the real generated notes application. withProjections is
// the one knob: the fixture registers an op-derived activity feed and a
// state-derived tag index (DESIGN.md §7.5), and dropping them is how the
// profile below attributes the read model's share.
func gateConfig(dir string, withProjections bool) local.Config {
	schema := gen.Schema()
	if !withProjections {
		schema.Projections = nil
	}
	return local.Config{
		AppID:   "dev.allons.gate-a",
		DataDir: dir,
		Schema:  schema,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// openGateWorkspace opens a workspace on a real filesystem path. The directory
// is the test's own temporary directory, which on every platform this ships to
// is a real filesystem with a real WAL — the gate is about fsync and page
// writes, so an in-memory database would answer a different question.
func openGateWorkspace(tb testing.TB, batchLimit int, withProjections bool) (*local.Workspace, string) {
	tb.Helper()
	dir := tb.TempDir()

	cfg := gateConfig(dir, withProjections)
	// The batch size under test is the framework's own cap, so that a run at
	// size 1 exercises exactly the code a run at 256 does. Slicing the input
	// instead would leave ApplyBatch's split unmeasured.
	cfg.Limits = local.Limits{MaxOpsPerBatch: batchLimit}

	app, err := local.Open(context.Background(), cfg)
	if err != nil {
		tb.Fatalf("open the gate workspace: %v", err)
	}
	tb.Cleanup(func() { _ = app.Close(context.Background()) })

	ws, ok := app.Active()
	if !ok {
		tb.Fatal("the default bootstrap created no workspace")
	}
	return ws, filepath.Join(dir, "workspaces", ws.ID().String())
}

// ── the workload ────────────────────────────────────────────────────────────

// peer is the replica the backlog came from. It is not this device: a catch-up
// is somebody else's month of edits, and an envelope signed here would skip
// nothing but would misrepresent whose signature is being verified.
type peer struct {
	priv ed25519.PrivateKey
	pub  oplog.ReplicaID
}

func newPeer(tb testing.TB) peer {
	tb.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		tb.Fatal(err)
	}
	var id oplog.ReplicaID
	copy(id[:], pub)
	return peer{priv: priv, pub: id}
}

// workload builds a backlog one chunk at a time.
//
// The shape is a month of one person's note-taking rather than a uniform
// stream: one entity is created for every four operations and the rest are
// updates spread across the entities that already exist, so the reducer's
// UPDATE statements run against a table that is growing and an index that is
// being maintained. A workload of nothing but creates would measure INSERT and
// call it catch-up.
//
// Removals are deliberately absent. An observed-remove carries the add-tags
// the remover had seen (DESIGN.md §7.3), which means reading them back from
// the authoring replica's own database — real, and a generator this file would
// then also be benchmarking.
type workload struct {
	ws     *local.Workspace
	author peer
	kind   string // "" means the real notes kinds; anything else forces quarantine
	seq    uint64
	hlc    uint64
	ids    []local.ID

	// admitted records that the authoring peer holds a capability in ws. A peer
	// that holds none has its operations stored unapplied (DESIGN.md §7.4 step
	// 5), which measures the quarantine path rather than the reducer.
	admitted bool
}

func newWorkload(ws *local.Workspace, author peer) *workload {
	return &workload{ws: ws, author: author, hlc: 1_700_000_000_000}
}

// next returns the next n envelopes, signed.
func (w *workload) next(tb testing.TB, n int) []oplog.Envelope {
	tb.Helper()
	if !w.admitted {
		local.AdmitForTest(tb, w.ws, local.ReplicaID(w.author.pub))
		w.admitted = true
	}
	out := make([]oplog.Envelope, 0, n)
	schemaVer := gen.Schema().AppSchemaVersion

	for i := 0; i < n; i++ {
		w.seq++
		w.hlc++

		var (
			kind    string
			payload []byte
		)
		if len(w.ids) == 0 || w.seq%4 == 1 {
			id := deterministicID(w.seq)
			w.ids = append(w.ids, id)
			title := fmt.Sprintf("note %d", w.seq)
			kind, payload = notes.KindCreate, notes.Payload{
				ID:      id,
				Title:   &title,
				AddTags: []string{"inbox"},
			}.Encode()
		} else {
			id := w.ids[int(w.seq)%len(w.ids)]
			body := fmt.Sprintf("edit %d — the body a real note would carry, long enough that "+
				"the payload is not a rounding error against the envelope", w.seq)
			views := int64(1)
			pinned := w.seq%7 == 0
			kind, payload = notes.KindUpdate, notes.Payload{
				ID:      id,
				Body:    &body,
				Views:   &views,
				Pinned:  &pinned,
				AddTags: []string{fmt.Sprintf("tag-%d", w.seq%16)},
			}.Encode()
		}
		if w.kind != "" {
			kind = w.kind
		}

		env := oplog.Envelope{
			WorkspaceID: oplog.WorkspaceID(w.ws.ID()),
			ReplicaID:   w.author.pub,
			Seq:         w.seq,
			HLC:         oplog.HLC(local.PackHLC(w.hlc, 0)),
			SchemaVer:   schemaVer,
			Kind:        kind,
			Payload:     payload,
		}
		if err := env.Sign(w.author.priv); err != nil {
			tb.Fatal(err)
		}
		out = append(out, env)
	}
	return out
}

// deterministicID derives an entity identifier from the sequence number, so a
// rerun at the same gate.ops builds byte-identical operations and two
// configurations are compared on the same workload rather than on two samples
// of one distribution.
func deterministicID(seq uint64) local.ID {
	var id local.ID
	for i := 0; i < 8; i++ {
		id[i] = byte(seq >> (8 * i))
	}
	copy(id[8:], "gate-a--")
	return id
}

// ── one run ─────────────────────────────────────────────────────────────────

// runResult is everything one catch-up run reports.
type runResult struct {
	Ops      int
	Applied  int
	Elapsed  time.Duration // apply only; generation and signing are excluded
	DBBytes  int64         // app.db at the end of the run, before Close checkpoints
	WALBytes int64         // app.db-wal at the same moment; the two are added for B/op
	PeakSys  uint64        // runtime.MemStats.Sys — memory obtained from the OS
	Alloc    uint64        // TotalAlloc over the run: cumulative, not resident
}

func (r runResult) opsPerSec() float64 {
	if r.Elapsed <= 0 {
		return 0
	}
	return float64(r.Ops) / r.Elapsed.Seconds()
}

// catchUp applies ops operations through ApplyBatch and returns what it cost.
//
// Only ApplyBatch is timed. Building and signing the backlog is the peer's
// work, not ours, and counting it would fold one ed25519 *signature* per
// operation into a figure that is supposed to be about storage.
func catchUp(tb testing.TB, ws *local.Workspace, dir string, w *workload, ops int) runResult {
	tb.Helper()
	ctx := context.Background()

	var before runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	res := runResult{Ops: ops}
	for done := 0; done < ops; {
		n := min(genChunk, ops-done)
		envs := w.next(tb, n)

		start := time.Now()
		out, err := ws.ApplyBatch(ctx, envs)
		res.Elapsed += time.Since(start)
		if err != nil {
			tb.Fatalf("ApplyBatch after %d operations: %v", done, err)
		}
		// A batch that no-opped because everything was already applied would
		// report a spectacular throughput. Checking every chunk is what makes
		// the number mean what it says.
		if out.Applied != n {
			tb.Fatalf("chunk at %d: applied %d of %d (%+v) — the workload is not doing the work",
				done, out.Applied, n, out)
		}
		res.Applied += out.Applied
		done += n
	}

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	res.PeakSys = after.Sys
	res.Alloc = after.TotalAlloc - before.TotalAlloc

	res.WALBytes = fileSize(filepath.Join(dir, "app.db-wal"))
	res.DBBytes = fileSize(filepath.Join(dir, "app.db"))
	return res
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}

// report writes the numbers where somebody reading CI output will see them.
// b.ReportMetric puts ops/s on the benchmark line; the log lines carry what a
// single metric cannot.
func report(b *testing.B, label string, r runResult) {
	b.ReportMetric(r.opsPerSec(), "ops/s")
	b.ReportMetric(0, "ns/op") // the per-iteration figure is meaningless here

	perOp := float64(0)
	if r.Ops > 0 {
		perOp = float64(r.DBBytes+r.WALBytes) / float64(r.Ops)
	}
	b.Logf("%s: %d ops in %s = %.0f ops/s | db %s + wal %s = %.0f B/op | peak sys %s | total alloc %s",
		label, r.Ops, r.Elapsed.Round(time.Millisecond), r.opsPerSec(),
		bytes(r.DBBytes), bytes(r.WALBytes), perOp,
		bytes(int64(r.PeakSys)), bytes(int64(r.Alloc)))
}

func bytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.2f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KiB", float64(n)/(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// ── the gate ────────────────────────────────────────────────────────────────

// BenchmarkGateACatchUp is the measurement ROADMAP 0.0.4 calls a gate: a
// catch-up against the real reducer and a real on-disk database, at four batch
// sizes so the shape of the curve is visible.
//
// The full gate:
//
//	go test ./local/ -run '^$' -bench 'GateACatchUp' -benchtime=1x -count=3 -gate.ops=1000000
//
// Never with -race. Race detection distorts these timings by 5–20x and would
// answer a question nobody is asking.
func BenchmarkGateACatchUp(b *testing.B) {
	// Both dimensions, because the first run of this benchmark showed they are
	// not the same measurement. `projections=on` was then dominated by a
	// quadratic that had nothing to do with storage — a remote apply reported no
	// changed entities, so every state-derived projection recomputed from scratch
	// once per transaction — and grading the single-writer connection on it would
	// have blamed the wrong layer.
	//
	// Reducers now report the rows they wrote (local.Touched), so the refresh is
	// handed a precise changed set — and the growth rate survived it. The
	// projection recounts each affected tag over a table that grows one row per
	// operation, and an average batch affects 13 of the workload's 17 tags, so
	// `projections=on` is still quadratic for a reason that is no longer the
	// changed set (docs/gate-a.md §7.2). Keeping both dimensions is what keeps
	// that visible rather than folded into a single number.
	//
	// `projections=off` remains the gate's actual subject: verification, the
	// reducer, the log, and the transaction boundary.
	for _, withProjections := range []bool{false, true} {
		for _, size := range gateBatchSizes {
			label := fmt.Sprintf("batch=%d/projections=%s", size, onOff(withProjections))
			b.Run(label, func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					ws, dir := openGateWorkspace(b, size, withProjections)
					w := newWorkload(ws, newPeer(b))
					b.StartTimer()

					r := catchUp(b, ws, dir, w, *gateOps)
					b.StopTimer()
					report(b, label, r)
					b.StartTimer()
				}
			})
		}
	}
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// BenchmarkGateAProfile attributes the catch-up's cost to its parts, so that a
// verdict of "too slow" names a bottleneck rather than a total.
//
// It is differential. Three runs over the same workload, all at batch=256 and
// all with projections off:
//
//	verify        env.Verify() alone, no database at all
//	quarantine    an unknown kind: duplicate check, verify, log append, heads —
//	              DESIGN.md §7.4 steps 1–3 and 6, with no reducer
//	bare          the whole pipeline
//
// From which: log append = quarantine − verify, and reducer = bare −
// quarantine. The subtraction assumes the parts do not interfere, which is not
// exactly true — a run that writes more pages spends more time in the pager
// regardless of who asked — so the split is indicative and the total is not.
//
// Projections are excluded and measured separately by
// BenchmarkGateAProjections, because their cost is not linear in the number of
// operations and folding a quadratic into a per-operation breakdown would put
// the blame on whichever component happened to be measured beside it.
func BenchmarkGateAProfile(b *testing.B) {
	ops := *gateOps
	ctx := context.Background()

	for i := 0; i < b.N; i++ {
		b.StopTimer()

		// Verification alone, against envelopes nothing will store. This is the
		// one component that can be measured directly rather than by
		// difference, and DESIGN.md §7.4 runs it before any decode, so every
		// operation pays it.
		probe, _ := openGateWorkspace(b, 256, false)
		vw := newWorkload(probe, newPeer(b))
		var verify time.Duration
		for done := 0; done < ops; {
			n := min(genChunk, ops-done)
			envs := vw.next(b, n)
			start := time.Now()
			for j := range envs {
				if err := envs[j].Verify(); err != nil {
					b.Fatalf("verify: %v", err)
				}
			}
			verify += time.Since(start)
			done += n
		}

		qws, _ := openGateWorkspace(b, 256, false)
		qw := newWorkload(qws, newPeer(b))
		qw.kind = "future.thing" // no reducer claims it, so it quarantines
		quarantine := quarantineRun(b, ctx, qws, qw, ops)

		bws, bdir := openGateWorkspace(b, 256, false)
		bare := catchUp(b, bws, bdir, newWorkload(bws, newPeer(b)), ops)

		b.Logf("profile over %d ops at batch=256, no projections (differential, not instrumented):", ops)
		b.Logf("  total                      %9s  %7.0f ops/s  %6.1f µs/op",
			bare.Elapsed.Round(time.Millisecond), bare.opsPerSec(), perOpMicros(bare.Elapsed, ops))
		b.Logf("  signature verification     %9s  %5.1f%% of total  %6.1f µs/op",
			verify.Round(time.Millisecond), pct(verify, bare.Elapsed), perOpMicros(verify, ops))
		b.Logf("  log append + heads         %9s  %5.1f%%  %6.1f µs/op",
			(quarantine - verify).Round(time.Millisecond), pct(quarantine-verify, bare.Elapsed),
			perOpMicros(quarantine-verify, ops))
		b.Logf("  reducer (merge statements) %9s  %5.1f%%  %6.1f µs/op",
			(bare.Elapsed - quarantine).Round(time.Millisecond), pct(bare.Elapsed-quarantine, bare.Elapsed),
			perOpMicros(bare.Elapsed-quarantine, ops))
		b.Logf("  database on disk           %9s  %.0f B/op",
			bytes(bare.DBBytes+bare.WALBytes), float64(bare.DBBytes+bare.WALBytes)/float64(ops))

		b.StartTimer()
	}
	b.ReportMetric(0, "ns/op")
}

func perOpMicros(d time.Duration, ops int) float64 {
	if ops == 0 {
		return 0
	}
	return float64(d.Microseconds()) / float64(ops)
}

// BenchmarkGateAProjections measures the read model's share at several backlog
// sizes.
//
// It exists because that share used to be the one component that was not linear
// in the number of operations. A remote apply reported no changed entities —
// nothing behind a peer's operation called tx.Notify, and reducers did not report
// what they wrote — so the state-derived projection's Refresh was handed an empty
// set, and its contract reads that as "recompute everything". Once per batch,
// over a table that is growing, is quadratic in the size of the backlog: 469.5
// µs/op at 40,000 operations, extrapolating to about ninety minutes against
// DESIGN.md §18 phase 4's ten-minute budget (docs/gate-a.md §4.4, §7.1).
//
// Reducer.Apply now returns a local.Touched naming the rows it wrote, on the
// remote path as much as the local one, so the refresh is incremental and the
// curve should be flat in ops. The scale-out is still the whole point, and now
// for the opposite reason: a single number would hide whether the growth is gone,
// and whether it is gone is the finding.
//
// What the numbers below mean therefore depends on the *generated* reducer
// reporting precisely — the fixture is the real notes model from
// internal/codegen, not a reducer this file owns. A generated reducer that fell
// back to local.TouchedEverything would compile, converge, and quietly restore
// the quadratic, and this benchmark is the only thing that would notice.
func BenchmarkGateAProjections(b *testing.B) {
	for _, ops := range []int{10_000, 20_000, 40_000, 80_000} {
		b.Run(fmt.Sprintf("ops=%d", ops), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				off, offDir := openGateWorkspace(b, 256, false)
				on, onDir := openGateWorkspace(b, 256, true)
				b.StartTimer()

				bare := catchUp(b, off, offDir, newWorkload(off, newPeer(b)), ops)
				full := catchUp(b, on, onDir, newWorkload(on, newPeer(b)), ops)

				b.StopTimer()
				b.ReportMetric(full.opsPerSec(), "ops/s")
				b.ReportMetric(0, "ns/op")
				b.Logf("ops=%d: without projections %s (%.0f ops/s), with %s (%.0f ops/s) — "+
					"read model costs %s, %.1f µs/op, %.1fx",
					ops, bare.Elapsed.Round(time.Millisecond), bare.opsPerSec(),
					full.Elapsed.Round(time.Millisecond), full.opsPerSec(),
					(full.Elapsed - bare.Elapsed).Round(time.Millisecond),
					perOpMicros(full.Elapsed-bare.Elapsed, ops),
					float64(full.Elapsed)/float64(bare.Elapsed))
				b.StartTimer()
			}
		})
	}
}

func pct(part, whole time.Duration) float64 {
	if whole <= 0 {
		return 0
	}
	return 100 * float64(part) / float64(whole)
}

// quarantineRun is catchUp for a workload whose kind no reducer claims. It is
// separate only because the success condition differs: nothing is applied, and
// a run that reported Applied would mean the kind is now known and the
// measurement is of something else entirely.
func quarantineRun(tb testing.TB, ctx context.Context, ws *local.Workspace, w *workload, ops int) time.Duration {
	tb.Helper()
	var elapsed time.Duration
	for done := 0; done < ops; {
		n := min(genChunk, ops-done)
		envs := w.next(tb, n)
		start := time.Now()
		out, err := ws.ApplyBatch(ctx, envs)
		elapsed += time.Since(start)
		if err != nil {
			tb.Fatalf("quarantine batch: %v", err)
		}
		if out.Quarantined != n {
			tb.Fatalf("quarantined %d of %d (%+v) — the probe is measuring the wrong path", out.Quarantined, n, out)
		}
		done += n
	}
	return elapsed
}

// BenchmarkGateAStoreFloor is modernc.org/sqlite with the framework removed: the
// same number of rows of the same shape, inserted into the same schema in
// transactions of the same size, with no signature, no reducer and no
// projection.
//
// It answers DESIGN.md §19.1's second storage row. If the framework's catch-up
// runs close to this, the driver is the wall and the build tag for
// mattn/go-sqlite3 is the lever. If it runs far below, the driver is not the
// problem and switching it would buy nothing.
func BenchmarkGateAStoreFloor(b *testing.B) {
	ctx := context.Background()
	ops := *gateOps

	for i := 0; i < b.N; i++ {
		b.StopTimer()
		ws, dir := openGateWorkspace(b, 256, false)
		author := newPeer(b)
		w := newWorkload(ws, author)

		// Envelopes are still built and signed so the rows carry realistic
		// widths, but nothing here verifies them.
		var elapsed time.Duration
		var written int
		for done := 0; done < ops; done += genChunk {
			n := min(genChunk, ops-done)
			envs := w.next(b, n)

			start := time.Now()
			for from := 0; from < n; from += 256 {
				to := min(from+256, n)
				err := ws.Commit(ctx, func(tx *local.Tx) error {
					for _, env := range envs[from:to] {
						if _, err := tx.Exec(
							`INSERT OR IGNORE INTO ops
							   (op_id, workspace_id, replica_id, seq, hlc, schema_ver, epoch_id,
							    kind, payload, signature, received_at, applied)
							 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1)`,
							env.OpID[:], ws.ID(), env.ReplicaID[:], int64(env.Seq), int64(env.HLC),
							int64(env.SchemaVer), env.EpochID[:], env.Kind, env.Payload,
							env.Signature[:], 0); err != nil {
							return err
						}
						written++
					}
					return nil
				})
				if err != nil {
					b.Fatalf("store floor insert: %v", err)
				}
			}
			elapsed += time.Since(start)
		}

		b.StopTimer()
		b.ReportMetric(float64(written)/elapsed.Seconds(), "ops/s")
		b.ReportMetric(0, "ns/op")
		b.Logf("store floor: %d rows in %s = %.0f rows/s | db %s + wal %s",
			written, elapsed.Round(time.Millisecond), float64(written)/elapsed.Seconds(),
			bytes(fileSize(filepath.Join(dir, "app.db"))),
			bytes(fileSize(filepath.Join(dir, "app.db-wal"))))
		b.StartTimer()
	}
}

// ── the correctness half ────────────────────────────────────────────────────

// TestBatchMatchesSingleApplyOnTheGeneratedModel is the equivalence property
// against the real reducer rather than against a hand-written one: the same
// operations applied one at a time and in batches must leave the same write
// model, fingerprint included (DESIGN.md §13.3).
//
// It lives beside the benchmark because it is the assertion that makes the
// benchmark's subject the right one. A fast ApplyBatch that converged
// differently would be a regression dressed as a result.
func TestBatchMatchesSingleApplyOnTheGeneratedModel(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	const ops = 600 // spans several batches at the default cap of 256

	// The two replicas must share a workspace identifier. An add-tag in an
	// observed-remove set is derived from the operation's own content hash
	// (DESIGN.md §7.3), which covers the workspace id — so two workspaces with
	// different identifiers would produce different tags for the same edit and
	// diverge for a reason that has nothing to do with batching.
	single, batched := twinReplicas(t)
	author := newPeer(t)
	// The peer is a member of both replicas: the grant is authored on the one
	// that founded the workspace and delivered to the other, which is what
	// replication would do (DESIGN.md §9.2).
	local.AdmitForTest(t, single, local.ReplicaID(author.pub), batched)
	envs := newWorkload(single, author).next(t, ops)

	for _, env := range envs {
		if _, err := single.Apply(ctx, env); err != nil {
			t.Fatalf("single apply: %v", err)
		}
	}

	res, err := batched.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	if res.Applied != ops {
		t.Fatalf("ApplyBatch = %+v, want %d applied", res, ops)
	}

	want, err := single.Fingerprint(ctx, gen.Schema().Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	got, err := batched.Fingerprint(ctx, gen.Schema().Fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("batched state differs from one-at-a-time\n  single  %s\n  batched %s",
			local.FingerprintHex(want), local.FingerprintHex(got))
	}

	// The fingerprint of two empty databases matches too.
	n, err := notes.Of(batched).Query().Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n < ops/8 {
		t.Fatalf("converged on %d entities from %d operations — too few to be exercising anything", n, ops)
	}
}

// twinReplicas returns two applications holding the *same* workspace, so an
// envelope is valid against both.
//
// There is no join protocol yet (DESIGN.md §9.5), and a workspace identifier is
// the hash of its genesis operation, so the only way to get two replicas of one
// workspace today is to copy the directory before anything is authored. The
// copied replica key is removed so each opens with a fresh signing identity —
// two devices sharing a replica_id is the one thing DESIGN.md §16.2 names as
// genuinely corrupting. This is converge_test.go's harness; when enrolment
// lands, both go away together.
func twinReplicas(t *testing.T) (*local.Workspace, *local.Workspace) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()

	seedDir := filepath.Join(root, "seed")
	seed, err := local.Open(ctx, gateConfig(seedDir, true))
	if err != nil {
		t.Fatalf("open the seed replica: %v", err)
	}
	ws, ok := seed.Active()
	if !ok {
		t.Fatal("the default bootstrap created no workspace")
	}
	id := ws.ID()
	if err := seed.Close(ctx); err != nil {
		t.Fatalf("close the seed replica: %v", err)
	}

	out := make([]*local.Workspace, 2)
	for i := range out {
		dir := filepath.Join(root, fmt.Sprintf("replica-%d", i))
		copyTree(t, seedDir, dir)
		// Replica 0 keeps the copied key, so it is the device that founded this
		// workspace and holds the capability its founding grant conferred
		// (ROADMAP decision 3); replica 1 gets a new key, which is what makes the
		// two two devices. Clearing both would leave a workspace whose owner's key
		// exists nowhere and whose operations would all be stored unapplied.
		if i > 0 {
			if err := os.Remove(filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key")); err != nil {
				t.Fatalf("clear replica %d's copied key: %v", i, err)
			}
		}
		app, err := local.Open(ctx, gateConfig(dir, true))
		if err != nil {
			t.Fatalf("open replica %d: %v", i, err)
		}
		t.Cleanup(func() { _ = app.Close(context.Background()) })
		w, ok := app.Active()
		if !ok || w.ID() != id {
			t.Fatalf("replica %d opened %v, want workspace %s", i, ok, id.Short())
		}
		out[i] = w
	}
	return out[0], out[1]
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// TestGateAHarnessRuns is the smoke test that keeps the benchmark honest
// between gate runs: the workload must actually apply, and the database must
// actually be on disk. Both are failures that would show up as a spectacular
// throughput rather than as an error.
func TestGateAHarnessRuns(t *testing.T) {
	if testing.Short() {
		t.Skip("gate A harness opens a real database and applies a few thousand operations")
	}
	t.Parallel()

	ws, dir := openGateWorkspace(t, 256, true)
	r := catchUp(t, ws, dir, newWorkload(ws, newPeer(t)), 2_000)

	if r.Applied != 2_000 {
		t.Fatalf("applied %d of 2000", r.Applied)
	}
	if r.DBBytes == 0 {
		t.Fatalf("no app.db under %s — the gate would be measuring an in-memory database", dir)
	}
	t.Logf("%d ops in %s = %.0f ops/s, db %s + wal %s",
		r.Ops, r.Elapsed.Round(time.Millisecond), r.opsPerSec(),
		bytes(r.DBBytes), bytes(r.WALBytes))
}

// Does lowering the apply batch make the read model worse, and by how much?
//
// docs/gate-a.md §7 recommends Limits.MaxOpsPerBatch 256 → 64, measured as both
// 16% faster and holding the write lock a quarter as long. 0.1-d split the wire
// cap from the apply batch, which removed the reason §7 gave for not acting on
// it — and then raised a competing concern: a state projection with no
// changed-set recomputed once per transaction, so quartering the batch
// quadrupled how often it recomputed per operation.
//
// The competing concern is what 0.1-f removed rather than balanced. A refresh
// now costs the rows the batch actually wrote, so a smaller batch means more
// refreshes over proportionally fewer rows each and the per-operation cost should
// be roughly flat in the batch size. Whether that is what happens is a
// measurement, not an argument, and this is still it — it is now the check that
// the trade-off is gone rather than the weighing of it. Run:
//
//	go test ./local/ -run '^$' -bench 'GateAProjectionsByBatch' -benchtime=1x
func BenchmarkGateAProjectionsByBatch(b *testing.B) {
	for _, ops := range []int{10_000, 20_000, 40_000} {
		for _, batch := range []int{64, 256} {
			b.Run(fmt.Sprintf("ops=%d/batch=%d", ops, batch), func(b *testing.B) {
				for i := 0; i < b.N; i++ {
					b.StopTimer()
					off, offDir := openGateWorkspace(b, batch, false)
					on, onDir := openGateWorkspace(b, batch, true)
					b.StartTimer()

					bare := catchUp(b, off, offDir, newWorkload(off, newPeer(b)), ops)
					full := catchUp(b, on, onDir, newWorkload(on, newPeer(b)), ops)

					b.StopTimer()
					b.ReportMetric(full.opsPerSec(), "ops/s")
					b.ReportMetric(perOpMicros(full.Elapsed-bare.Elapsed, ops), "proj-µs/op")
					b.ReportMetric(0, "ns/op")
					b.Logf("ops=%d batch=%d: bare %s (%.0f ops/s), with projections %s (%.0f ops/s) — "+
						"read model costs %.1f µs/op, %.2fx",
						ops, batch,
						bare.Elapsed.Round(time.Millisecond), bare.opsPerSec(),
						full.Elapsed.Round(time.Millisecond), full.opsPerSec(),
						perOpMicros(full.Elapsed-bare.Elapsed, ops),
						float64(full.Elapsed)/float64(bare.Elapsed))
					b.StartTimer()
				}
			})
		}
	}
}
