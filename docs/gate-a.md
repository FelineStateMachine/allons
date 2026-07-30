# Gate A — storage throughput

ROADMAP 0.0.4 calls this a gate rather than a metric:

> A million-op catch-up that is unusable on the single-writer connection means a
> storage redesign, and every subsequent milestone assumes the current one.
> Finding out here costs 0.0.4; finding out at 0.5.0 costs everything built on
> top.

So this document is written to be checkable: the threshold is stated before the
numbers, the method says what was and was not measured, and the section on what
would invalidate the result is not an afterthought.

---

## 1. The threshold, declared first

DESIGN.md §18 phase 4's exit criterion is *"cold join of a 1M-op workspace
completes over a relay"*. That is the load-bearing sentence, and it has two
halves: receiving a million operations and applying them. Gate A is only about
the second.

The receive side sets the scale. DESIGN.md §16.1 fixes `PeerBytesPerHour` at
256 MiB — the framework's own receiver-side rate limit. A million operations of
this shape are roughly 350 MB on the wire, so **receiving** a 1M-op backlog
takes on the order of 1.4 hours before any storage work happens at all. Storage
therefore does not have to be fast in the abstract; it has to be small enough
against that number that it is not what makes phase 4 fail.

Two thresholds, both fixed before the million-op runs:

**T1 — throughput.** A million operations must apply in **≤ 10 minutes**, i.e.
**≥ 1,667 ops/s** sustained to the end of the backlog. Ten minutes is under
1/8th of the transfer the framework's own rate limit implies, so at that speed
storage cannot be the reason a cold join does not complete; and a ten-minute
progress bar, once, at join, is a setup step rather than a defect.

**T2 — write-lock hold.** DESIGN.md §19.1 names *"SQLite single-writer
contention under sync bursts"* as the risk that `MaxOpsPerBatch` exists to
bound. A full 256-operation batch must hold the writer connection for **≤ 100
ms**, so a local commit that queues behind one still returns inside the window
that reads as instant. 100 ms per 256 operations is **≥ 2,560 ops/s**.

T2 binds. The gate passes at **≥ 2,560 ops/s sustained over a million
operations**, and fails below it.

Honest note on ordering: a 20,000-op probe was run while the harness was being
built, before these thresholds were written down. Both thresholds are derived
from §16.1's rate limit and §19.1's contention risk, not from that probe, and
neither number was adjusted afterwards.

---

## 2. Machine

