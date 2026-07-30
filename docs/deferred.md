# Deferred correctness items

Things that are *knowingly* incomplete, the milestone that has to resolve each,
and why leaving it is safe until then.

This file exists because the dangerous deferral is not the one someone argued
about — it is the one that was noticed once, fixed nowhere, and forgotten. Every
entry below was found while building something else, and each one is harmless
today for a reason that stops being true at a specific point in `ROADMAP.md`.

An entry leaves this file only when the thing is done, not when it stops being
convenient.

---

## ACK promises "committed", not "on the platter"

**Found at** 0.0.4, building the sync engine.
**Must be resolved by** 0.5.0 (compaction) — Gate C depends on it.

`DESIGN.md` §8.2 is explicit: **ACK means fsynced, not received.** The whole
compaction story rests on it, because §12.2 cuts an epoch floor only where
`peer_acks.acked_seq` covers everything below the floor. An ACK that overstates
durability means the floor deletes operations no peer actually holds.

The engine does the right thing at its own layer: it sends ACK only after
`Log.Apply` returns, and `Log.Apply` returns only after the SQLite transaction
commits. The gap is underneath. §6 runs SQLite with `synchronous=NORMAL`, under
which a WAL commit survives a **process** crash but is not durable against a
**power** loss until the next checkpoint. So today's ACK truthfully means
"committed and will survive this process dying" and not "fsynced".

Harmless now because nothing at 0.0.x deletes anything. At 0.5.0 the fix is one
of:

- `synchronous=FULL` on the connection that applies inbound operations, paying
  an fsync per batch — which batching already amortises, so the cost is bounded
  by batch count rather than operation count; or
- an explicit `wal_checkpoint` before ACK, which is the same fsync with worse
  granularity.

The first is probably right, but it should be measured against Gate A's numbers
rather than assumed, because it changes exactly the thing Gate A measures.

---

## `effects/` is not checked for the `gen` import cycle

**Found at** 0.0.3, wiring projection discovery.
**Must be resolved by** whenever an application first writes an effect in
`effects/` — realistically 0.1.0, when the authoring docs describe it.

`DESIGN.md` §5.1 states the rule for both directories: `projections/` and
`effects/` may import `gen/<model>`, but never `gen` itself, because the
registry imports them and the reverse direction cycles. The generator enforces
it for `projections/` with a clear error. `effects/` has the same rule and no
check, so an author gets `go build`'s cycle diagnostic instead — which names
the cycle but not the fix.

Harmless now because nothing generates from `effects/` yet.

---

## Retroactive operations make an op projection's counters wrong

**Found at** 0.0.3, writing the activity feed.
**Must be resolved by** 0.1.0, when two real devices first exchange history.

§7.5 warns that a retroactively-arriving operation from a long-offline peer
lands in the *middle* of an op projection's feed, not at the end. The feed
handles that — it orders by HLC, so a late operation sorts into its real place.

What does not survive is any value an `OpProjection` derives from *insertion*
order, such as a running counter assigned at `Apply` time: the incremental
result and the rebuilt result then disagree for any out-of-order delivery. The
shipped `ActivityFeed` deliberately has no such column, and the equality test
between incremental and rebuilt output is what keeps it that way.

This is a documentation gap rather than a code one: the constraint belongs in
the cookbook §18 assigns to the feature, in the words "anything you compute
from arrival order will be wrong after a peer comes back".

---

## Remote apply recomputes state projections in full — quadratic

**Found at** 0.0.3, and **measured at 0.0.4**, which changed its severity.
**Was assigned to** 0.1-d, which could not close it and made it worse; see the
note at the end. **Must now be resolved by 0.1.0**, before the first real
networked catch-up ships. It blocks DESIGN.md §18 phase 4's exit criterion
outright.

A `StateProjection` gets the entities a transaction touched so it can refresh
incrementally. A locally authored commit supplies them through `tx.Notify`. An
operation arriving from a peer does not — nothing tells a reducer to call
`Notify` for somebody else's operation — so `changed` is nil, and `Refresh`'s
contract reads that as *recompute everything* (§7.5). Once per batch, over a
table that is growing.

**This was filed as "correct, and slower than it needs to be". Gate A shows it
is quadratic**, which is a different thing:

| backlog | projection cost | ratio |
|---:|---:|---:|
| 10,000 | 51.3 µs/op | 1.3x |
| 20,000 | 80.1 µs/op | 1.4x |
| 40,000 | ~178 µs/op | ~1.9x |

Per-operation cost rising with backlog size means total cost is quadratic.
Extrapolated to a million operations it is on the order of ninety minutes
against Gate A's ten-minute budget — so phase 4's "cold join of a 1M-op
workspace" cannot be met with this path unchanged. See `docs/gate-a.md` §4.4.

Nothing in 0.0.x is affected, because there is no networked catch-up yet. That
is the only reason this is a deferral rather than a defect.

The fix: reducers report the rows they touched, so `Refresh` receives a real
changed-set on the remote path exactly as it already does on the local one. That
is a change to the `Reducer` contract and therefore to every generated reducer,
which is why it wants doing once and deliberately rather than patched around.

