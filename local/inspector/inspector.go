// Package inspector is the developer inspector of DESIGN.md §14.5: six panels
// mounted at /_allons/dev that answer the questions that come up while building
// on a replicated framework.
//
// Diagnostics for users can wait. Diagnostics for developers cannot, because the
// framework becomes hard to reason about the moment replication exists. Each
// panel here exists to answer one question that only appears when something has
// already gone wrong:
//
//   - Last command — I clicked save. Did it commit, what operation did it
//     produce, and what did the response tell the browser to do?
//   - Reduce / project — which reducers and projections are live, and is any
//     projection out of step with the log? A projection lagging the log is
//     invisible to every query that reads it and to every test that reads
//     through it.
//   - Queues — a change event that never reached the UI, or an effect that
//     never fired: outbox row, attempt count, next attempt, last error.
//   - Peers — not "backoff" but "backoff 12s after handshake rejected:
//     schema_hash_mismatch", plus the durable head/ack ledger, which is what
//     answers "which peer is behind, and by how many operations".
//   - Quarantine — stored-but-unapplied operations grouped by (kind,
//     schema_ver) with the reason, so the fix is legible: upgrade this build,
//     or drain what it already understands.
//   - Correlation — one request's whole chain, which is the panel that turns a
//     vague report into a five-minute fix.
//
// # It reads, and it cannot do anything else
//
// Every number on every panel comes from a SELECT against the query-only handle
// (DESIGN.md §3.2a). The Query interface below has no Exec for the same reason
// local.ReadDB has none: a write outside the operation log makes this replica
// diverge silently, and an inspector — a thing you reach for when you already
// distrust your state — is the last place that should be able to. There is one
// reducer (DESIGN rule 2) and the inspector is not a second path into state.
//
// # Why Source is an interface declared here
//
// This package imports local/diag and local/oplog and deliberately not local:
// local owns /_allons/ (DESIGN.md §11.1) and therefore mounts the inspector, so
// an import in the other direction would cycle. That cycle has already bitten
// this project once, with local/web. The pattern is the one DESIGN.md §2 uses
// for sync → transport: the consumer declares the narrow interface it needs and
// the owner satisfies it.
//
// The mount lives in package local behind the `dev`/`allons_dev` build tag, so a
// release binary contains no reference to this package and the linker drops it
// entirely (§14.5). This package itself carries no tag: it compiles and is tested on
// every build, because a diagnostic surface that only compiles under a tag
// nobody exercises is a diagnostic surface that is broken when you need it.
package inspector

import (
	"context"
	"database/sql"
	"time"

	"github.com/FelineStateMachine/allons/local/diag"
)

// Query is the read handle every panel reads through. It is structurally
// identical to local.ReadDB, declared here rather than imported for the reason
// in the package comment — and, like local.ReadDB, it has no Exec (DESIGN.md
// §3.2a). The connections behind it also run PRAGMA query_only=ON, so even a
// hand-written SELECT that turned out to be a write would fail at the driver.
type Query interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

// Source is the running application, as the inspector needs to see it.
//
// The split between Source and Snapshot is deliberate: a Source hands over
// identity, the registries, and a read handle, and this package does all the
// querying and all the derivation. That keeps the adapter in package local
// mechanical — it cannot get an answer subtly wrong, because it computes no
// answers — and it keeps every panel's logic testable against a real workspace.
type Source interface {
	// Process describes the whole application: identity, the five states of
	// §14.1, the frozen vocabulary, and the schema this build speaks.
	Process(ctx context.Context) (Process, error)

	// Workspaces lists every open workspace with the handles and registries
	// needed to inspect it. A workspace that will not open is absent, which is
	// itself worth reporting — see Snapshot.Notes.
	Workspaces(ctx context.Context) ([]Workspace, error)

	// Recorded returns the in-memory half: what the HTTP layer and the change
	// bus observed. It is bounded and not persisted, because persisting it would
	// mean the inspector writes (§3.2a) and because the log is the truth a chain
	// is only a lens on.
	Recorded() Recorded
}

// Recorded is what only a running process can know: which requests arrived,
// which change events were delivered, and what the bus had to drop.
type Recorded struct {
	// Chains are request chains, newest first.
	Chains []Chain
	// Notices are delivered change events, newest first.
	Notices []Notice
	// Dropped counts bus deliveries abandoned because a subscriber's buffer was
	// full. It is a freshness symptom, not data loss: the durable state is in
	// SQLite and the next event re-triggers the refresh.
	Dropped uint64
	// Reads counts requests deliberately not recorded because they emit no
	// operation, so a panel can say what it is not showing.
	Reads uint64
}

