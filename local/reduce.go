package local

import (
	"fmt"
	"sort"
	"strings"
)

// One reducer. Local writes and remote writes take the *same* path into
// materialized state — there is no "apply my own change" shortcut, because
// that is where divergence lives (DESIGN.md rule 2, §7.4).
//
// A repository method does not write rows. It emits an operation, and the
// operation is reduced. The row the caller reads back afterwards is the
// reduced state, not something written alongside it. That is why a Commit that
// returns has state a remote peer applying the same operation would also
// arrive at.

// Reducer applies one operation kind to materialized state. The generator
// emits one per kind as readable, steppable Go — not table-driven
// interpretation — so that when a merge semantic is wrong you can see exactly
// what SQL runs (DESIGN.md §5.3).
//
// Implementations must be deterministic: no wall clock, no randomness, no map
// iteration whose order reaches the output, no floating-point comparison. The
// permutation-convergence property test exists to catch violations, and the
// determinism lint keys on any type satisfying this interface rather than on a
// filename.
type Reducer interface {
	// Kind is the operation kind this reduces, e.g. "notes.update".
	Kind() string

	// SchemaVersion is the app_schema_version that introduced this kind.
	SchemaVersion() uint32

	// MinReadable is the oldest app_schema_version whose payloads for this
	// kind this build can still interpret. An operation above what the
	// reducer declares readable is quarantined rather than guessed at
	// (DESIGN.md §10.2).
	MinReadable() uint32

	// Apply reduces the payload into materialized state inside tx, and reports
	// the rows it wrote. It is called for local and remote operations alike,
	// and it may be called again for an operation already applied — the merge
	// comparison makes a re-apply a no-op rather than a duplicate effect.
	//
	// The report is not optional and it is not advisory: it is the only thing
	// that tells a state-derived projection what to refresh. See Touched for
	// why it is a return value.
	Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error)
}

// Touched is a reducer's report of which materialized rows its Apply wrote.
//
// It exists because a state-derived projection can only refresh incrementally
// if something says what changed, and on the remote path nothing else can. A
// generated repository calls tx.Notify for a write the local user made; there
// is no repository call behind a peer's operation. Until reducers reported,
// StateProjection.Refresh was handed an empty set on every remote apply and its
// contract reads that as *recompute everything* — once per transaction, over a
// growing table. That is what made catch-up quadratic: 469 µs/op at a 40,000
// operation backlog, extrapolating to about 90 minutes against DESIGN.md §18
// phase 4's ten-minute budget (docs/gate-a.md §4.4, §7.1).
//
// It is a return value rather than a method on Tx for one reason. A reducer
// that forgot to call a method would leave a projection quietly stale, and
// quietly stale derived data is found by a user rather than by a test. A return
// value cannot be forgotten — omitting it does not compile — and its zero value
// is the conservative answer rather than the dangerous one: it means "I did not
// enumerate what I wrote", which costs a full recompute and is never wrong.
type Touched struct {
	rows []EntityRef

	// known distinguishes "I wrote nothing" from "I did not enumerate". Both
	// are legitimate and they mean opposite things to a projection, so the
	// difference cannot live in the length of a slice.
	known bool
}

// TouchedRows reports exactly the rows the reducer wrote. Called with no
// arguments it reports that the operation wrote none — a different statement
// from not knowing, and the right one for a merge whose clock comparison lost.
//
// Used by generated code.
func TouchedRows(rows ...EntityRef) Touched {
	return Touched{rows: rows, known: true}
}

// TouchedEverything is the report of a reducer that cannot enumerate what it
// wrote. `data.purge` sweeping rows across every model is the case the frozen
// vocabulary already names, and its reducer arrives at 0.5.0.
//
// It is also the zero value, so a reducer that reports carelessly costs a full
// recompute rather than a stale projection.
//
// Used by generated code.
func TouchedEverything() Touched { return Touched{} }

// OpHeader is the envelope without its payload: what a reducer, an
// authorization policy, and a projection need.
//
// It is a distinct type from oplog.Envelope so that generated code, which
// lives in the application's own module, depends on one small struct rather
// than on the wire format. When the envelope grows a field, a reducer that
// does not need it does not change.
type OpHeader struct {
	OpID        OpID
	WorkspaceID WorkspaceID
	ReplicaID   ReplicaID
	Seq         uint64
	HLC         HLC
	SchemaVer   uint32
	EpochID     [32]byte
	Kind        string
}

// Model returns the part of Kind before the dot, which is the model a domain
// operation belongs to.
func (h OpHeader) Model() string {
	if i := strings.IndexByte(h.Kind, '.'); i > 0 {
		return h.Kind[:i]
	}
	return ""
}

