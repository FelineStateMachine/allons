# Gate B — the external dependency

ROADMAP 0.1-b is the milestone where iroh-ffi stops being an assumption:

> 0.1-b is where iroh-ffi on darwin/arm64 stops being an assumption. Three
> checks, in order: in-process loopback dial, two machines on a LAN, two machines
> across NATs.
>
> Because `sync` depends on `transport` interfaces only, a failure here delays
> 0.1.0 without invalidating anything in 0.0.x. Fallbacks in descending
> preference: pin an older iroh-ffi release; contribute the fix upstream;
> implement `transport` over `quic-go` with relay-only connectivity and no hole
> punching. **Name the fallback before you need it.**

So this document declares what each check means before reporting any of them,
says plainly which were run and which were not, and lists the things that were
predicted wrongly rather than quietly correcting them. One of the three checks
was run. **Two were not, and no amount of green in this file substitutes for
them.**

---

## 1. The thresholds, declared first

### Check 1 — in-process loopback dial

DESIGN.md §15.2 already specifies what this is:

> `allons doctor` … runs a **live loopback connection test**: it starts two
> endpoints in-process, dials one from the other over the real iroh stack,
> exchanges a HELLO, and reports the negotiated path.

HELLO belongs to 0.1-d, so at 0.1-b the exchange is bytes over the streams HELLO
will use. The check passes when all of the following hold in one process on
darwin/arm64, with relays disabled and address discovery off — so that nothing in
it can pass by reaching the network:

| | Criterion | Where it comes from |
|---|---|---|
| 1a | Two endpoints bind against a **statically linked** archive, not a dylib | §15.1 |
| 1b | One dials the other by ticket, and both sides report the other's endpoint id | §9.1, §9.5 |
| 1c | The path is reported as **direct** — not relay, not none | §14.1 |
| 1d | A bidirectional stream round-trips, and a half-close terminates the peer's read | §8.2 |
| 1e | A unidirectional stream delivers a batch and then EOF, with no reply channel | §8.2 |
| 1f | An **undrained 32 MiB** transfer does not block an ACK on another stream | §8.2 |
| 1g | A datagram crosses; an oversize one is refused with `ErrTooLarge`, not fragmented | §8.2 |
| 1h | `CloseWith`'s code **and reason** arrive at the peer | §8.3 |
| 1i | Unreachable ⇒ `ErrUnreachable`; a cancelled context returns promptly; a closed endpoint ⇒ `ErrClosed` | §8.3, §16.4 |
| 1j | `go build ./...` and `go test ./...` stay green on a machine with no Rust toolchain | ROADMAP 0.1-c, §15.3 |

1f and 1j are the two that would be easiest to skip and are the two most worth
having. 1f is the property the whole stream discipline rests on, and a transport
that multiplexed everything onto one ordered stream would satisfy
`transport.Conn` exactly and break it silently. 1j is what keeps a native-build
failure from being mistaken for a correctness failure — the reason ROADMAP puts
`transport` behind an interface in the first place.

### Check 2 — two machines on a LAN

Two builds on two physical machines on one subnet converge. **Requires two
machines.**

### Check 3 — two machines across NATs

The same two machines behind different NATs, connecting by hole punching, and
then again with relays only. **Requires two machines and two networks.**

### Packaging thresholds, since 0.1-c depends on them

| | Criterion | Where it comes from |
|---|---|---|
| P1 | The archive is a `.a` linked into the Go binary; no `@rpath`, no `install_name_tool`, no `DYLD_*` | §15.1 |
| P2 | Nobody hand-edits linker flags | §15 preamble |
| P3 | The build is reproducible from a pinned upstream tag, with a SHA-256 per artifact | §15.2 |
| P4 | The archive is 20–40 MB | §15.1 |

### An honest note on ordering

The loopback dial was working before this list was written down. The list is
derived from the `transport` interface contract and from the assertions
localtest already makes against the same interface — not from what happened to
pass. Nothing in it was added or removed after the fact.

Two entries did move: 1f's blob started at 4 MiB and became 32 MiB once it was
clear the smaller size might fit inside a receive window and quietly test
nothing, and 1h grew the words "and reason" once it turned out that could
actually be verified rather than assumed.

