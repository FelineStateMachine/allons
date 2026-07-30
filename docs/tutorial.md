# Tutorial — one window, ten minutes

By the end of this you will have a desktop application that stores data in a
local SQLite database through an operation log, renders HTML over htmx, and has
tests. Every command below was run against this checkout before it was written
down, and `docs/docs_test.go` re-runs the walkthrough so it cannot rot quietly.

**What this tutorial does not do: sync anything.** `DESIGN.md` §18 says the
tutorial is *"staged honestly against what exists"* — one local window now, two
simulated replicas in a test later, two real windows syncing after that. This is
the first stage.

The reason is no longer that networking is missing. The transport is real, the sync
engine negotiates and converges, and pairing by ticket works between two endpoints.
What is missing is the wiring in between: `local.App` builds no transport and
§3.1's `(*Workspace).Sync()` does not exist, so replication is reachable by
constructing an engine directly and not by an application. `docs/deferred.md` has
the entry, and it is the honest answer to "can I sync two devices with this yet" —
no, and not for the reason you would guess. Gate B's LAN and NAT checks have also
not run; `docs/gate-b.md` §5 is exact about which of the three checks passed.

The v0.1.0 promise, stated plainly because it decides whether you should build
on this: **the wire vocabulary is frozen; the Go API and the DB schema are
explicitly unstable.** Operation kinds, envelope fields, `replica_class`, and
every `auth.*` name will not change. Function signatures, struct layouts, and
table shapes will, without a deprecation cycle.

---

## What you need

| | |
|---|---|
| Platform | macOS on Apple silicon. Linux and Windows are DESIGN.md §18 phase 9. |
| Go | 1.25 or newer — the version the scaffolded `go.mod` declares. |
| A C linker | Xcode Command Line Tools. SQLite is pure Go; the C arrives with the Wails WebView. |
| This checkout | The module is not published yet, which is what step 3 is for. |

---

## 1. Build the CLI

The framework is not on a module proxy, so `go install
github.com/FelineStateMachine/allons/cmd/allons@latest` fails with *repository
not found*. Publishing is part of `allons release`, which ROADMAP puts at
v1.0.0. Until then, build the CLI from your checkout:

```console
$ cd /path/to/allons
$ go build -o bin/allons ./cmd/allons
$ export PATH="$PWD/bin:$PATH"
```

`bin/` is in the repository's `.gitignore`, so this leaves no trace to clean up.

Check it answers:

<!-- verify run 0 -- version -->
```console
$ allons version
```

It prints one bare token, so it is usable in a shell substitution. Do not read a
compatibility promise into whatever it says: the constant currently lags the
repository's tags, and `ROADMAP.md`'s compatibility ladder is the authority. It
promises nothing at all before v0.1.0.

---

## 2. Scaffold a project

Run this **next to your checkout**, not inside it — the relative path in the
next step assumes they are siblings.

```console
$ cd ..
$ allons new notes
created · notes · 10 files
generated · 11 files
advice · the module's dependencies are not resolved yet
  Run `go mod tidy` in notes once a Go toolchain can reach the module proxy.
next · cd notes && allons dev
```

Two things worth noticing in that output.

**Files were written before anything was checked.** `allons new` writes the
project first and reports toolchain problems as advice, because somebody on a
fresh machine should end up with a project and a sentence naming what to
install — not an empty directory and a refusal (DESIGN.md §17).

**The `advice` line is real, and step 3 is the fix.** The scaffolded `go.mod`
requires a published `github.com/FelineStateMachine/allons`, which does not
exist, so `go mod tidy` failed. The exit code is still 0: the project is on
disk and usable.

---

## 3. Point the module at your checkout

```console
$ cd notes
$ go mod edit -replace github.com/FelineStateMachine/allons=../allons
$ go mod tidy
```

This step disappears the day the module is published. It is here rather than
hidden inside `allons new` because a `replace` directive silently added to
someone's `go.mod` is the kind of thing that costs an afternoon when they later
wonder why their build ignores the version they pinned.

---

## 4. What you got

