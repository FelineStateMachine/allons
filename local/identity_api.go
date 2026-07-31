package local

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"fmt"
	"log/slog"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// Membership, from the outside: DESIGN.md §3.1's "Membership — the author-facing
// half of §9".
//
// Until this file existed there was no supported way to add a second person to a
// workspace. A workspace could be founded and it could authorize its own creator
// (local/app_impl.go, foundWorkspace), and everything above that was a test
// harness signing grant envelopes by hand — three of them, in three packages,
// each with its own copy of what a certificate has to look like. Three copies of
// a signing routine is what a missing API sounds like.
//
// # Every one of these is an ordinary operation
//
// Nothing here writes a membership row. Each method builds one of the seven
// `auth.*` payloads and emits it through tx.emitAny — the same signing, logging,
// authorizing and reducing path a note update takes, and the same one
// foundWorkspace uses. That is not symmetry for its own sake: a membership change
// made here and one relayed by a peer have to be the same event, or the replica
// that issued a grant and the replica that received it are two different systems
// (DESIGN.md rule 2, §7.4).
//
// So there is no permission check in this file. `Grant` does not ask whether the
// caller may grant; it emits a grant, and DESIGN.md §7.4 step 5 answers that
// question in the one place that answers it for every operation. An editor
// calling Grant fails through auth.Authorize exactly as an editor's inbound grant
// would, and the failure is the pipeline's rather than a second copy of the
// policy living here — which is the copy that stops agreeing with the first one.
//
// # What an invitation is, and is not
//
// [Workspace.Invite] mints a delegated capability keypair and stores it; it emits
// no operation, because DESIGN.md §9.5 defines no `auth.invite` kind and an
// invitation is not a fact about membership until somebody redeems it. The
// redemption is [Workspace.Enroll] and *that* is an operation — signed by the
// invitation's private key rather than by an admin, which is the whole point of
// §9.5: "no admin needs to be online".
//
// The consequence to keep in view is that `invites` does not replicate at
// v0.2.0. A peer that never saw the invitation cannot verify an enrollment
// against it and quarantines instead (auth.authorizeEnroll), so §9.5's "any peer
// can verify" is true of the issuing device and of any device the invitation was
// handed to, and not yet of a third one. That is a recorded deferral rather than
// a bug, and nothing in this file pretends otherwise.

// Grant confers a role on another device (DESIGN.md §9.2's `auth.grant`).
//
// The subject is a replica key and not a person, because a capability is
// conferred on a device: DESIGN.md §9.1 keeps the human and the device apart, and
// revoking one device says nothing about the other devices of the same human.
//
// The grant asserts no user id for the subject. A granter can name a key it has
// been given; it cannot prove whose key it is, and `Grant.subject_user` asserted
// by the issuer would be a claim the log records as if it were checked (the same
// gap 22eed29 reported for device records under §9.1). An enrolling device
// asserts its own user id in its own enrollment, which is the direction that
// carries evidence, so that is where `members.user_id` gets filled in.
//
// It is a normal operation and it is authorized normally. A caller whose role
// does not reach `auth.grant` gets the same refusal an unauthorized peer's grant
// gets, and the transaction rolls back — see [Tx.emitMembership].
func (w *Workspace) Grant(ctx context.Context, subject ReplicaID, role auth.Role) error {
	if !role.Valid() {
		return fmt.Errorf("local: %s is not a role — one of reader, editor, admin, owner", role)
	}
	return w.impl.commit(ctx, func(tx *Tx) error {
		cert, err := tx.issuerCert()
		if err != nil {
			return err
		}
		g := auth.Grant{
			Subject:    auth.SubjectKey(subject),
			Role:       role,
			IssuerCert: cert.Marshal(),
		}
		return tx.emitMembership(KindAuthGrant, g.Marshal())
	})
}

