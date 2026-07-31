package diag_test

import (
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/diag"
)

// DeriveState is a decision table, so it is tested as one: every input that
// changes the answer, and the precedence between inputs that are true at once.
//
// The precedence is the part worth guarding. A workspace really can be degraded
// *and* hold a quarantine backlog *and* sit on a forked ownership chain, and one
// field has to pick. A test that only checked each condition in isolation would
// pass on an implementation that returned whichever branch happened to come
// first, which is exactly the bug the precedence exists to prevent.

func TestDeriveStateAnswersEachConditionOnItsOwn(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		facts diag.StateFacts
		want  diag.WorkspaceState
	}{
		{"nothing wrong", diag.StateFacts{}, diag.Active},
		{"a quarantine backlog",
			diag.StateFacts{QuarantinedOps: 3}, diag.Quarantined},
		{"the §10.2 marker",
			diag.StateFacts{Degraded: diag.DegradedUpgradeRequired}, diag.UpgradeRequired},
		{"a marker this build does not know",
			diag.StateFacts{Degraded: "something-later"}, diag.UpgradeRequired},
		{"an ownership fork",
			diag.StateFacts{GovernanceForked: true}, diag.GovernanceFrozen},
		{"two compaction epochs",
			diag.StateFacts{EpochFork: true}, diag.EpochFork},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, reason := diag.DeriveState(tc.facts)
			if got != tc.want {
				t.Fatalf("state = %s, want %s", got, tc.want)
			}
			if tc.want == diag.Active {
				if reason != "" {
					t.Errorf("an Active workspace carries a reason: %q", reason)
				}
				return
			}
			if reason == "" {
				t.Error("a non-Active state with no cause is not a diagnosis (DESIGN.md §14.1)")
			}
		})
	}
}

// The precedence, stated as pairs. Each case has two conditions true at once and
// names which one the field must report.
func TestDeriveStatePrefersTheMostBlockingCondition(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		facts diag.StateFacts
		want  diag.WorkspaceState
	}{
		{"an epoch fork outranks an ownership fork",
			diag.StateFacts{EpochFork: true, GovernanceForked: true}, diag.EpochFork},
		{"an ownership fork outranks an upgrade",
			diag.StateFacts{GovernanceForked: true, Degraded: diag.DegradedUpgradeRequired},
			diag.GovernanceFrozen},
		{"an ownership fork outranks a backlog",
			diag.StateFacts{GovernanceForked: true, QuarantinedOps: 9}, diag.GovernanceFrozen},
		{"an upgrade outranks the backlog it causes",
			diag.StateFacts{Degraded: diag.DegradedUpgradeRequired, QuarantinedOps: 9},
			diag.UpgradeRequired},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, _ := diag.DeriveState(tc.facts); got != tc.want {
				t.Fatalf("state = %s, want %s", got, tc.want)
			}
		})
	}
}

// A backlog under an upgrade is still counted in the sentence. Reporting
// UpgradeRequired and dropping the number would hide how much data is waiting,
// which is the fact the user is actually asking about.
func TestAnUpgradeStillReportsHowMuchIsWaiting(t *testing.T) {
	t.Parallel()
	_, reason := diag.DeriveState(diag.StateFacts{
		Degraded: diag.DegradedUpgradeRequired, QuarantinedOps: 4,
	})
	if !strings.Contains(reason, "4 operations") {
		t.Errorf("the reason does not say how much is waiting: %q", reason)
	}
}

// A fork names its claimants where they are known. §9.6's freeze is settled by a
// person choosing between branches, and a freeze that does not say which
// branches is a freeze nobody can settle.
func TestAForkNamesItsClaimants(t *testing.T) {
	t.Parallel()
	_, reason := diag.DeriveState(diag.StateFacts{
		GovernanceForked: true,
		ForkClaimants:    []string{"aaaaaaaabbbbbbbb", "ccccccccdddddddd"},
	})
	for _, want := range []string{"2 branches", "aaaaaaaa", "cccccccc"} {
		if !strings.Contains(reason, want) {
			t.Errorf("the reason is missing %q: %q", want, reason)
		}
	}
	// §14.2's identifier convention: the first eight hex characters, so a panel
	// and a log line are greppable against each other.
	if strings.Contains(reason, "aaaaaaaabbbbbbbb") {
		t.Errorf("the claimant is rendered in full rather than shortened: %q", reason)
	}
}

// The derived state has to reach the sentence a user reads, or the derivation
// changed a field nobody renders.
func TestTheDerivedStateReachesTheSummaryLine(t *testing.T) {
	t.Parallel()
	state, reason := diag.DeriveState(diag.StateFacts{GovernanceForked: true})
	w := diag.WorkspaceStatus{
		State:       state,
		StateReason: reason,
		Local:       diag.LocalState{Committed: true},
		Replication: diag.Synced,
	}
	summary := w.Summary()
	if !strings.Contains(summary, "Membership changes are frozen") {
		t.Errorf("a governance freeze does not reach the status line: %q", summary)
	}
	if !strings.Contains(summary, "transfer") {
		t.Errorf("the status line states the freeze without its cause: %q", summary)
	}
}