```
notes/
├── go.mod
├── main.go                  wailsapp.Run — the whole desktop lifecycle
├── schema/note.go     HAND   the data model. Read this one first.
├── app/notes.go       HAND   handlers
├── views/             HAND   html/template + the components that bind to it
├── assets/            HAND   app.css, htmx.js — served under /static/
├── migrations/        FROZEN generator-authored, reviewed, never deleted
│   └── 0001_draft.sql        unsealed, gitignored, rewritten on every save
├── gen/               GENERATED — delete the directory, run `allons generate`
├── .gitattributes            gen/** -merge: never textually merge generated code
└── .allons/                  dev session state, gitignored
```

**Hand-written and generated code never share a directory.** That one invariant
is what makes `rm -rf gen && allons generate` safe by construction, lets one
`.gitattributes` line cover the lot, and means no filename prefix convention
has to be remembered (DESIGN.md §5.1).

`gen/` is committed rather than ignored, and that is deliberate:
`gen/registry.go` carries the schema hash that peers hard-reject on, so a
change to it outside review would ship a build that silently misinterprets
operations.

---

## 5. The model

Open `schema/note.go`. The struct is a **declaration only** — it is never
instantiated at runtime. `allons generate` reads it once, at build time, and
emits the typed repository the application actually uses.

<!-- verify source cmd/allons/scaffold/full/schema/note.go.tmpl -->
```go
type Note struct {
	ID    local.ID `local:"id"`
	Title string   `local:"lww"`
	Tags  []string `local:"orset"`

	// A tombstone, not a delete. The row stays, flagged, so an undelete
	// restores a *merged* record rather than a stale one — which is what a
	// user means by "I deleted it, Bob edited the title, I restored it"
	// (DESIGN.md §7.3).
	Deleted bool `local:"tombstone"`

	CreatedAt local.HLC `local:"created"`
	UpdatedAt local.HLC `local:"updated"`
}
```

The `local:` tags are the whole schema language, and each one is a decision
about how two concurrent edits merge:

- `lww` — a scalar has one value, so the later write wins.
- `orset` — two devices adding different tags while offline must both survive.
  `lww` here would replace the whole slice and lose one device's additions.
- `tombstone` — the row survives a delete, flagged, so an undelete restores a
  merged record rather than a stale one.

These matter more than they look. Changing a field's kind after release is a
versioned migration of everyone's data, and the generator refuses it — see
step 8 and `docs/daily.md`.

---

## 6. The loop

One command, and it is the one to bind to a keystroke:

<!-- verify step 0 match -- check -->
```console
$ allons check
checks passed · generate up to date · vet clean · test clean
```

It runs generation freshness first (cheapest, and the likeliest answer after a
schema edit), then `go vet`, then `go test`, and stops at the first failure —
`go vet` failing means `go test` is about to fail for the same reason, and
printing both makes you read twice to learn once.

Exit codes are part of the contract, not an implementation detail:

| | |
|---|---|
| 0 | success |
| 1 | the checked condition failed. The command ran; the answer is no. |
| 2 | usage error, or a command this milestone does not implement |
| 3 | the project itself is broken — unreadable schema, corrupt `lock.json` |

The distinction between 1 and 3 is the one that earns its keep: 1 means *fix
your change*, 3 means *fix your project*.

---

## 7. Write a test

`webtest` gives you a real `local.App` with your real routes. Nothing in it is
a double: the workspace middleware, the first-launch bootstrap, `Commit`, the
reducers, the projections, and the change bus all run. That is what makes a
passing test mean something.

Save this as `notes_test.go` next to `main.go`:

<!-- verify write notes_test.go -->
```go
package main

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/webtest"

	"notes/app"
	"notes/gen"
)

// config is the Config main.go hands to wailsapp.Run, minus the window. Sharing
// it is the point: a test that builds its own Config proves something about the
// test's Config and nothing about the application's.
func config() local.Config {
	return local.Config{
		AppID:  "dev.example.notes",
		Schema: gen.Schema(),
		Assets: assets,
		Routes: func(a *local.App) http.Handler {
			return app.Routes(&app.Handlers{App: a})
		},
	}
}

// A create is a full round trip: bind, commit, reduce, render. The response is
// committed state, which is why asserting on it is meaningful.
func TestCreateNote(t *testing.T) {
	c := webtest.New(t, config())

	c.Partial().Post("/notes", url.Values{"title": {"buy milk"}}).
		AssertStatus(http.StatusOK).
		AssertFragment().
		AssertContains("buy milk")

	// The same handler serves a bookmarkable page, which is what keeps
	// view-source and a hard reload working.
	c.Get("/notes").AssertFullPage().AssertContains("buy milk")
}

// A well-formed request with bad values is a 422 carrying the form again, not a
// 400 and not a 500. The fragment marks the field that failed.
func TestTitleIsRequired(t *testing.T) {
	c := webtest.New(t, config())

	c.Partial().Post("/notes", url.Values{"title": {""}}).
		AssertStatus(http.StatusUnprocessableEntity).
		AssertContains(`data-error="title"`)
}
```