---

## 2. Machine

| | |
|---|---|
| `go env GOOS GOARCH` | `darwin` `arm64` |
| CPU | Apple M5 Pro (18 logical CPUs) |
| RAM | 48 GB |
| Disk | internal APFS volume, SSD; 520 GB free |
| OS | macOS 26.5.1 (build 25F80) |
| Go | 1.26.5 |
| Rust | rustc 1.96.0, cargo 1.96.0 |
| Network | residential, dual-stack: routable IPv4 behind NAT and global IPv6 |

Pinned versions, both in `internal/irohbuild/main.go`:

| | |
|---|---|
| iroh-ffi | `v1.1.0` (iroh 1.0.0, uniffi 0.31.2 resolved) |
| uniffi-bindgen-go | `v0.7.1+v0.31.0` (third party, NordSecurity) |

**One machine.** That is the whole reason checks 2 and 3 are unrun, and it was
known before the work started rather than discovered at the end.

---

## 3. Method

`local/transport/iroh` implements the interfaces in `local/transport` over
`internal/irohffi`, which is the vendored UniFFI binding plus the static archive.
Everything that touches C is behind `//go:build iroh`, so the default build
compiles the package to a `New` that returns `ErrUnavailable` and needs no
archive on disk. The tag is a 0.1-b measure and 0.1-c removes it: DESIGN.md
§15.2's shape is one Go module per platform, where the module cache handles
download and integrity through `go.sum` and Go's own build constraints pick the
right archive. Until those modules exist, the tag is the only honest way to keep
criterion 1j true.

Check 1 is `local/transport/iroh/loopback_test.go`: 14 tests, two endpoints per
test, `DisableRelay` on and `Discovery` off in every one. Run with
`-tags iroh`, and also under `-race`, because the implementation is mostly
goroutines around blocking FFI calls and that is exactly what `-race` is for.

`local/transport/iroh/relay_test.go` holds one test that reaches the public
internet, skipped unless `-iroh.relay` is passed. It is not part of check 1 and
is not part of any check; it exists because ROADMAP's third fallback is
"relay-only connectivity", and whether the relay leg works at all is worth
knowing before that fallback is ever chosen.

The build is `go run ./internal/irohbuild`, which clones the pinned tag, builds
the archive, installs the pinned generator, generates the bindings,
post-processes them, derives the link line, and writes a checksum manifest.
`-verify` re-derives everything and reports differences instead of writing.

---

## 4. Results

### 4.1 It builds, it links, and it dials

**All ten criteria of check 1 pass.** The 14 tests in `loopback_test.go` are
green, and green under `-race`.

```
ok  github.com/FelineStateMachine/allons/local/transport/iroh   4.07s
ok  github.com/FelineStateMachine/allons/local/transport/iroh   5.32s   (-race)
```

Artifacts and costs:

| | |
|---|---|
| `libiroh_ffi.a` | **26.1 MiB** (27,344,656 bytes) |
| `bindings.go` | 9,851 lines, generated |
| `iroh_ffi.h` | 2,816 lines, generated |
| `cargo build --release --lib` | 1m37s warm-cache-cold-target |
| `cmd/allons`, no tag | 15.9 MiB |
| `cmd/allons`, `-tags iroh` | **32.5 MiB** |
| Implementation | 1,206 lines of Go across six files |
| Tests | 918 lines across three files |

P1, P4: pass. The archive links into `cmd/allons` and into the test binary, and
the result runs with no `DYLD_*` anything. 26.1 MiB is inside §15.1's 20–40 MB —
though see §4.7, because that range turns out to be a property of the build
profile rather than of iroh.

P3: pass, and better than expected. A rebuild from a **fresh clone in a different
directory** produces all four artifacts byte-for-byte identically, the 26 MiB
archive included:

```
irohbuild: 4 artifacts match a rebuild of v1.1.0
```

So the SHA-256s in `internal/irohffi/checksums.json` are a real pin, and moving
the iroh version is reviewable as "these four hashes changed" rather than as a
binary diff.

### 4.2 DESIGN.md §15.1's link line does not work, and fails at runtime

§15.1 sketches this:

