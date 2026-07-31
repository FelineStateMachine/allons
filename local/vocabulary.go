package local

import (
	"fmt"
	"sort"
	"strings"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// The wire vocabulary, frozen at v0.1.0.
//
// This file is the one place in the framework where "we can change it later" is
// false. A peer that does not recognise an operation kind quarantines it
// (DESIGN.md §10.2): it verifies the signature, stores the operation, forwards
// it, and does not reduce it. That is what makes a mixed-version mesh
// survivable — but it cuts the other way too. A kind introduced *after* real
// data exists is an unknown kind to every build already in the field, so an
// operation of that kind is silently honoured by nobody.
//
// DESIGN.md §12.7 spells out the consequence for the case that motivated this
// file: a `data.purge` added at phase 7 would be quarantined by every earlier
// replica, so a purge issued into a mixed-version mesh would erase nothing while
// appearing to succeed. Defining the kind now means every replica records the
// intent from its first release and honours it as soon as its build can.
//
// So: every kind this project will ever emit is named here, at 0.1.0, and most
// of them have no implementation. That asymmetry is deliberate and is the whole
// point of the milestone. `Implemented` says which are live; adding a kind after
// this file ships is a breaking change to the 0.x line rather than a feature.
//
// The rule that governs edits: **a kind's string is never reused with changed
// payload semantics.** Add `notes.update.v2` instead. The generator enforces it
// against migrations/lock.json, and `allons protocol-check` reports it.

// Kind names ─────────────────────────────────────────────────────────────────
//
// Domain kinds are generated per model as `<table>.create`, `<table>.update`,
// and `<table>.delete`, so they are not enumerable here — they belong to the
// application's schema. Everything below is framework vocabulary, and the
// framework owns these namespaces exclusively: a model may not be called
// `auth`, `epoch`, `data`, or `policy`.
const (
	// ── auth.* — membership and capability (DESIGN.md §9.2) ──────────────
	//
	// Authorization for any operation is evaluated against the membership view
	// as of that operation's HLC, which is what makes a forwarded operation
	// verifiable long after its author disconnects: the receiver needs the
	// operation and the replicated membership history, never a live
	// conversation.

	// KindAuthGrant confers a role on a replica until an optional expiry.
	KindAuthGrant = "auth.grant"

	// KindAuthRevoke withdraws a replica's authority from an effective HLC,
	// which may be in the past — the stolen-device case (§9.4). Applying one
	// triggers a re-evaluation pass over already-applied operations.
	KindAuthRevoke = "auth.revoke"

	// KindAuthRetire marks a replica as no longer participating, so that
	// compaction is not blocked forever by a device that will not return
	// (§12.2). Deliberate, replicated, and confirmed — never automatic.
	KindAuthRetire = "auth.retire"

	// KindAuthRotate replaces a replica's signing key, carrying proof of
	// possession of the old one. Rotation must not break the verifiability of
	// operations the old key already signed.
	KindAuthRotate = "auth.rotate"

	// KindAuthTransferOwner moves ownership, carrying the current owner's
	// signature. Two concurrent transfers fork the chain; §9.6 contains the
	// fork rather than preventing it, because it cannot be prevented.
	KindAuthTransferOwner = "auth.transfer_owner"

	// KindAuthEnroll is a device joining by redeeming an invitation. It is
	// signed by the *invite* key rather than by an admin, which is what lets a
	// join succeed with no admin online (§9.5).
	KindAuthEnroll = "auth.enroll"

	// KindAuthForkResolved clears a governance freeze, signed by whichever
	// claimant the deterministic rule selected. A human acknowledges; the
	// system's job is only to stop the fork compounding (§9.6).
	KindAuthForkResolved = "auth.fork_resolved"

	// ── epoch.* — compaction (DESIGN.md §12) ────────────────────────────

	// KindEpochCut establishes a new epoch floor. Every operation below the
	// floor is thereafter rejected by every peer in that epoch, which is the
	// single invariant all of tombstone retention, compaction safety, and
	// long-offline rejoin follow from (§12.1).
	KindEpochCut = "epoch.cut"

	// ── data.* — erasure (DESIGN.md §12.7) ──────────────────────────────

	// KindDataPurge records an *intent* to erase. It deletes nothing itself; it
	// obliges the next epoch cut to floor above the target's delete HLC.
	//
	// This kind is the reason this file exists at 0.1.0. The mechanism is phase
	// 7, but a purge is worthless if earlier replicas quarantine it, so the
	// vocabulary ships first and every replica records the intent from day one.
	KindDataPurge = "data.purge"

	// ── policy.* — replicated limits (DESIGN.md §16.1a) ─────────────────

	// KindPolicyLimits sets the workspace-wide ceilings.
	//
	// These must be replicated rather than configured locally, and the reason
	// is the rule in §16.1a: anything that can cause an operation to be
	// rejected or quarantined must be replicated policy, because two replicas
	// with different ceilings would diverge in materialized state while their
	// logs agreed — a partition by configuration, invisible to every
	// convergence test that compares fully-synced replicas.
	KindPolicyLimits = "policy.limits"
)

// Feature strings ────────────────────────────────────────────────────────────
//
// Features and replica classes ───────────────────────────────────────────────
//
// These are frozen too, and they are declared in `local/wire` rather than here,
// because the HELLO frame that carries them is defined there and `wire` cannot
// import this package. `wire.Features` is the list; `wire.ReplicaClassFull` is
// the one legal class in v1.
//
// The rule this follows is the one the whole file is about: a frozen string gets
// exactly one declaration. Two would eventually disagree, and a disagreement
// about a wire string is a disagreement about what an operation *means* — which
// is not something a compiler can catch, because both spellings compile.
//
// What they are, for a reader who came here first:
//
//   - blobs (§8.5) — attachment transfer. Absent: attachment metadata still
//     replicates and the bytes are unavailable, shown as a placeholder.
//   - snapshots (§12.3) — snapshot-first join. Absent: full-log catch-up, or
//     refuse if the joiner is below the epoch floor.
//   - zstd (§8.4) — frame compression, off by default in v1 because a
//     decompressor fed by an unauthenticated peer needs an output cap and a
//     ratio cap first. Absent: send uncompressed.
//   - blob-mirror (§8.5, §12.6) — this replica stores large attachments on
//     others' behalf within a declared budget; 0.4.0 turns it on. Absent: no
//     peer mirrors and large attachments are fetched lazily.
//
// Features negotiate as the intersection of both advertised sets and are
// strictly additive (§10.1), so each must have a defined absence behaviour: a
// feature nobody advertises has to degrade rather than fail, or a mixed-version
// mesh stops converging.
//
// `replica_class` is in HELLO from the first release specifically so that leaf
// and partial replicas can arrive later as negotiation rather than as a protocol
// break (§8.1). A peer receiving a class it does not recognise refuses the
// session rather than guessing, because guessing means assuming a peer holds
// history it does not.

// VocabularyFrozenAt names the release that fixed these strings. It is printed
// beside them so a reader knows the list is a commitment with a date on it
// rather than the current contents of a file.
const VocabularyFrozenAt = "v0.1.0"

// FrameworkKinds is every framework kind, in a fixed order.
//
// The order is the order they are documented in, not alphabetical, because this
// slice is what `allons protocol-check` and the diagnostics bundle print and
// grouping by namespace is more useful to read than sorting by name.
var FrameworkKinds = []string{
	KindAuthGrant,
	KindAuthRevoke,
	KindAuthRetire,
	KindAuthRotate,
	KindAuthTransferOwner,
	KindAuthEnroll,
	KindAuthForkResolved,
	KindEpochCut,
	KindDataPurge,
	KindPolicyLimits,
}

// reservedNamespaces are the kind prefixes the framework owns. A model may not
// take one, because `auth.grant` must mean membership on every replica forever
// and an application model called `auth` would make it mean two things.
var reservedNamespaces = []string{"auth", "epoch", "data", "policy", "sync", "blob"}

// ReservedNamespace reports whether a model table would collide with a
// framework kind namespace. The generator calls this so the collision is a
// build error naming the fix, rather than two meanings for one wire string
// discovered when two peers disagree.
func ReservedNamespace(table string) bool {
	for _, ns := range reservedNamespaces {
		if table == ns {
			return true
		}
	}
	return false
}

// ReservedNamespaces lists them, for a diagnostic that tells an author which
// names are unavailable instead of making them find out one rename at a time.
func ReservedNamespaces() []string {
	return append([]string(nil), reservedNamespaces...)
}

// KindStatus says whether a kind is live in this build.
type KindStatus struct {
	// Kind is the wire string.
	Kind string
	// Implemented reports whether a reducer for it exists. An unimplemented
	// kind is still frozen vocabulary: it is advertised, verified, stored, and
	// forwarded, and it quarantines rather than reducing (§10.2).
	Implemented bool
	// Milestone names where the mechanism arrives, for the ones that are not
	// implemented yet. It is documentation, never a wire value.
	Milestone string
}

// FrameworkVocabulary is the frozen list with each kind's current status. It is
// what `allons protocol-check` prints and what the diagnostics bundle records,
// so that "this build does not implement data.purge yet" is a visible fact
// rather than something inferred from a quarantine count.
func FrameworkVocabulary() []KindStatus {
	// Milestones are from ROADMAP.md. None of these is implemented at 0.1.0 by
	// design — the milestone defines the vocabulary and implements a fraction
	// of it.
	milestones := map[string]string{
		KindAuthGrant:         "v0.2.0",
		KindAuthRevoke:        "v0.2.0",
		KindAuthRetire:        "v0.2.0",
		KindAuthRotate:        "v0.2.0",
		KindAuthTransferOwner: "v0.2.0",
		KindAuthEnroll:        "v0.2.0",
		KindAuthForkResolved:  "v0.2.0",
		KindEpochCut:          "v0.5.0",
		KindDataPurge:         "v0.5.0",
		KindPolicyLimits:      "v0.2.0",
	}
	// The seven auth.* kinds gained reducers at v0.2.0 (local/auth_reduce.go).
	// Implemented means precisely "a reducer for it exists" — it is not a claim
	// that the surrounding mechanism is finished, which is why auth.retire is
	// here while §12.2's use of it waits for compaction at v0.5.0. A kind whose
	// reducer exists must not be advertised as quarantined: protocol-check would
	// tell an operator their peer is holding operations this build actually
	// applies. TestVocabularyStatusMatchesBehaviour checks the flag against what
	// the apply path really does, so this map cannot drift from the truth.
	implemented := map[string]bool{
		KindAuthGrant: true, KindAuthRevoke: true, KindAuthRetire: true,
		KindAuthRotate: true, KindAuthTransferOwner: true,
		KindAuthEnroll: true, KindAuthForkResolved: true,
	}
	out := make([]KindStatus, 0, len(FrameworkKinds))
	for _, k := range FrameworkKinds {
		out = append(out, KindStatus{
			Kind:        k,
			Implemented: implemented[k],
			Milestone:   milestones[k],
		})
	}
	return out
}

// ── domain kinds ────────────────────────────────────────────────────────────

// Domain kind verbs. A model contributes exactly these three, and the set is
// closed: a fourth verb would be new vocabulary, so an application that needs
// one adds a field rather than a kind.
const (
	VerbCreate = "create"
	VerbUpdate = "update"
	VerbDelete = "delete"
)

// DomainVerbs is the closed set.
var DomainVerbs = []string{VerbCreate, VerbUpdate, VerbDelete}

// DomainKind builds a model's kind string.
//
// Used by generated code.
func DomainKind(table, verb string) string { return table + "." + verb }

// DomainKinds returns every kind a model contributes, in verb order.
//
// Used by generated code.
func DomainKinds(table string) []string {
	out := make([]string, 0, len(DomainVerbs))
	for _, v := range DomainVerbs {
		out = append(out, DomainKind(table, v))
	}
	return out
}

// ── validation ──────────────────────────────────────────────────────────────

// ValidateKind checks a kind against the frozen grammar.
//
// It delegates to oplog, deliberately and without adding a rule. The grammar is
// wire vocabulary, oplog is the package that owns the wire, and a second
// validator here would be a second answer to "is this kind legal" — which for a
// frozen vocabulary is worse than no validator at all. Two peers disagreeing
// about whether a kind is well-formed is a disagreement about whether an
// operation exists.
//
// What this wrapper adds is the framework's own error voice for the paths that
// surface to an author (DESIGN.md §14.6). The verdict is oplog's.
func ValidateKind(kind string) error {
	if err := oplog.ValidateKind(kind); err != nil {
		return fmt.Errorf("local: %w"+
			"\n  A kind is <namespace>.<verb>, lowercase, e.g. \"notes.update\"."+
			"\n  A payload-semantics change takes a new suffix: \"notes.update.v2\".", err)
	}
	return nil
}

// MaxKindLen is oplog's limit, re-exported so that callers reasoning about
// kinds do not have to import the wire package for one constant. It is not a
// second source of truth: a mismatch here would be a compile error rather than
// a runtime disagreement, which is checked by TestKindLimitsAgree.
const MaxKindLen = oplog.MaxKind

// KindNamespace returns the part before the first dot.
func KindNamespace(kind string) string {
	if i := strings.IndexByte(kind, '.'); i > 0 {
		return kind[:i]
	}
	return ""
}

// FrameworkKind reports whether the kind is framework vocabulary rather than a
// model's. Authorization treats the two differently: an editor may emit any kind
// not prefixed `auth.` (DESIGN.md §3.3).
func FrameworkKind(kind string) bool { return ReservedNamespace(KindNamespace(kind)) }

// AllKnownKinds returns the framework kinds plus every kind the schema's models
// contribute, sorted — the set this build advertises and can name. It is what
// the inspector's quarantine panel diffs against to say "this operation's kind
// is unknown to this build" rather than merely "unknown".
func (s Schema) AllKnownKinds() []string {
	out := append([]string(nil), FrameworkKinds...)
	for _, m := range s.Models {
		out = append(out, DomainKinds(m.Table)...)
	}
	sort.Strings(out)
	return out
}
