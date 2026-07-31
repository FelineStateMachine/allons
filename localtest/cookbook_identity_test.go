package localtest

import (
	"context"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
)

// The compiled half of `docs/cookbook-identity.md`.
//
// DESIGN.md §18 makes "every code block in the docs compiles in CI" an exit
// criterion, and docs/docs_test.go implements it with `<!-- verify source -->`:
// a block in a document must appear *verbatim* in a repository file, so the
// snippet a reader copies is the snippet the compiler saw. Every Go block in the
// cookbook quotes one of the functions below.
//
// They live here rather than in docs/ because a function that only compiles is a
// weaker claim than one that runs, and this package already has the thing a
// membership example needs: several whole replicas of one workspace with the
// delivery order under the test's control (identity_harness_test.go). So
// TestCookbookIdentityWalkthrough performs the document — grant, invite, enroll,
// list, revoke, re-evaluate — against real replicas and asserts the outcome the
// prose promises. A cookbook whose steps are only type-checked can still describe
// a sequence that returns an error at step three.
//
// Each function takes its context and its workspace as parameters and returns an
// error rather than swallowing one, because that is the shape a reader is going
// to paste into a handler. None of them logs, and none of them retries.

// ── conferring a role ───────────────────────────────────────────────────────

// cookbookGrant confers a role on another device (DESIGN.md §9.2).
//
// The subject is a *replica* key and not a person: §9.1 keeps the human and the
// device apart, so revoking one laptop says nothing about the same person's
// phone.
func cookbookGrant(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.Grant(ctx, device, auth.RoleEditor)
}

// cookbookPromote raises an existing member. A second grant supersedes the first
// under DESIGN.md §9.3 rule 2 as ROADMAP decision 6 settles it — the later HLC
// wins, and rule 2's lower-role tie-break applies only among grants that share
// the winner's HLC.
//
// Lowering a role is *not* this: a grant that confers less does not take
// anything away. Removing privilege is a revocation.
func cookbookPromote(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.Grant(ctx, device, auth.RoleAdmin)
}

// ── who holds what ──────────────────────────────────────────────────────────

// cookbookWhoIsIn lists the capabilities in force now.
//
// `members` is a snapshot of the present and cannot answer a question about the
// past: a device revoked yesterday has no row here, and whether it was
// authorized to write last week is a question for the log. Authorization never
// reads this table, for exactly that reason.
func cookbookWhoIsIn(ctx context.Context, ws *local.Workspace) ([]auth.Member, error) {
	return ws.Members(ctx)
}

// ── invitations ─────────────────────────────────────────────────────────────

// cookbookMintInvitation mints a shareable capability (DESIGN.md §9.5).
//
// The returned value's URL is the only copy of the secret half that will ever
// exist: the private key is deliberately not stored, so an invitation whose URL
// was lost is replaced by minting another. Everything else about the invitation
// is safe to log.
//
// MaxUses is advisory. §9.5 says so in as many words — peers refuse enrollments
// beyond the cap "once they have observed that many", which converges but does
// not prevent a concurrent overuse.
func cookbookMintInvitation(ctx context.Context, ws *local.Workspace) (auth.Invite, error) {
	return ws.Invite(ctx, auth.InviteOptions{
		Role:    auth.RoleEditor,
		Expires: 7 * 24 * time.Hour,
		MaxUses: 1,
		Label:   "Dana's iPad",
	})
}

// cookbookOutstandingInvitations lists what this device has offered.
//
// It returns [auth.InviteRef] and not [auth.Invite]: no public key, no signed
// body, no secret. A list of these renders into a page without handing out what
// it describes.
func cookbookOutstandingInvitations(ctx context.Context, ws *local.Workspace) ([]auth.InviteRef, error) {
	return ws.Invites(ctx)
}

// cookbookRevokeInvitation withdraws an offer. Enrollments already applied
// stand — the devices are in, and expelling one is a revocation naming it.
func cookbookRevokeInvitation(ctx context.Context, ws *local.Workspace, id auth.InviteID) error {
	return ws.RevokeInvite(ctx, id)
}

// ── redeeming one ───────────────────────────────────────────────────────────

