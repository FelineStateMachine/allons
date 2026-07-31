package local

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// Joining a workspace from an invitation: DESIGN.md §3.1's
// `App.JoinWorkspace(ctx, invite)`, and an honest account of the half of it that
// cannot be built at v0.2.0.
//
// # What joining is made of
//
// DESIGN.md §4.5 calls the invitation "the whole pairing flow", and the cookbook
// (docs/cookbook-identity.md) spells what that means as three steps: create the
// database, dial the address the invitation carries, and redeem the invitation.
// Those three are not independent — they are a chain, and the chain has a cycle
// in it:
//
//  1. **Redeeming needs the log.** `auth.enroll` is an ordinary operation and is
//     authorized like one. auth.authorizeEnroll resolves the *issuing admin's*
//     role from the membership view at the enrollment's HLC, and a workspace
//     this device has just created is empty, so the issuer holds nothing in it
//     and the enrollment quarantines. [Tx.emitMembership] then refuses, because
//     an operation this device authored and did not admit is a failure rather
//     than a "not yet". TestJoinRefusesToCreateAWorkspaceItCannotFill measures
//     exactly this, through the public call.
//
//  2. **Getting the log needs a session.** The only mechanism in this build that
//     moves operations between devices is [sync.Engine], and a session begins
//     with the handshake in local/sync/handshake.go.
//
//  3. **Holding a session needs membership.** The issuing device answers
//     `Log.AdmitPeer` from its own `members` table (local/synclog.go), which has
//     no row for a device whose enrollment it has never seen — and the
//     enrollment is an operation, so the only thing that would deliver it is the
//     session being refused.
//
// So (1) needs (2), (2) needs (3), and (3) needs (1). No ordering of the
// operations that exist breaks it, which is why this file breaks the cycle by
// refusing rather than by picking an order: see [ErrNoSnapshotJoin].
//
// # What breaks the cycle, and where DESIGN puts it
//
// DESIGN.md §18 phase 4 lists **"snapshot-first join (mandatory at this tier)"**
// with the exit criterion "cold join of a 1M-op workspace completes over a
// relay", and §8.1's frame vocabulary already reserves `SnapshotWant` and
// `SnapshotChunk` for it (local/wire/message.go defines both; nothing sends
// either). A snapshot transfer moves the log *before* any membership question is
// asked, which resolves step 1 and step 2 together — and it must come with an
// admission rule for the peer that has an invitation and no membership yet,
// which resolves step 3.
//
// That admission rule is the part DESIGN does not specify, and it is flagged
// rather than chosen here. §8.1's `Hello` carries `membership_cert` and nothing
// else about identity; there is no field for an enrollment, and no proof in the
// handshake that the dialling device holds `invite_priv`. Admitting a peer on
// the strength of the certificate it presents would admit *anyone*, because the
// issuing admin's certificate is public — it travels inside every invitation and
// every grant. So a sound version needs a wire change, which is frozen
// vocabulary (local/wire, local/sync) and belongs to phase 4.
//
// # What this file does instead
//
// The one link of the chain that works is redemption into a log this device
// *already holds*, which is [Workspace.Enroll]. So [App.JoinWorkspace] resolves
// the invitation against the workspaces this device holds:
//
//   - held, and this device is already a member — return it, emit nothing;
//   - held, and this device is not a member — redeem, and it is a member;
//   - not held — refuse with [ErrNoSnapshotJoin], and create nothing.
//
// Nothing here dials. That is not an omission, and see [App.JoinWorkspace] for
// the defect it is avoiding.

// ErrNoSnapshotJoin is returned by [App.JoinWorkspace] for an invitation to a
// workspace this device does not hold.
//
// It is a sentinel so a handler can render "this needs the other device online
// and a build that can transfer a log" differently from "that invitation is not
// valid" — the two have different remedies and DESIGN.md §14.1's rule that a
// refusal and a failure must never look alike applies to a join as much as to a
// peer.
var ErrNoSnapshotJoin = errors.New("this build cannot obtain a workspace it does not hold")