An interim mitigation, if the contract change slips: skip state projections
during a catch-up entirely and rebuild each once at the end. `RebuildProjections`
already exists and is tested to agree with the incremental path, so the machinery
is there — it trades a stale read model during catch-up for a linear one, which
is very likely the better trade for a cold join.

**Why 0.1-d did not close it, and made it worse.** The fix is a change to the
`Reducer` contract, which lives in `local` — every reducer, and the generator
that writes them. 0.1-d owned `local/sync` and `local/wire`, and neither the
contract change nor the interim mitigation can be reached from the protocol side:
`sync.Log` deliberately cannot see a projection, and giving it a "this is a
catch-up, skip them" flag would be designing another package's mitigation through
a keyhole.

What 0.1-d *did* change is the batch size, and it cuts the wrong way here. The
receiver now applies in transactions of 64 operations instead of 256
(`sync.DefaultMaxApplyBatch`, from `docs/gate-a.md` §7). A state projection
recomputes once per transaction and its cost is a function of table size, not of
batch size — so the per-operation projection cost is now **four times** what
gate-a §4.4 measured. Storage got 16% faster and this got 4x slower, on the same
change, because the two costs are paid per batch and per operation respectively.

That is not an argument for putting the batch back: 256 was measured as worse on
both of storage's own axes, and a read-model defect should not be paid for with a
write-lock hold that makes keystrokes wait. It is an argument that the two land
together. Whoever fixes the `Reducer` contract should re-run
`BenchmarkGateAProjections` at both batch sizes, because the interaction is now
part of the answer.

---

## A persistent peer block does not survive a restart

**Found at** 0.1-d, implementing the strike system.
**Must be resolved by** 0.2.0, which is where a peer first has a durable
identity worth remembering across runs.

§8.4 asks for two limits and this file is about the second: "3 strikes ⇒ close +
15 min quarantine of that EndpointId; 10 strikes across sessions ⇒ **persistent
block requiring user action**". Both are implemented and both are in memory, so a
restart forgives a blocked endpoint and it starts again at zero.

The quarantine is fine in memory — it is fifteen minutes and a restart is a
plausible reason to give a peer another chance. The block is not: "persistent"
is the word §8.4 uses, and a block that clears itself when the application is
relaunched is exactly the wrong shape, because a desktop application is relaunched
constantly and the abuse it defends against is a reconnect loop that costs a
handshake every time.

The reason it is not fixed is a missing table, not a missing decision.
DESIGN.md §6.1 has no row for peer misbehaviour, and `sync` cannot add one: the
`Log` interface deliberately cannot create rows, which is what keeps the engine
from being able to write history. So the fix is a framework table (`peer_strikes`,
keyed by endpoint, holding the count and the block) plus two more methods on the
seam — and it wants doing next to the membership work at 0.2.0, where the
inspector's peers panel gains the "allow this device again" control that the
block's "user action" refers to.

Harmless until then because nothing is exposed to hostile peers yet: at 0.1.0 a
peer had to be handed a ticket by a human to reach us at all.

---

## Frame compression is refused rather than bounded

**Found at** 0.1-d.
**Must be resolved by** whichever release first wants `zstd` on the wire —
realistically 0.3.0, when attachments make frame size matter.

§8.4 requires that decompression be "bounded by an absolute output cap *and* a
ratio cap (100:1), enforced by a limited reader — never by trusting a declared
size". There is no decompressor in the tree at all, so there is nothing to bound,
and `zstd` is frozen vocabulary that a build could nonetheless advertise.

So `sync.New` refuses to advertise it. That is deliberately not the same as
ignoring it: a feature's *absence* has a defined behaviour under §10.1 ("no zstd
⇒ send uncompressed"), and its false presence has none — advertising it invites
a peer to send frames this build cannot decode, let alone bound. Refusing to
advertise keeps the negotiation honest and removes the resource-exhaustion
surface entirely, which is a better position than an unbounded decompressor and
a worse one than a bounded compressor.

When it lands, the bound is the interesting half and it must be written first:
the ratio cap is what stops a 1 KiB frame from becoming a gigabyte, and it can
only be enforced by counting output bytes as they are produced. A decompressor
that allocates from a declared size has already lost before the cap is checked.

---

## `MaxQuarantineBytes` is not enforced

**Found at** 0.1-d, implementing §8.4's limits.
**Must be resolved by** 0.2.0, when `policy.limits` makes the hard caps above it
real.

§16.1a's escalation ends: "Only when quarantine itself exceeds
`MaxQuarantineBytes` do ops get rejected outright, with strikes." The ceiling is
in `local.Limits` at 1 GiB and nothing consults it.

It cannot be consulted from the protocol side, which is where the strike would be
issued: `sync` has no idea how many bytes of unapplied operations the store holds,
and asking would mean a new method on the `Log` seam whose only caller would be a
limit whose lower layers — the replicated `WorkspaceLimits` of §16.1a — do not
exist yet. Adding the reporting method before the policy that makes it meaningful
would be a limit enforced against a number nobody can set.

Harmless at 0.1.0 because quarantine only fills from a *newer* peer's operations
(§10.2), which means a mixed-version mesh in the window before an upgrade — bounded
by how much a design partner authors in that window, not by anything an attacker
chooses. It stops being harmless as soon as an unauthorized peer can make us store
something, which is 0.2.0's territory exactly.
