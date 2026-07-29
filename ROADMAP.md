# Allons — delivery roadmap

Companion to `DESIGN.md`, which is locked. This document is **order, size, and exit criteria**. No dates and no durations: they would be guesses, and a wrong guess here becomes a commitment nobody agreed to.

---

## How to read this

**Size** — how much surface the work touches. Not how long it takes.

| | Meaning |
|---|---|
| **S** | One subsystem, known approach, mechanical. Reviewable in one sitting. |
| **M** | One subsystem with real design decisions inside it, or two that interact. |
| **L** | Several subsystems, new invariants to establish, needs its own test surface. |
| **XL** | Cross-cutting. Changes contracts other work depends on. Split it if you can. |

**Risk** — probability the work invalidates an assumption, independent of size.

| | Meaning |
|---|---|
| **S** | Known technique, failure is local and visible. |
| **M** | Subtle correctness traps; wrong answers are silent but detectable in tests. |
| **L** | Depends on something outside our control, or a wrong answer is expensive to reverse. |
| **XL** | A wrong answer is unrecoverable, or a hard external dependency with no fallback in hand. |

Size and risk are independent, and the mismatches are where attention goes. Freezing the wire vocabulary is **S / XL** — a day of typing that cannot be undone once real data exists.

---

## The one constraint that orders everything

**v0.1.0 freezes the wire vocabulary, not the implementation.**

Op kinds, the envelope's field set, `replica_class`, `data.purge`, and every `auth.*` kind are wire contract. A peer that does not recognize a kind quarantines it (`DESIGN.md` §10.2), so anything added *after* real data exists leaves early workspaces unable to converge with later builds.

So 0.1.0 defines the complete vocabulary and implements a fraction of it. Everything from 0.2.0 onward fills in mechanisms behind names that already shipped. Get this wrong and the whole 0.x line is a dead end rather than a migration path.

---

## v0.0.x — Foundations

Internal. No external users, no compatibility promise of any kind.

| # | Work | Size | Risk | Done when |
|---|---|---|---|---|
| 0.0.1 | `App`/`Workspace` lifecycle, `wailsapp.Run`, store + migrations, **draft-migration workflow**, chi, `web` helpers, bridge JS, atomic mtime-stable generation, `allons new`/`dev`/`check` | L | S | A notes app does local CRUD with htmx swaps, `-race` clean, zero networking. Renaming a field twice produces one migration. |
| 0.0.2 | Envelope, canonical encoding, ed25519 signing, HLC, the four CRDTs, **the code generator** (repo, update, query, codec, reducer, migrations) | XL | M | Permutation-convergence property test green for the notes model. |
| 0.0.3 | Projections, effect outbox, sqlc + SELECT fence, query-only `Read()` handles, `webtest` | L | S | A denormalized projection and an activity feed both rebuild from a snapshot; an `OnLocalCommit` effect survives `kill -9` between commit and dispatch. |
| 0.0.4 | `localtest` sim transport, deterministic scheduler, fault matrix, fingerprint, seeded reproduction, **million-op batched-apply benchmark** | L | M | The convergence test passes against a *simulated* network. No iroh anywhere. |

**Split 0.0.2 if it stalls.** The generator and the CRDT runtime are separable: hand-write one model's repository first, prove the reducers converge, then generate what you hand-wrote. XL items that cannot be split are where schedules go to die.

### ▸ Gate A — storage throughput

The benchmark in 0.0.4 is a gate, not a metric. A million-op catch-up that is unusable on the single-writer connection means a storage redesign, and every subsequent milestone assumes the current one. Finding out here costs 0.0.4; finding out at 0.5.0 costs everything built on top.

---

## v0.1.0 — MVP

**Audience: you and two or three design partners.** Not end users.

| # | Work | Size | Risk | Notes |
|---|---|---|---|---|
| 0.1-a | **Freeze the wire vocabulary** — every op kind, envelope field, HELLO field, and feature string defined, most unimplemented | S | **XL** | Do this deliberately, with the whole design open. It is the only item here that cannot be revised later. |
| 0.1-b | `transport` over iroh-ffi: endpoint, ALPN, dial/accept, streams, tickets, path reporting | M | **XL** | First contact with the external dependency. See Gate B. |
| 0.1-c | Native packaging: per-platform Go modules, checksums, `doctor` loopback dial | M | L | Static archives are what later make `go install` viable — do not shortcut to dylibs. |
| 0.1-d | Protocol: HELLO negotiation, WANT/OPS/ACK, anti-entropy, backpressure, strikes, limits | L | M | The fault matrix from 0.0.4 now runs over the real transport. |
| 0.1-e | Pairing by ticket, single implicit editor role | S | S | Roles arrive at 0.2.0 behind vocabulary that already shipped. |
| 0.1-f | Inspector: last-command, reduce, queues, peers, quarantine panels | M | S | Debugging replication without this is guesswork. |
| 0.1-g | Docs layers 1–2: tutorial (one local window), Daily Allons | M | S | Also a design instrument — if the guide is hard to write, the API is not done. |

**Explicitly out, and published as such:** roles and revocation, compaction (the log grows forever), attachments, always-on replica, distribution.

**Exit:** a design partner runs a real internal tool across three of their own devices for two weeks with no data loss, and the published caveat list matches what they actually hit. That second clause matters more than the first.

**Promise:** wire vocabulary frozen. Go API and DB schema explicitly unstable.