// Framework reports whether this is a framework operation rather than a domain
// one. Authorization treats the two differently: editors may emit any kind not
// prefixed `auth.` (DESIGN.md §3.3).
func (h OpHeader) Framework() bool {
	m := h.Model()
	return m == "auth" || m == "epoch" || m == "data" || m == "policy"
}

// ── the registry ────────────────────────────────────────────────────────────

// Reducers is the generated registry, keyed by kind. gen/registry.go builds it
// once at startup; nothing mutates it afterwards.
type Reducers map[string]Reducer

// NewReducers builds a registry, rejecting a duplicate kind. Two reducers for
// one kind is not a conflict to resolve at runtime — it means two models
// claimed the same wire vocabulary, and DESIGN.md §10.2's rule that a kind is
// never reused with changed semantics starts with a kind having one owner.
func NewReducers(rs ...Reducer) (Reducers, error) {
	out := make(Reducers, len(rs))
	for _, r := range rs {
		k := r.Kind()
		if k == "" {
			return nil, fmt.Errorf("local: reducer %T declares an empty kind", r)
		}
		if prev, dup := out[k]; dup {
			return nil, fmt.Errorf(
				"local: two reducers claim the kind %q (%T and %T) — "+
					"a kind has exactly one owner, or peers cannot agree on what it means",
				k, prev, r)
		}
		out[k] = r
	}
	return out, nil
}

// MustReducers is NewReducers for generated code, where a duplicate is a
// generator bug rather than a runtime condition.
//
// Used by generated code.
func MustReducers(rs ...Reducer) Reducers {
	out, err := NewReducers(rs...)
	if err != nil {
		panic(err)
	}
	return out
}

// Kinds returns every registered kind, sorted, which is what HELLO advertises
// and what the inspector's quarantine panel groups by.
func (r Reducers) Kinds() []string {
	out := make([]string, 0, len(r))
	for k := range r {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ── the apply outcome ───────────────────────────────────────────────────────

// ApplyResult says what happened to one operation, so that the caller can
// advance heads, count a rejection by reason, or record a quarantine without
// re-deriving any of it (DESIGN.md §7.4).
type ApplyResult int

const (
	// Applied means the reducer ran and materialized state moved.
	Applied ApplyResult = iota

	// AlreadyApplied means the operation's content hash was already in the
	// log. Duplicate delivery is free, and this is the cheap path that makes
	// it so — it costs one primary-key lookup and no decode.
	AlreadyApplied

	// Quarantined means the operation was verified and stored but not
	// reduced: an unknown kind, or a schema version above what our reducer
	// declares readable. It is retained and forwardable, which is what turns
	// an out-of-date peer from a liability into a relay (DESIGN.md §10.2).
	Quarantined

	// Rejected means the operation was refused and not stored.
	Rejected
)

func (r ApplyResult) String() string {
	switch r {
	case Applied:
		return "applied"
	case AlreadyApplied:
		return "already_applied"
	case Quarantined:
		return "quarantined"
	case Rejected:
		return "rejected"
	default:
		return fmt.Sprintf("ApplyResult(%d)", int(r))
	}
}

// RejectReason is the machine-readable cause of a rejection or quarantine.
// Every rejection path has a distinct one so that support can grep a single
// field (DESIGN.md §14.2).
type RejectReason string

const (
	ReasonBadSignature      RejectReason = "bad_signature"
	ReasonBelowFloor        RejectReason = "below_floor"
	ReasonUnauthorized      RejectReason = "unauthorized"
	ReasonUnknownKind       RejectReason = "unknown_kind"
	ReasonSchemaTooNew      RejectReason = "schema_too_new"
	ReasonMalformedPayload  RejectReason = "malformed_payload"
	ReasonClockDrift        RejectReason = "clock_drift"
	ReasonPayloadTooLarge   RejectReason = "payload_too_large"
	ReasonWorkspaceMismatch RejectReason = "workspace_mismatch"
)

// RejectError carries the reason alongside the failure, so a caller maps one
// value rather than matching on prose.
type RejectError struct {
	Reason RejectReason
	Detail string
}

func (e *RejectError) Error() string {
	if e.Detail == "" {
		return "local: rejected: " + string(e.Reason)
	}
	return "local: rejected: " + string(e.Reason) + ": " + e.Detail
}

// Reject builds a RejectError.
func Reject(reason RejectReason, detail string) error {
	return &RejectError{Reason: reason, Detail: detail}
}
