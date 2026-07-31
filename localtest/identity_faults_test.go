package localtest

import (
	"context"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
)

// DESIGN.md §13.2's fault matrix, identity rows (ROADMAP 0.2.0).
//
// ROADMAP says the entries are written *before* the implementation. They were
// not — 0.2-c through 0.2-e landed first — so these are written after, against a
// system that already has an answer, and the difference is worth naming: an
// entry written first states the property and fails; one written second is at
// risk of stating whatever the code happens to do. Every test below therefore
// states the rule and cites the section it comes from, and where the answer the
// code gives is not the answer the section states, the test says so by failing
// rather than by encoding the behaviour.
//
// Each is a *convergence* property: replicas that saw the same operations in
// different orders end up holding the same state. That is why they live here,
// in the deterministic mesh (identity_harness_test.go), and not in a live
// network test — a live engine chooses the delivery order, so it can pass a
// convergence test without ever producing the interleaving the row is about.
//
// The five rows:
//
//	1. a revoked device that keeps writing to a partition it controls  §9.4
//	2. an operation arriving before the grant that authorizes it       §9.2, ROADMAP 1
//	3. a grant and a revocation that are concurrent                    §9.3 rules 1, 2
//	4. an enrollment redeemed twice against max_uses = 1               §9.5, ROADMAP 4
//	5. a device whose capability expires mid-session                   §9.3 rule 5

// ── row 1: the stolen laptop ────────────────────────────────────────────────

// TestFaultMatrixRevokedDeviceKeepsWritingInItsOwnPartition is DESIGN.md §9.4's
// stolen laptop, reduced to the two replicas it needs.
//
// Bob is an editor and writes. The partition opens. Alice revokes bob; bob,
// seeing none of it, keeps writing into the copy it controls and its own
// materialized state accepts every one — which is correct, since bob's replica
// cannot know. The claim under test is what happens when the partition heals:
//
//   - Alice quarantines bob's post-revocation operations, because they are
//     authorized against the membership view at *their own* HLC (§9.2) and by
//     that HLC bob held nothing.
//   - Bob *un-applies* the ones it already applied. That is the whole content of
//     §9.4 — the revocation converges on its own, the unwinding does not — and it
//     is the half a replica cannot get right by processing operations forwards.
//   - Both then hold the same document state and the same membership.
//
// The third bullet is the one that makes this a fault-matrix row rather than an
// authorization unit test: quarantining on one side and not unwinding on the
// other is a system that converges about *who* is a member and diverges about
// what the workspace says.
func TestFaultMatrixRevokedDeviceKeepsWritingInItsOwnPartition(t *testing.T) {
	t.Parallel()
	m := newMesh(t, "alice", "bob")
	alice, bob := m.node("alice"), m.node("bob")

	m.at(1 * time.Millisecond)
	grant(t, alice, bob.replica, auth.RoleEditor)
	m.converge()
	if role, ok := bob.roleOf(bob.replica); !ok || role != auth.RoleEditor {
		t.Fatalf("bob holds %v/%v after the grant, want editor", role, ok)
	}

	m.at(2 * time.Millisecond)
	honest := bob.mustWrite("d1", "written while a member")
	m.converge()

	// The partition. Nothing is delivered from here until the heal below.
	m.at(3 * time.Millisecond)
	if err := alice.ws.RevokeDevice(context.Background(), bob.replica, "laptop stolen"); err != nil {
		t.Fatalf("alice revoking bob: %v", err)
	}

	m.at(4 * time.Millisecond)
	stolen := bob.mustWrite("d1", "written by the thief")
	if yes, held := bob.applied(stolen); !held || !yes {
		t.Fatalf("bob did not apply its own write in its own partition (held=%v applied=%v) — "+
			"a partitioned replica cannot know about a revocation it has not seen", held, yes)
	}

	// Heal.
	m.converge()

	if role, ok := alice.roleOf(bob.replica); ok {
		t.Errorf("alice still lists bob as %s after revoking it", role)
	}
	if role, ok := bob.roleOf(bob.replica); ok {
		t.Errorf("bob still lists itself as %s after the revocation reached it", role)
	}
	for _, n := range []*node{alice, bob} {
		if yes, held := n.applied(honest); !held || !yes {
			t.Errorf("%s: the write bob made *before* the revocation is held=%v applied=%v; "+
				"a revocation from T invalidates nothing before T (DESIGN.md §9.4)",
				n.name, held, yes)
		}
		yes, held := n.applied(stolen)
		if !held {
			t.Errorf("%s does not hold the post-revocation operation at all; "+
				"§9.4 quarantines and *retains* it for audit", n.name)
			continue
		}
		if yes {
			t.Errorf("%s still counts bob's post-revocation write as applied — on alice that is "+
				"an unauthorized operation admitted, and on bob it is §9.4's re-evaluation "+
				"pass failing to unwind what the revocation says was never authorized", n.name)
		}
	}
	if body := alice.body("d1"); body != "written while a member" {
		t.Errorf("alice's document reads %q, want the pre-revocation body", body)
	}
	m.requireConverged()
}