// RevokeDevice withdraws a device's authority from `effective` onward
// (DESIGN.md §3.1, §9.2's `auth.revoke`). The reason is prose for the audit
// record and is never interpreted.
//
// # The HLC, and why the signature has one
//
// DESIGN.md §3.1 prints `RevokeDevice(ctx, subject, reason)`, and that signature
// can only revoke from now: it invalidates nothing the device already authored.
// §9.4's stolen laptop is the other thing — "the admin revokes at T+1h with
// `effective_hlc = T`" — and the whole mechanism for it exists
// (local/reevaluate.go) with no way to ask for it. A phase whose exit criterion
// is the stolen laptop cannot be met by an engine whose only public revocation
// starts at the present moment, so the parameter is here and the departure from
// §3.1 is deliberate, authorised, and confined to this one call.
//
// A zero `effective` means this transaction's HLC, which is what the three-
// argument form did and is what the ordinary case wants. It is a sentinel rather
// than a real reading and it costs nothing to spend, because a revocation
// effective at HLC 0 is a revocation that undoes nothing: §9.3 rule 1 lets any
// grant authored *after* the effective HLC re-admit the subject, every real
// grant is authored above zero, so the value it displaces is the one value of
// the parameter that could never have an effect. There is no other way to spell
// "now" from outside — the transaction's clock reading is not visible until
// there is a transaction.
//
// # What a past HLC costs
//
// Everything the subject authored at or above it is re-examined and un-applied,
// and the write model is recomputed from the log that remains
// (local/reevaluate.go). That is a replay of the epoch, and on a workspace whose
// log has been compacted it is a refusal and a diagnostic rather than a repair —
// see [Workspace.UnrecoverableRevocations]. Both are §9.4's, not this call's,
// and neither is a reason for the parameter to be missing.
//
// A future `effective` is accepted and is not a scheduled revocation: nothing
// re-runs the pass when the clock reaches it, so it withdraws authority from
// operations authored above it as they arrive and undoes nothing that is already
// applied. DESIGN describes no scheduling and this invents none.
func (w *Workspace) RevokeDevice(ctx context.Context, subject ReplicaID, effective HLC, reason string) error {
	if len(reason) > auth.MaxReason {
		return fmt.Errorf("local: the revocation reason is %d bytes, over the %d-byte limit",
			len(reason), auth.MaxReason)
	}
	return w.impl.commit(ctx, func(tx *Tx) error {
		from := effective
		if from == 0 {
			from = tx.hlc
		}
		v := auth.Revoke{
			Subject:   auth.SubjectKey(subject),
			Effective: auth.HLC(from),
			Reason:    reason,
		}
		return tx.emitMembership(KindAuthRevoke, v.Marshal())
	})
}

// Retire records that a device has left for good (DESIGN.md §12.2, §9.2's
// `auth.retire`).
//
// It is not a revocation and the difference is the point: a retired device's
// past operations stay valid, because it left rather than being expelled. What
// the record unblocks is compaction, which arrives at v0.5.0.
//
// A device may always retire itself, whatever role it holds — auth.authorizeRetire
// admits self-retirement without consulting the policy, because "I will not be
// back" is not a privilege. Retiring somebody else needs the authority to.
func (w *Workspace) Retire(ctx context.Context, subject ReplicaID) error {
	return w.impl.commit(ctx, func(tx *Tx) error {
		r := auth.Retire{
			Subject:   auth.SubjectKey(subject),
			Effective: auth.HLC(tx.hlc),
		}
		return tx.emitMembership(KindAuthRetire, r.Marshal())
	})
}

