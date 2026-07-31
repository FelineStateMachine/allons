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

**Status: all seven items landed.** 0.1-a through 0.1-g are implemented and committed, plus the wiring that made them reachable from an application (`Workspace.Sync()`, `Config.Sync`, the production `sync.Log`) and the localhost port §14.5 requires. The *exit criterion* is not met: nobody has run a real tool across three devices for two weeks, and Gate B is one check of three. Shipping the items is not the same as passing the gate, and this table is about the items.

### ▸ Carried forward — deferrals on the timeline

A deferral takes a place in this timeline. It does not drop a feature, weaken a promise, or live only in `docs/deferred.md` where nobody reading the plan will find it. `docs/deferred.md` holds the *reasoning*; the schedule is here.

| Carried item | Now owned by | Why it moved |
|---|---|---|
| **Remote apply recomputes state projections in full — quadratic** | **0.2.0, and it still blocks §18 phase 4** | Assigned to 0.1.0 and did not land. Both halves of the fix have now landed — the `Reducer` contract change (0.2-a) and the `TagFacets` membership redesign (0.2-b) — and the row-visit count is measurably flat: 18 changed notes, 58 memberships read, 48 written, unchanged at 4x the table. **It is still not enough.** Measured at a million operations rather than extrapolated: **30m20s** at the shipping `sync.MaxApplyBatch = 64` and **11m33s** at 256, against phase 4's ten-minute budget, with `projections=off` at 4m29s. Growth is **still quadratic**, now measured inside `Refresh` rather than differenced: a 4x backlog costs 15.6x the refresh time (58.5 → 228.8 µs/op, exponent 0.99). The redesign bought a ~6x constant factor, not a change of growth. Three causes eliminated by measurement — the rebuild fallback, the page cache (64 MiB changes it by <1%), and flat row counts, which count rows returned and cannot see the cost that grows. Cause narrowed, not identified (`docs/gate-a.md` §7.4). |
| **T2 has never been measured as the threshold states it** | 0.2.0, with the quadratic row | `docs/gate-a.md` §1 fixes T2 as a latency promise — "a local commit that queues behind one still returns inside the window that reads as instant" — but every T2 number in that document is elapsed time divided by batch count, taken with **projections off** and with no second writer on the database at any point. The same arithmetic with projections on at a million operations gives 116 ms and 177 ms against a 100 ms ceiling. **Now measured, and T2 fails** (`docs/gate-a.md` §7.5): a local commit queued behind a catch-up waits p50 96.7 ms / max 144.8 ms at `batch=256` with projections **off** — over the ceiling 41.8% of the time — and p50 198.7 ms at the shipping default with them on, over it 73.8% of the time. T2 holds at `batch=64` with no projection and nowhere else, which is not a configuration any real application runs. §4.1a's and §5's T2 verdicts are withdrawn. The wait is consistently 1.5–1.9x a whole batch where uniform arrival predicts 0.5x; suspected mutex barging at the writer seam, **unconfirmed** — confirm before fixing, because if it holds the fix is a fair queue and not a smaller batch. |
| **`sync.MaxApplyBatch = 64` is no longer a justified default** | 0.2.0, with the quadratic row | Set from `docs/gate-a.md` §7 when 64 looked 16% faster; §4.1a withdrew that (256 is 2–3% faster) and §7.3 kept 64 anyway on a measured 18% penalty at 40,000 operations. At a million the penalty is **163%** — 30m20s against 11m33s — because the projection refresh costs ~99 ms per batch regardless of batch size, so 64 buys 15,625 of them. The write-lock argument that justified it needs the row above before it can be trusted. Do not move the constant on throughput alone. |
| **`max_uses` does not converge** | 0.2.0 — found by the fault matrix, on its first run | DESIGN.md:1694 says the cap "converges but does not prevent a concurrent overuse". The second clause holds; **the first is false.** `EnrollmentsBefore` counts records strictly earlier in HLC order — a pure function of the *complete* set — but the verdict is reached on a partial one and never revisited, so it depends on arrival order. Two devices redeeming one single-use invitation concurrently leave the mesh at a fixed point in permanent disagreement about who is a member. A quarantine is recoverable because the drain re-examines it; an **admission is not**, since nothing un-applies an operation except §9.4's pass and only a `Revoke` triggers it. **Decided:** admit the first N by (HLC, op_id) over the full set and quarantine the rest, re-evaluating as records arrive — which requires extending §9.4's trigger beyond `Revoke`. `TestFaultMatrixAnInvitationIsRedeemedTwiceAgainstMaxUsesOne` is written exactly as it should pass and skipped, so un-skipping it is the whole acceptance check. |
| **`Workspace.Status()` still reports zeroes to everyone but the inspector** | 0.2.0, with the identity milestone | `diag.DeriveState` is a pure function from measured facts to a workspace state, and the inspector calls it. `local/workspace_impl.go`'s `status()` — which the HTTP status route, an application, and any future diagnostics bundle read — does not, so they still see `State` unset and `QuarantinedOps` zero. The derivation was deliberately written as a pure function so the one-line change there reaches the same verdict. |
| **There is no supported way to join a workspace** | 0.2.0 — this is the milestone's largest hole | Found independently by two units from opposite ends. v0.1.0 ticket pairing copies the log and confers no capability, so since 0.2-d the joining device presents no certificate and is refused at the handshake — **and the `auth.grant` that would admit it is an operation that can only arrive over the session being refused.** Enrollment is the intended replacement and solves the other half: it produces a capability with no admin online, but `Enroll` joins a log this device *already holds*, and `App.JoinWorkspace(ctx, invite)` does not exist. So one path gives the log without the right and the other the right without the log. Every test that pairs two devices now hands the grant over out of band; `TestPairingAloneDoesNotAdmitADevice` pins that this is real and not a harness artefact. |
| **§9.4's retroactive revocation is unreachable from the public API** | 0.2.0, before the milestone can be called done | `local/reevaluate.go` implements the re-evaluation pass and is tested, and it triggers on a `Revoke` whose `effective_hlc` is in the past. §3.1 spells `RevokeDevice(ctx, r, reason) error` with no HLC parameter, so the API can only revoke from now — and the stolen-laptop scenario that is **phase 5's exit criterion** needs a revocation back-dated to before the theft. The mechanism exists and nothing can ask for it. Adding a parameter changes a signature DESIGN fixes, so it wants an owner decision rather than an implementer's. |
| **`members.cert` holds two different things and one of them is not a certificate** | 0.2.0 — half fixed here, the seam still disagrees | For a grant that column holds the granter's `auth.Cert`; for an enrollment it holds the marshalled *invitation*, deliberately, because an audit answering "who let this device in" wants checkable bytes. `syncLog.capability` presented the column in HELLO regardless, and an invitation does not decode as a certificate — field 2 is 16 bytes against 32 — so `checkCapability` scored it `StrikeMalformedFrame`, the engine redialled, and §8.4's persistent limit made the block **durable on the peer's side, clearable only by a person**. Enrolling therefore left a device strictly worse off than never enrolling. Found by the join unit, which refused to dial rather than damage the inviter's ledger on the joiner's behalf. **Fixed at the sending site**: `capability` now presents nothing unless what it found decodes. The seam itself is unresolved — one column still means two things — and the real repair is a certificate naming the enrolled device as subject, which is the row above. |
| **`Hello.MembershipCert` proves less than §9.2 asks** | 0.3.0 | §9.2 wants a capability such that "a peer that has never heard of us can authorize us without a third party". `members.cert` holds the *granter's* certificate, and no operation mints one whose **subject** is the granted device, so the handshake check establishes only that this replica's membership descends from a certificate somebody signed. A stranger's self-signed certificate passes it — refused a moment later by `AdmitPeer`, which reads replicated membership, so nothing is lost today. But the certificate check is a filter and not a trust boundary, and making it one needs a field in a frozen payload. |
| **Multi-workspace inbound routing: the sync half only** | 0.3.0, with the row it replaces | The engine now refuses a foreign-workspace HELLO **without striking** — previously that misrouting cost the peer a strike, so a legitimate member of workspace B misrouted to A three times was quarantined and ten times blocked permanently once blocks became durable. The remaining half is `netKit.deliver` (`local/endpoint.go`): with two or more replicating workspaces and an unknown dialer the connection is refused with `CloseBusy` before HELLO is read, so the target workspace is never learned. Needs a HELLO peek in the demux or a workspace-scoped ALPN. |
| **A locally authored grant does not drain the quarantine** | 0.2.0, with the drain row | `applyBatch` drains after a batch that applied a membership operation, which covers a grant arriving from a peer. An owner admitting a device *from this machine* goes through the local emit path, which has no such trigger — so that device's already-received backlog stays quarantined until some later batch happens to carry membership. |
| **Nothing triggers the quarantine drain** | 0.2.0, with the identity milestone | Decision 1 accepts that an unauthorized operation quarantines and is "drained when the grant arrives" — and nothing arranges the second half. `DrainQuarantine` is public and correct, and neither the sync path nor `ApplyBatch` ever calls it, so an operation that quarantined for want of a capability stays quarantined until somebody asks by hand. The authorization half of decision 1 is done; the liveness half is not. |
| **Copying a workspace directory produces a permanent gap at seq 1** | 0.2.0, with the identity milestone | Founding burns sequence number 1 on the self-signed grant, so a workspace directory copied to a second device inherits `next_seq = 2` and its first operation lands at seq 2 with nothing at seq 1. `contiguous_seq` never advances past the hole, so that device's work never propagates — silently. Found because three test harnesses clone workspaces this way and all three broke. Any real clone, restore-from-backup or device-migration flow must reset `replica_seq` and take a fresh identity; none exists yet, and the failure is invisible until a peer is waiting. |
| **`Config` has no `Policy` field** | 0.2.0, with the identity milestone | §3.3 says authors "override per-kind or per-workspace by supplying their own Policy", and `auth.DefaultPolicy{}` is hardwired into `tx.authorize`. Every authorization decision in the framework is currently made by a policy an application cannot replace. |
| **An enrollment cannot be verified by a peer that never saw the invitation** | 0.2.0, with the identity milestone | §9.5 says "any peer can verify" an enrollment, but `Enroll`'s four spelled fields carry neither the invitation nor its public key, and DESIGN describes no replication path for invitations. Found building `local/auth`, which exposes it as an optional `InviteLookup` rather than inventing a wire field — a view that has not seen the invitation quarantines, which is correct but means a third peer cannot admit an enrollment at all. Needs an `invites` table and a decision about whether invitations replicate. |
| **`workspace_id` is not the hash of the genesis op** | 0.3.0 — it cannot move without changing every existing workspace's identity | `0001_framework.sql:11` documents `workspace_id` as "32B, = hash of genesis op"; `newWorkspaceID` (`local/app_impl.go:353`) hashes creator + created-HLC + name instead. The consequence found in 0.2.0: a self-signed genesis grant is unforgeable *as an operation* (signature + `seq == 1` + author == subject) but is not bound to the workspace it names, so a replica that never joined W can emit its own op 1 claiming W. A peer holding W's real genesis quarantines it; a peer that does not is unprotected. `0001` is checksum-immutable, so even its inaccurate comment cannot be corrected in place. |
| **Capability expiry has no renewal** | 0.2.0, with the identity milestone | §9.4 says capabilities are "renewed automatically while healthy" with a 90-day default, and specifies neither what healthy means, who signs the renewal, nor what happens past the deadline. `DefaultCapabilityLifetime` is declared and nothing renews it. Expiry without renewal locks out exactly the long-offline device §12.2 is careful to protect, so the two have to land together or expiry must not be enforced. |
| **A device record is asserted by its issuer, not proved by the user key** | 0.3.0 | §9.1 says "the user root key signs device records", and the frozen vocabulary has no operation carrying such a signature. `Grant.subject_user` and `Enroll.user_id` are claims the issuer makes about which human a replica belongs to, with nothing from that human's key. Adding one post-0.2.0 means a new kind, which §10.2 makes expensive — so decide whether §9.1 is binding before 0.2.0 ships rather than after. |
| **§3.3's default policy makes key rotation impossible below admin** | 0.2.0, with the identity milestone | Only the holder of a key can produce `auth.rotate`'s proof of possession, and §3.3's "admins may emit `auth.*`" means an editor cannot rotate their own key and no admin can do it for them. Implemented literally in `DefaultPolicy` rather than inventing a permission. Either §3.3 needs a carve-out for a self-subject rotate, or rotation is admin-only by design and should say so. |
| A projection refresh cannot use any generated index | 0.2.0, with the row above | Found measuring that change, twice independently. `StateProjection.Refresh` is handed a `*sql.Tx` and `[]EntityRef`, and **neither carries a workspace identifier** — while every generated index is led by `workspace_id`. So no projection refresh can seek any of them; `EXPLAIN QUERY PLAN` reports `SCAN` for a correctly-scoped refresh. Silent, applies to every application, and hits well-written projections hardest. |
| A remote operation moves state and publishes no change event | 0.2.0 | DESIGN.md §7.4's step 9 (`tx.Notify(topic_for(kind))`) is not implemented; `tx.apply` has steps 1–6 and stops. Confirmed by probe: a local commit publishes, the same envelope applied remotely publishes nothing. Harmless while every workspace is one device — which stops being true at 0.1.0's own exit criterion. |
| Retroactive operations make an op projection's insertion-order counters wrong | 0.2.0 | Assigned to 0.1.0 as a documentation gap; the cookbook it belongs in is not written. |
| `effects/` is not checked for the `gen` import cycle | 0.2.0 | Comes due the first time an application writes an effect, and the authoring docs now describe how. |
| Multi-workspace inbound connection routing | 0.2.0 | Found by the sync wiring. One endpoint, one `Accept`, and the target workspace is named in HELLO. Bites only with two or more replicating workspaces *and* an unknown dialer. |
| A persistent peer block does not survive a restart | 0.2.0 | Needs a durable table `sync.Log` cannot create. |
| `MaxQuarantineBytes` is not enforced | 0.2.0 | Needs replicated `policy.limits`. |
| `diag.WorkspaceStatus` is only partly fed from the log | 0.2.0 | Peers/replication now are; `State`, `QuarantinedOps`, `Conflicts`, `Epoch`, `Local.PendingOps` are not. |
| Pre-coalescing change-event depth is invisible | 0.2.0 | Needs a `Bus.Pending()` accessor. |
| `allons dev --replicas N` orchestration and fault panel | 0.2.0 | Per-replica ports exist; multi-replica orchestration does not. |
| uniffi-bindgen-go patches carried locally | 0.2.0, re-verified at **every** iroh pin move | Three upstream defects, one fatal. Fixing upstream is the named resolution. |
| ACK promises "committed", not "on the platter" | 0.5.0 (Gate C) | The compaction floor is what makes it load-bearing. Re-run Gate A when it changes. |
| Frame compression refused rather than bounded | whichever release first wants `zstd` | No decompressor exists, so it is not advertised. |
| Only darwin/arm64 has a native transport | **partly done — linux/amd64 landed for Gate B.** Windows and darwin/amd64 remain, at 0.6.0/Gate D | Was 0.6.0/Gate D, pulled forward because Gate B check 2 needed a second platform. linux/amd64 now has a derived link line, a static archive and its own checksum manifest. What it does *not* have: portability off the NixOS host that built it, or a byte-identical rebuild from a fresh clone (darwin has both). |
| The linux archive's manifest is invisible to `allons doctor` | 0.1-c, with per-platform modules | `internal/packaging` reads exactly `checksums.json`, and that file is correctly the darwin one, so on any other platform `doctor` reports it describes `darwin_arm64` artifacts and verifies nothing local. `irohbuild -verify` does verify them. The manifest format is one-platform-per-file by construction, which is right — DESIGN.md §15.2 ships one Go module per platform — so this dissolves rather than needing a fix. |
| No Rust floor is recorded beside the iroh pin | 0.1-c | iroh-ffi v1.1.0 requires rustc ≥ 1.91 and nothing in the repository says so. Found the slow way: nixpkgs 25.05's cargo 1.86 fails the build with 37 lines of version complaints. The two pins in `internal/irohbuild` are coupled to each other and now also to a toolchain minimum. |
| Per-platform modules specified but not published | Gate D, before 0.6.0 | `go install` cannot produce a networked binary until CI publishes them. |
| `MACOSX_DEPLOYMENT_TARGET` unpinned for the Rust build | Gate D | Every link warns. §15.3 already requires it pinned. |
| `doctor` runs `quick_check`, never `integrity_check` | 0.6.0 | Lands with `doctor --rebuild`. |
| Commit and per-reducer/projection durations unmeasured | 0.6.0 | Same instrumentation as §14.3's commit span. |
| `EXPLAIN QUERY PLAN` index advice does not exist | 0.6.0 | §5.1 promises it in dev builds. |

