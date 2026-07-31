package local

import (
	"testing"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/sync"
)

// diagPeer's reason code (DESIGN.md §14.2).
//
// The rule the field's documentation states is the whole test: the code must be
// a claim the engine actually made, in the vocabulary it made it in. So there
// are two assertions and they are opposites — the one state that carries an
// unambiguous code carries it, and every other state carries none rather than a
// plausible guess.
//
// The second half matters more than the first. A reason code is what a support
// query groups by, and §14.2's set is closed precisely so that grouping means
// something; a code invented for a state that did not produce one would make
// every such query quietly wrong, and nothing downstream could tell.

func TestAnEjectedPeerCarriesTheReasonTheEngineLogged(t *testing.T) {
	t.Parallel()
	got := diagPeer(sync.PeerStatus{
		State:  sync.PeerEjected,
		Reason: "endpoint blocked after 10 strikes",
	}, oplog.ReplicaID{}, 0)

	if got.Reason != diag.ReasonQuotaExceeded {
		t.Errorf("an ejected peer reports reason_code %q, want %s — local/sync logs "+
			"quota_exceeded for exactly this condition, and a panel that said something "+
			"else would disagree with a grep over the logs",
			got.Reason, diag.ReasonQuotaExceeded)
	}
	if got.Detail != "endpoint blocked after 10 strikes" {
		t.Errorf("the engine's prose did not reach Detail: %q", got.Detail)
	}
	// Why renders both, which is the point of keeping them apart.
	if why := got.Why(); why == "" || why == got.State.String() {
		t.Errorf("Why() is %q — a state without its cause sends the user to the logs", why)
	}
}

func TestEveryOtherPeerStateLeavesTheReasonCodeEmpty(t *testing.T) {
	t.Parallel()
	// Every state but Ejected. A handshake refusal is the interesting one: the
	// engine knows the code (unauthorized, schema_hash_mismatch) and
	// sync.PeerStatus does not carry it, so PeerIncompatible must stay blank
	// rather than borrowing one.
	for _, s := range []sync.PeerState{
		sync.PeerIdle, sync.PeerDialing, sync.PeerHandshaking, sync.PeerCatchingUp,
		sync.PeerLive, sync.PeerDraining, sync.PeerBackoff, sync.PeerIncompatible,
	} {
		got := diagPeer(sync.PeerStatus{State: s, Reason: "some prose"}, oplog.ReplicaID{}, 0)
		if got.Reason != "" {
			t.Errorf("state %s reports reason_code %q; the engine produced no code for it, "+
				"so a code here is a machine-readable claim nobody made", s, got.Reason)
		}
	}
}