```
#cgo LDFLAGS: -framework CoreFoundation -framework Security -framework SystemConfiguration
#cgo LDFLAGS: -lresolv -lc++
```

What iroh-ffi v1.1.0 actually needs, per `cargo rustc -- --print
native-static-libs`:

```
-framework Security -framework SystemConfiguration -framework CoreWLAN
-framework SecurityFoundation -framework Foundation -framework CoreFoundation
-lSystem -lobjc -liconv -lc -lm
```

Three frameworks and two libraries missing; `-lresolv` and `-lc++` listed and not
required.

**The missing one that matters is CoreWLAN, and it does not fail at link time.**
It links clean and then panics inside the first `Endpoint::bind`:

```
panic: class CWWiFiClient could not be found
```

Because iroh's macOS network monitor reaches CoreWLAN through Objective-C runtime
class lookup, the symbol is never referenced at link time — the class is resolved
by name at runtime, and the lookup fails when the framework was never loaded.
There is no undefined-symbol wall to warn you. A build that shipped like this
would be a binary that compiles, installs, starts, and cannot open a socket.

This is Gate B's most valuable finding and it is not a code fix, it is a process
one: **the link line is now derived, not written.** `internal/irohbuild` asks
rustc for it and generates `internal/irohffi/cgo_darwin_arm64.go` from the
answer, so an iroh upgrade that reaches for another framework updates the line by
being rebuilt. That is what makes §15's "authors must never hand-edit linker
flags" survive an upgrade rather than being true once. P2: pass, by construction.

### 4.3 Three defects in uniffi-bindgen-go, one of them fatal

DESIGN.md §15.1 describes `bindings.go` as "UniFFI-generated Go, vendored, never
hand-edited". It is generated and vendored. It is not usable unedited.

**(a) `map[[]byte]T` — the generated file does not compile.** iroh-ffi's
`EndpointOptions.protocols` is a Rust `HashMap<Vec<u8>, Arc<dyn
ProtocolCreator>>`, keyed by ALPN. uniffi-bindgen-go renders it as
`map[[]byte]ProtocolCreator`, and a Go map key cannot be a slice:

```
irohffi/bindings.go:8133:17: invalid map key type []byte
… 21 occurrences
```

The correct rendering is `map[string]T` — Go strings hold arbitrary bytes,
compare by value, and hash. Three conversions move with the key type.

**(b) `Error()` throws the message away.** The generator gives an error object
this:

```go
func (_self IrohError) Error() string { return "IrohError" }
```

The message crosses the FFI and is then discarded by the one accessor Go's
`error` interface uses. Formatting any failure with `%v` produces the string
`IrohError` — which is worse than useless, because it looks like a diagnosis.
Handled at our layer, in `detail()`, which reaches for `Message()`: a refused
dial now reads

```
transport: peer unreachable: 4 direct addresses: TransportError(Error { code:
Code::crypto(78), … reason: "peer doesn't support any known protocol" })
```

and there is a test that fails if it ever reads `IrohError` again.

**(c) A value receiver over an atomic.** The same method copies an `FfiObject`,
which contains an `atomic.Int64`, so `go vet -tags iroh ./...` fails copylocks.
A pointer receiver is also the only correct one: the counter is what stops a
handle being freed while a call is in flight, and a copy of it protects nothing.

(a) and (c) are patched mechanically by `internal/irohbuild`, from a list where
every entry declares the exact number of occurrences it must match — so an
upstream change that alters the shape fails the build at the point of the change
instead of producing a compile error somewhere in 9,851 generated lines. (b) is
handled in our own code, because patching behaviour into generated output is a
different and worse thing than patching it into compiling.

**Named fallback: this is ROADMAP's second one, "contribute the fix upstream."**
It has not been done and is not blocking. See §6.

### 4.4 What check 1 actually establishes about the interface

The tests worth naming, because each covers a property that a plausible
implementation could satisfy the interface without having:

- **Half-close terminates the peer's read.** `io.ReadAll` on a bidirectional
  stream returns only because `CloseWrite` arrives as EOF. If it were a no-op the
  test would hang, which is the failure it is there to catch — and the control
  stream's frames have no length prefix to fall back on.