// joinWorkspace implements [App.JoinWorkspace].
//
// # Why it does not dial the address the invitation carries
//
// DESIGN.md §4.5 puts the issuing device's iroh ticket in the invitation so the
// joining device can dial it, and this deliberately does not.
//
// A device that has enrolled presents, as its HELLO `membership_cert`, whatever
// `members.cert` holds for it (local/synclog.go, capability). For an enrollment
// that column holds the marshalled **invitation** — local/auth_reduce.go's
// enrollReducer stores `inv.Marshal()`, for the good reason that the invitation
// is the signed statement that conferred the role. But an invitation is not an
// [auth.Cert], so the peer's checkCapability cannot decode it, and a capability
// that does not decode is `StrikeMalformedFrame` (local/sync/handshake.go). The
// engine redials, so the strikes accumulate, and at DESIGN.md §8.4's persistent
// limit the joining device is **durably blocked** on the issuer — a block that
// survives a restart and that only a human clearing the peers panel undoes.
//
// TestEnrollingMakesThisDeviceUnpresentableToItsPeers pins that, measured rather
// than asserted. Dialling from here would therefore not merely fail; it would
// damage the other device's ledger, permanently, on the joining device's behalf.
// So the ticket is read, reported in the log line, and not used.
//
// The defect is at the seam between local/auth_reduce.go and local/synclog.go —
// one of them is sending the wrong bytes — and both belong to other units, so it
// is reported rather than fixed here.
func (a *appImpl) joinWorkspace(ctx context.Context, inv auth.Invite) (*Workspace, error) {
	a.mu.RLock()
	closed := a.closed
	a.mu.RUnlock()
	if closed {
		return nil, ErrClosed
	}

	// Everything checkable from the invitation's own bytes, before anything is
	// looked up. A tampered invitation and an invitation to a workspace nobody
	// here holds are different problems with different remedies, and checking
	// the bytes first is what stops the second message from being printed for
	// the first fault.
	if err := checkInvitation(inv, a.joinHLC()); err != nil {
		return nil, err
	}

	id := WorkspaceID(inv.Workspace)
	ws, err := a.openWorkspace(ctx, id)
	if errors.Is(err, ErrNotFound) {
		return nil, fmt.Errorf(
			"local: %w: invitation %s is for workspace %s and this device does not hold it.\n"+
				"  Joining a workspace from nothing needs the log transferred before membership can "+
				"be established — DESIGN.md §18 phase 4's snapshot-first join, which this build does "+
				"not have. Nothing was created.\n"+
				"  What works today: obtain the workspace another way, then run this again to redeem "+
				"the invitation into it.",
			ErrNoSnapshotJoin, inv.ID, inv.Workspace.Short())
	}
	if err != nil {
		return nil, err
	}

	held, role, err := a.holdsCapability(ctx, ws)
	if err != nil {
		return nil, err
	}
	if held {
		// Nothing emitted. See the doc comment: a re-join is not a role change,
		// and a second redemption would spend another of §9.5's advisory uses.
		a.log.Info("invitation not redeemed: this device is already a member",
			slog.String("workspace", id.Short()),
			slog.String("invite", inv.ID.String()),
			slog.String("role", role.String()))
		return ws, nil
	}

	if err := ws.Enroll(ctx, inv); err != nil {
		return nil, err
	}
	a.log.Info("joined workspace",
		slog.String("workspace", id.Short()),
		slog.String("invite", inv.ID.String()),
		slog.String("role", inv.Role.String()),
		slog.String("replication", joinReplicationNote(inv)))
	return ws, nil
}

// checkInvitation is everything decidable from the invitation and this device's
// clock, in the order whose failures are most specific first.
//
// It repeats three checks [Workspace.Enroll] also makes, and the repetition is
// the point: the refusal for a workspace this device does not hold happens
// between them, so an invitation that is forged, truncated or dead has to be
// caught before that or it would be reported as a missing workspace.
func checkInvitation(inv auth.Invite, now auth.HLC) error {
	if inv.Workspace.IsZero() {
		return fmt.Errorf("local: the invitation names no workspace — it is not an invitation")
	}
	if err := inv.Verify(); err != nil {
		// Wraps auth's own sentinel, so a caller can still tell a forged
		// signature from a truncated body (auth.ErrBadSignature, auth.ErrMalformed).
		return fmt.Errorf("local: invitation %s: %w", inv.ID, err)
	}
	if len(inv.Priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("local: invitation %s carries no secret half, so it cannot be "+
			"redeemed — the part of the URL after the '#' is what redeems it, and "+
			"auth.ParseInvite reads it when it is there. An invitation without it is the "+
			"form to show a third party", inv.ID)
	}
	if !inv.ValidAt(now) {
		return fmt.Errorf("local: invitation %s expired at %s and it is now %s.\n"+
			"  Ask for a new one: DESIGN.md §9.5 gives an invitation 24 hours by default, "+
			"and expiry is what bounds a bearer capability somebody left in a chat log",
			inv.ID, HLC(inv.NotAfter), HLC(now))
	}
	return nil
}

// joinHLC is the reading expiry is judged against here.
//
// DESIGN.md §9.3 rule 5 fixes the *binding* judgement to the enrollment's own
// HLC, and this is not that judgement — auth.authorizeEnroll makes it, inside
// the transaction, and its verdict is the one that replicates. This is a
// pre-flight courtesy so that a dead invitation is reported as dead rather than
// as an operation that was authored and not admitted.
//
// It is sound as a pre-flight because the workspace clock never reads below wall
// time (local/clock.go): an invitation this says is dead is one the enrollment's
// own HLC would also find dead. It is deliberately not consulted for anything
// else.
func (a *appImpl) joinHLC() auth.HLC {
	return auth.HLC(PackHLC(uint64(a.now().UnixMilli()), 0))
}

// holdsCapability reports whether this device already holds a role in the
// workspace, which is what makes a second join a no-op.
//
// It reads `members` through [Workspace.Members] rather than with its own query,
// because `members` is recomputed from the record set on every membership
// operation (local/membership.go) and a second reader of that table is a second
// place for the definition of "is a member" to drift.
func (a *appImpl) holdsCapability(ctx context.Context, ws *Workspace) (bool, auth.Role, error) {
	members, err := ws.Members(ctx)
	if err != nil {
		return false, 0, err
	}
	me := auth.SubjectKey(oplog.ReplicaID(ws.impl.replicaID))
	for _, m := range members {
		if m.ReplicaID == me {
			return true, m.Role, nil
		}
	}
	return false, 0, nil
}

// joinReplicationNote is the one line the log carries about what did *not*
// happen, so that a device which joined and then never syncs has an explanation
// in its own log rather than in a document.
func joinReplicationNote(inv auth.Invite) string {
	if inv.Ticket == "" {
		return "no peer added: the invitation carries no address (this build has no native transport)"
	}
	return "no peer added: the invitation carries an address and dialling it would earn this " +
		"device a durable block, because an enrolled device presents an invitation where its " +
		"peer expects a certificate (see App.JoinWorkspace)"
}