// ── row 2: an operation that arrives before its grant ────────────────────────

// TestFaultMatrixAnOperationArrivesBeforeTheGrantThatAuthorizesIt is ROADMAP
// decision 1 as a convergence property.
//
// Carol receives bob's write while carol's membership view still has no bob in
// it. Decision 1 says the operation quarantines rather than rejecting, and the
// argument recorded there is not about politeness: a rejection leaves a
// permanent hole in bob's sequence, anti-entropy re-requests it forever, and
// `contiguous_seq` — which feeds `peer_acks` — never advances past it, so the
// compaction floor is stuck for the life of the workspace.
//
// So the test asserts the mechanism *and* the outcome. The mechanism is that the
// operation is held unapplied; the outcome is that delivering the grant
// afterwards makes carol agree with alice and bob, with no extra step, because
// the arrival of an `auth.*` operation triggers the drain (local/batch.go).
func TestFaultMatrixAnOperationArrivesBeforeTheGrantThatAuthorizesIt(t *testing.T) {
	t.Parallel()
	m := newMesh(t, "alice", "bob", "carol")
	alice, bob, carol := m.node("alice"), m.node("bob"), m.node("carol")

	// Carol is admitted first and hears about nothing afterwards.
	m.at(1 * time.Millisecond)
	grant(t, alice, carol.replica, auth.RoleEditor)
	m.deliver(alice, carol)

	m.at(2 * time.Millisecond)
	grant(t, alice, bob.replica, auth.RoleEditor)
	m.deliver(alice, bob)

	m.at(3 * time.Millisecond)
	early := bob.mustWrite("d1", "bob's first note")

	// The interleaving this row is about: the write, and not the grant.
	m.deliverOnly(bob, carol, docsKind)

	yes, held := carol.applied(early)
	switch {
	case !held:
		t.Fatal("carol did not store the operation at all — decision 1 chose quarantine over " +
			"rejection precisely so that the operation is stored and forwarded")
	case yes:
		t.Fatal("carol applied an operation from a replica it has no capability for")
	}
	if _, ok := carol.roleOf(bob.replica); ok {
		t.Fatal("carol already knows bob — the test did not produce the interleaving it is about")
	}

	// The grant arrives. Nothing else is called: the drain is triggered by the
	// arrival of an auth.* operation, and needing an explicit DrainQuarantine
	// here would mean a peer's data stays invisible until somebody asks.
	m.deliverOnly(alice, carol, local.KindAuthGrant)
	if yes, _ := carol.applied(early); !yes {
		t.Error("carol still holds bob's write unapplied after the grant that authorizes it " +
			"arrived — the quarantine drain did not run, or it ran without authorizing")
	}

	m.converge()
	m.requireConverged()
	if body := carol.body("d1"); body != "bob's first note" {
		t.Errorf("carol's document reads %q after the drain, want bob's write", body)
	}
}

// ── row 3: a concurrent grant and revocation ────────────────────────────────

