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
**Must be resolved by** 0.1-d at the latest. It blocks DESIGN.md §18 phase 4's
exit criterion outright.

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

---

## HELLO's channel binding carries no nonce

**Found at** 0.0.4.
**Must be resolved by** 0.1-d (protocol hardening).

§8.1's binding is `BLAKE3(local_endpoint ‖ remote_endpoint ‖ nonce)`. The
implementation omits the nonce, because exchanging one needs a round trip that
the simultaneous-HELLO shape in §8.3 does not have.

The residual risk is that a proof is replayable between the *same* endpoint
pair. It is bounded by the transport already authenticating the connection, so
an attacker who could replay it could also just relay the original. Worth
closing properly when the handshake is hardened, and worth not forgetting,
because "the binding is nonced" is the sort of thing a later reader will assume
from the design document rather than check.