### ▸ Gate B — the external dependency

0.1-b is where iroh-ffi on darwin/arm64 stops being an assumption. Three checks, in order: in-process loopback dial, two machines on a LAN, two machines across NATs.

Because `sync` depends on `transport` interfaces only, a failure here delays 0.1.0 without invalidating anything in 0.0.x. Fallbacks in descending preference: pin an older iroh-ffi release; contribute the fix upstream; implement `transport` over `quic-go` with relay-only connectivity and no hole punching. Name the fallback before you need it.

---

## v0.2.0 → v0.6.0 — Road to launch

One release per capability, so upgrading is never a cliff. Each fills in a mechanism behind vocabulary frozen at 0.1.0.

| # | Work | Size | Risk | Exit criterion |
|---|---|---|---|---|
| **0.2.0** | Identity: roles, capability certs, invites, enrollment, revocation + re-evaluation pass, membership history, ownership-fork freeze | XL | L | The stolen-device scenario passes, including retroactive re-evaluation of already-applied ops. |
| **0.3.0** | Attachments: BLAKE3 CAS, staged writes, `BLOB_WANT`/`BLOB_CHUNK`, resume, refcount GC, size-threshold push, pinning | L | M | Crash injection at every stage of the staged write leaves no inconsistent state. |
| **0.4.0** | Availability: headless `allons serve`, `blob-mirror` with declared budget, opt-in mirroring | M | S | A workspace syncs while every interactive device is closed. |
| **0.5.0** | Lifecycle: snapshots, epochs, compaction, retirement, full resync, quarantine drain, `data.purge` honored, mixed-version matrix | XL | L | A replica offline across a compaction rejoins correctly and its below-floor work is **exported, not silently lost**. |
| **0.6.0** | Operability: OTLP metrics/traces, diagnostics bundle, integrity check, `doctor --rebuild`, encrypted export, at-rest encryption | L | S | `doctor --rebuild` reconstructs materialized state from the log on a deliberately corrupted database. |

**0.2.0 and 0.5.0 are the two XLs left.** Both resist splitting because their value is the invariant, not the code: partial authorization is not authorization, and partial compaction can lose data. Budget attention accordingly, and write the fault-matrix entries before the implementation in both.

### ▸ Gate C — compaction correctness

0.5.0 is the only milestone that can destroy user data. It does not ship until the fault matrix covers: offline-across-epoch rejoin, below-floor rejection with export, tombstone retention through the floor, and a returning peer that cannot resurrect deleted data. If any of those is red, 1.0.0 waits.

### ▸ Standing item — the long-lived workspace

**Start at 0.1.0 and never stop.** Keep one workspace alive from the first MVP build and upgrade it through every subsequent release. It is the only real test of the vocabulary-freeze decision, and it cannot be created retroactively. Losing it means losing the evidence that the 0.x line was a migration path rather than a series of restarts.

---

## v1.0.0 — First launch

| Work | Size | Risk |
|---|---|---|
| Homebrew tap and bottles, `go install` verified on a clean machine | M | M |
| Docs layers 3–4: cookbooks, this design document as reference | M | S |
| API freeze and semver commitment | S | M |

**Two exit criteria, both end to end:**

1. `brew install` on a machine that has never seen Go or Rust → pair by invite link → use offline for a week.
2. The standing workspace from 0.1.0 upgrades through every intermediate release and still converges with a fresh 1.0.0 replica.

### ▸ Gate D — the clean machine

Verify `go install` and a bottle install on a machine with no developer toolchain **before** 0.6.0, not at 1.0.0. The failure modes are environmental — missing linker, missing SDK, quarantine behavior — and they are cheap to fix early and embarrassing to discover at launch.

---

## Compatibility ladder

What each release actually promises. This is what determines whether early adopters get stranded.

| | Wire vocabulary | Protocol version | DB schema | Go API |
|---|---|---|---|---|
| 0.0.x | — | — | — | — |
| 0.1.0 | **frozen** | negotiated | forward-only migrations | unstable |
| 0.2–0.6 | frozen | negotiated, N−1 supported | forward-only from 0.1.0 | unstable, changes documented per release |
| 1.0.0 | frozen | N−1 supported | forward-only from 0.1.0 | **semver** |

---

## Parallelization

Everything through 0.0.4 is effectively serial — each milestone is the substrate for the next.

**After 0.0.4 the work forks cleanly**, because `sync` depends on `transport` interfaces rather than iroh:

```
0.0.4 ──┬── 0.1-b/c  transport + native packaging   ← needs CGO, macOS, network access
        └── 0.1-d/f/g protocol, inspector, docs     ← runs entirely on the simulator
```

A second person is worth most here: one owns the native and network edge, the other owns protocol logic and developer experience, and neither blocks the other. The same split holds later — 0.3.0 attachments and 0.4.0 always-on replica are independent of 0.2.0 identity, though all three merge before 0.5.0.

---

## What would change this plan

- **Gate A fails** → storage redesign before any networking work. Reorder, do not push through.
- **Gate B fails** → 0.1.0 slips to the named fallback; 0.0.x work is unaffected.
- **A design partner cannot build their tool at 0.1.0** → the gap is in the authoring API, not the roadmap. Fix it before 0.2.0 rather than adding capability on top of friction.
- **The standing workspace fails to upgrade** → the vocabulary freeze was incomplete. Stop and fix the migration path; every later release compounds the problem.