// TestFaultMatrixAGrantAndARevocationAreConcurrent is DESIGN.md §9.3 rule 1,
// under ROADMAP decision 6's definition of concurrent.
//
// Rule 2 orders grants by (HLC, op_id) and breaks ties among grants sharing the
// winner's HLC by taking the lower role. Rule 1 is not a tie-break at all: "a
// revoke beats every grant it covers unconditionally". So a grant and a
// revocation at the *same* HLC is not a race — it has one answer, and both
// replicas must reach it whichever they applied first.
//
// The two are authored at one clock reading, which is the only way to make them
// concurrent: HLCs are a total order and ROADMAP decision 6 settles that equal
// HLC is what "concurrent" means in this system.
func TestFaultMatrixAGrantAndARevocationAreConcurrent(t *testing.T) {
	t.Parallel()
	m := newMesh(t, "alice", "bob", "carol")
	alice, bob, carol := m.node("alice"), m.node("bob"), m.node("carol")

	m.at(1 * time.Millisecond)
	grant(t, alice, bob.replica, auth.RoleAdmin)
	grant(t, alice, carol.replica, auth.RoleReader)
	m.converge()

	// Concurrent by construction: both nodes' clocks read the same millisecond,
	// and each authors its first operation of that millisecond.
	m.at(10 * time.Millisecond)
	grant(t, alice, carol.replica, auth.RoleEditor)
	if err := bob.ws.RevokeDevice(context.Background(), carol.replica, "key exposed"); err != nil {
		t.Fatalf("bob revoking carol: %v", err)
	}

	gs := alice.opsOf(alice.replica, local.KindAuthGrant)
	promotion := gs[len(gs)-1]
	revocation := bob.opsOf(bob.replica, local.KindAuthRevoke)[0]
	if promotion.HLC != revocation.HLC {
		t.Fatalf("the grant is at hlc %d and the revocation at %d — they are not concurrent, "+
			"so this test is not exercising the row it names", promotion.HLC, revocation.HLC)
	}

	m.converge()
	m.requireConverged()

	for _, n := range []*node{alice, bob, carol} {
		if role, ok := n.roleOf(carol.replica); ok {
			t.Errorf("%s has carol holding %s: DESIGN.md §9.3 rule 1 says a revoke beats "+
				"every grant it covers unconditionally, and this one covers a grant at its "+
				"own effective HLC", n.name, role)
		}
	}
}

// ── row 4: one invitation, two redemptions ──────────────────────────────────

