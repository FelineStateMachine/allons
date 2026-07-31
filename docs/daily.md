# Daily Allons

The reference for the things you do repeatedly. Each section is **how**, then
**what goes wrong** — because half of learning a framework is recognising its
failures, and a rule whose failure you cannot name is a rule you will work
around.

`docs/tutorial.md` gets you from nothing to a working app. This file assumes you
have one. `DESIGN.md` is why any of it is shaped this way, and is locked.

Everything here was run against this checkout. Where something does not exist
yet, the milestone that brings it is named — see `ROADMAP.md`. The scope promise
for v0.1.0 is worth repeating because it decides what you should depend on:
**the wire vocabulary is frozen; the Go API and the DB schema are explicitly
unstable.** Kinds, envelope fields, `replica_class`, and every `auth.*` name are
fixed forever. Signatures and table shapes are not, and will change without a
deprecation cycle.

---

## Contents

1. [The three commands](#1-the-three-commands)
2. [Adding a model](#2-adding-a-model)
3. [Adding a field](#3-adding-a-field)
4. [Choosing the kind](#4-choosing-the-kind)
5. [Changing your mind](#5-changing-your-mind-rename-retype-remove)
6. [Sealing a migration](#6-sealing-a-migration)
7. [Checking protocol compatibility](#7-checking-protocol-compatibility)
8. [Adding a query](#8-adding-a-query)
9. [Adding a projection](#9-adding-a-projection)
10. [Writing a handler](#10-writing-a-handler)
11. [Testing](#11-testing)
12. [Reading status](#12-reading-status)
13. [Pairing a second device](#13-pairing-a-second-device)
14. [Exit codes and `--json`](#14-exit-codes-and---json)
15. [What you will hit](#15-what-you-will-hit)

---

## 1. The three commands

```console
allons check      generation freshness, then go vet, then go test. Bind this to a key.
allons generate   write gen/ from schema/, queries/, and projections/
allons dev        regenerate on save and run the application
```

`allons check` stops at the first failing step, because `go vet` failing means
`go test` is about to fail for the same reason and printing both makes you read
twice to learn once. A clean tree is one line; a failure is the failing step's
output and nothing else.

`allons generate` is what `//go:generate allons generate ./...` in `schema/`
runs. The package pattern is accepted and used only to locate the project root
— the generator always reads the whole project, because a schema half-read is a
schema misread.

`allons dev` watches exactly the generator's inputs — `schema/`, `queries/`,
`projections/`, `effects/`, `views/` — and nothing else. Watching the whole tree
would rebuild on every write to `gen/`, which regeneration itself performs.

It prints one line when the application answers, and that is the only line you
get while things work:

```console
ready · http://localhost:34117 · 1 replica (alice) · inspector /_allons/dev
```

The port is real. A dev build binds it on `127.0.0.1` — loopback only, never
`0.0.0.0` — and records the address in `<data-dir>/inspector.url`, which is how
`allons inspect` finds a running replica. A release build binds nothing and
writes nothing: the listener is compiled out along with the inspector, so a
shipped application has no port for anything to reach. Open the URL in a browser
and you get the real application, served by the same handler the window uses.

**What goes wrong**

- *`allons generate` seems to hang the first time.* It is compiling `sqlc`,
  which is vendored through `go tool`. `--verbose` says so: `running go tool
  sqlc (the first run compiles it)`.
- *A typo in `schema/` while `dev` is running.* Nothing breaks. Regeneration is
  built in memory and swapped in only for files whose bytes changed, so the
  previously generated code and the running application survive. `dev` prints
  the diagnostic and waits for the next save. It does not exit.
- *No ready line appears.* The line prints only once something accepts a
  connection on the reserved port, so its absence means nothing bound it: a
  binary built without the `dev` tag, a link failure, or a port already held —
  which the framework refuses with the port and the fix on the child's stderr
  rather than starting on a port it does not own.
- *`dev` cannot open a window in this checkout.* Wails 2.13's macOS frontend
  references `UTType` without linking *UniformTypeIdentifiers*, so the link
  fails with `_OBJC_CLASS_$_UTType` undefined — with `-tags dev` and with
  `-tags desktop,production` alike. Verified workaround:
  `CGO_LDFLAGS="-framework UniformTypeIdentifiers" allons dev`.
- *`-C` and the project root.* Every command takes `-C <dir>`, before or after
  the verb. Without it the project is the module root; with it, the named
  directory is the project root even when it is not a module root — which is
  the only way to point a command at `examples/notes`, since that lives inside
  the framework's own module.

---

## 2. Adding a model

Add a struct with `local:` tags anywhere in `schema/`. The generator finds
models by their tags, not by filename, so one file per model is a convention
rather than a requirement.

```go
package schema

import "github.com/FelineStateMachine/allons/local"

type Tag struct {
	ID    local.ID `local:"id"`
	Name  string   `local:"lww"`
	Notes []string `local:"orset"`

	CreatedAt local.HLC `local:"created"`
	UpdatedAt local.HLC `local:"updated"`
}
```

Then `allons generate`. You get `gen/tags/` with `tags.Of(ws)`, `tags.In(tx)`,
the field namespaces for queries, one `Option` per field per kind, and a
reducer registered in `gen/registry.go`.

The **table name is the operation namespace**: a model in table `tags` emits
`tags.create`, `tags.update`, and `tags.delete`. The default table name is the
snake-cased struct name pluralised by three documented rules — `s x z ch sh` →
`+es`, consonant + `y` → `+ies`, everything else → `+s`. Override it with
`+allons:model table=…` on the struct's doc comment; the struct keeps its name.

Multi-model writes are the normal case, not an escape hatch:

<!-- verify source examples/notes/notes_test.go -->
```go
	err := ws.Commit(ctx, func(tx *local.Tx) error {
		if _, err := notes.In(tx).Create(notes.SetTitle("first")); err != nil {
			return err
		}
		_, err := notes.In(tx).Create(notes.SetTitle("second"))
		return err
	})
```

`Of(ws)` opens its own transaction; `In(tx)` joins the caller's. The first is
sugar for the second, which keeps one code path. `In(tx)` methods take no
`ctx`, because the transaction already carries one and accepting a second
invites passing a different context than the transaction is running under.

**What goes wrong**

- *A model named for a framework namespace.* `auth`, `epoch`, `data`, `policy`,
  `sync`, and `blob` are reserved, and the reason is not aesthetic:

  ```console
  build failed · schema/bad.go:6 · model Session would use the operation namespace "auth", which the framework owns
                   Its operations would be named auth.create, which is already framework vocabulary.
                   Rename the table with +allons:model table=... — the struct can keep its name.
                   Reserved: auth, epoch, data, policy, sync, blob.
  ```

  Unlike a Go name collision, this one would not surface as a build failure
  anywhere downstream. It would surface as a peer reducing the wrong thing.
- *Two models that pluralise to the same table.* The generator refuses and tells
  you to set `+allons:model table=…` on one of them.
- *A fourth verb.* There isn't one. `create`, `update`, `delete` is a closed
  set — a fourth would be new wire vocabulary after the freeze, so an
  application that wants one adds a *field* instead.

---

## 3. Adding a field

Add it to the struct, run `allons generate`, look at the draft, seal when you
are happy:

```console
$ allons generate
generated · 12 files · 10 changed
draft · migrations/0002_draft.sql · seal it with: allons schema seal <name>

$ allons schema seal --status
  draft       migrations/0002_draft.sql
  seals as    migrations/0002_<name>.sql
  app_schema  1 → 2
  changes     notes.Note +Body string lww (compatible)
              notes.Note +Views int64 counter (compatible)
```

Adding a field is `compatible`: a new column and a new field in the operation
payload, which older peers ignore.

**What goes wrong**

- *You add a field and the dev database is wiped.* Only if the change is
  destructive relative to the draft the database was built from — see §5. It is
  never silent: the path and the backup are printed.
- *An index on the new field.* `+allons:index` is a directive in the file, not a
  struct tag:

  <!-- verify source examples/notes/schema/note.go -->
  ```go
  // +allons:index notes(pinned DESC, updated_hlc DESC) where deleted = 0
  ```

  An index is a purely local storage change: it does not move
  `app_schema_version`, because it changes how rows are found and not what an
  operation means.
- *`lww` on a slice.* Refused at build time with the fix in the message: `A
  last-writer-wins register must be string, bool, int, int64, float64,
  local.ID, or local.HLC. Use `orset` for a slice or `blob` for an attachment.`

---

## 4. Choosing the kind

Ask, rather than guess:

<!-- verify run 0 match -- -C examples/notes schema explain schema.Note.Tags -->
```console
$ allons schema explain schema.Note.Tags
  suggested  orset
  why        []string — concurrent additions from two devices both survive
  instead    lww replaces the whole slice; the later write wins and the
             other device's additions are lost
  also       counter (numeric totals), tombstone (soft delete)
```

It takes `Model.Field` or any longer qualification — `schema.Note.Tags`,
`Note.Tags`, whatever your editor gave you. A wrong field name lists the real
ones.

| Tag | Go type it must be | Generated verbs | Merge |
|---|---|---|---|
| `id` | `local.ID` | — | the identity; exactly one per model |
| `lww` | any scalar a STRICT column holds: `string`, `bool`, the sized ints, `float32/64`, `[]byte`, `local.ID`, `local.HLC` | `SetX` | later HLC wins; ties break on replica id |
| `orset` | `[]string` — **only** `[]string` in this release | `AddX` `RemoveX` | concurrent adds all survive; a remove only removes what it saw |
| `counter` | `int64` | `IncX` — **no setter** | increments commute and sum |
| `tombstone` | `bool` | `Delete()` | the row survives, flagged |
| `blob` | `local.Blob` | `SetX` | LWW on the content hash |
| `created` / `updated` | `local.HLC` | — | maintained by the framework |

Every one of those type constraints is a build error with the fix in the
message, not a runtime surprise. `orset` on a `[]int` says *only `[]string` sets
are replicated in this release; encode richer elements as strings*.

Two of these are worth arguing about with yourself before you ship.

**`counter` has no setter, and that is the point.** Two devices each recording
`+1` while offline converge on `+2`. An `lww` int would converge on `+1`, and
one of the increments is simply gone — silently, with no conflict to see.

**`tombstone` is not a row deletion.** The row stays so that an undelete
restores a *merged* record rather than a stale one, which is what a user means
by "I deleted it, Bob edited the title, I restored it". A tombstoned entity is
still readable by `Get`; the generated read view `<table>_v` hides it, and
`Where(notes.Deleted.Eq(false))` is how a query does.

**What goes wrong**

- *`custom`.* The generator refuses the tag today: *custom reducers arrive with
  the operation log; tag the field `lww` for now*. A field the generator accepts
  but no verb can write would be worse than a refusal.
- *`blob`.* The field declares and stores a content hash now. The content-addressed
  store, `BLOB_WANT`/`BLOB_CHUNK`, resume, and refcount GC are ROADMAP 0.3.0, so
  the bytes are not there yet.
- *Getting it wrong and shipping.* Changing a kind after release is forbidden —
  §5. Spend the minute now.

---

## 5. Changing your mind: rename, retype, remove

Which of these is free depends on **one thing**: whether the field is inside the
unsealed draft or in a sealed migration.

### Inside the draft — free

The draft absorbs every change since the last seal and is rewritten in place, so
renaming a new field three times still produces one migration:

```console
$ allons schema seal --status
  draft       migrations/0003_draft.sql
  seals as    migrations/0003_<name>.sql
  app_schema  2 → 3
  changes     notes.Note +Shade string lww (compatible)
  resets      notes.Note -Hue string lww
```

The `resets` row is the price: the dev database was built from the previous
draft and no longer matches, so it will be recreated. Never silently:

```console
$ allons dev
schema changed · notes.Note -Hue string lww
dev database reset · .allons/dev/alice/workspaces/<id>/app.db
  backup: .allons/dev/alice/workspaces/<id>/app.db.prev
  keep your data instead with: allons dev --keep-data
```

`--keep-data` refuses the regeneration instead, for when the dev database holds
a reproduction you care about:

```console
$ allons dev --keep-data
regeneration refused · the dev database cannot carry this change forward
  --keep-data is set, so nothing was reset and the generated code is unchanged.
  Drop --keep-data to reset .allons/dev/alice/workspaces/<id>/app.db, or revert the change in schema/.
```

### After a seal — not free

Migrations are additive-only. A sealed column cannot be renamed, retyped, or
dropped, and the generator refuses with the alternative rather than just the
verdict:

```console
$ allons protocol-check
  notes.Note -Views int64 counter  FORBIDDEN       migrations are additive-only, so the
                                                   column cannot go away. Mark the field
                                                   `+allons:deprecated` instead: the column
                                                   stays in SQLite, the field leaves the
                                                   generated Go API, and an older binary
                                                   still reads the database.
protocol check failed · 1 forbidden change
```

```console
$ allons protocol-check
  notes.Note Views counter → lww    FORBIDDEN       changing a replicated type rewrites what
                                                    an operation means. Add a new field with
                                                    the type you want and mark the old one
                                                    `+allons:deprecated`.
```

The rule behind both: a kind's string is never reused with changed payload
semantics. The remedy is a new field, and `+allons:deprecated` on the old one:

```go
type Note struct {
	// +allons:deprecated
	Views int64 `local:"counter"`
}
```

```console
$ allons protocol-check
  notes.Note Views deprecated  compatible      the column stays; only the generated Go API
                                               loses the field
```

The column stays in SQLite so an older binary still reads the database; the
accessor and the option disappear from `gen/`, so nothing new can write it.

**What goes wrong**

- *A rename after a seal reads as a removal plus an addition,* because that is
  what it is at the wire level. There is no rename operation and there cannot
  be one — a peer that learned `body` does not learn `text` by being told they
  are the same word.
- *`allons generate` exits 3, not 1, on a forbidden change.* 3 means *the project
  is broken*: the generator cannot produce a legal migration from what is on
  disk. `protocol-check` exits 1 for the same condition, because there the
  question was "is this allowed" and the answer is no.
- *Editing a sealed migration by hand.* `lock.json` records each sealed
  migration's SHA-256 and the generator verifies it on every read, so an edit
  fails with the recorded digest, the actual one, and the file name. Restore the
  file from version control. The check exists because an edit otherwise
  conflicts with nothing: sealed SQL is replayed to build the baseline the next
  draft diffs against, and it feeds the schema hash peers compare — so a hand
  edit silently gives your checkout a database shape and a schema hash that
  disagree with everybody else's.

---

## 6. Sealing a migration

```console
$ allons schema seal --status          # what the draft is and what it would become
$ allons schema seal add_tags          # freeze it
sealed · migrations/0002_add_tags.sql · app_schema 1 → 2
```

Sealing assigns the number and the name, records the SHA-256 in
`migrations/lock.json`, and bumps `app_schema_version` **if the change is
semantic** — that is, if the model descriptor changed. A draft that only adds a
local index changes storage without changing what an operation means, so the
version stays put and `--status` says so in those words:

```
  app_schema  2 — unchanged, the draft carries no model change
```

`lock.json` is one line per migration, sorted by number, so two people adding
fields on two branches usually merge textually without conflict. When it does
conflict, regenerate rather than hand-edit. **Never hand-resolve `gen/`** —
`.gitattributes` marks it `-merge` precisely so git will not try; take either
side and run `allons generate`, because the content is a pure function of
`schema/` and `queries/`.

**What goes wrong**

- *Nothing to seal.* `there is no draft migration to seal` — with the fix:
  edit `schema/` and run `allons generate`, or run `--status` to confirm.
- *A draft in a commit.* `migrations/*_draft.sql` is gitignored, unanchored on
  purpose because the generator keeps a copy under `gen/migrations/` for
  `registry.go`'s `//go:embed` and an anchored pattern would ignore the
  original while committing the copy.
- *A draft build reaching a real workspace.* It cannot. A draft build advertises
  a schema hash derived from the unsealed schema, so it hard-rejects against any
  sealed peer and can only sync with identical draft builds.
- *Renumbering after a branch merge.* `allons schema rebase` is in DESIGN.md
  §6.5 and refuses today: it needs the released/unreleased distinction that
  `allons release` records, which arrives at v1.0.0.

---

## 7. Checking protocol compatibility

```console
$ allons protocol-check
```

Three classifications, and each comes with the reason and the alternative,
because a bare verdict tells you that you are stuck and a reason tells you what
to type next:

| | Meaning |
|---|---|
| `compatible` | older peers ignore it; nothing to coordinate |
| `requires-bump` | `app_schema_version` moves; peers negotiate |
| `FORBIDDEN` | uppercase because it is a stop, not information |

Exit 0 when nothing is forbidden, 1 when something is. `--json` gives the same
data keyed for an editor.

The other half of this command needs no project at all, because the vocabulary
is a property of the framework:

<!-- verify run 0 match -- protocol-check --vocabulary -->
```console
$ allons protocol-check --vocabulary
framework operation kinds  (frozen at v0.1.0)

  auth.grant           reduced
  auth.revoke          reduced
  auth.retire          reduced
  auth.rotate          reduced
  auth.transfer_owner  reduced
  auth.enroll          reduced
  auth.fork_resolved   reduced
  epoch.cut            quarantined until v0.5.0
  data.purge           quarantined until v0.5.0
  policy.limits        quarantined until v0.2.0

application kinds          <table>.{create,update,delete}
reserved namespaces        auth, epoch, data, policy, sync, blob
negotiable features        blobs, snapshots, zstd, blob-mirror
replica class              full
kind length limit          128 bytes
```

**Read the right-hand column carefully, because it is the whole point of the
freeze.** Ten kinds were frozen at v0.1.0 and *none* of them was implemented
then; the seven `auth.*` kinds gained reducers at v0.2.0 and the remaining three
have not. A frozen-but-unimplemented kind is not a stub: it is advertised,
verified, stored, and forwarded, and it *quarantines* rather than reducing. The
mesh carries it; nothing applies it.

That column moves one kind at a time, and it is the only honest way to answer
"does your build do this yet". A v0.1.0 replica and a v0.2.0 replica disagree
about `auth.grant` — the older one quarantines and forwards what the newer one
applies — and both are correct for their build. The status is per-replica, not a
property of the network.

The reason is `data.purge`. A purge kind introduced at v0.5.0 would be an
unknown kind to every build already in the field, so a purge issued into a
mixed-version mesh would erase nothing while appearing to succeed. Defining the
name now means every replica records the intent from its first release and
honours it as soon as its build can.

**What goes wrong**

- *"It says quarantined, so the peer is broken."* No — the peer is older than
  the feature. That distinction is exactly why the status column exists rather
  than being inferred from a quarantine count.
- *Adding a kind after this.* Don't. It is a breaking change to the whole 0.x
  line rather than a feature. A payload-semantics change takes a new suffix:
  `notes.update.v2`.

---

## 8. Adding a query

The generated repository covers **one model**: field predicates, boolean
combinators, ordering, keyset pagination. It does not cover joins, aggregates,
grouping, subqueries, or relation membership. Those go to a `.sql` file and
sqlc, which is a one-file step rather than a wall.

Create `queries/facets.sql`:

<!-- verify source examples/notes/queries/facets.sql -->
```sql
SELECT tag, notes
FROM tag_facets
WHERE workspace_id = ?
ORDER BY notes DESC, tag ASC
LIMIT ?;
```

The `-- name: TopTags :many` comment above it is sqlc's, and it is what names
the generated method and decides whether it returns one row or many.

`allons generate` writes `gen/db/`. Read it through the query-only handle:

<!-- verify source examples/notes/app/notes.go -->
```go
	facets, err := db.New(ws.Read()).TopTags(r.Context(), db.TopTagsParams{
		WorkspaceID: ws.ID(),
		Limit:       10,
	})
```

`ws.Read()` returns a `ReadDB` with `QueryContext` and `QueryRowContext` and
nothing else. There is no `Exec` to call.

**What goes wrong**

- *`gen/db` never appears.* sqlc is not in a scaffolded project by default. The
  generator says so instead of skipping silently, because "the queries were
  checked but sqlc did not run" and "this project has no queries" look identical
  otherwise:

  ```console
  $ allons generate --verbose
    checked 1 query file
  advice · the queries were checked, but sqlc did not run
    sqlc is not available — add it with `go get -tool github.com/sqlc-dev/sqlc/cmd/sqlc`, or install it on PATH. The queries were checked either way; only gen/db is missing.
  ```

  Run that `go get -tool` line once, then regenerate. The first run compiles
  sqlc, so it is slow exactly once.
- *A write through sqlc.* Refused at build time, and the message says why it is
  the most damaging line an author can write:

  ```console
  build failed · queries/bad.sql:1 · the query TouchNote is an UPDATE, and every sqlc query must be a SELECT
                   Writes go through the generated repositories, which sign the change and append it to the log.
                   A write issued through sqlc would move this replica's state and no peer's, with nothing to
                   detect it short of a fingerprint mismatch.
  ```

  The fence is one of three defences. The interface has no `Exec`, the read pool
  opens connections with `PRAGMA query_only=ON`, and this check runs at generate
  time.
- *An ordering with no index.* SQLite still answers it, slowly and silently.
  DESIGN.md §5.1 has dev builds running `EXPLAIN QUERY PLAN` over composed
  queries and logging the scan plus the index that would fix it; that is not
  implemented yet, so for now the only way to find a missing index is to look.
  `+allons:index` is how you add one.

---

## 9. Adding a projection

A projection is a **derived read model**. Nothing in it travels over the wire,
which means adding or changing one is a purely local migration: no protocol
bump, no peer coordination, no compatibility matrix. That asymmetry is why the
read model can be shaped freely while the write model stays a conservative wire
contract.

Two kinds, and picking the wrong one is the mistake that matters.

### `StateProjection` — a function of current state

Implement `Name`, `Version`, `Migrate`, and `Refresh`. Put it in
`projections/`; the generator discovers it by method set and registers it in
`gen/registry.go`, so a projection that exists is a projection that runs.

<!-- verify source examples/notes/projections/tag_facets.go -->
```go
func (TagFacets) Refresh(tx *sql.Tx, changed []local.EntityRef) error {
	if len(changed) == 0 {
		return rebuildFacets(tx)
	}
	ids := changedNotes(changed)
	if len(ids) == 0 {
		return nil
	}
	return adjustFacets(tx, ids)
}
```

Three cases, and the third is the one that is easy to get wrong.

A nil or empty `changed` slice means **recompute everything** — that is the
rebuild path. A changed set that names rows this projection does not care about
means **no work at all**; returning the empty set onward would ask for a full
recompute in exactly the situation that needs none. Everything else is the
incremental path.

Sharing one statement between the incremental and full paths is deliberate: a
projection whose incremental result and rebuilt result can disagree looks
correct until somebody rebuilds, and then quietly is not. Here
`qualifyingMembership` is that statement, and there is a test that the two paths
agree after deletes, undeletes, tag removals and re-adds.

**The expensive mistake this projection exists to demonstrate.** Counting notes
per tag looks like an aggregate to recompute: `changed` tells you which tags were
touched, so recount those. That is O(notes carrying an affected tag) per
transaction, and with a tag like `inbox` carrying thousands of notes it is
effectively O(table) — a catch-up applying a month's backlog then pays it once per
batch. The framework will not warn you; the projection is *correct*, just
quadratic, and the symptom is a cold join that never finishes.

So it keeps a membership table instead — one row per (tag, note) that currently
counts — and moves each count by the **membership** delta. That reads only the
changed notes' own rows, whatever the table's size. A delta from an *operation*
would not be idempotent and the reducers' merge comparison is what keeps state
sane; a delta from membership is, because membership is recomputed from current
state, so refreshing twice finds no difference and applies nothing.

`Version()` is the rebuild lever. A bug in the arithmetic ships as a version
bump rather than as a data migration, which is the point of rebuild being
first-class — and a projection that grows a table, as this one did to hold
memberships, has to bump it, because the old database has counts and no
memberships to adjust against.

### `OpProjection` — a function of the log

Implement `Apply(tx, header, payload)`. Use it when converged state cannot
express the answer: state says what a title *is*, only the log says that Bob
changed it, when, and what it was before. Activity feeds, audit trails,
per-author attribution, "what changed while I was away".

**What goes wrong**

- *Importing `gen` from `projections/`.* Refused with the fix, rather than left
  to `go build`'s cycle diagnostic:

  ```console
  build failed · projections/tag_facets.go:7 · projections/ imports notes/gen, and gen imports projections/ back
                   A projection may import gen/<model> — the typed repository for one model — but never gen
                   itself: the registry is what registers projections, so the dependency runs one way only.
  ```

- *Anything an `OpProjection` computes from arrival order will be wrong.* A
  retroactively-arriving operation from a long-offline peer lands in the
  *middle* of the feed, not at the end — its HLC is older than rows already
  shown, and that is correct, because the work genuinely happened then. Order by
  HLC. A running counter assigned at `Apply` time makes the incremental result
  and the rebuilt result disagree for any out-of-order delivery, and no test
  that never delivers out of order will catch it.
- *An op projection in the convergence fingerprint.* It must never be there.
  The fingerprint covers the write model only, precisely so that a correct
  order-dependent feed does not fail every convergence assertion for doing its
  job.
- *Adjusting a count by a delta.* Recompute from the live table instead. The
  reducer's merge is idempotent; an increment is not, so a re-applied operation
  would drift the count.
- *A projection that costs more to maintain than to compute.* That ratio is the
  whole test for whether something deserves to be a projection. An aggregate
  computed once per request is not a projection; one that costs a small UPDATE
  per changed row and a correlated subquery per request is.

---

## 10. Writing a handler

A handler returns `error`. `web.Handler` maps it to a status, so there is no
`errors.As` in the handler body.

<!-- verify source examples/notes/app/notes.go -->
```go
func (h *Handlers) CreateNote(w http.ResponseWriter, r *http.Request) error {
	ws := local.WorkspaceFrom(r.Context())

	// Bind classifies for us: a validation failure becomes a 422 carrying the
	// fragment, a malformed request stays a 400. No errors.As in the handler.
	form, err := web.Bind[NewNoteForm](r, views.NoteErrors)
	if err != nil {
		return err
	}
```

The pieces, and what each is for:

| Call | What it does |
|---|---|
| `local.WorkspaceFrom(ctx)` | the active workspace, put there by the framework's middleware |
| `web.Bind[T](r, onInvalid)` | parse + validate; a validation failure becomes 422 carrying `onInvalid`'s fragment, a malformed request stays 400 |
| `web.ParamID(r, "id")` | a real 400 for a malformed id, instead of a mysterious 404 |
| `web.Render(w, r, layout, frag)` | full page for a navigation, fragment alone for an htmx swap |
| `web.Fragment(w, r, c)` | always the fragment |
| `web.NoContent(w, r)` | 204: nothing rendered, so the change event drives the refresh |
| `web.Redirect`, `web.Retarget`, `web.OOB` | the rest of the htmx surface |

**One handler serves both a bookmarkable page and a swap target.** That is what
keeps view-source, back/forward, and a hard reload working, and it is why the
response `Vary`s on `HX-Request`.

**The echo rule.** A window that mutated must not also refresh from its own
change event: the response already rendered committed state, so refreshing
would cost a redundant round trip and a visible flicker. A rendering response
carries `X-Allons-Echo: suppress`; a 204 carries `dispatch`, because nothing was
rendered and the event is the only thing that can drive the refresh.

Templates subscribe to a model's change topic, which is `local:<table>-changed`:

<!-- verify source examples/notes/views/notes.html -->
```html
<section id="notes"
         hx-get="/notes"
         hx-trigger="local:notes-changed from:body delay:80ms"
         hx-swap="outerHTML">
```

Every `hx-` attribute is spelled out rather than inherited. htmx v4 does not
inherit by default, and relying on an ancestor across a swap boundary is how
fragments quietly stop working.

**What goes wrong**

- *Assigning to a field.* `note.Title = "x"` does not compile. The generated
  read type has unexported fields and value-receiver accessors, so the
  read/write asymmetry is structural rather than documented. Mutation has
  exactly one spelling: an `Option` inside `Create` or `Update`.
- *A validation failure rendered as a 500.* It isn't, if you pass an `onInvalid`
  component to `Bind`. The framework hands your component a
  presentation-neutral `*local.ValidationError` with stable field codes; the
  wording is yours, which is why the mapping lives in `views/` and not in the
  framework.
- *A partial that appends the new row in the wrong place.* Re-render the list
  rather than the one card when position depends on the ordering. It is one
  extra query and it is visibly correct.
- *`tx.Actor()`.* DESIGN.md §3.2 lists it; there is no `auth` package yet and no
  role vocabulary, so it is absent rather than stubbed against an invented type.
  Roles arrive at ROADMAP 0.2.0 behind vocabulary that already shipped.

---

## 11. Testing

`webtest` is a real `local.App` with your real routes. Nothing in it is a
double.

```go
c := webtest.New(t, config())

c.Partial().Post("/notes", url.Values{"title": {"x"}}).
	AssertStatus(http.StatusOK).
	AssertFragment().
	AssertContains("x")

c.Get("/notes").AssertFullPage()
```

| | |
|---|---|
| `New(t, cfg)` | a replica with a workspace named `test`, `DataDir` in `t.TempDir()`, closed on cleanup |
| `NoWorkspace()` | first launch, so `RequireWorkspace` redirects to the welcome path. Call before the first request. |
| `Partial()` `Header(k,v)` `Upload(...)` | derived clients — one test can issue a navigation and a swap against the same data |
| `Workspace()` `App()` | the real objects, for assertions the HTTP edge cannot make |
| `AssertFragment` / `AssertFullPage` | the split that breaks silently otherwise |
| `AssertEvents(topics...)` / `AssertNoEvents()` | which change events a mutation published |
| `Select("css")` | `Count` `Text` `Attr` `AssertText` `AssertAttr` `AssertCount` |

A failed assertion prints the request, the status, and the body — deliberately,
because "got 422" is useless when the 422 body says which field was invalid and
chasing it costs a re-run with a print statement.

**What goes wrong**

- *`AsRole`.* DESIGN.md §13.5 lists it. It is absent for the same reason
  `tx.Actor` is: a test helper's signature is a promise, and one invented here
  would have to break when the real one lands at 0.2.0.
- *Testing convergence.* You cannot yet, from `webtest`. Replication tests are
  `localtest` against the simulated transport; two *real* replicas need ROADMAP
  0.1-b.
- *Asserting on generated SQL text.* Don't. A set predicate is a correlated
  subquery against the element table, and that is the one query shape whose
  failure is invisible to a text assertion — it only appears when the statement
  runs. Assert against a real database, as `examples/notes/notes_test.go` does.

---

## 12. Reading status

Five states, kept deliberately distinct:

```json
{
  "network": "offline",
  "local": { "committed": true, "pending_ops": 0 },
  "replication": "isolated",
  "storage": "healthy",
  "workspace": "active",
  "partial_current": 1,
  "partial_total": 1
}
```

That is `GET /_allons/status`, which the framework serves unconditionally.
`App.Status()` is the same thing in Go, and `diag.Status.Summary()` renders the
plain-language line without emoji, so one string works in the UI, in a log, and
in a diagnostics bundle.

**Never collapse these into a single green dot.** "Saved on this device" is your
data is safe. "Fully synchronized" is a claim about *known* peer heads and means
everyone has it. Conflating them is how local-first apps lose user trust, and
the UI copy should say the second one out loud:

> Saved on this device · 2 of 3 devices up to date

At this milestone `network` is `offline` and `replication` is `isolated` **by
construction rather than by measurement**, because there is no sync engine. Do
not read those two as measurements yet. `local` is the state that carries a real
claim here, and it is the one that matters: *saved on this device* is true with
no peers at all.

The framework change topics your UI can subscribe to unconditionally, whatever
your schema contains:

<!-- verify source local/topics.go -->
```go
var FrameworkTopics = []string{
	TopicSyncStatus,
	TopicPeerChanged,
	TopicWorkspaceChanged,
	TopicConflict,
	TopicBlobProgress,
	TopicUpgradeRequired,
}
```

### The inspector, from the terminal

Two verbs read the developer inspector (`DESIGN.md` §14.5) without a browser, so
the same answers are available over SSH and in CI:

- `allons inspect` — the five states above, plus heads, peers, pending effects
  and conflicts for each open workspace. `allons inspect ops` lists the log and
  `allons inspect quarantine` lists what is stored but unapplied.
- `allons explain` takes a request id or an operation id and prints that
  request's whole chain: the workspace, the authorization decision, the
  operation it committed, the change event that was delivered, the effects it
  queued, and the response's echo verdict.

```console
$ allons explain req_caa6086f98dd9f9f
POST /inc → 200 in 1.7ms · req_caa6086f98dd9f9f
  ├ workspace   59b65d47…
  ├ authorized  single implicit editor role at v0.1.0 — roles and capability
                certificates arrive at v0.2.0
  ├ committed   op 17198fe4 kind=test.inc seq=1 hlc=18:34:34.797+0 applied
  ├ notified    local:test-changed entities=[019fb071…] fields=[pos]
  ├ effects     none queued
  └ echo        suppress — this response rendered committed state, so the
                bridge held its own event (§11.3)
```

Every rung prints even when there is nothing behind it, because a partial chain
is exactly what you have when something broke: a 200 with no operation under it
is the failure this is most often reached for, and a silently shorter chain
would hide it.

`allons inspect --open` opens the same panels in a browser.

Both verbs address a **running** replica, because the inspector is mounted on
the application's own HTTP handler and only in a dev build — a release binary
answers that route with one sentence naming the fix, and both verbs relay it.
Nothing answers while the process is stopped, and that is what they say:

<!-- verify run 1 match -- inspect -->
```console
$ allons inspect
error: replica alice is not running — no inspector address is recorded at .allons/dev/alice/inspector.url
  Start it with `allons dev` and run this again, or name a running replica's address with
  `--url`. The inspector is served by the application itself at /_allons/dev, so nothing
  answers while the process is stopped.
```

A running dev replica **is** found by name, with no flags inside a project. A dev
build binds a loopback port during `App.Start` and writes the address to
`<data-dir>/inspector.url`; `App.Close` removes it. So the message above means
what it says — nothing is running here — and its sibling, *"recorded its
inspector at … but nothing is listening there"*, means the process that wrote the
file died rather than quit. The targeting flags choose which replica's directory
is read, spelled as they are everywhere else: `--replica`, `--workspace`,
`--data-dir`, `--session`, `--app`. `--url` still exists for a replica this
machine has no data directory for — one behind an SSH tunnel, or one in CI.

A **release build binds nothing and writes nothing.** The listener is compiled
out with the inspector (`local/devserve` is imported only under `-tags
dev`/`allons_dev`), so a shipped application never opens a port for a local
process to find. That asymmetry is deliberate: on your machine the port grants
strictly less than the data directory it sits in — identifiers, counts and
reasons, not payloads — and on a user's machine it would be a socket nobody asked
for in front of an application's own write routes.

---

## 13. Pairing a second device

A second device joins by **pairing offer**: one pasteable string carrying the
workspace to replicate, a transport ticket saying where to reach a device that
already holds it, and an expiry. `local/pairing` mints and parses them, and
`(*sync.Engine).AddPeer` is the one call that redeems one.

```go
// On the device that already has the workspace.
ticket, err := ws.Ticket(ctx)                       // where this device is reachable
offer, err := pairing.Mint(oplog.WorkspaceID(ws.ID()), ticket, pairing.Options{
	Name:     "Notes",                              // shown to the joining device
	Lifetime: pairing.DefaultLifetime,              // 24h; a week is the ceiling
})
show(offer.Encode())                                // allons-pair:v1:…

// On the joining device.
offer, err := pairing.Parse(pasted)
err = pairing.Redeem(ctx, ws.Sync(), offer, oplog.WorkspaceID(ws.ID()), time.Now())
```

`ws.Sync()` is the engine `App.Start` already started for you, and it is never
nil: in a build without the native transport it converges with nobody and
`AddPeer` fails with an error naming the build tag, rather than panicking. Asking
for a ticket binds the endpoint if nothing has yet, which is why `Config.Sync`'s
`Autostart` can be off on a device that should not be reachable until someone asks.

Read this part before you use it, because the version you are holding protects
less than the version that is designed:

**An offer is a bearer token, and it cannot be revoked at v0.1.0.** Anyone
holding the string joins, and once a device has joined there is no way to remove
it. Membership is a set of replicated `auth.*` operations (§9.2 of `DESIGN.md`)
and every one of their reducers arrives at 0.2.0 — so joining emits no operation,
leaves no membership record, and `auth.revoke` would be quarantined by every
build in the field. A local refusal to connect would be worse than nothing: the
device keeps its complete copy and reaches the workspace through any third peer.
The only remedy at this release is to stop using that workspace.

**There are no roles.** Every device that pairs is an editor and may write
anything except framework vocabulary, which `Tx.Emit` refuses outright. That is
the whole of "single implicit editor role".

**The workspace id is access-bearing.** The handshake proves that a peer holds
the replica key it claims and that it names *this* workspace; the membership
check is the part that arrives at 0.2.0. So knowing a workspace id and reaching a
device that holds it is currently enough to replicate it.

**The expiry stops a stale link being followed, and nothing more.** It is checked
when an offer is redeemed, by this build, as a convention. The endpoint the
ticket names is the device's persistent one, so anyone who kept the string can
extract the address and dial anyway. Single-use is not enforceable without an
online authority (§9.5), so an offer works as many times as it is pasted, until
it expires.

Before you act on a string somebody sent you, run it through `allons pair`, which
reads it, judges it, and — with `--dial` — checks whether that device still
answers:

<!-- verify run 1 -- pair allons-pair:v1:ae72cau4iqaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaabiz2abavnotubzmbjdxutbspxgaaaaaz6hhic2aaabkon52gk4yah5xg6zdfmfywcy3emvtgo2djnjvwy3lon5yhc4ttor2xm53ypf5demzugu3doylcmnsgkzthnbuwu23mnvxg64drojzxi5lwo54hs6q63a2c4zscxaza -->
```console
$ allons pair allons-pair:v1:ae72cau4iqaaaaaa…
pair · offer um5aaqi · workspace 3fa1029c · "Notes" · EXPIRED
  expires      expired 42h13m5s ago, at 2026-07-01T09:00:00Z — this offer
               will not be redeemed by this build
  fingerprint  l2zbkaxk
  endpoint     e4a1b7c2 · relay https://euw1-1.relay.iroh.network. · 2 direct addresses
  grants       full read and write on this workspace — every operation, past
               and future. There are no roles at v0.1.0, so a joining device
               is an editor by construction (ROADMAP 0.1-e).
  records      nothing. Joining emits no operation, because the auth.enroll
               and auth.grant reducers arrive at v0.2.0, so there is no
               membership record and no way to revoke a device that redeemed
               this (DESIGN.md §9.2, §9.5).
  this device  does not hold this workspace yet, so redeeming would start it
               from an empty log
advice · a pairing offer is a bearer token: anyone holding this string joins the workspace
  Treat it like a password. It cannot be revoked at v0.1.0, and a device that
  redeems it keeps full access even after the offer expires.
```

An expired offer, an unreadable one, and one whose device does not answer are all
exit 1 — the command ran and the answer is no. The `endpoint` row needs a build
with networking, because only the transport that minted a ticket parses it; a
build without the native transport says so instead of guessing. The §17.1
targeting flags select which replica the `this device` row compares against.

`allons pair` **cannot mint or redeem**, and that is structural rather than
missing plumbing: one generic `allons` binary has never seen your generated
`local.Schema`, so it cannot open a workspace or own a sync engine for one — the
same reason `allons inspect` is an HTTP client of your running application. Both
halves of pairing belong in the application, which is also where `DESIGN.md` §4.5
puts them.

---

## 14. Exit codes and `--json`

| | Meaning | Typical cause |
|---|---|---|
| 0 | success | |
| 1 | the checked condition failed — the command ran, the answer is no | stale generation, a failing test, a forbidden change |
| 2 | usage error, or a command this milestone does not implement | a typo; `allons compact` |
| 3 | the project is broken | unreadable `schema/`, corrupt `lock.json`, a migration hand-edited into nonsense |

A CI job that retries on the wrong one of 1 and 3 wastes a machine-hour
discovering it. 1 means *fix your change*; 3 means *fix your project*.

Every command takes `--json` and emits newline-delimited events with stable
keys, which is what makes the CLI usable from an editor:

```console
$ allons check --json
{"event":"check","exit":0,"ok":true,"steps":[{"name":"generate","ok":true,"detail":"up to date"},{"name":"vet","ok":true,"detail":"clean"},{"name":"test","ok":true,"detail":"clean"}]}
```

`--verbose` adds per-file generation and process detail. Neither belongs on the
default stream: `allons dev` is quiet when things work and specific when they do
not.

**Destructive commands name their target and back it up first**, then require a
confirmation unless `--yes` is passed. A non-interactive stream is never
silently treated as consent — a CI job that means it passes the flag.

---

## 15. What you will hit

Ordered by how likely it is to cost you an afternoon. Milestones are from
`ROADMAP.md`; the correctness items live in `docs/deferred.md`, which names
every knowingly-incomplete thing and the milestone that must resolve it.

**A cold join recomputes the read model once per batch.** Sync is wired: `App.Start`
binds the endpoint and starts an engine per workspace, `ws.Sync()` is §3.6's
surface, and two applications converge through it. What is not fixed is the cost of
catching up — a state projection with no changed-set recomputes in full for every
64-operation transaction a peer sends, which is quadratic in the table it reads.
It is the first entry in `docs/deferred.md` assigned to 0.1.0 for that reason, and
it is the thing to know before pointing a new device at a large workspace.

**Two devices are unverified.** Gate B's check 1 — an in-process loopback dial —
passes. Checks 2 and 3, two machines on a LAN and two across NATs, have not been
run at all, because they need hardware this repository does not have. Everything
green about pairing is green on one machine. See `docs/gate-b.md` §5.

**No window in this checkout without one environment variable.** Wails 2.13
does not link `UTType` against the current macOS SDK, under any build tag.
`CGO_LDFLAGS="-framework UniformTypeIdentifiers"` fixes it and is verified.

**The framework is not a published module.** `go install …@latest` fails; a
`replace` directive pointing at your checkout is required. Publishing is part of
`allons release`, at v1.0.0.

**The log grows forever.** Compaction is 0.5.0 and is explicitly out of scope
for 0.1.0. Nothing deletes anything before then, which is also the only reason
several items in `docs/deferred.md` are deferrals rather than defects.

**Remote apply recomputes state projections in full, and it is quadratic.** A
local commit tells its projections which entities changed; an operation
arriving from a peer does not, so `Refresh` reads a nil changed-set as
*recompute everything* — once per batch, over a growing table. Measured at Gate
A: 51 µs/op at a 10,000-op backlog, ~178 µs/op at 40,000. Extrapolated to a
million operations that is roughly ninety minutes against a ten-minute budget.
Must be fixed by 0.1-d. See `docs/gate-a.md` §4.4.

**ACK means "committed", not "on the platter".** SQLite runs with
`synchronous=NORMAL`, under which a WAL commit survives a process crash but is
not durable against power loss until the next checkpoint. Harmless while nothing
deletes anything; it must be resolved by 0.5.0, because compaction's floor
depends on it.

**`effects/` is watched but not wired.** `allons dev` reloads on changes there
and the generator produces nothing from it: `Schema.Effects` is never
populated, so an effect has to be installed by hand. The `gen` import-cycle
check that `projections/` gets is also missing for `effects/`, so you get
`go build`'s cycle diagnostic instead of the one that names the fix.

**`lock.json`'s digests are recorded and never verified.** A hand-edited sealed
migration is accepted silently.

**No `custom` field kind, no attachment bytes, no roles.** Each refuses with the
milestone that brings it rather than half-working.

**`allons version` lags the repository's tags,** because it is a constant in
`cmd/allons` rather than something derived from the build. The compatibility
ladder in `ROADMAP.md` is the authority, and it promises nothing before v0.1.0.