### ▸ Gate B — the external dependency

0.1-b is where iroh-ffi on darwin/arm64 stops being an assumption. Three checks, in order: in-process loopback dial, two machines on a LAN, two machines across NATs.

**Checks 1 and 2 pass** (`docs/gate-b.md`). Check 3 was removed from the gate — see the scoping decision below — and **was never run**, which is a different statement from passing and must not be read as one.

**Scoping decision, taken by the project owner:** NAT traversal is **out of Gate B**. Proving iroh does hole punching is not this project's job — it is iroh's — and the cost of a Cloudflare-hosted peer to demonstrate it buys little. Local and LAN verification are sufficient. If NAT behaviour is ever wanted, host a peer and dial it from a laptop; do not treat it as a release gate.

**Check 2 (LAN) has since passed.** It was blocked on a build rather than on hardware. The LAN host `ssh slate` is **Linux x86_64, NixOS, with no cargo and a system Go of 1.24.10** — below `go.mod`'s **1.26.0**, which is worth stating precisely because this line and `docs/handoff.md` both said "1.25+" and were stale before anyone read them. Both prerequisites were met on the host itself through one pinned `nix shell` (cargo 1.97.0 — iroh-ffi v1.1.0 requires rustc ≥ 1.91, so nixpkgs 25.05's cargo 1.86 is *not* enough — plus Go 1.26.5 and gcc): a linux/amd64 iroh-ffi archive with a **derived** link line, then the two-host check. Eleven criteria, five mutations, all five failing the check. `docs/gate-b.md` §1 and §4.9.

