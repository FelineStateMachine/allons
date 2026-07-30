# Handoff — picking this up at v0.1.0

Written for the next agent. It assumes you have read nothing yet and tells you
what is true, what is a trap, and what to do first.

`DESIGN.md` is a **locked** specification: implement it, never revise it.
`ROADMAP.md` is the ordering authority and now also carries the deferral
schedule. `docs/deferred.md` holds the reasoning behind each deferral. Where
those three disagree with this file, they win — this file rots and they do not.

---

## 1. Where the work stands

All seven v0.1.0 items landed, each as its own commit, from `55aef36` (the
vocabulary freeze) to `f1fb255` (the sync wiring). Everything builds and every
test passes in three modes: default, `-tags allons_dev`, `-tags iroh`.

What that does **not** mean:

- **v0.1.0's exit criterion is not met.** It asks for a design partner running a
  real tool across three devices for two weeks. Nobody has run it across two.
  Shipping the items is not passing the gate.
- **Gate B is one check of three.** In-process loopback passes. See §5 below —
  the LAN check is now the only one outstanding and it is blocked on a build.
- **The largest known defect has no owner.** See §3.

Read `docs/gate-a.md` and `docs/gate-b.md` before trusting any performance or
connectivity claim. Both are written threshold-first and both record predictions
that turned out wrong rather than deleting them. That is the house standard for
measurement: if you re-measure something and the old number was wrong, strike it
through and put the new one beside it.

---

## 2. How to work here

The instructions the previous session ran under, and which produced the commit
series above:

- **Up to five opus subagents, orchestrating rather than implementing.** Give each
  a disjoint file scope. Tell every one of them explicitly: **do not run any git
  write command.** You review and you commit.
- **One commit per milestone**, written when the milestone is *validated*, not
  when the agent reports done.
- **Validate the agents' work yourself.** They are wrong often enough to matter,
  and they are wrong in a specific way: the code is usually fine and the *claim
  about the code* is overstated. See §4 for what to actually check.

### The one mistake most worth not repeating

Two commits in this history did not build, and the cause was concurrency. An
agent added a one-line command registration to `cmd/allons/main.go` while I was
staging that same file for a different milestone; I had grepped it clean minutes
earlier. Both commits were rewritten and verified in a detached worktree.

So: **before every commit, verify the staged tree builds in isolation**, not that
your working tree builds.

```sh
W=$(mktemp -d); git worktree add -q --detach "$W" HEAD
(cd "$W" && go build ./... && go test ./... -count=1)
git worktree remove --force "$W"
```

And when agents run in parallel, treat `cmd/allons/main.go`, `cmd/allons/stubs.go`,
`cmd/allons/cli_test.go`, `docs/daily.md` and `docs/deferred.md` as contended.
Re-read immediately before editing; never stage a contended file without reading
its diff first.

### Build tags you must not forget

| Tag | What it turns on |
|---|---|
| *(none)* | No native transport. `iroh.Available()` is false; `Ticket`/`AddPeer` refuse by name. |
| `iroh` | The real transport. Needs `internal/irohffi/lib/` — **gitignored**, rebuild with `go run ./internal/irohbuild` (~6 min, needs cargo). `-verify` re-derives and diffs. |
| `dev` / `allons_dev` | The inspector and the localhost port. `dev` is also Wails' own tag. |

macOS: Wails 2.13 does not link under `-tags dev` on the current SDK. Use
`CGO_LDFLAGS="-framework UniformTypeIdentifiers"`. `allons doctor` diagnoses this
with a link probe and names the fix.

---

## 3. Do this first

**The quadratic state-projection recompute.** It is the largest known defect, it
is measured, and `ROADMAP.md` now assigns it to 0.2.0 where it blocks §18 phase 4
outright.

A `StateProjection` gets the rows a transaction touched so it can refresh
incrementally. A locally authored commit supplies them via `tx.Notify`. An
operation arriving from a peer does not, so `changed` is nil and `Refresh`'s
contract reads that as *recompute everything* — once per transaction, over a
growing table.

Measured (`BenchmarkGateAProjectionsByBatch`), at a 40,000-operation backlog:

| batch | projection cost | catch-up |
|---:|---:|---:|
| 256 | 120.2 µs/op | 12.4 s |
| 64 | 469.5 µs/op | 26.5 s |

The per-*batch* cost is ~30 ms at **both** sizes. It is a fixed cost per
transaction, so no batch size fixes this — a smaller batch just buys more
recomputes. That is why `docs/gate-a.md` §7's recommendation to lower
`Limits.MaxOpsPerBatch` was **withdrawn**, and why `sync.MaxApplyBatch` is left at
64 despite being slower end-to-end: shorter individual stalls against half the
total wall clock is a real trade, and it disappears entirely once this is fixed.

The fix is that reducers report the rows they touched — a change to the `Reducer`
contract, therefore to every generated reducer and to the generator. Do it once,
deliberately. Two things to know before you start:

- The interim mitigation (skip projections during catch-up, `RebuildProjections`
  once at the end) **cannot be expressed at the `sync.Log` seam**: `Apply` receives
  envelopes and no session context, deliberately. The "this is a catch-up" signal
  has to be inferred inside `local`.
- When you change it, re-run `BenchmarkGateAProjectionsByBatch` at both batch
  sizes and reinstate `gate-a.md` §7 for both constants if the numbers say so.

Also re-measure `gate-a.md` §4.1 on an **idle** machine. My run did not reproduce
its 16% advantage for batch=64, and I could not explain the difference; subagents
were running concurrently. The projection ratios above are within-run and solid;
the absolute throughputs are not comparable.

---