// cookbookRedeem redeems an invitation from the joining device (DESIGN.md §9.5).
//
// The envelope is signed by this device's own replica key, which proves
// possession and confers nothing; the payload is signed by the invitation's
// private key, which is what an admin delegated. A peer holding the invitation
// checks both halves from bytes alone, so **no admin needs to be online**.
//
// What this does not do is obtain the workspace. The device calling it must
// already hold a copy of the log.
func cookbookRedeem(ctx context.Context, ws *local.Workspace, url string) error {
	inv, err := auth.ParseInvite(url)
	if err != nil {
		return err
	}
	return ws.Enroll(ctx, inv)
}

// ── withdrawing authority ───────────────────────────────────────────────────

// cookbookRevoke withdraws a device's authority (DESIGN.md §9.2). The reason is
// prose for the audit record and is never interpreted.
//
// It takes effect from this transaction's HLC, so it invalidates nothing the
// device already authored. Back-dating it — §9.4's stolen laptop — is not
// reachable from this signature; see the cookbook's "What this cannot do".
func cookbookRevoke(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.RevokeDevice(ctx, device, 0, "laptop stolen")
}

// cookbookRetire records that a device has left for good (DESIGN.md §12.2).
//
// It is not a revocation and the difference is the point: a retired device's past
// operations stay valid, because it left rather than being expelled. A device may
// always retire itself, whatever role it holds.
func cookbookRetire(ctx context.Context, ws *local.Workspace, device local.ReplicaID) error {
	return ws.Retire(ctx, device)
}

// ── after a retroactive revocation ──────────────────────────────────────────

// cookbookUnrecoverable reports operations a retroactive revocation un-applied
// but could not unwind, because their history is below the compaction floor
// (DESIGN.md §9.4).
//
// The list is durable because the condition is: those operations stay
// `applied = 0`, the materialized state still contains their effects, and the two
// disagree until somebody with the missing history repairs it. An empty list is
// the ordinary answer.
func cookbookUnrecoverable(ctx context.Context, ws *local.Workspace) ([]local.UnrecoverableRevocation, error) {
	return ws.UnrecoverableRevocations(ctx)
}

// ── the document, performed ─────────────────────────────────────────────────