That closes the "only darwin/arm64 has a native transport" carried item for the purpose that pulled it forward, and not further: the linux archive is built against nixpkgs glibc and has no demonstrated portability off that machine, and no byte-identical rebuild from a fresh clone. See the rows below.

Because `sync` depends on `transport` interfaces only, a failure here delays 0.1.0 without invalidating anything in 0.0.x. Fallbacks in descending preference: pin an older iroh-ffi release; contribute the fix upstream; implement `transport` over `quic-go` with relay-only connectivity and no hole punching. Name the fallback before you need it. **No fallback has been taken.**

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

### ▸ 0.2.0 — five readings of DESIGN, decided by the owner before implementation

DESIGN is locked and implemented, never revised. But five things it says are
either ambiguous or absent, and each one produces a materially different system.
They were put to the owner and decided before any 0.2.0 code was written, because
three of them fix wire bytes that §10.2's freeze makes unrevisable — "never reuse
a kind string with changed payload semantics", and 0.2.0 is the release that puts
the `auth.*` payloads in the field for the first time.

| # | The ambiguity | Decided |
|---|---|---|
| 1 | §7.4 step 5 says an unauthorized op is `Reject(Unauthorized)`; §9.4 and §16.1a say quarantine. | **Quarantine**, `applied = 0`, drained when the grant arrives. Rejection is self-healing for an op that merely arrived early — `contiguous_seq` stalls at the gap and the op is re-requested (`local/emit.go:243`). It is *not* recoverable for a genuinely unauthorized op: the gap is permanent, anti-entropy re-requests forever, and since `contiguous_seq` feeds `peer_acks` the compaction floor never advances. The cost accepted is that an unauthenticated op is stored and forwarded. |
| 2 | A 0.1.0 replica quarantines-and-forwards `auth.*` ops it cannot interpret, and `local/quarantine.go`'s drain calls reducers directly, bypassing `tx.apply` — so registering the reducers at 0.2.0 opens an unauthenticated path that can confer a role. | **Authorize the drain too**, through the same check as the live path. No second, weaker entry point into the reducers, and no data-loss rule DESIGN does not authorize. This is what forced decision 3. |
| 3 | Nothing says how a workspace acquires its first owner, for a new workspace or an upgraded one. | **A self-signed `auth.grant` as op 1**, conferring Owner on the creating replica; valid iff the signature verifies *and* `seq == 1` *and* author == subject. The root of a trust chain is self-signed by construction. The `0002` migration synthesizes the same grant for the local replica of an upgraded 0.1.0 workspace. One code path, and no "there are no members yet" special case anywhere in the authorization check. |
| 4 | §9.5 requires `Invite.max_uses` in prose — "peers refuse enrollments beyond it once they have observed that many" — but the payload it spells out has seven fields and none is `max_uses`. | **An eighth payload field.** The prose requires *peers* to enforce the cap, which is impossible unless the cap is on the wire; local-only bookkeeping on the issuer cannot converge. An addition to a format DESIGN spells out, taken deliberately and fixed permanently here. |
| 5 | §9.5 says revoking an invite is "a `Revoke` on `invite_pub`", but `Revoke`'s only subject field is `subject_replica`. | **One subject field, keyed by public key.** A replica id and an `invite_pub` are both 32-byte ed25519 keys and revocation means the same for both: nothing signed by this key counts from `effective_hlc` onward. `revocations` and `RevokedAt` become key-keyed. No new field, one lookup path, and §9.5 reads correctly as written. |
| 6 | §9.3 rule 2 says "lower role wins on **concurrent** grants", but HLCs are a total order and nothing in the log distinguishes a concurrent grant from a sequential one. The literal minimum-over-all-effective-grants reading freezes every subject at the role it enrolled with, because the enrollment grant stays effective alongside the promotion. | **Equal HLC means concurrent; otherwise the latest grant wins.** Order by (HLC, op_id); rule 2 breaks ties among grants sharing the winner's HLC. Join-then-promote works. The safety given up is bounded by rule 1 — actually removing privilege is a `Revoke`, which beats every grant it covers unconditionally, so demotion has a correct mechanism that is not rule 2. The alternative considered and declined was a `supersedes` field on `Grant`, which would make rule 2 literal and was available only while the payload was being defined. |

Decisions 1, 4, 5 and 6 are unrevisable once 0.2.0 ships. Decisions 2 and 3 are
mechanism rather than format and could in principle be changed later, but 3 is
written into the log of every workspace created from 0.2.0 onward, so in practice
it is unrevisable too.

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