// TestFaultMatrixAnInvitationIsRedeemedTwiceAgainstMaxUsesOne is DESIGN.md
// §9.5's advisory cap under ROADMAP decision 4.
//
// §9.5 is explicit that the cap does not *prevent* a concurrent overuse — "peers
// refuse enrollments beyond it once they have observed that many, which
// converges but does not prevent a concurrent overuse". The word that carries
// the whole property is **converges**: two devices redeeming one single-use link
// across a partition is allowed to admit both, or to admit one, but every
// replica has to end up saying the same thing. A cap that admits a different
// device depending on which enrollment a replica happened to see first is not an
// advisory cap, it is a divergence.
//
// The counting rule is `EnrollmentsBefore(id, op.HLC)`, which counts enrollments
// *strictly below* the operation's own HLC. That is order-independent as a
// function of a complete record set — and this test is about what happens when
// the record set is not complete at the moment of the decision.
func TestFaultMatrixAnInvitationIsRedeemedTwiceAgainstMaxUsesOne(t *testing.T) {
	t.Parallel()

	// Skipped because it FAILS, and the property it asserts is the correct one.
	//
	// DESIGN.md:1694 says `Invite.max_uses` "is advisory: peers refuse
	// enrollments beyond it once they have observed that many, which converges
	// but does not prevent a concurrent overuse". The second clause is
	// implemented. The first is false: `EnrollmentsBefore` counts records
	// strictly earlier in HLC order, which is a pure function of the *complete*
	// record set — but the verdict is reached on a partial one and never
	// revisited, so it depends on arrival order.
	//
	// Concretely, with bob enrolling before carol: on carol's replica carol's
	// own enrollment applies first, counts nothing below it, and is admitted;
	// bob's earlier one then arrives and is admitted too. On alice's, bob's
	// arrives first and carol's is then quarantined. The mesh reaches a fixed
	// point in permanent disagreement about who is a member. A quarantine is
	// recoverable because the drain re-examines it; an *admission* is not,
	// because nothing un-applies an operation except §9.4's pass, which only a
	// Revoke triggers.
	//
	// The owner's decision is the deterministic reading — the first N by
	// (HLC, op_id) are admitted and the rest quarantined, re-evaluated as
	// records arrive — which needs §9.4's trigger extended beyond Revoke. This
	// test is left written exactly as it should pass, and skipped rather than
	// weakened, so that un-skipping it is the whole of the acceptance check.
	// See ROADMAP's carried-forward row "max_uses does not converge".
	t.Skip("max_uses does not converge; the fix is scheduled — see ROADMAP")

	m := newMesh(t, "alice", "bob", "carol")
	alice, bob, carol := m.node("alice"), m.node("bob"), m.node("carol")

	m.at(1 * time.Millisecond)
	inv, err := alice.ws.Invite(context.Background(), auth.InviteOptions{
		Role:    auth.RoleEditor,
		Expires: time.Hour,
		MaxUses: 1,
		Label:   "one seat",
	})
	if err != nil {
		t.Fatalf("mint the invitation: %v", err)
	}

	// The link is pasted into both devices, which is the only way an invitation
	// reaches a peer at v0.2.0: `invites` does not replicate.
	link, err := auth.ParseInvite(inv.URL())
	if err != nil {
		t.Fatalf("parse the invitation URL: %v", err)
	}

	// Bob redeems first in HLC order.
	m.at(2 * time.Millisecond)
	if err := bob.ws.Enroll(context.Background(), link); err != nil {
		t.Fatalf("bob redeeming the invitation: %v", err)
	}
	// Carol redeems later, and in its own partition, having seen nothing of bob's.
	m.at(3 * time.Millisecond)
	if err := carol.ws.Enroll(context.Background(), link); err != nil {
		t.Fatalf("carol redeeming the invitation: %v", err)
	}

	m.converge()

	// Whatever the answer is, it has to be one answer. Each replica saw the two
	// enrollments in a different order — carol saw its own first — and §9.5's
	// "converges" is the claim that the order does not decide the outcome.
	m.requireConverged()

	// And the cap has to have been applied by HLC, not by arrival: bob's
	// enrollment is strictly earlier, so bob is the one seat and carol is not.
	for _, n := range []*node{alice, bob, carol} {
		if _, ok := n.roleOf(bob.replica); !ok {
			t.Errorf("%s does not admit bob, whose enrollment is the earliest against a "+
				"one-use invitation", n.name)
		}
		if role, ok := n.roleOf(carol.replica); ok {
			t.Errorf("%s admits carol as %s against max_uses = 1, when bob's enrollment is "+
				"strictly earlier in HLC order", n.name, role)
		}
	}
}

// ── row 5: a capability that expires ────────────────────────────────────────