// Invite mints an invitation (DESIGN.md §3.1, §9.5). The returned value's
// [auth.Invite.URL] is the shareable string, secret half included; everything
// else about it is safe to log.
//
// The invitation is stored on this device so that this device can admit the
// enrollment that redeems it. Its private half is deliberately not stored —
// local/membership.go's putInvite says why — so the URL returned here is the only
// copy of the secret that will ever exist. An invitation whose URL was lost is
// replaced by minting another.
//
// It emits no operation. §9.5 defines no `auth.invite` kind, and the fact worth
// replicating is the enrollment rather than the offer; the cost is that a third
// peer cannot yet verify an enrollment against an invitation it never saw. That
// is the deferral this file's comment names.
//
// # The address
//
// An invitation carries the issuing device's transport ticket (§4.5: "the invite
// carries both the capability and the iroh ticket (§9.5), so this is the whole
// pairing flow"), and asking for one binds the endpoint — [Workspace.Ticket]
// documents that, and asking to be reachable is asking for a socket. A build with
// no native transport has no socket to offer, and that is the one failure this
// tolerates: the invitation is minted without an address and the omission is
// logged, because a capability with no way to reach the issuer is still a
// capability and refusing to mint one would make invitations unusable in every
// default build. Any other failure to bind is returned, since an application that
// could have been reachable and silently was not is the case a warning gets
// scrolled past.
func (w *Workspace) Invite(ctx context.Context, o auth.InviteOptions) (auth.Invite, error) {
	if o.Expires < 0 {
		return auth.Invite{}, fmt.Errorf("local: an invitation cannot expire %s ago", -o.Expires)
	}
	o = o.WithDefaults()

	ticket, err := w.Ticket(ctx)
	if err != nil {
		if !noTransport(err) {
			return auth.Invite{}, fmt.Errorf(
				"local: an invitation carries this device's address (DESIGN.md §4.5, §9.5): %w", err)
		}
		w.impl.log.Info("minting an invitation with no address: this build has no native transport",
			slog.String("action", "rebuild with -tags iroh, or hand the joining device an address another way"))
		ticket = ""
	}

	var inv auth.Invite
	if err := w.impl.commit(ctx, func(tx *Tx) error {
		cert, err := tx.issuerCert()
		if err != nil {
			return err
		}
		notAfter, err := expiryHLC(tx.hlc, o.Expires)
		if err != nil {
			return err
		}
		// auth.Mint refuses to confer more than the certificate holds, which is
		// the delegation rule as bytes; whether this device *still* holds it is
		// asked again, of the membership view, when an enrollment arrives.
		inv, err = auth.Mint(oplog.WorkspaceID(w.impl.id), o, notAfter,
			string(ticket), cert, w.impl.signingKey)
		if err != nil {
			return err
		}
		return putInvite(tx, inv, tx.hlc, o.Label)
	}); err != nil {
		// Never a half-minted invitation: the caller gets the secret half or an
		// error, and an invitation whose row did not commit is one this device
		// could not admit an enrollment against.
		return auth.Invite{}, err
	}
	return inv, nil
}

// RevokeInvite invalidates future enrollments against an invitation
// (DESIGN.md §3.1, §9.5: "revoking an invite is a `Revoke` on `invite_pub`").
//
// It is an ordinary revocation of an ordinary key, which is what ROADMAP decision
// 5 bought: an invitation and a replica are both 32 bytes of ed25519 and
// revocation means the same thing for both. Enrollments already applied stand —
// the devices are in, and expelling them is [Workspace.RevokeDevice] naming each
// one.
func (w *Workspace) RevokeInvite(ctx context.Context, id auth.InviteID) error {
	return w.impl.commit(ctx, func(tx *Tx) error {
		inv, ok, err := loadInvite(tx.ctx, tx.Read(), tx.ws.id, id)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("local: %w: invitation %s in workspace %s",
				ErrNotFound, id, tx.ws.id.Short())
		}
		v := auth.Revoke{Subject: inv.Pub, Effective: auth.HLC(tx.hlc)}
		return tx.emitMembership(KindAuthRevoke, v.Marshal())
	})
}