<!-- verify step 0 match -- check -->
```console
$ allons check
checks passed · generate up to date · vet clean · test clean
```

`webtest.New` creates and activates a workspace named `test` and points
`DataDir` at the test's temporary directory, so nothing leaks between tests and
nothing lands near a real workspace.

---

## 8. Seal the starting point

Your project has an **unsealed draft migration**. Look:

<!-- verify step 0 match -- schema seal --status -->
```console
$ allons schema seal --status
  draft       migrations/0001_draft.sql
  seals as    migrations/0001_<name>.sql
  app_schema  0 → 1
  changes     notes.Note +model notes (compatible)
```

A draft is one machine's scratch space. It is gitignored, rewritten in place on
every regeneration, and absorbs every change since the last seal — so renaming
a field five times during an afternoon produces one file rather than five
permanent migrations (DESIGN.md §6.4).

Freeze it:

<!-- verify step 0 match -- schema seal init -->
```console
$ allons schema seal init
sealed · migrations/0001_init.sql · app_schema 0 → 1
```

That file is now immutable, its SHA-256 is recorded in `migrations/lock.json`,
and the draft is gone:

<!-- verify step 0 match -- schema seal --status -->
```console
$ allons schema seal --status
no draft · app_schema 1
```

---

## 9. Add a field

Now do the thing you will do a hundred times. Add two fields to `Note`, right
after the `Title` line:

<!-- verify insert schema/note.go local:"lww" -->
```go
	Body  string   `local:"lww"`
	Views int64    `local:"counter"`
```

`Views` is a `counter` rather than an `lww` int, and the CLI will tell you why:

<!-- verify run 0 match -- -C examples/notes schema explain schema.Note.Views -->
```console
$ allons schema explain schema.Note.Views
  suggested  counter
  why        int64 — increments commute, so two devices adding to the same
             total both count
  instead    lww stores the total itself; two devices each recording +1
             while offline converge on +1, and one of the increments is gone
  also       lww (a number you set rather than accumulate)
```

Regenerate:

<!-- verify step 0 -- generate -->
```console
$ allons generate
generated · 12 files · 10 changed
draft · migrations/0002_draft.sql · seal it with: allons schema seal <name>
```

Ask what it costs a peer:

<!-- verify step 0 match -- protocol-check -->
```console
$ allons protocol-check
  notes.Note +Body string lww      compatible      additive field, new op kind
  notes.Note +Views int64 counter  compatible      additive field, new op kind
```

Then freeze it:

<!-- verify step 0 match -- schema seal add_body_and_views -->
```console
$ allons schema seal add_body_and_views
sealed · migrations/0002_add_body_and_views.sql · app_schema 1 → 2
```

The generated verbs follow the tags. `Body` got a setter; `Views` got an
incrementer and **no setter at all**, because "set a counter" is the operation
that cannot converge. Save this as `body_test.go`:

<!-- verify write body_test.go -->
```go
package main

import (
	"context"
	"testing"

	"github.com/FelineStateMachine/allons/webtest"

	"notes/gen/notes"
)

func TestBodyAndViews(t *testing.T) {
	ctx := context.Background()
	ws := webtest.New(t, config()).Workspace()

	note, err := notes.Of(ws).Create(ctx, notes.SetTitle("with a body"))
	if err != nil {
		t.Fatal(err)
	}

	updated, err := notes.Of(ws).Update(ctx, note.ID(),
		notes.SetBody("the body"),
		notes.IncViews(1),
		notes.IncViews(1),
	)
	if err != nil {
		t.Fatal(err)
	}
	if updated.Body() != "the body" {
		t.Errorf("Body = %q, want %q", updated.Body(), "the body")
	}
	if updated.Views() != 2 {
		t.Errorf("Views = %d, want 2 — increments accumulate", updated.Views())
	}
}
```