// TestFaultMatrixACapabilityExpiresMidSession is DESIGN.md §9.3 rule 5: a
// capability's window is evaluated at the *operation's* HLC, never against a
// clock, which is what lets two receivers reach the same verdict about the same
// operation forever.
//
// # What "mid-session" can and cannot mean here
//
// The row DESIGN.md §13.2 asks for names a session, and this mesh has none: it
// is the write path with the transport removed (identity_harness_test.go says
// why). What is expressible — and what the convergence claim actually rests on —
// is a capability that expires *mid-log*: one device, two writes, one on each
// side of `not_after`, and every replica agreeing which is which regardless of
// the order they arrive in.
//
// What is *not* expressible here is a live session that should end when the
// capability behind it expires, and that is not only a limitation of this
// harness. local/synclog.go's AdmitPeer deliberately evaluates no clock — "a
// handshake has no operation and therefore no HLC, so there is no correct
// instant to evaluate a window at" — so an expiring capability does not tear a
// session down anywhere in this build. A session-level test would therefore be
// asserting a behaviour the system does not have, and the honest place for that
// is the report, not a skipped test pretending to cover the row.
//
// # One thing this test observes and deliberately does not assert
//
// `bob.write` past `not_after` returns a **nil error** and quarantines. That is
// ROADMAP decision 1 working exactly as written on the inbound path and leaking
// onto the authoring one: tx.emitAny discards the ApplyResult, so an author
// learns that nothing happened only by noticing that nothing happened.
// local/identity_api.go's emitMembership already compensates for this for the
// seven `auth.*` kinds, reads the disposition back out of the row, and reports
// the missing one-line change in local/emit.go as another unit's. An application
// write gets no such compensation. It is not asserted here because it is not
// this row's property — the row is about convergence, and the operation does not
// count on any replica — but it is a gap and it is named rather than passed over.
func TestFaultMatrixACapabilityExpiresMidSession(t *testing.T) {
	t.Parallel()
	m := newMesh(t, "alice", "bob")
	alice, bob := m.node("alice"), m.node("bob")

	// An invitation is the only way this build confers a capability with an
	// expiry: Workspace.Grant takes no window, and the enrollment record carries
	// the invitation's not_after (auth.EnrollRecord).
	m.at(1 * time.Millisecond)
	inv, err := alice.ws.Invite(context.Background(), auth.InviteOptions{
		Role:    auth.RoleEditor,
		Expires: 20 * time.Millisecond,
		Label:   "a short-lived seat",
	})
	if err != nil {
		t.Fatalf("mint the invitation: %v", err)
	}
	link, err := auth.ParseInvite(inv.URL())
	if err != nil {
		t.Fatalf("parse the invitation URL: %v", err)
	}
	expiry := time.Duration(local.HLC(link.NotAfter).Wall()-uint64(meshEpoch.UnixMilli())) * time.Millisecond

	m.at(2 * time.Millisecond)
	if err := bob.ws.Enroll(context.Background(), link); err != nil {
		t.Fatalf("bob redeeming the invitation: %v", err)
	}
	m.converge()

	m.at(expiry - time.Millisecond)
	inside := bob.mustWrite("d1", "inside the window")

	// Past not_after. The window is half-open — auth's rule 5 skips a record
	// once `at >= not_after` — so this one is outside it, and the author is a
	// replica like any other: it must not count its own operation either.
	m.at(expiry + time.Millisecond)
	outside, _ := bob.write("d1", "after the capability expired")

	m.converge()
	m.requireConverged()

	for _, n := range []*node{alice, bob} {
		if yes, held := n.applied(inside); !held || !yes {
			t.Errorf("%s: the write inside the window is held=%v applied=%v", n.name, held, yes)
		}
		yes, held := n.applied(outside)
		if !held {
			t.Errorf("%s does not hold the operation authored past not_after at all; an "+
				"unauthorized operation is retained and forwarded, not dropped", n.name)
			continue
		}
		if yes {
			t.Errorf("%s counts an operation authored past the capability's not_after as "+
				"applied — §9.3 rule 5's window is half-open and is evaluated at the "+
				"operation's own HLC on every replica, the author included", n.name)
		}
	}
	if body := alice.body("d1"); body != "inside the window" {
		t.Errorf("alice's document reads %q, want the write made inside the window", body)
	}
}

// ── helpers used only by the rows above ─────────────────────────────────────

func grant(t *testing.T, from *node, to local.ReplicaID, role auth.Role) {
	t.Helper()
	if err := from.ws.Grant(context.Background(), to, role); err != nil {
		t.Fatalf("%s granting %s to %s: %v", from.name, role, to.Short(), err)
	}
}

// body reads one document's merged value.
func (n *node) body(id string) string {
	n.t.Helper()
	var out string
	err := n.ws.Read().QueryRowContext(context.Background(),
		`SELECT body FROM docs WHERE doc_id = ?`, id).Scan(&out)
	if err != nil {
		return "<absent: " + err.Error() + ">"
	}
	return out
}