// Invites lists the invitations this replica holds (DESIGN.md §3.1, and the
// source for `allons inspect invites`).
//
// It returns [auth.InviteRef] and not [auth.Invite]: no public key, no signed
// body, no secret. A list of these renders into a page without handing out what
// it describes, which a list of invitations would.
//
// `Uses` is what *this* replica has observed, per §9.5's "once they have observed
// that many". A partitioned peer sees fewer, and the honest number is the one we
// hold rather than a total nobody can know.
func (w *Workspace) Invites(ctx context.Context) ([]auth.InviteRef, error) {
	rows, err := w.impl.store.Read().QueryContext(ctx,
		`SELECT i.invite_id, i.role, i.not_after, i.max_uses, i.issued_by, i.issued_hlc, i.label,
		        (SELECT COUNT(*) FROM membership_history h
		          WHERE h.workspace_id = i.workspace_id
		            AND h.invite_id = i.invite_id AND h.kind = ?),
		        EXISTS (SELECT 1 FROM revocations r
		                 WHERE r.workspace_id = i.workspace_id AND r.replica_id = i.invite_pub)
		   FROM invites i
		  WHERE i.workspace_id = ?
		  ORDER BY i.issued_hlc DESC`, auth.KindEnroll, w.impl.id)
	if err != nil {
		return nil, fmt.Errorf("local: list invitations: %w", err)
	}
	defer rows.Close()

	var out []auth.InviteRef
	for rows.Next() {
		var (
			ref             auth.InviteRef
			id, issuedBy    []byte
			role, notAfter  int64
			maxUses, issued int64
			label           sql.NullString
			uses, revoked   int
		)
		if err := rows.Scan(&id, &role, &notAfter, &maxUses, &issuedBy, &issued, &label,
			&uses, &revoked); err != nil {
			return nil, fmt.Errorf("local: read an invitation: %w", err)
		}
		if role < 0 || !auth.Role(role).Valid() {
			return nil, fmt.Errorf("local: invitation %x holds role %d, and this build defines 0..%d",
				id, role, auth.RoleOwner)
		}
		copy(ref.ID[:], id)
		copy(ref.IssuedBy[:], issuedBy)
		ref.Role = auth.Role(role)
		ref.NotAfter = auth.HLC(notAfter)
		ref.MaxUses = uint32(maxUses)
		ref.IssuedHLC = auth.HLC(issued)
		ref.Label = label.String
		ref.Uses = uses
		ref.Revoked = revoked != 0
		out = append(out, ref)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("local: list invitations: %w", err)
	}
	return out, nil
}

// Members lists who holds a capability now (DESIGN.md §3.1).
//
// It reads `members`, which is a snapshot of the present and cannot answer a
// question about the past: a device revoked yesterday has no row, and whether it
// was authorized to write last week is a question for membership_history and
// local/auth. Authorization never reads this table, for that reason.
func (w *Workspace) Members(ctx context.Context) ([]auth.Member, error) {
	rows, err := w.impl.store.Read().QueryContext(ctx,
		`SELECT replica_id, user_id, role, not_before, not_after, granted_by, granted_hlc, cert
		   FROM members
		  WHERE workspace_id = ?
		  ORDER BY role DESC, replica_id`, w.impl.id)
	if err != nil {
		return nil, fmt.Errorf("local: list members: %w", err)
	}
	defer rows.Close()

	var out []auth.Member
	for rows.Next() {
		var (
			m                     auth.Member
			replica, user, issuer []byte
			role, notBefore, hlc  int64
			notAfter              sql.NullInt64
		)
		if err := rows.Scan(&replica, &user, &role, &notBefore, &notAfter,
			&issuer, &hlc, &m.Cert); err != nil {
			return nil, fmt.Errorf("local: read a member: %w", err)
		}
		if role < 0 || !auth.Role(role).Valid() {
			return nil, fmt.Errorf("local: member %x holds role %d, and this build defines 0..%d",
				replica, role, auth.RoleOwner)
		}
		copy(m.ReplicaID[:], replica)
		copy(m.UserID[:], user)
		copy(m.GrantedBy[:], issuer)
		m.Role = auth.Role(role)
		m.NotBefore = auth.HLC(notBefore)
		m.NotAfter = auth.HLC(notAfter.Int64)
		m.GrantedHLC = auth.HLC(hlc)
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("local: list members: %w", err)
	}
	return out, nil
}

