# Allons

A local-first desktop application framework for Go. You write structs,
handlers, templates, and tests; the framework owns the desktop shell, the
database, the operation log, the crypto, and the network.

`DESIGN.md` is the specification and is locked. `ROADMAP.md` is the order of
work. This file says only what exists **today**.

## Status: v0.0.1 — foundations

No networking of any kind. No operation log, no CRDTs, no replication. What
works is the substrate everything else is built on:

| Package | What it does |
|---|---|
| `local` | `App`/`Workspace` lifecycle, the `Commit` transaction contract, HLC clock, HTTP handler assembly, workspace resolution, the event bridge |
| `local/store` | SQLite with the design's pragmas, a single-writer pool and a query-only read pool, framework DDL, additive-only migrations |
| `local/web` | `Render`/`Fragment`/`Redirect`, the error-to-status mapping, `Form[T]`/`Bind[T]`/`File` |
| `local/events` | The coalescing change bus |
| `local/diag` | The five status states, kept distinct |
| `internal/codegen` | Schema parsing, DDL emission, the draft-migration workflow, typed repositories |
| `cmd/allons` | `new`, `dev`, `generate`, `schema seal`, `check` |
| `wailsapp` | `Run` — the whole desktop lifecycle in one call |

## Requirements

Go 1.25+ and a C linker (Xcode Command Line Tools on macOS). SQLite is pure Go
via `modernc.org/sqlite`; the only C in the build arrives with the Wails
WebView, and iroh-ffi joins it at v0.1.0.

## Development

```
go test ./... -race
go vet ./...
```

## Layout

```
local/            the framework
  store/          SQLite, migrations, integrity
  web/            rendering and form binding
  events/         the change bus
  diag/           status and reason codes
internal/codegen/ the schema-to-Go generator
cmd/allons/       the CLI
wailsapp/         the desktop adapter
examples/notes/   the compile-checked vertical slice (DESIGN.md §4.5)
```
