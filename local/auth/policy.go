package auth

import (
	"errors"
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// Authorization: DESIGN.md §7.4 step 5, and the answer it is allowed to give.
//
// Step 5 as written says `Reject(Unauthorized)`. It cannot mean that, and the
// reason is delivery order. Operations arrive from third parties — "any peer
// can relay any op" (DESIGN.md §7.1) — so a replica routinely sees an
// operation before it sees the grant that authorized it. A rejection is
// permanent: nothing re-delivers a rejected operation, `peer_heads` advances
// only on insert, and the replica that rejected one never converges with the
// two that did not. Meanwhile §9.4 marks revocation-invalidated operations
// `applied = 0` ("quarantined, retained for audit") and §16.1a quarantines
// over-cap operations "rather than discarding them". So the answer this
// package gives is three-valued, and the third value is the one that makes
// convergence hold.
//
// The line between the two refusals is drawn once and it is worth stating
// plainly, because everything below follows from it:
//
//	A failure that depends on the membership view QUARANTINES.
//	A failure that depends only on the operation's own bytes FORBIDS.
//
// The view grows — a grant authored last Tuesday can arrive tomorrow — so no
// view-dependent "no" is final. The bytes do not change: a certificate whose
// signature does not verify, an expiry the operation's own HLC is past, a
// self-signed grant claiming to be operation 1 of a log where it is operation
// 9 — none of those become true later, and treating them as "not yet" would
// keep forged material in the quarantine forever and hand a peer an unbounded
// way to make us store things.

// Actor is who is acting (DESIGN.md §3.3).
type Actor struct {
	// UserID is the human. Authorization never depends on it — a capability is
	// conferred on a replica, not on a person — so [Authorize] leaves it zero
	// on the paths where the membership view is the only source and the view
	// interface does not carry it. A caller reading from `members`, which has
	// the column, can fill it in for display.
	UserID UserID
	// ReplicaID is the device: the key that signed the operation.
	ReplicaID ReplicaID
	// Role is the role that key held at the operation's HLC — resolved, not
	// claimed.
	Role Role
	// Workspace scopes the whole question. A capability in one workspace is
	// nothing in another.
	Workspace WorkspaceID
}

// Policy is consulted for BOTH local commands and inbound remote operations.
// It must be a pure function of (actor, op, membership snapshot at op.HLC)
// (DESIGN.md §3.3).
//
// It answers one question — may an actor *of this role* emit this kind — and
// deliberately not "is this actor a member", which [Authorize] has already
// resolved, nor anything about the payload, which it cannot see. An
// implementation that returns [ErrForbidden] is saying its refusal is
// structural and no operation arriving later will change it; any other error is
// treated as provisional and quarantines. An implementation that is unsure
// should return a plain error, which is the conservative answer.
type Policy interface {
	Allow(a Actor, op oplog.Header, m MembershipView) error
}

// DefaultPolicy is DESIGN.md §3.3's default: "readers may emit nothing; editors
// may emit any `kind` not prefixed `auth.`; admins may emit `auth.*` except
// `auth.transfer_owner`; owner only for that."
//
// Two departures from the literal sentence, both narrow, both toward refusing
// more rather than less:
//
//   - `epoch.*`, `data.*` and `policy.*` require an admin, though they are not
//     prefixed `auth.`. §3.3's sentence predates the reserved namespaces, and
//     local/vocabulary.go states that the framework owns all four exclusively:
//     `policy.limits` sets the ceilings that decide whose operations are
//     rejected (§16.1a) and `epoch.cut` moves the floor below which history
//     stops existing (§12.1). Neither is an editing action. Reading §3.3's
//     "any kind not prefixed auth." literally would hand both to every editor,
//     and being stricter than the specification breaks nothing today: no
//     reducer for those kinds ships before v0.5.0.
//
//   - `auth.enroll` is permitted at any role, because the enrolling device's
//     role is not where its authority comes from. §9.5: the enrollment is
//     "signed by the INVITE key, not an admin", and the whole point of the
//     mechanism is that "no admin needs to be online". [Authorize] checks the
//     invitation; a role check here would refuse the one operation §9.5 exists
//     to permit.
//
// Authors override per-kind or per-workspace by supplying their own Policy.
type DefaultPolicy struct{}

// Allow implements [Policy].
func (DefaultPolicy) Allow(a Actor, op oplog.Header, _ MembershipView) error {
	if !a.Role.Valid() {
		return fmt.Errorf("%w: %s is not a role", ErrForbidden, a.Role)
	}
	if a.Workspace != op.WorkspaceID {
		// Not "not yet": a capability held in another workspace is not a
		// capability here, and no operation that arrives later makes it one.
		return fmt.Errorf("%w: the actor holds %s and the operation is for %s",
			ErrForbidden, a.Workspace.Short(), op.WorkspaceID.Short())
	}

	need := RoleEditor
	switch namespace(op.Kind) {
	case "auth":
		switch op.Kind {
		case KindTransferOwner:
			need = RoleOwner
		case KindEnroll:
			need = RoleReader
		default:
			need = RoleAdmin
		}
	case "epoch", "data", "policy":
		need = RoleAdmin
	}

	if !a.Role.AtLeast(need) {
		return fmt.Errorf("%w: %s may not emit %s, which needs %s",
			ErrNotPermitted, a.Role, op.Kind, need)
	}
	return nil
}

// namespace is the part of a kind before the dot: the model for a domain
// operation, the framework area for a reserved one. It mirrors
// local.OpHeader.Model, which this package cannot import.
func namespace(kind string) string {
	if i := strings.IndexByte(kind, '.'); i > 0 {
		return kind[:i]
	}
	return ""
}

// ── the answer ──────────────────────────────────────────────────────────────

// Disposition is what the apply path must do with an operation.
//
// The zero value is [Quarantine], and that is the same choice local.Touched
// makes for the same reason: the value a caller gets by forgetting to set one
// should be the one that is never *wrong*, only costly. Quarantining an
// operation retains it, forwards it, and lets it be re-examined when more of
// the log arrives; the cost is a row. Admitting one by accident applies an
// unauthorized change, and rejecting one by accident loses data and diverges a
// replica permanently.
//
// There is deliberately no `Authorized() bool` on [Decision]. A boolean has two
// values and this has three, and the collapse that a boolean invites — "not
// admitted, therefore refuse" — is exactly the bug that costs convergence.
type Disposition uint8

const (
	// Quarantine means: store the operation with `applied = 0`, forward it,
	// and try again later. It is the answer to every "not authorized *yet*",
	// which includes an author whose grant has not arrived, an author whose
	// role is too low for now, and an author who was revoked — §9.4 keeps
	// those, "quarantined, retained for audit", rather than dropping them.
	Quarantine Disposition = iota

	// Admit means the operation may be reduced. [Decision.Actor] carries the
	// resolved actor, so the caller does not resolve it a second time and
	// cannot resolve it differently.
	Admit

	// Forbid means the operation is refused and not stored, and no operation
	// arriving later would change that. It is the disposition that costs a
	// strike (DESIGN.md §8.4, local/sync/strike.go's StrikeUnauthorizedOp),
	// because by construction it can only be reached by material that was
	// forged, corrupted, or self-contradictory.
	Forbid
)

// String returns the name used in diagnostics and log lines.
func (d Disposition) String() string {
	switch d {
	case Quarantine:
		return "quarantine"
	case Admit:
		return "admit"
	case Forbid:
		return "forbid"
	default:
		return fmt.Sprintf("Disposition(%d)", uint8(d))
	}
}

// Decision is [Authorize]'s answer: the disposition, the actor when there is
// one, and a reason in the two cases where a human will ask.
//
// Reason is prose for a diagnostic record and an inspector row
// (DESIGN.md §14.5, §14.6), never something to match on. Callers branch on
// Disposition.
type Decision struct {
	Disposition Disposition
	Actor       Actor
	Reason      string
}

// String renders the decision for a log line.
func (d Decision) String() string {
	if d.Reason == "" {
		return d.Disposition.String()
	}
	return d.Disposition.String() + ": " + d.Reason
}

func admit(a Actor) Decision { return Decision{Disposition: Admit, Actor: a} }

func quarantine(format string, args ...any) Decision {
	return Decision{Disposition: Quarantine, Reason: fmt.Sprintf(format, args...)}
}

func forbid(format string, args ...any) Decision {
	return Decision{Disposition: Forbid, Reason: fmt.Sprintf(format, args...)}
}

// GenesisView is an optional face of a [MembershipView] that can say whether
// the workspace's genesis grant has been observed, and whose it is.
//
// It exists to bound the one thing the genesis rule cannot check from bytes.
// See [Authorize]'s treatment of the self-signed grant, and the caveat there.
type GenesisView interface {
	Genesis() (SubjectKey, bool)
}

// ── the single entry point ──────────────────────────────────────────────────

// Authorize is DESIGN.md §7.4 step 5 for every operation, local or remote.
//
// It is one function on purpose. There are three operations whose authority
// does not come from the author's role — the self-signed grant that founds a
// workspace, the enrollment signed by an invitation key, and the rotation
// proved by the key being replaced — and each of them would otherwise be a
// special case at every call site, tested for by callers who would eventually
// disagree about it. Here they are three branches of one switch, and a caller
// asks the same question about every operation it applies.
//
// It takes the payload because it must. The header cannot say who a grant is
// about, and "may Alice revoke Bob" is not answerable from a kind string. That
// is a departure from oplog.Header's remark that a policy "cannot come to
// depend on payload contents": the [Policy] interface still cannot see them,
// and only this function decodes them, only for the seven `auth.*` kinds. A
// domain payload is never looked at — its bytes are the reducer's business and
// authorization has no opinion about them.
//
// The same call authorizes the live path and the quarantine drain. A drain that
// re-applied stored operations through a different check would be a second
// implementation of this file's rules, and the two would diverge in the
// direction nobody tests: local/quarantine.go's drain re-applies whatever an
// older build stored, and a v0.1.0 workspace's quarantine can contain `auth.*`
// operations authored by anyone who could reach it.
//
// m may be any [MembershipView]; if it also implements [InviteLookup] or
// [GenesisView], the enrollment and genesis paths can answer more precisely. A
// view that implements neither is not wrong, it is just less informed, and less
// informed means quarantine.
func Authorize(p Policy, op oplog.Header, payload []byte, m MembershipView) Decision {
	if p == nil {
		p = DefaultPolicy{}
	}
	if m == nil {
		return quarantine("no membership view: nothing is known about %s at %d",
			op.ReplicaID.Short(), op.HLC)
	}

	if !IsAuthKind(op.Kind) {
		return authorizeByRole(p, op, m)
	}

	switch op.Kind {
	case KindGrant:
		g, err := UnmarshalGrant(payload)
		if err != nil {
			return forbid("%s", err)
		}
		return authorizeGrant(p, op, g, m)
	case KindEnroll:
		e, err := UnmarshalEnroll(payload)
		if err != nil {
			return forbid("%s", err)
		}
		return authorizeEnroll(p, op, e, m)
	case KindRotate:
		r, err := UnmarshalRotate(payload)
		if err != nil {
			return forbid("%s", err)
		}
		return authorizeRotate(p, op, r, m)
	case KindTransferOwner:
		t, err := UnmarshalTransfer(payload)
		if err != nil {
			return forbid("%s", err)
		}
		return authorizeTransfer(p, op, t, m)
	case KindRevoke:
		v, err := UnmarshalRevoke(payload)
		if err != nil {
			return forbid("%s", err)
		}
		return authorizeRevoke(p, op, v, m)
	case KindForkResolved:
		f, err := UnmarshalForkResolved(payload)
		if err != nil {
			return forbid("%s", err)
		}
		if f.Owner != op.ReplicaID {
			// §9.6: "signed by the rule-determined winner". A resolution
			// naming somebody else contradicts its own envelope.
			return forbid("%s names %s as the winner and is signed by %s",
				op.Kind, f.Owner.Short(), op.ReplicaID.Short())
		}
		return authorizeByRole(p, op, m)
	case KindRetire:
		t, err := UnmarshalRetire(payload)
		if err != nil {
			return forbid("%s", err)
		}
		return authorizeRetire(p, op, t, m)
	}
	// Unreachable while IsAuthKind and this switch agree; a new auth kind that
	// reached here would quarantine, which is the safe direction.
	return quarantine("%s has no authorization rule in this build", op.Kind)
}

// authorizeByRole is the ordinary path: resolve the author's role at the
// operation's HLC and ask the policy.
func authorizeByRole(p Policy, op oplog.Header, m MembershipView) Decision {
	a, d, ok := resolveActor(op, m)
	if !ok {
		return d
	}
	return decide(p, a, op, m)
}

// resolveActor turns an operation's author into an [Actor] as of its HLC, or
// returns the quarantine that says why it could not.
func resolveActor(op oplog.Header, m MembershipView) (Actor, Decision, bool) {
	if m.RevokedAt(op.ReplicaID, op.HLC) {
		// Rule 1. Retained, not rejected: §9.4's re-evaluation pass marks
		// exactly these `applied = 0` and keeps them for audit, and a
		// revocation that turns out to have been issued in error is repaired
		// by a later grant, which would make this operation applicable again.
		return Actor{}, quarantine("%s was revoked as of %d", op.ReplicaID.Short(), op.HLC), false
	}
	role, ok := m.RoleAt(op.ReplicaID, op.HLC)
	if !ok {
		// The grant that authorizes this may be in flight. Quarantine and
		// forward: the drain will find it.
		return Actor{}, quarantine("no capability for %s at %d — the grant may not have arrived",
			op.ReplicaID.Short(), op.HLC), false
	}
	return Actor{ReplicaID: op.ReplicaID, Role: role, Workspace: op.WorkspaceID}, Decision{}, true
}

// decide asks the policy and maps its answer onto a disposition.
func decide(p Policy, a Actor, op oplog.Header, m MembershipView) Decision {
	if err := p.Allow(a, op, m); err != nil {
		if errors.Is(err, ErrForbidden) {
			return forbid("%s", err)
		}
		// Everything else is provisional, including an error a custom policy
		// invented. An unrecognised refusal costs a quarantine row; treating
		// it as final would cost convergence.
		return quarantine("%s", err)
	}
	return admit(a)
}

// authorizeGrant handles `auth.grant`, including the self-signed root.
//
// The carried certificate is checked first because all of it is bytes-only: it
// either verifies under the key it names, is for this workspace, belongs to
// this operation's author, and covers this operation's HLC — or it is material
// nothing later fixes.
func authorizeGrant(p Policy, op oplog.Header, g Grant, m MembershipView) Decision {
	cert, err := g.Cert()
	if err != nil {
		return forbid("%s issuer_cert: %s", op.Kind, err)
	}
	if err := cert.Verify(); err != nil {
		return forbid("%s issuer_cert: %s", op.Kind, err)
	}
	if cert.Workspace != op.WorkspaceID {
		return forbid("the issuer certificate is for workspace %s and the operation is for %s",
			cert.Workspace.Short(), op.WorkspaceID.Short())
	}
	if cert.Subject != op.ReplicaID {
		return forbid("the issuer certificate belongs to %s and the operation is signed by %s",
			cert.Subject.Short(), op.ReplicaID.Short())
	}
	if !cert.ValidAt(op.HLC) {
		// Rule 5, and the direction that matters: this is *not* "the
		// certificate expired today". It is "the certificate did not cover the
		// moment the operation claims to have been authored", which no later
		// arrival changes.
		return forbid("the issuer certificate covers [%d,%d) and the operation is at %d",
			cert.NotBefore, cert.NotAfter, op.HLC)
	}
	if g.Role > cert.Role {
		return forbid("a grant of %s carries a certificate for %s — a capability cannot confer more than it holds",
			g.Role, cert.Role)
	}

	// Founding is "self-signed *and* naming its own author", not "self-signed".
	//
	// The two coincide at operation 1 and never again. Decision 3 (ROADMAP,
	// "five readings of DESIGN") founds a workspace with a self-signed grant
	// whose author is its own subject — the root of a trust chain is self-signed
	// by construction. That makes the owner's certificate self-signed for the
	// whole life of the workspace, because nobody outranks the owner and so
	// nobody can ever issue it a different one.
	//
	// Testing only SelfSigned() therefore sends every grant the owner will ever
	// issue down the founding branch, where it is forbidden for not being
	// operation 1, and the workspace can never gain a second member.
	//
	// Narrowing it takes nothing on trust that was not taken before. A grant
	// naming somebody else falls through to resolveActor, which reads the
	// author's role out of the membership view; a self-signed certificate is a
	// claim, not a capability, so a stranger who mints one conferring Owner on
	// itself still resolves to no role at all. TestTheFounderCanAdmitSomebodyElse
	// and TestASelfSignedCertificateStillConfersNothingOnAStranger are the two
	// halves of that, and they fail in opposite directions.
	if cert.SelfSigned() && g.Subject == op.ReplicaID {
		return authorizeGenesis(op, g, cert, m)
	}

	a, d, ok := resolveActor(op, m)
	if !ok {
		return d
	}
	if d := decide(p, a, op, m); d.Disposition != Admit {
		return d
	}
	if g.Role > a.Role {
		// View-dependent, so provisional: the issuer's own grant to a higher
		// role may still be in flight.
		return quarantine("%s holds %s and the grant confers %s", a.ReplicaID.Short(), a.Role, g.Role)
	}
	return admit(a)
}

// authorizeGenesis is the self-signed root of the trust chain: a workspace's
// first owner (DESIGN.md §9.1's "Capability | signed cert, not a key" has to
// start somewhere, and for a workspace created offline there is nobody else to
// sign).
//
// Three conditions make it unforgeable as an operation: the certificate
// verifies, the operation is number 1 of its author's log, and the author is
// the subject. Nothing else in a log can satisfy all three — operation 1 is
// claimed once per replica per workspace and the sequence is signed
// (DESIGN.md §7.1), so a member cannot later mint itself a second founding.
//
// What the three conditions do *not* bound is which workspace the founding is
// for: a replica that never joined workspace W can sign a certificate naming W
// and emit it as its own operation 1. A peer that has already seen W's real
// genesis refuses it here. A peer that has not is not protected by this
// function, and cannot be: closing that hole needs the workspace id to be
// derived from the genesis operation, which 0001_framework.sql:11 asserts
// ("32B, = hash of genesis op") and no code yet computes — `newWorkspaceID`
// hashes a constant. This is reported rather than silently patched, because the
// derivation is a workspace-identity decision and not this package's to make.
func authorizeGenesis(op oplog.Header, g Grant, cert Cert, m MembershipView) Decision {
	if op.Seq != 1 {
		return forbid("a self-signed grant founds a workspace and can only be operation 1, not %d", op.Seq)
	}
	if g.Subject != op.ReplicaID {
		return forbid("a self-signed grant must name its own author, and this one names %s",
			g.Subject.Short())
	}
	if gv, ok := m.(GenesisView); ok {
		if founder, seen := gv.Genesis(); seen && founder != op.ReplicaID {
			// Deliberately not Forbid. Two founding grants is DESIGN.md §9.6's
			// ownership fork in its most basic form, and §9.6's answer to a
			// fork is to contain it, not to pick a side by discarding one
			// claimant's operations.
			return quarantine("this workspace was already founded by %s", founder.Short())
		}
	}
	return admit(Actor{
		UserID:    g.SubjectUser,
		ReplicaID: op.ReplicaID,
		Role:      cert.Role,
		Workspace: op.WorkspaceID,
	})
}

// authorizeEnroll handles `auth.enroll` (DESIGN.md §9.5).
//
// The authority is the invitation, not the author: a joining device is not a
// member and its envelope signature proves only that it holds its own new key.
// Verification needs the invitation itself, which the payload does not carry —
// see [InviteLookup].
func authorizeEnroll(p Policy, op oplog.Header, e Enroll, m MembershipView) Decision {
	if e.ReplicaID != op.ReplicaID {
		return forbid("an enrollment names %s and is signed by %s — the joining device signs its own",
			e.ReplicaID.Short(), op.ReplicaID.Short())
	}

	lookup, ok := m.(InviteLookup)
	if !ok {
		return quarantine("this view cannot resolve invitation %s", e.InviteID)
	}
	inv, seen := lookup.InviteAt(e.InviteID, op.HLC)
	if !seen {
		// The invitation may reach us after the enrollment does; §9.5's whole
		// premise is that the admin is not online to ask.
		return quarantine("invitation %s has not been observed", e.InviteID)
	}
	if inv.Workspace != op.WorkspaceID {
		return forbid("invitation %s is for workspace %s", e.InviteID, inv.Workspace.Short())
	}
	if err := inv.Verify(); err != nil {
		return forbid("invitation %s: %s", e.InviteID, err)
	}
	if !inv.ValidAt(op.HLC) {
		// Rule 5 again: judged at the enrollment's HLC, so a join authored
		// before the deadline stands however slowly it was relayed.
		return forbid("invitation %s expired at %d and the enrollment is at %d",
			e.InviteID, inv.NotAfter, op.HLC)
	}
	if err := e.VerifyInviteSig(op.WorkspaceID, inv.Pub); err != nil {
		return forbid("%s", err)
	}

	// The invitation is a delegated capability, so it is revocable exactly like
	// the replica it delegates to: "revoking an invite is a `Revoke` on
	// `invite_pub`" (§9.5). This is the payoff for keying revocation by key
	// rather than by replica id.
	if m.RevokedAt(inv.Pub, op.HLC) {
		return quarantine("invitation %s was revoked before %d", e.InviteID, op.HLC)
	}

	// The admin who signed must have held the authority when the enrollment
	// was authored — not when the invitation was minted, and not now.
	issuer, err := inv.Issuer()
	if err != nil {
		return forbid("invitation %s: %s", e.InviteID, err)
	}
	if m.RevokedAt(issuer, op.HLC) {
		return quarantine("the admin %s who issued invitation %s was revoked", issuer.Short(), e.InviteID)
	}
	role, known := m.RoleAt(issuer, op.HLC)
	if !known {
		return quarantine("no capability for the issuing admin %s at %d", issuer.Short(), op.HLC)
	}
	if !role.AtLeast(RoleAdmin) {
		return quarantine("invitation %s was issued by %s, who holds %s", e.InviteID, issuer.Short(), role)
	}
	if inv.Role > role {
		return quarantine("invitation %s confers %s and its issuer holds %s", e.InviteID, inv.Role, role)
	}

	// §9.5's advisory cap. "Peers refuse enrollments beyond it *once they have
	// observed* that many, which converges but does not prevent a concurrent
	// overuse." Quarantine rather than forbid, because two devices redeeming
	// the same link across a partition is the case DESIGN says is
	// unresolvable, and the loser of that race did nothing wrong.
	//
	// # The word that carries the property is "converges"
	//
	// The cap admits the first `max_uses` enrollments in §9.3's (HLC, op_id)
	// order and quarantines the rest. That is a function of the record set and
	// of nothing else — which is what a rule in this package has to be — and it
	// is deliberately *not* a function of the order the records arrived in.
	//
	// The distinction is the whole bug this replaced. Counting the enrollments
	// this replica has admitted is a partial count: a replica that authored its
	// own enrollment first counts none below it and admits itself, and the
	// earlier enrollment it has not yet seen would have displaced it. Reaching
	// that verdict once and never revisiting it left two replicas at a fixed
	// point disagreeing about who is a member, because a quarantine is
	// re-examined by the drain and an *admission* is not.
	//
	// So this decision is only half of the mechanism, and the other half is in
	// local/reevaluate.go: an arriving enrollment that displaces an
	// already-admitted one triggers §9.4's re-evaluation pass, which asks this
	// same question again and un-applies the loser. This function answers over
	// whatever record set it is given; the pass is what guarantees the set it is
	// asked about eventually holds every enrollment against the invitation.
	if inv.MaxUses > 0 {
		if used := enrollmentsPreceding(m, lookup, e.InviteID, op); used >= int(inv.MaxUses) {
			return quarantine("invitation %s has been redeemed %d times below this enrollment "+
				"in (hlc, op_id) order and allows %d", e.InviteID, used, inv.MaxUses)
		}
	}

	a := Actor{UserID: e.UserID, ReplicaID: e.ReplicaID, Role: inv.Role, Workspace: op.WorkspaceID}
	return decide(p, a, op, m)
}

// enrollmentsPreceding counts the enrollments the cap has already spent: those
// this replica has admitted against the invitation that sort below this one in
// §9.3's (HLC, op_id) order.
//
// The fallback is the reason [EnrollmentOrder] is optional. A view that answers
// only [InviteLookup.EnrollmentsBefore] orders by HLC alone, which is a total
// order everywhere except on an exact tie — so it admits both halves of a tie
// where a view that can see op ids admits one. Both are convergent, since both
// are functions of the record set; the weaker one spends an extra seat on the
// case ROADMAP decision 6 calls concurrent, which is the case §9.5 already says
// the cap cannot prevent. Silently ordering by something else, or refusing to
// answer at all, would not be.
func enrollmentsPreceding(m MembershipView, lookup InviteLookup, id InviteID, op oplog.Header) int {
	if o, ok := m.(EnrollmentOrder); ok {
		return o.EnrollmentsPreceding(id, op.HLC, op.OpID)
	}
	return lookup.EnrollmentsBefore(id, op.HLC)
}

// authorizeRotate handles `auth.rotate`.
//
// The envelope is signed by the new key and the payload is signed by the old
// one, so neither alone is enough and both are checked here. The role consulted
// is the *old* key's, since that is the authority being moved; the new key has
// none yet, by construction.
//
// The policy is consulted with the old key's actor, which under
// [DefaultPolicy] means only admins and owners may rotate. That follows §3.3's
// sentence literally and it is worth naming what it costs: only the holder of a
// key can produce the proof of possession, so an editor whose key needs
// rotating cannot rotate it and no admin can do it for them. DESIGN does not
// address this; it is reported rather than quietly fixed by inventing a
// permission.
func authorizeRotate(p Policy, op oplog.Header, r Rotate, m MembershipView) Decision {
	if r.New != op.ReplicaID {
		return forbid("a rotation to %s is signed by %s — the new key announces itself",
			r.New.Short(), op.ReplicaID.Short())
	}
	if r.Old == r.New {
		return forbid("a rotation from a key to itself is not a rotation")
	}
	if err := r.VerifyProof(op.WorkspaceID); err != nil {
		return forbid("%s", err)
	}
	if m.RevokedAt(r.Old, op.HLC) {
		return quarantine("the rotating key %s was revoked as of %d", r.Old.Short(), op.HLC)
	}
	role, ok := m.RoleAt(r.Old, op.HLC)
	if !ok {
		return quarantine("no capability for the rotating key %s at %d", r.Old.Short(), op.HLC)
	}
	a := Actor{ReplicaID: r.Old, Role: role, Workspace: op.WorkspaceID}
	if d := decide(p, a, op, m); d.Disposition != Admit {
		return d
	}
	// The admitted actor is the *new* key at the old key's role: that is what
	// the operation establishes, and it is what the caller records.
	return admit(Actor{ReplicaID: r.New, Role: role, Workspace: op.WorkspaceID})
}

// authorizeTransfer handles `auth.transfer_owner` (§9.3 rule 3).
func authorizeTransfer(p Policy, op oplog.Header, t Transfer, m MembershipView) Decision {
	if err := t.VerifyPrevOwner(op.WorkspaceID, op.ReplicaID); err != nil {
		// "`Transfer` must carry a signature from the current owner", and the
		// current owner is the author. A transfer whose detached signature is
		// not the author's is self-contradictory whoever the owner turns out
		// to be.
		return forbid("%s", err)
	}
	if t.NewOwner == op.ReplicaID {
		return forbid("a transfer to the current owner moves nothing")
	}
	return authorizeByRole(p, op, m)
}

// authorizeRevoke handles `auth.revoke`, including §9.3 rule 4.
func authorizeRevoke(p Policy, op oplog.Header, v Revoke, m MembershipView) Decision {
	a, d, ok := resolveActor(op, m)
	if !ok {
		return d
	}
	if d := decide(p, a, op, m); d.Disposition != Admit {
		return d
	}
	// Rule 4: "Admins cannot revoke the owner. Enforced structurally in the
	// policy." It cannot in fact be enforced *by* the [Policy] interface —
	// that interface sees a header and a revocation's subject is in the
	// payload — so it is enforced structurally here, and again in the rules
	// themselves ([revokeIsEffective]) so that a revocation admitted by some
	// other path still has no effect.
	//
	// Provisional, because who owns the workspace is a question for the view:
	// the transfer that made the subject the owner, or the one that made them
	// an ordinary member again, may not have arrived.
	if subject, known := m.RoleAt(v.Subject, v.Effective); known && subject == RoleOwner {
		if a.Role != RoleOwner {
			return quarantine("%s holds %s and %s is the owner at %d — an admin cannot revoke the owner",
				a.ReplicaID.Short(), a.Role, v.Subject.Short(), v.Effective)
		}
	}
	return admit(a)
}

// authorizeRetire handles `auth.retire`.
//
// A device retiring itself is not a privilege escalation — it is a device
// saying it will not be back, which is the case DESIGN.md §12.2 wants to be
// deliberate and confirmed rather than automatic. So self-retirement is allowed
// at any role and retiring somebody else goes through the policy like any other
// membership operation.
func authorizeRetire(p Policy, op oplog.Header, t Retire, m MembershipView) Decision {
	a, d, ok := resolveActor(op, m)
	if !ok {
		return d
	}
	if t.Subject == op.ReplicaID {
		return admit(a)
	}
	return decide(p, a, op, m)
}