// Enroll redeems an invitation from this device (DESIGN.md §9.5).
//
// This is §9.5's redemption, and the signature it produces is the mechanism's
// whole reason for existing: the envelope is signed by this device's own replica
// key, which proves possession of that key and confers nothing, and the payload
// is signed by the *invitation's* private key, which is what an admin delegated.
// A peer holding the invitation can check both halves from bytes alone. **No
// admin needs to be online**, and none is consulted here.
//
// It takes an [auth.Invite] with its secret half present — the part of the URL
// after the `#`, which auth.ParseInvite fills in. A public invitation cannot be
// redeemed, which is exactly the property that makes it safe to show one.
//
// What it does not do is *obtain* the workspace. This device must already hold a
// copy of the log it is enrolling into; DESIGN.md §3.1's
// `App.JoinWorkspace(ctx, invite)` is the call that would create the database,
// dial the address in the invitation, and then do this — and it does not exist
// yet. Reported rather than invented here, because it belongs to `App` and to the
// sync engine rather than to a workspace that is already open.
func (w *Workspace) Enroll(ctx context.Context, inv auth.Invite) error {
	if inv.Workspace != oplog.WorkspaceID(w.impl.id) {
		return fmt.Errorf("local: the invitation is for workspace %s and this is %s",
			inv.Workspace.Short(), w.impl.id.Short())
	}
	if len(inv.Priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("local: invitation %s carries no secret half — redeeming needs the "+
			"part of the URL after the '#', which auth.ParseInvite reads when it is there", inv.ID)
	}
	if err := inv.Verify(); err != nil {
		return fmt.Errorf("local: invitation %s: %w", inv.ID, err)
	}
	return w.impl.commit(ctx, func(tx *Tx) error {
		// Stored first, and in this transaction, because the enrollment is
		// authorized and reduced inside it: auth.Authorize resolves the role from
		// the invitation, and the reducer reads it again to record which
		// invitation let this device in. A view built over the transaction handle
		// sees this write (local/membership.go).
		if err := putInvite(tx, inv, tx.hlc, ""); err != nil {
			return err
		}
		e := auth.Enroll{
			InviteID:  inv.ID,
			ReplicaID: auth.ReplicaID(tx.ws.replicaID),
			UserID:    auth.UserID(tx.ws.userID),
		}
		copy(e.InviteSig[:], ed25519.Sign(inv.Priv, e.SigningInput(oplog.WorkspaceID(tx.ws.id))))
		return tx.emitMembership(KindAuthEnroll, e.Marshal())
	})
}

// ── the two things every membership command needs ───────────────────────────

// issuerCert is this device's own capability, as bytes an operation can carry.
//
// A grant and an invitation both carry the issuer's certificate so that a peer
// can see the key which signed them held the authority it exercised, without
// walking the membership log first (local/auth/cert.go). Nothing issues this
// device such a certificate: `members.cert` holds the certificate the *granter*
// carried, not one about the subject, and DESIGN describes no operation that
// mints a capability certificate for somebody else. So it is self-signed,
// asserting the role the membership view already resolves for this key at this
// transaction's HLC.
//
// That is safe, and it is safe for a reason worth stating rather than assuming: a
// self-signed certificate is a claim and never a capability. auth.authorizeGrant
// reads the role of a grant's author out of the membership view, not out of the
// certificate it carries, and the certificate only bounds what may be conferred
// from bytes alone — which is why a stranger who mints one naming itself owner
// still confers nothing (auth's TestASelfSignedCertificateStillConfersNothingOnAStranger).
// The founding grant's certificate is self-signed for the whole life of the
// workspace for the same structural reason: nobody outranks the owner, so nobody
// can ever issue it a different one.
//
// The window is [0, ∞), the same three zeroes foundWorkspace explains: a
// certificate that opened at "now" would fail to cover an operation whose HLC
// sorts below it, and one that expired would expire with no mechanism anywhere
// to renew it (DESIGN.md §9.4 specifies none).
func (tx *Tx) issuerCert() (auth.Cert, error) {
	w := tx.ws
	view := newMembershipView(tx.ctx, tx.sqlTx, w.id)
	role, held := view.RoleAt(auth.SubjectKey(w.replicaID), auth.HLC(tx.hlc))
	if err := view.Err(); err != nil {
		return auth.Cert{}, err
	}
	if !held {
		return auth.Cert{}, Reject(ReasonUnauthorized, fmt.Sprintf(
			"this device (%s) holds no capability in workspace %s, so it cannot confer one",
			w.replicaID.Short(), w.id.Short()))
	}
	cert := auth.Cert{
		Workspace:   oplog.WorkspaceID(w.id),
		Subject:     auth.SubjectKey(w.replicaID),
		SubjectUser: auth.UserID(w.userID),
		Role:        role,
	}
	if err := cert.Sign(w.signingKey); err != nil {
		return auth.Cert{}, fmt.Errorf("local: sign this device's capability: %w", err)
	}
	return cert, nil
}