// TestCookbookIdentityWalkthrough runs docs/cookbook-identity.md in order,
// against two real replicas of one workspace.
//
// It asserts outcomes and not prose. What would make the cookbook wrong is a
// step that errors, or a step whose effect is not what the sentence beside it
// claims — an invitation that cannot be redeemed, a revocation that leaves the
// device a member, a members list that does not change.
func TestCookbookIdentityWalkthrough(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMesh(t, "alice", "bob", "carol")
	alice, bob, carol := m.node("alice"), m.node("bob"), m.node("carol")

	// Roles. Alice founded the workspace, so alice is its owner (ROADMAP
	// decision 3) and is the only device that can confer anything.
	m.at(1 * time.Millisecond)
	if err := cookbookGrant(ctx, alice.ws, bob.replica); err != nil {
		t.Fatalf("grant: %v", err)
	}
	m.converge()
	if role, ok := bob.roleOf(bob.replica); !ok || role != auth.RoleEditor {
		t.Fatalf("after the grant bob holds %v/%v, want editor", role, ok)
	}

	m.at(2 * time.Millisecond)
	if err := cookbookPromote(ctx, alice.ws, bob.replica); err != nil {
		t.Fatalf("promote: %v", err)
	}
	m.converge()
	if role, _ := bob.roleOf(bob.replica); role != auth.RoleAdmin {
		t.Fatalf("after the promotion bob holds %s — join-then-promote is what "+
			"ROADMAP decision 6 exists to make work", role)
	}

	members, err := cookbookWhoIsIn(ctx, alice.ws)
	if err != nil {
		t.Fatalf("list members: %v", err)
	}
	if len(members) != 2 {
		t.Fatalf("the members list has %d rows, want the founder and the device it admitted",
			len(members))
	}

	// Invitations. Bob is an admin now, so bob can issue one.
	m.at(3 * time.Millisecond)
	inv, err := cookbookMintInvitation(ctx, bob.ws)
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}
	refs, err := cookbookOutstandingInvitations(ctx, bob.ws)
	if err != nil {
		t.Fatalf("list invitations: %v", err)
	}
	if len(refs) != 1 || refs[0].ID != inv.ID {
		t.Fatalf("the issuing device lists %d invitations, want the one it just minted", len(refs))
	}
	if refs[0].Uses != 0 || refs[0].Revoked {
		t.Fatalf("a freshly minted invitation reports uses=%d revoked=%v", refs[0].Uses, refs[0].Revoked)
	}

	// The consequence of `invites` not replicating, asserted rather than
	// described: the *owner* cannot withdraw an offer another admin issued,
	// because RevokeInvite resolves the invitation's public key out of the local
	// `invites` table and alice has never seen this one. The cookbook says so.
	m.converge()
	if err := cookbookRevokeInvitation(ctx, alice.ws, inv.ID); err == nil {
		t.Error("the owner revoked an invitation it has never seen — if that starts " +
			"working, `invites` has begun replicating and the cookbook's caveat is stale")
	}

	// The issuer can, and that is the whole of the workaround.
	m.at(4 * time.Millisecond)
	if err := cookbookRevokeInvitation(ctx, bob.ws, inv.ID); err != nil {
		t.Fatalf("the issuing device could not revoke its own invitation: %v", err)
	}
	m.converge()
	refs, err = cookbookOutstandingInvitations(ctx, bob.ws)
	if err != nil {
		t.Fatalf("list invitations: %v", err)
	}
	if len(refs) != 1 || !refs[0].Revoked {
		t.Fatalf("the invitation is not reported as revoked: %+v", refs)
	}

	// Revoking a device.
	m.at(5 * time.Millisecond)
	if err := cookbookGrant(ctx, alice.ws, carol.replica); err != nil {
		t.Fatalf("grant carol: %v", err)
	}
	m.converge()
	m.at(6 * time.Millisecond)
	if err := cookbookRevoke(ctx, alice.ws, carol.replica); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	m.converge()
	for _, n := range []*node{alice, bob, carol} {
		if role, ok := n.roleOf(carol.replica); ok {
			t.Errorf("%s still lists the revoked device as %s", n.name, role)
		}
	}

	// Retiring. A device may always retire itself, whatever role it holds.
	m.at(7 * time.Millisecond)
	if err := cookbookRetire(ctx, bob.ws, bob.replica); err != nil {
		t.Fatalf("a device must always be able to retire itself: %v", err)
	}
	m.converge()

	reports, err := cookbookUnrecoverable(ctx, alice.ws)
	if err != nil {
		t.Fatalf("read the retroactive-revocation diagnostics: %v", err)
	}
	if len(reports) != 0 {
		t.Fatalf("a workspace with no compaction floor reported %d unrecoverable "+
			"revocations, and there is nothing below a floor of zero", len(reports))
	}
	m.requireConverged()
}

// TestCookbookRedeemingAnInvitationOnADeviceThatHoldsTheLog is the enrollment
// half of the cookbook, kept separate because it needs its own workspace.
//
// It is also the honest demonstration of the caveat: the redeeming device is one
// that *already holds a copy of this workspace*. There is no supported way to
// obtain one — DESIGN.md §3.1's App.JoinWorkspace does not exist — so a document
// that showed enrollment without this sentence would be describing a flow nobody
// can perform.
func TestCookbookRedeemingAnInvitationOnADeviceThatHoldsTheLog(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	m := newMesh(t, "alice", "bob")
	alice, bob := m.node("alice"), m.node("bob")

	m.at(1 * time.Millisecond)
	inv, err := cookbookMintInvitation(ctx, alice.ws)
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}

	m.at(2 * time.Millisecond)
	if err := cookbookRedeem(ctx, bob.ws, inv.URL()); err != nil {
		t.Fatalf("redeem the invitation: %v", err)
	}
	m.converge()

	if role, ok := bob.roleOf(bob.replica); !ok || role != auth.RoleEditor {
		t.Fatalf("the enrolled device holds %v/%v, want the invitation's role", role, ok)
	}
	if role, ok := alice.roleOf(bob.replica); !ok || role != auth.RoleEditor {
		t.Fatalf("the issuing device sees the enrolled device as %v/%v", role, ok)
	}
	refs, err := cookbookOutstandingInvitations(ctx, alice.ws)
	if err != nil {
		t.Fatalf("list invitations: %v", err)
	}
	if len(refs) != 1 || refs[0].Uses != 1 {
		t.Fatalf("the issuer observes uses=%v against a single-use invitation", refs)
	}
	m.requireConverged()
}