- **A stalled 32 MiB transfer does not block an ACK.** The blob is written with
  nobody reading it, so its writer is genuinely parked in flow control; the ACK
  round-trips on another stream while it sits there; and the test then asserts
  the writer *is still parked*, because if the whole transfer had fit in a buffer
  the test would be green while measuring nothing.
- **`CloseWith` carries its reason.** Read back off the receiving connection's
  QUIC close reason, which is the only place that proves the string crossed the
  wire rather than being formatted locally.
- **An empty address is `ErrUnreachable`, and says so.** A stale row in the
  `endpoints` hint table must back off gently like a network fault, not hard like
  a semantic rejection (§8.3) — and the message has to say the address was empty
  or the two are indistinguishable in a log.
- **A different ALPN cannot connect.** Refused at connection time, and nothing
  reaches the listener's accept queue. An implementation that let the connection
  up and quarantined the operations afterwards would present as data corruption.

**No disagreement was found between localtest and the real transport** on any
property both assert. That is a result, not an absence of one: it is the first
evidence that the fault matrix in DESIGN.md §13 has been validating behaviour
QUIC actually has.

### 4.5 The relay leg works, and the migration to direct is reported

Not part of any check, and run explicitly with `-iroh.relay`:

| | |
|---|---|
| Home relay acquired | ~400 ms (`usw1-1.relay.n0.iroh.link`, and `use1-1` on another run) |
| Dial with **only** a relay address | 569 ms, path reported `relay`, RTT 568 ms |
| Data over the relay | delivered |
| Upgrade to direct | within one poll interval, `Migrations` → 1 |
| STUN-discovered public address | correct |

Two things follow. The relay path carries data on its own, so ROADMAP's third
fallback — quic-go with relay-only connectivity — is a decision that can be made
rather than a hope. And `PathKind` genuinely distinguishes the two states on one
connection, with the migration counted, which is the distinction §14.1 forbids
collapsing.

It says **nothing** about NAT traversal between two machines. Both endpoints are
in one process, so the hole punch is trivially successful. That is check 3 and it
needs two networks.

### 4.6 Numbers that are worth having on record

| | |
|---|---|
| `Endpoint::bind`, discovery off | 6–21 ms |
| Loopback dial, ticket to connection | ~10 ms |
| `Close`, idle / established / abandoned dial in flight | 100–600 µs |
| Relay-path RTT as reported | 568 ms |
| Direct-path RTT as reported | **0 s** |

**`PathInfo.RTT` is unusable on a fast path.** iroh-ffi reports RTT as whole
milliseconds (`PathSnapshot.rtt_ms`), so a direct path on one machine — and, by
extension, on a LAN — truncates to zero. `transport.PathInfo` documents zero as
"unknown", which means a healthy direct connection is indistinguishable from one
whose RTT was never measured. The relay path reports 568 ms and is fine, so the
defect only bites where the answer matters least; it still means the inspector
cannot show a LAN RTT at all. Millisecond granularity is the wrong unit and the
fix is upstream, in the FFI record. Belongs in `docs/deferred.md` against 0.1-f,
which is the milestone that displays this number.

One unexplained observation, recorded rather than smoothed over:
`TestDialHonoursContextCancellation` takes 3.0 s, all of it in teardown, and the
cost is **not** in `Close` — that was measured at ~120 µs in the same shape,
including with an abandoned dial in flight toward an address that never answers.
It was not isolated. It is inside DESIGN.md §16.4's 10 s shutdown budget and
inside the test's own bound, so it is not blocking, but three seconds of
unexplained teardown in a transport is the kind of thing that becomes a hang
later.

### 4.7 Predictions this produced that were wrong

Kept rather than deleted, because the pattern in them is the finding.

**"iroh-ffi ships vendored UniFFI Go bindings."** Read straight off §15.1's
`bindings.go // UniFFI-generated Go, vendored`. It does not. iroh-ffi v1.1.0 has
Swift, Kotlin, Python and JavaScript targets, CI workflows for each, and **no Go
target at all**. Go bindings come from a third-party generator versioned
separately against uniffi-rs, and the two pins are coupled: an iroh-ffi release
that moves to a uniffi minor the generator has not caught up to cannot be bound.
That coupling is now the single most likely way this build breaks on an upgrade,
and it is why both pins live next to each other in one file.