// Process is the application-wide half of the inspector: what this build is,
// what it speaks, and the five states DESIGN.md §14.1 insists stay distinct.
type Process struct {
	// AppID is the reverse-DNS identifier that names the data directory and
	// derives the sync ALPN.
	AppID string
	// DataDir is the resolved storage location, which is what every error
	// message about the database should name.
	DataDir string
	// ALPN is the negotiated application protocol name. Apps never share one.
	ALPN string
	// Build is the module version and Go toolchain, when the binary carries
	// build info.
	Build string

	// Status is the five states. The inspector renders them as five things:
	// "locally committed" and "fully synchronized according to known peer
	// heads" are different promises and collapsing them is how a local-first
	// application loses user trust (§14.1).
	Status diag.Status

	// ActiveWorkspace is the id of the workspace the window is displaying, or
	// empty on a first launch that created none.
	ActiveWorkspace string

	// SchemaVersion and SchemaMinReadable are this build's app_schema_version
	// and app_schema_min_readable, which decide what a peer's operations do
	// here: full sync, receive-and-quarantine, or refusal (§10.2).
	SchemaVersion     uint32
	SchemaMinReadable uint32
	// SchemaHash is the generated-schema hash. Two builds at equal version with
	// different hashes never sync — it means a hand-edited generated build
	// (§10.2) — so it belongs on the panel that explains a refusal.
	SchemaHash string

	// VocabularyFrozenAt names the release that fixed the wire vocabulary.
	VocabularyFrozenAt string
	// Vocabulary is every framework kind with whether this build reduces it and
	// the milestone that brings the mechanism. This is what makes "this build
	// does not implement data.purge yet" a visible fact rather than something
	// inferred from a quarantine count.
	Vocabulary []Kind
	// KnownKinds is every kind this build can name: framework vocabulary plus
	// each model's three verbs. The quarantine panel diffs against it to say
	// "unknown to this build" rather than merely "unknown".
	KnownKinds []string
}

// Kind is one frozen wire kind and its status in this build.
type Kind struct {
	// Kind is the wire string. It is never reused with changed payload
	// semantics; a semantics change takes a new suffix (§10.2).
	Kind string
	// Implemented reports whether a reducer for it exists here. An
	// unimplemented kind is still advertised, verified, stored, and forwarded —
	// it quarantines rather than reducing.
	Implemented bool
	// Milestone names where the mechanism arrives. Documentation, never a wire
	// value.
	Milestone string
}

// Workspace is one workspace as the Source hands it over: identity, the
// registries this build was linked with, and a query-only handle.
type Workspace struct {
	// ID is the workspace identifier in hex; Name is its label.
	ID   string
	Name string
	// Active reports whether this is the workspace the window is displaying.
	Active bool
	// Replica is this device's operation-signing identity in this workspace, in
	// hex. Every panel that distinguishes "our operations" from "theirs" keys on
	// it, and the peer ledger would be unreadable without it.
	Replica string

	// Status is this workspace's slice of the diagnostic model.
	Status diag.WorkspaceStatus

	// Read is the query-only handle. Nil is tolerated and reported rather than
	// panicked on: a workspace whose database failed to open is exactly when
	// the inspector is wanted.
	Read Query

	// SchemaVersion is the app_schema_version operations authored here carry.
	SchemaVersion uint32

	// Reducers, Projections, and Effects are the registries this build was
	// linked with, which is what lets a panel say whether a stored operation is
	// unknown or merely unreduced, and whether a dead letter has an owner.
	Reducers    []Reducer
	Projections []Projection
	Effects     []Effect
}

// Reducer is one registered reducer's declared compatibility window. Reducers
// are registered as (kind, schema_version_introduced, min_readable), and an
// operation above what the reducer declares readable quarantines rather than
// being guessed at (§10.2).
type Reducer struct {
	Kind        string
	Introduced  uint32
	MinReadable uint32
}

// Projection is one registered projection: its name, the version its tables
// should have been built by, and whether it derives from state, from
// operations, or both.
type Projection struct {
	Name string
	// Version is what this build declares. A bump drops the tables and
	// replays, which is what lets a projection bug ship as a version bump
	// rather than a data migration (§7.5).
	Version int
	// State and Op report which interfaces it implements. An op-derived
	// projection is order-dependent by design and carries the rebuild horizon
	// caveat; a state-derived one does not.
	State bool
	Op    bool
}

// Flavour names the projection's kind for display: the distinction decides
// whether a lagging cursor is meaningful (op-derived) or whether the rebuild
// horizon applies (op-derived), so it is never elided.
func (p Projection) Flavour() string {
	switch {
	case p.State && p.Op:
		return "state+op"
	case p.Op:
		return "op"
	case p.State:
		return "state"
	default:
		// NewProjections refuses a registry entry that is neither, so this is
		// only reachable through a hand-built Source.
		return "none"
	}
}

// Effect is one registered effect. Scope and UserVisible are here because both
// change what a dead letter means: an exhausted OnLocalCommit effect is
// consequential and silent — the invite email never sent, and the user believes
// it did — while an exhausted OnAnyApply effect is usually background noise the
// next apply queues again (§7.6).
type Effect struct {
	Name        string
	Scope       string
	UserVisible bool
}

// Options configures a handler. The zero value is usable.
type Options struct {
	// Now is the clock, injectable so that "5 minutes ago" in a test is a fact
	// rather than a race.
	Now func() time.Time

	// Recent caps how many operations each per-workspace panel lists. Panels
	// are bounded because a 1M-operation log must not turn the inspector into
	// the slowest page in the application. Non-positive means DefaultRecent.
	Recent int
}

// DefaultRecent is the default row cap for the log and outbox listings. It is
// small on purpose: the panels answer "what just happened", and the whole log
// is what `allons inspect` and the diagnostics bundle are for.
const DefaultRecent = 25

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

func (o Options) recent() int {
	if o.Recent <= 0 {
		return DefaultRecent
	}
	return o.Recent
}
