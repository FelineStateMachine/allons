package localtest

import (
	"context"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
)

// The second half of DESIGN.md §18 phase 5's exit criterion: "forwarded-op
// verification after author disconnect passes."
//
// The first half — the revoke-a-stolen-device scenario with retroactive
// re-evaluation — is TestFaultMatrixRevokedDeviceKeepsWritingInItsOwnPartition
// and TestRevokeDeviceReachesBackWhenItIsGivenAnHLC. This file is the half
// nothing covered, and it is the half most likely to be assumed rather than
// checked, because every part of it is separately true and the composition is
// what matters.
//
// The property: an operation must remain verifiable by a replica that has never
// exchanged a byte with its author. That is what makes a mesh a mesh rather than
// a star — DESIGN.md §7.4's "any peer can relay any op" — and it is the reason
// §9.3 rule 5 evaluates a capability at the *operation's* HLC rather than at
// wall clock. A verifier reached through two relays, a week later, on a device
// whose clock disagrees, has to reach the same verdict as the author's own
// neighbour did.
//
// Carol never receives anything from bob in either test below. Everything bob
// authored reaches carol through alice.
func TestAForwardedOperationVerifiesAfterItsAuthorIsGone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMesh(t, "alice", "bob", "carol")
	alice, bob, carol := m.node("alice"), m.node("bob"), m.node("carol")

	// Alice admits bob. Carol is not involved and does not yet know bob exists.
	m.at(1 * time.Millisecond)
	if err := alice.ws.Grant(ctx, bob.replica, auth.RoleEditor); err != nil {
		t.Fatalf("grant bob: %v", err)
	}
	m.deliver(alice, bob)

	// Bob writes, and alice receives it directly.
	m.at(2 * time.Millisecond)
	op := bob.mustWrite("doc-1", "written by bob")
	m.deliver(bob, alice)

	if applied, _ := alice.applied(op); !applied {
		t.Fatal("alice did not apply the operation she received from bob directly")
	}

	// Bob disconnects. Nothing from bob reaches carol from here on: the only
	// path is through alice, who holds bob's grant and bob's operation and
	// signed neither.
	if err := bob.app.Close(ctx); err != nil {
		t.Fatalf("close bob: %v", err)
	}

	m.at(3 * time.Millisecond)
	m.deliver(alice, carol)

	// Carol must have applied it. She verified bob's signature from the
	// envelope, which is self-contained, and bob's authority from the grant
	// alice relayed — neither of which required bob to be reachable.
	applied, held := carol.applied(op)
	if !held {
		t.Fatal("carol never received bob's operation through alice, so this test " +
			"proved nothing about forwarding")
	}
	if !applied {
		t.Fatal("carol holds bob's operation and did not apply it. A replica that has " +
			"never exchanged a byte with an author must still be able to verify its " +
			"work — otherwise every operation depends on its author staying reachable, " +
			"and the mesh is a star (DESIGN.md §7.4)")
	}

	if role, ok := carol.roleOf(bob.replica); !ok || role != auth.RoleEditor {
		t.Fatalf("carol resolves bob as (%v, %v), want editor — the capability has to "+
			"travel with the log, not with a session", role, ok)
	}
}

// The same, with an expiry the verifier has already passed.
//
// This is the case §9.3 rule 5 exists for, stated in DESIGN.md:1667 as "a
// capability that expired yesterday still validates ops authored the day
// before". It is what makes the first test survive contact with time: an
// operation relayed slowly must not become unverifiable merely because it
// arrived after its author's capability lapsed.
//
// The failure this guards against is the tempting one. Evaluating the window at
// the verifier's own clock — or at the moment of arrival — looks correct on one
// machine and quietly discards a relayed peer's work on another, and the two
// replicas then disagree about the contents of the workspace forever.
func TestAForwardedOperationSurvivesItsAuthorsCapabilityLapsing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMesh(t, "alice", "bob", "carol")
	alice, bob, carol := m.node("alice"), m.node("bob"), m.node("carol")

	m.at(1 * time.Millisecond)
	if err := alice.ws.Grant(ctx, bob.replica, auth.RoleEditor); err != nil {
		t.Fatalf("grant bob: %v", err)
	}
	m.deliver(alice, bob)

	// Bob writes while authorized, and only alice hears about it.
	m.at(2 * time.Millisecond)
	op := bob.mustWrite("doc-1", "authored while authorized")
	m.deliver(bob, alice)

	// Bob is then revoked, effective *after* the write. Rule 1 reaches
	// everything at or above the effective HLC and nothing below it, so bob's
	// earlier work stands.
	// Zero means "from this transaction", and alice's transaction is strictly
	// after bob's write — so the revocation reaches forward and not back, which
	// is the case this test needs. The back-dated case is
	// TestRevokeDeviceReachesBackWhenItIsGivenAnHLC.
	m.at(3 * time.Millisecond)
	if err := alice.ws.RevokeDevice(ctx, bob.replica, 0, "device returned"); err != nil {
		t.Fatalf("revoke bob: %v", err)
	}

	if err := bob.app.Close(ctx); err != nil {
		t.Fatalf("close bob: %v", err)
	}

	// Carol learns of bob's existence, his work, and his revocation all at
	// once, in one delivery, from a replica that is not bob — and after the
	// revocation is already in force.
	m.at(5 * time.Millisecond)
	m.deliver(alice, carol)

	applied, held := carol.applied(op)
	if !held {
		t.Fatal("carol never received bob's operation")
	}
	if !applied {
		t.Fatal("carol discarded work bob authored while authorized, because by the " +
			"time she saw it his capability had lapsed. §9.3 rule 5 evaluates the " +
			"window at the operation's own HLC precisely so that a slow relay cannot " +
			"change a verdict (DESIGN.md:1667)")
	}

	// And alice, who saw the same operations in a different order and while bob
	// was still a member, agrees. Compared directly rather than through
	// requireConverged, because bob is closed and cannot be fingerprinted —
	// which is the point of the test.
	if aliceApplied, _ := alice.applied(op); !aliceApplied {
		t.Fatal("alice and carol disagree about an operation neither of them authored")
	}
	if a, c := alice.fingerprint(), carol.fingerprint(); a != c {
		t.Fatalf("alice and carol did not converge: %x vs %x — they received the same "+
			"operations in different orders and from different sources", a[:8], c[:8])
	}
}