**"§15.1's link line works."** §4.2. It is short by three frameworks and two
libraries, and lists two that are not needed. The important part of being wrong
here is *how* it fails: at runtime, in a class lookup, with no link error.

**"The risky part is the dial."** The dial worked the first time it linked, and
so did streams, datagrams, tickets, close codes and path reporting. Every problem
was in the toolchain seam — the generator, the link line, and object lifetime
across the FFI. Gate B was written expecting to learn whether iroh works on
darwin/arm64. What it actually measured is whether the *binding pipeline* works,
and that is where every defect was: three in the generator and one in the link
line.

**"`BindAddr: 127.0.0.1:0` confines the endpoint to loopback."** It binds
`127.0.0.1:<p>` **and** `[::]:<p'>` — an IPv6 socket on all interfaces — and its
ticket then advertises this machine's global IPv6 addresses. The loopback tests
are hermetic in the sense that matters (relays disabled, discovery off, nothing
outside the process contacted), but "bound to loopback" was wrong and the comment
in the test file now says so.

**"The archive will be 20–40 MB, per §15.1."** True, but not for the reason
assumed. With upstream's release profile (fat LTO) it is 26.1 MiB; with LTO
turned off during early iteration it is **88 MiB**. §15.1's figure is a property
of the build profile, so it is not a number to check a build against without also
checking the profile.

**One bug my own test found, worth recording because the test looked
unnecessary.** `Dial` had `defer target.Destroy()` on the FFI address object. On
a cancelled context, `Dial` returns while the connect goroutine is still using
it, so the defer freed it out from under the call — and the bindings answer a
use-after-free with a panic, not an error. Found by
`TestDialHonoursContextCancellation`, which existed only to check that a
cancelled context returns promptly.

---

## 5. Verdict

**Check 1 — in-process loopback dial: PASS.** All ten criteria, on
darwin/arm64, against the real iroh stack, statically linked, green under
`-race`. iroh-ffi on this platform is no longer an assumption.

**Check 2 — two machines on a LAN: NOT RUN.** One machine available. Nothing in
this document is evidence about it.

**Check 3 — two machines across NATs: NOT RUN.** Same reason, twice over: it
needs two machines on two networks. The relay leg and the relay→direct migration
*are* verified (§4.5), on one machine, which is a strictly weaker statement than
hole punching between two.

**Packaging P1–P4: PASS.** Static archive, derived link line, byte-reproducible
build from a pinned tag with a checksum manifest, 26.1 MiB.

**Gate B as a whole is therefore INCOMPLETE, not passed.** ROADMAP names three
checks in order and one is done. 0.1-b's own exit condition — the in-process
loopback dial — is met, and 0.1-c and 0.1-d may proceed on it, because both need
a transport that works locally before they need one that works between machines.
0.1.0 does not ship on one check.

**No fallback has been taken.** The pinned iroh-ffi release is the current one,
not an older one; nothing was reimplemented over quic-go. Three things are being
worked around rather than fixed, and all three are in the *binding generator*
rather than in iroh:

- `map[[]byte]T` generating invalid Go, patched mechanically (§4.3a);
- an error object's `Error()` discarding its message, worked around in `detail()`
  (§4.3b);
- a value receiver over an atomic, patched mechanically (§4.3c).

**The right resolution for all three is ROADMAP's second fallback, "contribute
the fix upstream."** They are small, they are in one third-party repository, and
until they are fixed there this repository carries a patch list that has to be
re-checked at every upgrade. Belongs in `docs/deferred.md` rather than here,
because it is a thing that is wrong rather than a result.

### What would invalidate this

- **A different platform.** Everything here is darwin/arm64. §15.1 names four
  platforms and three of them have no archive, no cgo file, and no evidence. The
  Linux and Windows link lines are unknown, and §4.2 is the reason not to guess
  them.
- **An iroh-ffi upgrade.** The generator pin and the iroh pin are coupled through
  uniffi's contract version (§4.7). The patch list in `internal/irohbuild` is
  the tripwire: it fails loudly on a shape change rather than mis-patching.