## 4. Validating a subagent, concretely

What actually caught real problems in this session:

- **Mutate the check out and confirm the test fails.** 0.1-d closed the HELLO
  nonce gap and its suite would still have passed with the engine's session-proof
  verification deleted. I added a test, then mutated `session.go` to confirm the
  test fails. Do this for any security-relevant check.
- **Inject a lie into a harness that claims to prevent lies.** `docs/docs_test.go`
  verifies documented commands and snippets. I fed it a fake flag, a nonexistent
  path, and a snippet drifted from its source. All three were caught with file and
  line — but I did not know that until I tried.
- **Measure the claim, do not read it.** 0.1-b estimated ~100 OS threads at 32
  sessions. Measured: flat at +3 from one connection to eight, because the pumps
  park in Go and not inside cgo. Note the trap — `runtime/pprof`'s threadcreate
  profile only counts threads the *Go* runtime made, and iroh is Rust with its
  own; counting at the kernel is what made the number honest.
- **Check whether a "frozen" string has two declarations.** Twice, one owner was
  missing: the kind grammar (`oplog` owns it) and the feature strings (`wire`
  owns them). Two spellings of a wire string both compile and disagree only in
  the field.
- **Run the thing by hand.** `allons inspect` reported "not running" for a
  replica that *was* running because nothing wrote `inspector.url`. Its tests
  passed. One manual run found it.
- **Distrust reported greenness during concurrency.** Diagnostics showed
  `undefined` symbols in a file that built fine; they were mid-edit snapshots.
  Conversely an agent reported all-green while another agent's file did not
  compile. Verify at the moment you commit, not from a report.

---

## 5. Gate B check 2, precisely

The project owner has **removed NAT traversal from the gate**: proving hole
punching is iroh's job, and local plus LAN verification is sufficient. Do not
treat NAT as a release blocker. (If it is ever wanted: host a peer, dial it from
a laptop, and keep it out of the gate.)

A LAN host exists at `ssh slate`. I inspected it: **Linux x86_64, no cargo, Go
1.24.10** — below the 1.25 the framework requires. So check 2 needs, in order:

1. A **linux/amd64 iroh-ffi archive.** This is the carried item "only darwin/arm64
   has a native transport", pulled forward from 0.6.0 by this dependency.
   `internal/irohbuild` builds darwin/arm64 from a pinned tag reproducibly; it
   needs a linux/amd64 path, either cargo on the host or a cross toolchain.
   **Do not hand-write the link line.** §15.1's own documented line for
   darwin/arm64 was wrong in the way that links cleanly and panics at runtime
   (missing CoreWLAN → an Objective-C class lookup fails, so there is no undefined
   symbol). Derive it from `cargo rustc --print native-static-libs`, as the
   darwin path does.
2. **Go 1.25+ on slate.**

Then two real hosts, two workspaces, a ticket across the wire, convergence by
fingerprint, and `PathKind` asserted — mirroring
`TestTwoAppsPairAndConvergeOverIroh` but across the network. Record it in
`docs/gate-b.md` threshold-first, and update §5's verdict, which currently reads
"Gate B as a whole is INCOMPLETE, not passed."

---

## 6. Traps specific to this codebase

- **One reducer** (DESIGN rule 2). Local and remote writes take the same path. If
  you find yourself writing a second way to mutate state, stop — two writers is
  where divergence lives.
- **The wire vocabulary is frozen and enforced.** `Tx.Emit` refuses framework
  kinds from application code (`emitAny` is the framework's own path); the
  generator refuses a model whose table is a reserved namespace; `sync.New`
  refuses an unknown feature string. Adding a kind after v0.1.0 means every
  replica in the field quarantines it — and quarantine *forwards*, so a
  `data.purge` added later would erase nothing while appearing to succeed.
- **Quarantine is not rejection.** An unknown kind is stored `applied=0`,
  verified, and forwarded. `sync.Log.Range` deliberately does not filter on
  `applied` for exactly this reason.
- **Reads are query-only** (§3.2a): no `Exec` on the interface, `PRAGMA
  query_only=ON`, and the generator rejects non-SELECT sqlc. If you want a write
  on a read path, you have misread the design.
- **`RetirePeer` refuses**, and there is a test that it refuses and authors
  nothing. §3.6 annotates it "emits auth.retire" and that reducer arrives at
  0.2.0. Emitting one now would put a signed operation in the log that every peer
  quarantines and forwards.
- **Revocation does not exist and must not be faked.** A local block would be
  worse than nothing: the paired device holds a complete copy and reaches the
  workspace through any third peer. The workspace id is access-bearing until
  0.2.0's membership reducers, and `local/pairing`'s package comment says so.
- **Sealed migrations are immutable and now verified** — `lock.json`'s digest is
  checked on every read, not just written at seal time.
- **`local/web` imports `local`.** Nothing in `local` may import `local/web`.
  That cycle has bitten this project twice.

---

## 7. Standing rules from the project owner

- **A deferral takes a place on the timeline.** It does not drop a feature, weaken
  a compatibility promise, or live only in `docs/deferred.md`. `ROADMAP.md` now
  has a "Carried forward" table; when you defer something, put it there with the
  milestone that owns it. Six items in this session arrived assigned to milestones
  that had already shipped, which is worse than being late: an item assigned to a
  finished milestone is not skipped, it stops being read.
- **Honest refusal beats a convincing fake.** This was called out explicitly and
  approvingly about revocation. When a mechanism does not exist, say so in the
  error, name the milestone, and write no operation.
- **Do not narrate status instead of working.** Earned feedback from this session.
  Prefer landing a milestone over reporting on one.
