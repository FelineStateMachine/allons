package diag

import (
	"strconv"
	"strings"
)

// Deriving a workspace's state from facts, rather than defaulting it.
//
// [WorkspaceStatus.State] has five values and a workspace can genuinely be in
// more than one of them at once: a build that cannot reduce a peer's operations
// is `UpgradeRequired` *and* has a quarantine backlog, and an ownership fork can
// sit on top of both. One field has to pick one, so the precedence is written
// down here rather than being an accident of whichever `if` came first at each
// call site.
//
// DESIGN.md §14.1 lists the five and gives no precedence, which is a gap rather
// than an instruction — so the order below is chosen and argued, and it is the
// kind of thing to correct in one place if DESIGN is ever read differently.
//
// The order is by *what a human has to do*, most-blocking first:
//
//  1. EpochFork — two incompatible compaction epochs. Catch-up below the floor
//     is impossible without a snapshot, so no amount of waiting fixes it and no
//     later operation can flow past it (§12).
//  2. GovernanceFrozen — an ownership fork (§9.6). Data operations still flow;
//     `auth.*` operations are refused until a human acknowledges, precisely so
//     two halves of an org cannot compound the fork. It outranks the two below
//     because nothing but a person clears it.
//  3. UpgradeRequired — peers are producing operations this build cannot reduce
//     (§10.2). A person is needed, but only to install a build; no judgement is
//     required and the fix is unambiguous.
//  4. Quarantined — operations are stored and not applied. This is the one that
//     can clear itself: the grant arrives, or the drain runs.
//
// The reason string is not optional decoration. §14.1's own rule is that a
// degraded state without its cause is not a diagnosis, and `State` is the field
// a UI renders as a badge — the badge is useless without the sentence beside it.

// StateFacts is what a replica can read about one workspace, as inputs to
// [DeriveState]. Every field is a fact somebody measured; none of them is a
// verdict.
//
// The zero value derives [Active], which is the right answer for a workspace
// where nothing is wrong and the honest answer for a caller that measured
// nothing — a caller that could not measure says so with the reason, not by
// inventing a state.
type StateFacts struct {
	// QuarantinedOps is how many operations are stored with applied = 0.
	QuarantinedOps int

	// Degraded is the workspaces row's own degradation marker, which §10.2 sets
	// to "upgrade-required" when a peer's operations cannot be reduced here.
	// Empty means not degraded. It is deliberately the raw column value: this
	// package must not become a second place that decides what the marker means.
	Degraded string

	// EpochFork reports that two incompatible compaction epochs were observed.
	EpochFork bool

	// GovernanceForked reports DESIGN.md §9.6's ownership fork: an owner signed
	// more than one `auth.transfer_owner`, so two branches of the trust chain
	// each believe they were handed over to.
	GovernanceForked bool

	// ForkClaimants names the keys a live ownership branch ends at, when they
	// are known. A fork with no claimants named still freezes; naming them is
	// what turns the freeze into something a person can settle.
	ForkClaimants []string
}

// DegradedUpgradeRequired is the value §10.2 writes into `workspaces.degraded`.
// It is spelled here so that a caller comparing against it and this package
// interpreting it cannot drift apart.
const DegradedUpgradeRequired = "upgrade-required"

// DeriveState answers §14.1's WorkspaceState from measured facts, with the
// precedence this file documents, and returns the sentence that goes beside it.
//
// It is a pure function of its argument: no clock, no database, no I/O. That is
// what lets the inspector, a status handler, and a diagnostics bundle reach the
// same verdict from the same numbers instead of each reaching its own.
func DeriveState(f StateFacts) (WorkspaceState, string) {
	switch {
	case f.EpochFork:
		return EpochFork, "two incompatible compaction epochs were observed, so " +
			"operations below the floor cannot be exchanged without a snapshot"

	case f.GovernanceForked:
		s := "an owner signed more than one ownership transfer, so the trust chain " +
			"has two branches (DESIGN.md §9.6). Capabilities granted under a losing " +
			"branch stay valid; auth.* operations are refused until a person settles it"
		if n := len(f.ForkClaimants); n > 0 {
			s += " — " + strconv.Itoa(n) + " branches end at: " + joinShort(f.ForkClaimants)
		}
		return GovernanceFrozen, s

	case f.Degraded == DegradedUpgradeRequired:
		s := "a peer is producing operations this build cannot reduce, so they are " +
			"stored and forwarded rather than applied (DESIGN.md §10.2)"
		if f.QuarantinedOps > 0 {
			s += "; " + count(f.QuarantinedOps, "operation") + " waiting"
		}
		return UpgradeRequired, s

	case f.Degraded != "":
		// A marker this build does not know is still a marker. Reporting it as
		// Active because the string did not match would hide exactly the case
		// where an older build meets a newer one's vocabulary.
		return UpgradeRequired, "this workspace is marked degraded (" + f.Degraded +
			"), and this build does not recognise that marker"

	case f.QuarantinedOps > 0:
		return Quarantined, count(f.QuarantinedOps, "operation") +
			" stored and not applied: present, verified and forwarded, and not yet " +
			"readable here"

	default:
		return Active, ""
	}
}

// joinShort renders identifiers §14.2's way — the first eight hex characters —
// so a fork's claimants are greppable against a log line.
func joinShort(ids []string) string {
	out := make([]string, len(ids))
	for i, id := range ids {
		if len(id) > 8 {
			id = id[:8]
		}
		out[i] = id
	}
	return strings.Join(out, ", ")
}