- **A newer macOS SDK.** Every link emits `object file … was built for newer
  'macOS' version (26.2) than being linked (26.0)`. Harmless today. §15.3 already
  requires `MACOSX_DEPLOYMENT_TARGET` pinned for `allons build`, and it is not
  pinned in this build.
- **Two machines.** Obviously, and it is the whole remainder of this gate.
- ~~**`MaxPeerSessions` at its default of 32.** Each connection uses up to three
  blocking cgo calls, each of which occupies an OS thread while parked. One
  connection is three threads; 32 sessions is close to a hundred. Nothing here
  measured that, because nothing here opened more than one connection.~~

  **Measured after the fact, and this was wrong.** The reasoning was sound and
  the premise was false. `TestThreadCostPerConnection` opens eight live
  connections, each with a bidirectional stream carrying real bytes, and counts
  threads at the kernel rather than through `runtime/pprof` — because pprof's
  `threadcreate` profile only sees threads the *Go* runtime made, and iroh is
  Rust with its own runtime, so measuring it alone would have understated exactly
  the thing in question.

  | connections | OS threads above baseline | goroutines |
  |---:|---:|---:|
  | 1 | 3 | 14 |
  | 4 | 3 | 47 |
  | 8 | 3 | 91 |

  The thread count does not move between one connection and eight, so the cost is
  **O(1) in connections, not O(n)**: the pumps park in Go rather than inside cgo,
  and iroh's runtime is a fixed-size pool. Only the goroutine count is linear
  (~11 per connection, so ~355 at 32 sessions), and that is the cheap axis.

  Extrapolating "0.5 threads per connection" from these numbers would be its own
  mistake — the shape is flat, not shallow.

  The test asserts the shape rather than the number, because the regression it
  guards against is invisible until it is expensive: a change that made any pump
  genuinely block inside cgo would restore the linear cost, and nothing else in
  the suite would notice. At 32 sessions that is the difference between about
  eleven threads and about a hundred.

  Caveat: eight connections, one process, loopback, idle after one round trip. It
  falsifies the per-connection-thread claim; it says nothing about behaviour under
  sustained concurrent load.

### Reproducing

```
# build the archive and regenerate the bindings (needs cargo; ~4 min cold)
go run ./internal/irohbuild

# check the committed artifacts against a rebuild of the pinned tag
go run ./internal/irohbuild -verify

# check 1 — the gate
go test -tags iroh -count=1 ./local/transport/iroh/
go test -tags iroh -race -count=1 ./local/transport/iroh/

# the relay leg, which contacts n0's public relays
go test -tags iroh -count=1 ./local/transport/iroh/ -iroh.relay

# 1j — the default build needs no Rust toolchain and no archive
go build ./... && go test ./local/transport/... ./localtest/...
```

`-work <dir>` on `irohbuild` reuses a checkout, a cargo target directory, and an
installed generator, which turns a four-minute build into seconds.

---

## 6. Two recommendations this produced

**Take all three uniffi-bindgen-go defects upstream.** `map[[]byte]T` generating
invalid Go, an error object's `Error()` returning its type name instead of its
message, and a value receiver over an atomic. Each is a few lines, each affects
every Go consumer of that generator, and each is currently carried here — two as
patches in `internal/irohbuild` and one as a workaround in `detail()` — with the
patch list re-verified at every upgrade. This is ROADMAP's second fallback taken
deliberately rather than drifted into, and it is the one piece of work that makes
`bindings.go` match what DESIGN.md §15.1 says it is.

**Pin `MACOSX_DEPLOYMENT_TARGET` for the Rust build too, not only for `wails
build`.** §15.3 pins it on the Go side. The archive is compiled against whatever
SDK the machine has, which is why every link warns about objects built for macOS
26.2. Today it is noise; the moment a bottle is built on a newer runner than the
oldest supported target, it is a load failure on somebody's machine — and that is
Gate D's category of problem, which §15.3 explicitly wants found early.

The second is filed here rather than in `docs/deferred.md` because it is not wrong
yet — it is a default that will become wrong on a build machine newer than the
oldest supported target. The first is genuinely wrong today and is recorded there
too; it appears here because "who fixes it" is a decision, not a defect.