| | |
|---|---|
| `go env GOOS GOARCH` | `darwin` `arm64` |
| CPU | Apple M5 Pro (18 logical CPUs reported by the runtime) |
| RAM | 48 GB |
| Disk | internal APFS volume, **SSD**; 524 GB free |
| OS | macOS 26.5.1 |
| Go | 1.26.5 |
| Driver | `modernc.org/sqlite` v1.55.0 (pure Go, DESIGN.md §6's default) |

Pragmas actually in force on the write connection, read back rather than
assumed: `journal_mode=wal`, `synchronous=1` (NORMAL), `foreign_keys=1`,
`page_size=4096`, `cache_size=-2000` (**2 MiB**), `wal_autocheckpoint=1000`.

Benchmarks were run **without `-race`**. Race detection distorts these timings
by roughly 5–20x and would answer a question nobody is asking. `-race` is used
for the correctness suite instead (§8).

---

## 3. Method

`local/bench_test.go`. Everything runs against the real generated notes fixture
(`internal/codegen/testdata/build/notes`) — real reducers, real merge
statements, real projections — and a real on-disk SQLite file under the test's
temporary directory. Not `:memory:`: the gate is about the WAL and the pager,
and an in-memory database answers a different question. The harness asserts
`app.db` exists and is non-empty, so an accidental in-memory run fails rather
than reporting a spectacular number.

The workload is one absent peer's month of edits: one `notes.create` per four
operations and `notes.update` for the rest, spread over the entities that
already exist, each with a body string, a counter increment, a tag add and a
pinned flag. Every envelope is distinct and signed by an `ed25519` key that is
**not** this replica's, so the whole of DESIGN.md §7.4 runs on every operation
— duplicate check, signature verification, decode, merge, log append,
projections. Every batch's `BatchResult.Applied` is asserted to equal the batch
size, which is what rules out the failure mode where a batch silently no-ops
because every operation came back `AlreadyApplied`.

Building and signing the backlog is excluded from the timings. It is the
sending peer's work, and folding one `ed25519` *signature* per operation into a
storage figure would inflate it by about 25 µs/op for no reason. Envelopes are
generated 8,192 at a time so peak memory is a property of the chunk rather than
of the backlog.

The component breakdown is **differential, not instrumented**. The same
workload is run through three deliberately shortened pipelines — verification
alone, then an unknown op kind (which verifies, appends and advances heads but
never reduces), then the whole pipeline — and the differences attributed. That
assumes the parts do not interfere, which is not exactly true: a run that
writes more pages spends more time in the pager regardless of which component
asked for it. The split is indicative; the totals are measured.

Every configuration was run three times (`-count=3`). Spreads are reported.

---

## 4. Results

### 4.1 The curve — one million operations, projections off

Three runs each, `-benchtime=1x -count=3`, on the machine in §2.

| batch | ops/s | wall time for 1M | WAL | spread |
|---:|---:|---|---:|---|
| 1 | 2,895 / 3,199 / 3,143 | 5m45s / 5m13s / 5m18s | 4.0 MiB | ±5% |
| 16 | 3,977 / 3,988 / 4,045 | 4m11s / 4m11s / 4m07s | 4.4 MiB | ±1% |
| **64** | **4,250** | **3m55s** | 5.0 MiB | — |
| 256 | 3,690 / 3,657 | 4m31s / 4m33s | 8.2 MiB | ±1% |

Database on disk: **1,006 MiB for a million operations — ~1,060 B/op**, stable to
within 0.5 MiB across every configuration. Peak resident 39–48 MiB, i.e. a
property of the 8,192-envelope generation chunk and not of the backlog, which is
what the chunking was for.

~~**The curve turns over, and 256 is on the wrong side of it.** 1 → 16 buys 26%,
16 → 64 buys another 6%, and 64 → 256 *loses* 14%.~~ The WAL column is the tell:
a 256-operation transaction leaves 8.2 MiB of WAL against 5.0 at 64, because it
dirties more pages than the 2 MiB page cache (§2) holds and the pager spills
them mid-transaction instead of writing them once at commit.

This was worth measuring rather than assuming. The four sizes were chosen so the
`MaxOpsPerBatch = 256` default from §16.1 would be "either justified or revealed
as wrong", and it is revealed as wrong — on *both* axes, which is the unusual
part. ~~**64 is 16% faster and holds the write lock a quarter as long**: 15 ms per
batch against 70 ms. There is no trade here to balance, so §7 recommends the
change.~~

#### 4.1a Re-measured, and the 16% does not reproduce

The throughput half of the paragraph above is **withdrawn**. It was flagged as
unreproducible by the project owner, re-run here, and it does not hold.

`-bench 'GateACatchUp/batch=(64|256)/projections=off' -benchtime=1x -count=3
-gate.ops=1000000`. Machine as §2. Load average 4.7–6.3 throughout: no other
build, test or agent work of this project was running, but this is a desktop
session with a browser and chat applications open, not a dedicated quiet host.
Stating that rather than the word "idle", because the word is what let the
original figure stand.

| batch | ops/s, three runs | wall time for 1M | WAL | spread |
|---:|---|---|---:|---|
| 64 | 3,755 / 3,917 / 3,912 | 4m26s / 4m15s / 4m16s | 5.0 MiB | ±2.1% |
| 256 | 3,962 / 4,014 / 4,001 | 4m12s / 4m09s / 4m10s | 8.1–8.2 MiB | ±0.7% |

**256 is 2–3% faster than 64, not 16% slower**, and the difference is the same
order as the spread. Dropping the first batch=64 run as cold leaves 1.9%. There is
no turnover in the curve at these two sizes; there is a tie.

Everything else in §4.1 reproduces *exactly*, which is what makes the throughput
disagreement worth trusting rather than dismissing as a different machine:

| | §4.1 | re-run |
|---|---|---|
| database on disk | 1,006 MiB, ~1,060 B/op | 1,005.7 MiB, 1,060 B/op (1,063 at 256) |
| WAL at 64 / at 256 | 5.0 / 8.2 MiB | 5.0 / 8.1–8.2 MiB |
| peak resident | 39–48 MiB | 48.1 MiB |

So the pager-spill mechanism the WAL column describes is real and is *not* what
sets throughput here.

~~**The write-lock half of the claim stands.** It was not re-measured directly, but
it follows from these numbers: 64 operations at 3,912 ops/s is **16.4 ms** of lock
hold per batch, and 256 at 4,001 ops/s is **64 ms**. That is the quarter §4.1
claimed, and T2's 100 ms ceiling is met at both sizes.~~

> **Withdrawn by §7.5, which measured it instead of deriving it.** The measured
> waits are 30.9 ms and 96.7 ms at the median and 62.4 ms and 144.8 ms at the
> maximum — the derivation is low by about half at p50 and by two to four times at
> the tail. A 256-operation batch exceeds 100 ms **41.8%** of the time with no
> projection at all, so T2 is not met at both sizes; it is met at `batch=64` only,
> and only with projections off. The sentence "it was not re-measured directly,
> but it follows from these numbers" is the whole error: it does not follow, and
> the way to find that out was to build the second writer this document never had.

**T1 is met at both sizes** — 3,900+ ops/s against a 1,667 ops/s threshold — so
nothing about Gate A's verdict changes. What changes is §7: its recommendation
rested on "both directions favour 64, so there is no trade to weigh", and with the
throughput advantage gone, the write-lock hold is the *only* argument for it. §7.2
withdraws it for an unrelated and stronger reason, so the two agree, but they
agree by accident and this is the honest reason.

**Batch sizes 1 and 16 were not re-run.** The contested claim was 64 against 256
and running four sizes at three counts each is two hours of machine time for a
question nobody asked. The 1 → 16 → 64 part of the curve is therefore still §4.1's
single-machine figure and should be treated as such.

**Even the unbatched path clears the gate.** `batch=1` is one transaction and one
WAL commit per operation, which is what `Workspace.Apply` did before
`ApplyBatch` existed, and it still sustains ~3,000 ops/s over a million
operations.

### 4.2 The driver is not the wall

`BenchmarkGateAStoreFloor` — same row shapes, same schema, same 256-row
transactions, no signature, no reducer, no projection:

**38,512 and 39,134 ops/s.**

The framework's catch-up runs at roughly **11% of the driver's ceiling**. That
answers DESIGN.md §19.1's second storage row directly: `modernc.org/sqlite` is
not the limiting factor, and the `mattn/go-sqlite3` build tag is a lever with
nothing to pull against. There is a 9x headroom above where we sit.

### 4.3 Where the time goes

`BenchmarkGateAProfile`, 200,000 operations, batch=256, projections off.
Differential, with the caveat in §3.

| component | time | share | µs/op |
|---|---:|---:|---:|
| total | 53.8s | 100% | 269.2 |
| reducer (merge statements) | 32.7s | **60.7%** | 163.5 |
| log append + heads | 15.6s | 28.9% | 77.8 |
| signature verification | 5.6s | 10.4% | 27.9 |

The reducer dominates. That is the useful part of this table: it says the lever
for a faster catch-up is the generated merge SQL — the per-field
`UPDATE … WHERE (hlc, rep) < (?, ?)` statements of §7.3, one per changed field —
and *not* storage, the driver, or crypto. `ed25519` verification, the thing that
looks expensive, is a tenth of it.

### 4.4 The read model does not scale on the remote-apply path

`BenchmarkGateAProjections`, batch=256, the shipped fixture's state projection:

| backlog | without | with | projection cost | ratio |
|---:|---:|---:|---:|---:|
| 10,000 | 5,244 ops/s | 4,132 ops/s | 51.3 µs/op | 1.3x |
| 20,000 | 4,845 ops/s | 3,490 ops/s | 80.1 µs/op | 1.4x |
| 40,000 | ~4,800 ops/s | 2,595 ops/s | ~178 µs/op | ~1.9x |

**Per-operation cost grows with backlog size, which means total cost is
quadratic.** The cause is known and was recorded in `docs/deferred.md` before
this measurement: a remote apply reports no changed entities, because nothing
tells a reducer to call `Notify` for somebody else's operation, so
`StateProjection.Refresh` is called with an empty set — and its contract reads
that as *recompute everything* (§7.5). Once per batch, over a table that is
growing.

Extrapolated, 1M operations with this projection enabled is on the order of an
hour and a half, against a ten-minute budget. So this is not a rounding error to
be optimised later; it is the one thing measured here that fails.

It is a **read-model** defect, not a storage one, and the distinction is the
whole reason the two dimensions were measured separately. ~~The fix is the one
already named in `docs/deferred.md`: reducers report the rows they touched, so
`Refresh` receives a real changed-set on the remote path as it already does on
the local one. That is a change to the `Reducer` contract and therefore to every
generated reducer, which is why it wants doing once and deliberately.~~

**That fix has landed and this defect is still open. See §7.2.** Reducers do now
report the rows they touched, and the changed set a remote apply supplies is
precise. The per-operation cost still grows with backlog, because the projection
recounts each *affected tag* over a table that grows one row per operation and an
average batch affects 13 of the workload's 17 tags. The empty changed set was
real, and it was not the binding constraint. Nothing in this section was wrong
about *what* was measured; the sentence struck through above was wrong about what
would follow from fixing it.

### 4.5 A note on how batch=256 was obtained

The `-count=3` sweep was interrupted after the `batch=64` group, so `batch=256`
was re-run separately at `-count=2`.

Worth recording, because an earlier draft of this document predicted from the
curve's shape that 256 would land "within a few percent of `batch=64`". It did
not — it is 14% below. The prediction is left here rather than quietly deleted,
because the reason four batch sizes were measured instead of two and an
extrapolation is precisely that the extrapolation was wrong.

---

## 5. Verdict

**The gate passes for what it was written to test, and it found one real
problem beside it.**

**Storage: PASS.** Against T2's binding threshold of ≥2,560 ops/s sustained over
a million operations, the default configuration delivers ~4,250 ops/s and even
the unbatched path delivers ~3,000. A million-operation catch-up applies in
**under four minutes**, against a ten-minute budget and against the ~1.4 hours
that §16.1's own `PeerBytesPerHour` implies for *receiving* the same backlog.
Storage is not what will make DESIGN.md §18 phase 4's cold join fail. **No
storage redesign is required, and every milestone after 0.0.4 may go on
assuming the current design.**

~~T2's write-lock clause holds at every batch size measured, though not with equal
room: 70 ms per batch at 256 against the 100 ms budget, and 15 ms at 64. A local
commit queued behind a catch-up batch returns inside the window that reads as
instant either way, but the margin at 64 is the one worth having.~~

> **Withdrawn by §7.5.** Measured rather than derived, a local commit queued
> behind a catch-up batch waits 96.7 ms at the median and 144.8 ms at worst at
> `batch=256` with projections off, and 198.7 ms at the median at the shipping
> default with projections on. T2 holds at `batch=64` with no projection and
> nowhere else. This paragraph is the claim §7.5 exists to correct, and it is left
> in place because the storage verdict above it still stands and the two should
> not be confused.

**Read model: FAIL, and it blocks phase 4 rather than this milestone.** A
`StateProjection` maintained across a remote catch-up is quadratic in backlog
size. Nothing in 0.0.x is affected — there is no networked catch-up yet — but
DESIGN.md §18 phase 4's exit criterion is exactly "cold join of a 1M-op
workspace", and that criterion cannot be met with this path unchanged. Recorded
in `docs/deferred.md` with the fix and its cost.

**Driver: not implicated.** At 11% of the pure-driver floor, pure-Go SQLite has
9x of headroom over where the framework sits. §19.1's `mattn/go-sqlite3` build
tag stays a contingency for a workload that does not exist yet.

### What would invalidate this

- **An fsync-per-batch ACK.** `docs/deferred.md` records that ACK currently means
  "committed" rather than "fsynced", and that 0.5.0's compaction floor needs the
  stronger promise. `synchronous=FULL` on the apply path changes precisely what
  this document measures, so Gate A must be re-run when that lands rather than
  assumed to survive it.
- **A spinning disk, or a network filesystem.** Every number here is an APFS SSD.
  §2 names the disk for this reason.
- **A wider model.** The fixture's `Note` has four replicated fields. The
  reducer's 60.7% is roughly linear in changed fields per operation, so a model
  with twenty would move the total substantially. The gate should be re-run
  against the widest real model a design partner brings.
- **More than one projection.** §4.4 measures one. Two would compound.
- **A different platform.** darwin/arm64 with 18 cores. The single writer means
  core count matters less than it looks, but fsync behaviour is per-platform.

### Reproducing

```
# the gate
go test ./local/ -run '^$' -bench 'GateACatchUp' -benchtime=1x -count=3 -gate.ops=1000000

# where the time goes, and whether the driver is the wall
go test ./local/ -run '^$' -bench 'GateAProfile'    -benchtime=1x -gate.ops=200000
go test ./local/ -run '^$' -bench 'GateAStoreFloor' -benchtime=1x -count=2 -gate.ops=200000

# the read model's growth
go test ./local/ -run '^$' -bench 'GateAProjections' -benchtime=1x
```

Never with `-race`. The ordinary suite runs these at `-gate.ops=50000`, which is
seconds rather than minutes, so the gate stays runnable without being a tax.

---

## 7. One recommendation this produced

**Lower `Limits.MaxOpsPerBatch` from 256 to 64.**

§4.1 measures 64 as 16% faster than 256 *and* holding the write lock for a
quarter as long — 15 ms per batch against 70 ms. Both directions favour it, so
there is no trade to weigh, which is rare enough to act on.

> **Both halves of that sentence have since been overtaken, and the
> recommendation is withdrawn twice over.** §4.1a re-measures the throughput
> advantage at 2–3% *against* 64 rather than 16% for it, so "both directions
> favour it" is no longer true. §7.2 withdraws the recommendation on the read
> model's numbers, which is the stronger reason. The rest of this section is kept
> as written because the reasoning it records is still the reasoning that was
> acted on, and §7.1 and §7.2 are the corrections.

The cause is visible in the WAL column: a 256-operation transaction dirties more
pages than the 2 MiB page cache holds, so the pager spills mid-transaction
rather than writing once at commit. It is a property of this page-size and
cache-size pairing rather than a universal optimum, so the number belongs in
`Limits` where an application can move it — which it already is.

Not changed as part of Gate A, for two reasons. `MaxOpsPerBatch` also bounds the
`Ops` batch on the wire (§8.1's "≤ 256 per batch"), so the two uses want
separating before either moves — a receiver's transaction size and a sender's
frame budget are not the same decision and should not share a constant. And the
figure should be re-measured once ACK means fsynced (`docs/deferred.md`), because
`synchronous=FULL` changes the cost of a commit and therefore where this curve
turns over.

Filed here rather than in `docs/deferred.md`: that file is for things that are
wrong, and this is a default that is merely suboptimal.

### 7.1 The split happened, and then the recommendation was withdrawn

0.1-d split the two uses, which removed the first objection above:
`wire.MaxOpsPerFrame` stays frozen at 256 and `sync.MaxApplyBatch` became 64 on
the receiver's own transaction.

**The recommendation to lower `Limits.MaxOpsPerBatch` is withdrawn.** It was
measured against a workspace with no state projection, and every real application
has one. `BenchmarkGateAProjectionsByBatch` measures both sizes with the read
model on:

| backlog | batch | projection cost | overall |
|---:|---:|---:|---:|
| 10,000 | 256 | 42.1 µs/op | 4,895 ops/s |
| 10,000 | 64 | 104.4 µs/op | 3,694 ops/s |
| 20,000 | 256 | 72.1 µs/op | 4,103 ops/s |
| 20,000 | 64 | 194.7 µs/op | 2,652 ops/s |
| 40,000 | 256 | 120.2 µs/op | 3,213 ops/s |
| 40,000 | 64 | **469.5 µs/op** | **1,512 ops/s** |

The mechanism is not in doubt, because the per-*batch* projection cost is the same
at both sizes: at 40,000 operations it is 18.78 s over 625 batches (30.0 ms) at
64, and 4.81 s over 156 batches (30.8 ms) at 256. A state projection with no
changed-set recomputes once per transaction and its cost is a function of table
size, not batch size (§4.4, and the quadratic entry in `docs/deferred.md`). So
quartering the batch does not make each recompute cheaper. It buys four times as
many of them.

This leaves a real trade on the receiver's path rather than a clear answer, which
is why 0.1-d's `MaxApplyBatch = 64` is **left alone** rather than reverted:

- 64 holds the write lock for a shorter *single* stall — about 45 ms per batch
  against about 100 ms — which is what §19.1 cares about for a keystroke landing
  during a catch-up.
- 256 finishes the catch-up in half the wall-clock time: 12.4 s against 26.5 s at
  40,000 operations, so it holds the lock far less in total.

~~Both are defensible and neither is right. The trade only exists because remote
apply recomputes everything, and it disappears entirely when the `Reducer`
contract change lands — at which point 64 wins on every axis and this
recommendation should be reinstated for both constants.~~

### 7.2 The contract change landed, and the recommendation is still withdrawn

**The prediction in the struck-through paragraph was wrong, and this section is
what replaces it.** Reducers now report the rows they wrote, so a remote apply
hands `Refresh` a precise changed set — 18 entities for a 64-operation batch,
instrumented. The trade did **not** disappear.

Re-measured, `-benchtime=1x -count=2`, load average 2.6–3.4, no other agents
running. Both columns are this build; §7.1's column is kept beside them:

| backlog | batch | §7.1, before | after | after, indexed |
|---:|---:|---:|---:|---:|
| 10,000 | 256 | 42.1 µs/op | 56.8 | 49.6 |
| 10,000 | 64 | 104.4 µs/op | 142.2 | 111.5 |
| 20,000 | 256 | 72.1 µs/op | 99.0 | 83.6 |
| 20,000 | 64 | 194.7 µs/op | 275.3 | 198.0 |
| 40,000 | 256 | 120.2 µs/op | 171.4 | 139.0 |
| 40,000 | 64 | **469.5 µs/op** | **594.3** | **393.6** |

**256 is still about 3x cheaper than 64 on the projection axis at every backlog,
so §7's recommendation to lower `Limits.MaxOpsPerBatch` is not reinstated, and
`sync.MaxApplyBatch` stays at 64 for the same reason as before** — shorter
individual stalls against roughly half the total wall clock. The trade §7.1
describes is intact.

Three things about that table need saying plainly.

**It got worse, and the comparison is defensible.** §7.1 warns that its absolute
throughputs are not comparable to §4.1's, and the same caution applies in reverse
here — except that this run's *no-projection* baselines came out 15–25% **faster**
than §7.1's overall figures, so the machine was quieter, not busier. A quieter
machine producing a higher per-operation projection cost is evidence about the
code rather than about the machine. The direction is reliable; the exact ratio is
not.

**Why it got worse is measured, not guessed.** Before, a refresh was one
whole-table aggregate with a `GROUP BY`, once per transaction. Now it is one
aggregate *per affected tag*, and an average batch affects 13 of the workload's 17
distinct tags (`inbox` plus `tag-0`…`tag-15`). Thirteen passes cost more than one.
The per-*batch* cost is the tell: it was flat at 30.0 ms (batch=64) and 30.8 ms
(batch=256) before, and is now 38.0 ms and 43.9 ms — a cost that moves with the
number of operations in the transaction is a cost that is reading the changed set.
So the contract change is working. It is being spent on the wrong shape of
refresh.

**The growth rate is unchanged, so the quadratic is not fixed.** 56.8 → 99.0 →
171.4 µs/op across 10k/20k/40k at batch=256 is still linear in backlog.
`notes_tags` grows one row per operation (6,432 → 12,832 → 19,232 rows,
instrumented mid-run) and 13 of 17 tags is most of it, so an "incremental" refresh
still visits a linearly growing row set however precise the changed set is. The
remaining work is a projection design that is O(rows changed) rather than O(rows
carrying an affected tag) — see `docs/deferred.md`.

### 7.3 The projection was redesigned, and the quadratic in the refresh is gone

> **The heading is wrong and §7.4 is the correction.** The quadratic is not gone.
> Measured inside `Refresh` rather than by differencing two runs, a 4x backlog
> costs 15.6x the refresh time — per-operation cost still rising linearly, total
> work still quadratic. What this section actually establishes, and what stands,
> is a large **constant-factor** win: 594 → 101 µs/op at 40,000 operations. Two
> specific claims below do not survive: that the growth is "sub-linear, so the
> per-operation cost no longer tracks table size", which holds only over the
> 10,000→40,000 range it was measured on; and that flat row counts show "the
> row-visit count is now independent of table size, which is the property the
> milestone was for", which counts rows *returned* and cannot see the cost that
> actually grows. The section is kept as written because the design it records is
> the design that shipped, and because the inference it got wrong — reading flat
> row counts as flat cost — is worth leaving visible.

§7.2's remaining work was a refresh costing O(rows the transaction changed) rather
than O(rows carrying an affected tag). `TagFacets` now keeps a projection-owned
**membership** table — one row per (tag, note) that currently counts — and moves
each count by the *membership* delta rather than recomputing an aggregate.

Re-measured, same benchmark, `-count=2`, load average 3.8–4.9. The `before` column
is §7.2's, i.e. after the `Reducer` contract change and before this:

| backlog | batch | before | after | before ms/batch | after ms/batch |
|---:|---:|---:|---:|---:|---:|
| 10,000 | 256 | 56.8 µs/op | **46.0** | 14.5 | **11.8** |
| 10,000 | 64 | 142.2 µs/op | **62.1** | 9.1 | **4.0** |
| 20,000 | 256 | 99.0 µs/op | **40.5** | 25.3 | **10.4** |
| 20,000 | 64 | 275.3 µs/op | **71.3** | 17.6 | **4.6** |
| 40,000 | 256 | 171.4 µs/op | **72.0** | 43.9 | **18.4** |
| 40,000 | 64 | **594.3 µs/op** | **101.1** | 38.0 | **6.5** |

**Growth across a 4x backlog increase: 4.18x → 1.63x at batch=64, and 3.02x →
1.57x at batch=256.** Sub-linear, so the per-operation cost no longer tracks table
size — and *still rising*, which §7.4 is about. Saying "the quadratic is fixed"
without that second clause would be the same mistake §7.2 records.

The mechanism is measured rather than argued. Instrumented at both 40,000 and
160,000 operations — a 4x table — every batch reports the same work:

```
avg_ids=18.0  avg_live=58.0  avg_recorded=10.0  avg_add=48.0  avg_del=0.0
```

Eighteen changed notes, 58 live memberships read, 48 membership rows written,
unchanged at 4x the data. The row-visit count is now independent of table size,
which is the property the milestone was for.

**Why a delta is legitimate here** when the previous version's comment refused
one. The objection was real and it was about a different delta: `notes = notes + 1`
driven by an *operation* is not idempotent, because the same add relayed by two
peers, or drained out of quarantine, would increment twice. A delta driven by a
*membership change* is idempotent, because membership is recomputed from current
state — refreshing twice finds no difference and applies nothing. There is a test
that asserts exactly that, and it fails when the increment is made to fire per row
seen rather than per change.

`Version()` went 1 → 2, which is load-bearing rather than tidy: a database built
by v1 holds counts and no memberships, so adjusting against an empty recorded set
would double every tag on first touch. The version bump makes the first open drop
and rebuild instead.

**§7's recommendation is still not reinstated, but the trade has changed shape.**
At 40,000 operations batch=256 remains cheaper on the projection axis — 72.0
against 101.1 µs/op — and finishes the catch-up in 10.4 s against 12.2 s. What
moved is the size of the penalty: choosing 64 used to cost **2.1x** the total wall
clock (26.5 s against 12.4 s) and now costs **18%**. So `sync.MaxApplyBatch = 64`
stops being a coin-flip and becomes the clear choice for the receiver — a ~2.8x
shorter write-lock hold for 18% more total time — while `Limits.MaxOpsPerBatch`
stays at 256, because a direct `ApplyBatch` caller has no keystroke waiting on it.
That is §7.1's trade resolved by the numbers rather than balanced on judgement.

The **indexed** column is a projection-owned experiment, not this build's default:
three indexes led by the column each statement constrains
(`notes_tags(element, workspace_id, id) WHERE removed = 0`,
`notes_tags(id, element)`, `tag_facets(tag)`). It buys about 1.5x at 40k/64 and
changes no growth rate. Worth recording for two reasons. Under `EXPLAIN QUERY
PLAN` the unindexed statements are `SCAN notes_tags USING COVERING INDEX
notes_tags_live` — a *scan*, because that index is led by `workspace_id` and a
projection refresh has no workspace identifier to bind, which is now its own
entry in `docs/deferred.md`. And an index led by `workspace_id` instead of by
`element` buys **nothing measurable**, which is one wrong measurement this
document owes its own method: the first attempt here used that column order,
reported "indexes do not help", and was corrected only by reading the query plan
rather than trusting the timing.

`Limits.MaxOpsPerBatch` therefore stays at 256. Lowering it would impose the 4x
projection penalty on direct `ApplyBatch` callers, who are not the ones with a
keystroke waiting.

**Caveat on these numbers.** The projection ratios are within-run comparisons
taken under identical conditions and are solid. The absolute throughputs are not
directly comparable to §4.1's: this run used a smaller backlog and shared the
machine with other work, and its no-projection baselines came out about equal at
64 and 256 rather than reproducing §4.1's 16% advantage for 64. That difference is
unexplained and is a reason to re-measure §4.1 on a quiet machine before
reinstating anything, not a reason to trust either figure over the other.

### 7.4 Measured at a million operations, and phase 4 is still not met

§7.3 ends by saying the growth is sub-linear *and still rising*, and that a 4x
sweep at 40,000 operations is not the right instrument for deciding whether
phase 4's budget is met. This section is the direct measurement instead of the
extrapolation.

`-bench 'GateACatchUp/batch=(64|256)/projections=(on|off)' -benchtime=1x
-count=1 -gate.ops=1000000`, one run per configuration, 51m33s of machine time.
Machine as §2. Load average 2.6–4.2 throughout — a desktop session, not a quiet
host, stated for the reason §4.1a states it.

| batch | projections | wall time for 1M | ops/s | T1 (≥1,667) | T2 (≥2,560) |
|---:|---|---:|---:|---|---|
| 64 | off | 4m29.1s | 3,716 | pass | pass |
| 256 | off | 4m14.3s | 3,932 | pass | pass |
| 64 | **on** | **30m20.8s** | **549** | **fail, 3.0x over** | **fail** |
| 256 | **on** | **11m33.1s** | **1,443** | **fail, by 15%** | **fail** |

**The read model, not storage, is what fails the gate at a million operations** —
which is what §5's verdict already said, now with a measured number instead of an
extrapolated one. Storage reproduces §4.1a almost exactly and clears both
thresholds at both batch sizes.

**On what this does and does not say about the redesign.** The 1M run measures
the current code only. The previous projection was never run at a million
operations; §4.4's "about ninety minutes" is an extrapolation from 40,000. So the
improvement *at this scale* is not a measured quantity and is not claimed here.
What is measured is that the redesigned projection takes 30m20s at the shipping
default and 11m33s at `batch=256`, against a ten-minute budget.

#### The growth is still quadratic, measured inside `Refresh` itself

§7.3's heading says the quadratic is gone. **It is not gone, and this is the
measurement that says so** — taken inside `Refresh` rather than by differencing
two runs, because a differential cannot tell projection cost from the cost of
running against a bigger database.

`Refresh` was instrumented with a nanosecond accumulator and counters for which
path it took. `batch=64`, one run each:

| backlog | catch-up total | inside `Refresh` | share | µs/op in `Refresh` |
|---:|---:|---:|---:|---:|
| 40,000 | 12.171 s | 2.340 s | 19.2% | 58.5 |
| 160,000 | 81.101 s | 36.615 s | 45.1% | 228.8 |

**A 4x backlog costs 15.6x the time inside `Refresh`.** Per operation that is
3.9x over 4x the data — an exponent of 0.99, which is per-operation cost rising
*linearly* with backlog and therefore total refresh work that is still
**quadratic**. §7.3 measured 1.63x over 10,000→40,000 and read the curve as
flattening; extended one step further it does not flatten. Small backlogs are
where the fixed costs dominate, which is exactly the range §7.3 had.

**What the redesign did achieve is a constant factor, and a large one** — 594 →
101 µs/op at 40,000 operations, §7.3's own measurement and not in dispute. What
it did not achieve is a change in growth. Both things are true and the section
title claiming otherwise is corrected in place above.

#### Three explanations tested and eliminated

None of these is the cause, and each was measured rather than argued:

- **The `Refresh` fallback to a full rebuild.** `Refresh` rebuilds the whole
  table when it is handed an empty changed set, which would be O(table) for any
  batch that set `touchedAll`. Instrumented over both runs: **one** rebuild each,
  the initial one, against 625 and 2,500 incremental adjustments. Never taken
  during a catch-up.
- **The page cache.** §7.3 attributed the residual to random-key inserts against
  a 2 MiB cache. Raising the write connection's `cache_size` to 64 MiB — verified
  applied by probing `PRAGMA cache_size`, and verified to fail when removed —
  changes the numbers by **less than 1%**: 2.291 s and 36.683 s against 2.340 s
  and 36.615 s. At a million operations it is the same story (30m36s against
  30m20s at `batch=64`), while the same pragma makes `projections=off` 6.8–7.2%
  faster, so the pragma demonstrably works and this path is simply not
  cache-bound.
- **Rows visited.** §7.3's instrumentation showing 18 changed / 58 read / 48
  written unchanged at 4x the table is reproduced here (`avg_ids` flat at 18.0)
  and is *not* evidence of flat cost. It counts rows returned, which cannot see
  work that scales with rows examined or pages touched. Reading it as "the
  row-visit count is now independent of table size, which is the property the
  milestone was for" is the one inference in §7.3 that the data does not support.

So the cost is inside `Refresh`, it is not the rebuild path, it is not the cache,
and the statements' row counts are flat. That narrows it without identifying it,
and identifying it is carried forward rather than guessed at here.

#### The per-batch cost is flat in batch size, which decides the batch question

The mechanism is §7.1's, unchanged, and it is what the wall times above are made
of:

| batch | batches | storage per batch | projection per batch |
|---:|---:|---:|---:|
| 64 | 15,625 | 17.2 ms | **99.3 ms** |
| 256 | 3,906 | 65.1 ms | **112.3 ms** |

A refresh costs about the same whether the transaction carried 64 operations or
256. Quartering the batch does not quarter it; it buys four times as many of
them. That is why `batch=64` spends 25m52s on projections against `batch=256`'s
7m19s.

**§7.3's recommendation for `sync.MaxApplyBatch` is withdrawn, and this is the
third time this section has had to correct itself on the same constant.** §7.3
said choosing 64 costs "18% more total time" and called it "the clear choice for
the receiver — a ~2.8x shorter write-lock hold for 18% more total time". At
40,000 operations that was true. At a million it costs **163%** more, and the
write-lock argument for it does not survive either: a refresh that costs 99 ms at
64 and 112 ms at 256 is not a 2.8x shorter hold, it is a 1.13x shorter one, and
both are over T2's 100 ms ceiling before storage is added at all.

`Limits.MaxOpsPerBatch` stays at 256 for the reason §7.3 gives, which is
unaffected. What `sync.MaxApplyBatch` should be is now an open question rather
than a settled 64, and it should not be moved on this table alone — see §7.5,
because every T2 figure in this document including the one just quoted is derived
from throughput rather than measured.

#### T2 has never been measured as stated

§1 fixes T2 as a *latency* threshold: "a local commit that queues behind one
still returns inside the window that reads as instant." Every T2 number in this
document is instead elapsed time divided by batch count — §4.1a says so
explicitly ("It was not re-measured directly, but it follows from these
numbers"), and §7.1, §7.2 and §7.3 all follow it.

That derivation measures how long an average transaction lasts. T2 is about how
long a commit waits, and the two differ in at least three ways that all flatter
the result: an average hides the tail T2 exists to bound; no benchmark in the
tree has ever had a second writer, so the mutex handoff and the `BEGIN
IMMEDIATE` behind it cost nothing in any run; and a commit arrives partway
through a batch rather than before one.

**Every T2 verdict in this document is therefore provisional, and every one of
them was taken with projections off.** With projections on, the same arithmetic
that produced §4.1a's "16.4 ms / 64 ms, T2 met at both sizes" produces 116 ms and
177 ms — over the ceiling at both. `local/bench_t2_test.go` now measures the
stated quantity directly. Its numbers are not in this document yet, because the
machine was not idle when it was written, and putting a smoke test in a gate
document is how §4.1's 16% got here.

### 7.5 T2 measured as stated, and it fails

§7.4 ends by saying every T2 figure in this document is elapsed time divided by
batch count, and that `local/bench_t2_test.go` measures the stated quantity
instead. It has now been run. **T2 does not hold, including in a configuration
this document has twice recorded as passing it.**

The benchmark runs a real catch-up in one goroutine while a second issues single
local commits against the same workspace and times each one from the caller's
side. Arrivals are jittered from the previous commit's return rather than driven
by a ticker: a ticker pending during a long commit fires the instant the writer
releases, which is the one moment the queue is provably empty, and it produced a
bimodal p50 of 400 µs before it was found and removed.

`-bench 'GateAT2CommitLatency' -benchtime=1x -count=1 -gate.ops=1000000 -v`.
Machine as §2, load average 2.8–4.5.

| batch | projections | p50 | p90 | p99 | max | over 100 ms | samples |
|---:|---|---:|---:|---:|---:|---:|---:|
| 64 | off | 30.9 ms | 39.9 | 44.6 | 62.4 | **0.0%** | 4,989 |
| 256 | off | **96.7 ms** | 116.6 | 130.0 | 144.8 | **41.8%** | 2,388 |
| 64 | on | **198.7 ms** | 364.3 | 419.0 | 451.0 | **73.8%** | 8,071 |
| 256 | on | **274.7 ms** | 475.8 | 522.2 | 540.9 | **80.3%** | 2,400 |

**T2 is met in exactly one configuration: `batch=64` with no state projection.**
Every application this framework is for has one, so the configuration that meets
T2 is not a configuration anybody runs. At the shipping default — `batch=64`,
projections on — the median local commit waits **198.7 ms** against a 100 ms
ceiling, and 74% of commits exceed it.

**§4.1a's derivation understates the wait, and the tail worst.** It computed 16.4
ms and 64 ms per batch from throughput and concluded "T2's 100 ms ceiling is met
at both sizes":

| batch (projections off) | §4.1a derived | measured p50 | measured max |
|---:|---:|---:|---:|
| 64 | 16.4 ms | 30.9 ms (1.9x) | 62.4 ms (3.8x) |
| 256 | 64.0 ms | 96.7 ms (1.5x) | 144.8 ms (2.3x) |

So the derived figure is not a conservative estimate of the same quantity; it is
a different quantity, low by about half at the median and by two to four times at
the tail. **§4.1a's T2 conclusion is withdrawn, and §5's "T2's write-lock clause
holds at every batch size measured" is withdrawn with it.** A 256-operation batch
holds the writer past 100 ms 42% of the time with no projection at all.

**The wait is consistently 1.5–1.9x a whole batch**, where a commit arriving
uniformly within a batch would predict about half of one:

| configuration | one batch | measured p50 | ratio |
|---|---:|---:|---:|
| 64 / off | 16.4 ms | 30.9 ms | 1.88x |
| 256 / off | 64.0 ms | 96.7 ms | 1.51x |
| 64 / on | 116.5 ms | 198.7 ms | 1.71x |
| 256 / on | 177.4 ms | 274.7 ms | 1.55x |

That ratio holds with projections on and off and at both batch sizes, so it is a
property of the queue rather than of the work. The suspected mechanism is that
`sync.Mutex` barges: the catch-up loop releases `store`'s writer mutex and
immediately reacquires it for the next batch, and the queued local commit only
wins once it has waited long enough for the mutex to switch to starvation-mode
handoff — by which point it has lost at least one extra batch. **That is
inference from the regularity plus a reading of `local/store`, and it is not
confirmed.** Confirming it is worth doing before any fix, because if it is right
then the fix is a fair queue at the seam and *not* a smaller batch.

#### What this does to the batch-size question

§7.4 left `sync.MaxApplyBatch` open pending this measurement. It is still a
trade, but both sides are now measured on the axis each cares about, at a
million operations, with projections on:

| | `batch=64` | `batch=256` |
|---|---:|---:|
| catch-up wall clock | 30m20s | **11m33s** |
| local commit, p50 | **198.7 ms** | 274.7 ms |
| local commit, max | **451 ms** | 540.9 ms |

64 is 1.4x better on latency; 256 is 2.6x better on throughput. Neither meets
T2, and neither meets T1 — so this is not a choice between a passing
configuration and a failing one, it is a choice between two failing ones, and it
should not be made until the read model's growth (§7.4) is fixed. Both numbers
move when that lands, and the ratio may invert again: it has already inverted
twice in this document.

**Recorded, because it is the third time this section has been wrong about this
constant.** §7 recommended 64 on a 16% throughput advantage that §4.1a withdrew.
§7.3 kept 64 on a "~2.8x shorter write-lock hold" that this section measures at
1.4x with projections on. The pattern is that every one of those figures was
derived rather than measured, and each time the derivation was optimistic in the
direction the author already preferred.