// emitMembership emits one `auth.*` operation and refuses to report success for
// an operation the pipeline did not admit.
//
// tx.emitAny reaches tx.apply, which answers with three dispositions and turns
// only one of them into an error. Forbid rejects and returns one. Quarantine
// stores the operation unapplied and returns *nil*, which is right for an inbound
// operation — the grant that authorizes it may still arrive, and ROADMAP decision
// 1 keeps it for that — and wrong for an operation this device is authoring right
// now, where the author would learn that nothing happened only by noticing that
// nothing happened.
//
// So the disposition is read back from the row. That is not a second
// authorization decision: nothing here re-asks who may do what, it reports what
// tx.apply already decided. Returning an error rolls the caller's transaction
// back, so the unadmitted operation is not stored and never replicates, and it
// costs no sequence number — nextSeq is allocated inside the same transaction, so
// the rollback takes it with it and leaves no permanent hole for anti-entropy to
// re-request forever.
//
// The shape this wants is for tx.emitAny to return its ApplyResult, which it
// discards. local/emit.go belongs to another unit, so the one-line change is
// reported rather than made.
func (tx *Tx) emitMembership(kind string, payload []byte) error {
	id, err := tx.emitAny(kind, payload)
	if err != nil {
		return err
	}

	var applied int
	if err := tx.QueryRow(`SELECT applied FROM ops WHERE op_id = ?`, id).Scan(&applied); err != nil {
		return fmt.Errorf("local: read back the %s this device just authored: %w", kind, err)
	}
	if applied == 1 {
		return nil
	}
	return Reject(ReasonUnauthorized, fmt.Sprintf(
		"%s was authored and not admitted: this device (%s) holds %s in workspace %s",
		kind, tx.ws.replicaID.Short(), tx.roleHeld(), tx.ws.id.Short()))
}

// roleHeld renders what this device holds, for the sentence emitMembership
// prints. It is display and never a decision — the decision was tx.apply's — so a
// view that cannot be read says so rather than failing a command that has already
// failed.
func (tx *Tx) roleHeld() string {
	view := newMembershipView(tx.ctx, tx.sqlTx, tx.ws.id)
	role, held := view.RoleAt(auth.SubjectKey(tx.ws.replicaID), auth.HLC(tx.hlc))
	switch {
	case view.Err() != nil:
		return "an unreadable capability"
	case !held:
		return "no capability"
	default:
		return role.String()
	}
}

// expiryHLC turns a lifetime into the HLC an invitation expires at.
//
// local/auth has no clock by design — expiry is compared against operation HLCs
// (DESIGN.md §9.3 rule 5) and never against the wall clock — so the conversion
// belongs to whoever owns the workspace's clock, which is here. The reading is
// the transaction's own, so an invitation minted in a transaction expires a fixed
// distance from that transaction rather than from whenever this function was
// reached.
func expiryHLC(at HLC, d time.Duration) (auth.HLC, error) {
	ms := uint64(d.Milliseconds())
	if ms == 0 {
		// Below one millisecond the packed reading does not move, and an
		// invitation whose not_after equals the moment it was minted is dead on
		// arrival rather than short-lived. Refusing beats minting one.
		return 0, fmt.Errorf("local: an invitation lifetime of %s is below the clock's "+
			"millisecond resolution", d)
	}
	wall := at.Wall()
	if wall+ms < wall {
		return 0, fmt.Errorf("local: an invitation lifetime of %s overflows the clock", d)
	}
	return auth.HLC(PackHLC(wall+ms, 0)), nil
}