<!-- verify step 0 match -- check -->
```console
$ allons check
checks passed · generate up to date · vet clean · test clean
```

There is no `notes.SetViews`. Try writing one and the compiler will tell you so,
which is the whole reason the read type has unexported fields: an ordinary-looking
assignment that silently does nothing durable is the worst available failure.

That is the daily loop. `docs/daily.md` is the reference for the rest of it.

---

## 10. Open the window — and the caveat

Everything above ran without a window, on purpose: the tests are the fast path
and they exercise the same handler chain the window does.

To actually see it:

```console
$ allons dev
```

**In this checkout that link fails, and here is exactly why.** Wails 2.13's
macOS frontend references `UTType` from the *UniformTypeIdentifiers* framework
but does not link it, so against the current macOS SDK the linker reports:

```
Undefined symbols for architecture arm64:
  "_OBJC_CLASS_$_UTType", referenced from: …
ld: symbol(s) not found for architecture arm64
```

It fails the same way with `-tags dev` and with `-tags desktop,production`, so
it is not a build-tag mistake. `allons dev` does not die on it — the atomic
generator swap means the previously generated code and any running application
are left intact, so it prints the diagnostic and waits for the next save.

The workaround is one environment variable, and it is verified to produce a
real window serving the real application:

```console
$ CGO_LDFLAGS="-framework UniformTypeIdentifiers" allons dev
```

Two more honest notes about `dev` at this milestone:

- The `ready · http://localhost:… · inspector /_allons/dev` line appears once the
  application answers on the port, and not before: a dev build binds it on
  `127.0.0.1` during startup and records the address for `allons inspect`. If the
  link above fails, nothing binds and there is therefore no ready line — the
  silence is the same silence, and it is the honest one.
- `--replicas 3` — three windows with real endpoints, which is the whole point
  of the flag — needs the iroh transport (ROADMAP 0.1-b). In this checkout the
  flag is accepted and refused with the milestone that brings it, rather than
  rejected as a spelling mistake.

---

## 11. What is not here yet

`allons help` is the authority on the command surface: every verb `DESIGN.md`
§17 describes is present, and the ones this build does not implement print an
honest refusal naming the milestone that brings them and exit 2. A silent
"unknown command" for something the design document describes reads as *you
typed it wrong*, and somebody who believes that goes looking in the wrong
place.

At the capability level, from `ROADMAP.md`. Four rows left this table while this
tutorial was being written, which is worth saying rather than quietly editing: the
transport, native packaging, protocol hardening and the inspector all landed, so
what remains is smaller than it was.

Networking exists but is not finished. The transport works and Gate B's in-process
loopback dial passes; Gate B's LAN and NAT checks **have not run**, because they
need two machines. `docs/gate-b.md` is the authority on exactly what is verified,
and it is deliberately blunt about the difference.

| Missing | Arrives |
|---|---|
| Pairing by ticket, so a second device can join | 0.1-e |
| Roles, revocation, invitations | 0.2.0 |
| Attachment *bytes*. A `blob` field declares and stores its hash today; the CAS and the transfer are later. | 0.3.0 |
| Compaction. **The log grows forever** in the meantime, and that is published rather than discovered. | 0.5.0 |
| A `custom` field kind — the generator refuses the tag today and says to use `lww` for now | with hand-written reducers |

`docs/deferred.md` lists the correctness items that are knowingly incomplete,
each with the milestone that must resolve it. Read it before you trust anything
here with data you would miss.

---

## Where to go next

- **`docs/daily.md`** — the reference for everything you will do repeatedly:
  models, fields, queries, projections, migrations, tests, and what goes wrong
  in each.
- **`examples/notes/`** — the same application, fuller: a projection, a sqlc
  aggregate, an activity feed, and the tests that assert every read path
  agrees. It is compile-checked by CI, so it cannot drift from the framework.
- **`DESIGN.md`** — why any of this is shaped the way it is. It is a locked
  specification, and it is the wrong thing to read on your first afternoon.
