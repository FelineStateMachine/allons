package auth

import (
	"crypto/ed25519"
	"fmt"
)

// The payloads of the seven `auth.*` operations (DESIGN.md §9.2).
//
// Membership is not a side channel: each of these is the body of an ordinary
// operation in the ordinary log, signed by the ordinary envelope signature and
// verified by the ordinary pipeline. What the envelope's signature already
// proves is therefore not repeated here — every payload below is authenticated
// as having come from `op.replica_id` before anything in this file looks at it
// (DESIGN.md §7.4 step 3 precedes step 5).
//
// The extra signatures that *are* here exist because something other than the
// author has to consent, and the proof has to survive being copied out of the
// envelope into `membership_history.cert`:
//
//	Enroll.InviteSig      the invite key, which the author holds but is not
//	Rotate.Proof          the *old* replica key, which the author is replacing
//	Transfer.PrevOwnerSig the previous owner, whose chain the author is extending
//
// Each is bound to the workspace at signing time even though the workspace id
// is not one of their fields: the verifier knows it from the envelope, so
// putting it in the signed input costs nothing on the wire and stops a
// signature harvested from one workspace being presented in another.

// MaxReason bounds `Revoke.reason`. It is prose written by an admin for an
// audit log — "laptop stolen at the airport" — and a megabyte of it is a peer
// filling our disk through a field nothing reads back.
const MaxReason = 512

// MaxCert bounds an embedded certificate. A Cert is a little over 200 bytes;
// the limit is generous enough never to bind a real one and small enough that a
// hostile `issuer_cert` cannot be the payload.
const MaxCert = 4 << 10

// ── auth.grant ──────────────────────────────────────────────────────────────

// Grant confers a role on a subject until an optional expiry (DESIGN.md §9.2).
//
// IssuerCert is the *granter's own* capability, not a certificate over the
// subject. The grant's own authenticity is the envelope signature; what the
// carried certificate adds is that the key which signed the envelope can be
// seen to have held the authority it exercised, from the operation's own bytes,
// without first walking the membership log. It is also what makes the
// self-signed root expressible: see [Authorize].
type Grant struct {
	Subject     SubjectKey // field 1, §9.2 `subject_replica`
	SubjectUser UserID     // field 2
	Role        Role       // field 3
	NotBefore   HLC        // field 4
	NotAfter    HLC        // field 5, zero = no expiry
	IssuerCert  []byte     // field 6, a marshalled Cert
}

var grantWire = []int{
	grantSubject - 1:     wireBytes,
	grantSubjectUser - 1: wireBytes,
	grantRole - 1:        wireVarint,
	grantNotBefore - 1:   wireVarint,
	grantNotAfter - 1:    wireVarint,
	grantIssuerCert - 1:  wireBytes,
}

// Marshal encodes the grant.
func (g Grant) Marshal() []byte {
	n := sizeBytesField(len(g.Subject)) +
		sizeBytesField(len(g.SubjectUser)) +
		sizeVarintField(uint64(g.Role)) +
		sizeVarintField(uint64(g.NotBefore)) +
		sizeVarintField(uint64(g.NotAfter)) +
		sizeBytesField(len(g.IssuerCert))

	b := make([]byte, 0, n)
	b = appendBytesField(b, grantSubject, g.Subject[:])
	b = appendBytesField(b, grantSubjectUser, g.SubjectUser[:])
	b = appendVarintField(b, grantRole, uint64(g.Role))
	b = appendVarintField(b, grantNotBefore, uint64(g.NotBefore))
	b = appendVarintField(b, grantNotAfter, uint64(g.NotAfter))
	b = appendBytesField(b, grantIssuerCert, g.IssuerCert)
	return b
}

// UnmarshalGrant decodes a grant payload.
func UnmarshalGrant(b []byte) (Grant, error) {
	var g Grant
	err := scan(KindGrant, b, grantWire, func(num int, d *decoder) error {
		switch num {
		case grantSubject:
			return d.fixed(KindGrant, num, g.Subject[:])
		case grantSubjectUser:
			return d.fixed(KindGrant, num, g.SubjectUser[:])
		case grantRole:
			r, err := d.role(KindGrant, num)
			g.Role = r
			return err
		case grantNotBefore:
			v, err := d.varint()
			g.NotBefore = HLC(v)
			return err
		case grantNotAfter:
			v, err := d.varint()
			g.NotAfter = HLC(v)
			return err
		case grantIssuerCert:
			p, err := d.bytes()
			if err != nil {
				return err
			}
			if len(p) > MaxCert {
				return fmt.Errorf("%w: %s issuer_cert is %d bytes, limit %d",
					ErrMalformed, KindGrant, len(p), MaxCert)
			}
			// Copied, never aliased: the caller's buffer is usually a reused
			// read buffer and the payload outlives it.
			g.IssuerCert = append([]byte(nil), p...)
			return nil
		}
		return nil
	})
	if err != nil {
		return Grant{}, err
	}
	return g, nil
}

// Cert decodes the carried issuer certificate.
func (g Grant) Cert() (Cert, error) { return UnmarshalCert(g.IssuerCert) }

// ── auth.revoke ─────────────────────────────────────────────────────────────

// Revoke withdraws a subject's authority from an effective HLC, which may be in
// the past — the stolen-device case (DESIGN.md §9.4).
//
// There is one subject field and it is a key, not a replica id with a
// discriminator beside it. DESIGN.md §9.5 says "revoking an invite is a
// `Revoke` on `invite_pub`", and revocation means exactly the same thing for
// both: nothing signed by this key counts from `effective_hlc` onward. A
// discriminator would add a second place for two implementations to disagree
// about what one 32-byte value is, and would buy nothing — the subject either
// appears in the membership log as a replica or does not.
type Revoke struct {
	Subject   SubjectKey // field 1, §9.2 `subject_replica`
	Effective HLC        // field 2, operations at or after this HLC are invalid
	Reason    string     // field 3, for the audit record; never interpreted
}

var revokeWire = []int{
	revokeSubject - 1:   wireBytes,
	revokeEffective - 1: wireVarint,
	revokeReason - 1:    wireBytes,
}

// Marshal encodes the revocation.
func (r Revoke) Marshal() []byte {
	n := sizeBytesField(len(r.Subject)) +
		sizeVarintField(uint64(r.Effective)) +
		sizeBytesField(len(r.Reason))

	b := make([]byte, 0, n)
	b = appendBytesField(b, revokeSubject, r.Subject[:])
	b = appendVarintField(b, revokeEffective, uint64(r.Effective))
	b = appendBytesField(b, revokeReason, []byte(r.Reason))
	return b
}

// UnmarshalRevoke decodes a revocation payload.
func UnmarshalRevoke(b []byte) (Revoke, error) {
	var r Revoke
	err := scan(KindRevoke, b, revokeWire, func(num int, d *decoder) error {
		switch num {
		case revokeSubject:
			return d.fixed(KindRevoke, num, r.Subject[:])
		case revokeEffective:
			v, err := d.varint()
			r.Effective = HLC(v)
			return err
		case revokeReason:
			p, err := d.bytes()
			if err != nil {
				return err
			}
			if len(p) > MaxReason {
				return fmt.Errorf("%w: %s reason is %d bytes, limit %d",
					ErrMalformed, KindRevoke, len(p), MaxReason)
			}
			r.Reason = string(p)
			return nil
		}
		return nil
	})
	if err != nil {
		return Revoke{}, err
	}
	return r, nil
}

// ── auth.retire ─────────────────────────────────────────────────────────────

// Retire marks a replica as no longer participating, so that compaction is not
// blocked forever by a device that will not return (DESIGN.md §12.2).
//
// It is deliberate, replicated and confirmed, never automatic
// (local/vocabulary.go): "automatic retirement is how you lose someone's data
// while they are on parental leave" (DESIGN.md §12.2). The payload exists at
// v0.2.0 so that the format is fixed alongside its six siblings; the reducer
// and the compaction it unblocks are v0.5.0, per local/vocabulary.go's
// milestone map.
//
// It is not a revocation. A retired replica's past operations remain valid —
// it left, it was not expelled — which is why the two are separate kinds with
// separate effects even though their payloads look alike.
type Retire struct {
	Subject   SubjectKey // field 1
	Effective HLC        // field 2
}

var retireWire = []int{
	retireSubject - 1:   wireBytes,
	retireEffective - 1: wireVarint,
}

// Marshal encodes the retirement.
func (r Retire) Marshal() []byte {
	n := sizeBytesField(len(r.Subject)) + sizeVarintField(uint64(r.Effective))
	b := make([]byte, 0, n)
	b = appendBytesField(b, retireSubject, r.Subject[:])
	b = appendVarintField(b, retireEffective, uint64(r.Effective))
	return b
}

// UnmarshalRetire decodes a retirement payload.
func UnmarshalRetire(b []byte) (Retire, error) {
	var r Retire
	err := scan(KindRetire, b, retireWire, func(num int, d *decoder) error {
		switch num {
		case retireSubject:
			return d.fixed(KindRetire, num, r.Subject[:])
		case retireEffective:
			v, err := d.varint()
			r.Effective = HLC(v)
			return err
		}
		return nil
	})
	if err != nil {
		return Retire{}, err
	}
	return r, nil
}

// ── auth.rotate ─────────────────────────────────────────────────────────────

// Rotate replaces a replica's signing key (DESIGN.md §9.2).
//
// local/vocabulary.go states the constraint the format has to satisfy:
// "Rotation must not break the verifiability of operations the old key already
// signed." Nothing here touches those operations — the old key's signatures
// stand forever, and the membership view keeps the old replica's grants valid
// for HLCs below the rotation. Rotation adds a member; it does not rewrite one.
//
// The envelope is signed by the **new** key: the new device is announcing
// itself, so its key must be on the outside where the pipeline already checks
// it. Proof is signed by the **old** key, which is the direction
// local/vocabulary.go names ("carrying proof of possession of the old one") and
// the one that matters — anyone can generate a new keypair, and the question is
// whether the replica that already holds authority consents to move it.
type Rotate struct {
	Old   SubjectKey // field 1, the replica whose authority moves
	New   SubjectKey // field 2, the key it moves to
	Proof [64]byte   // field 3, ed25519 by Old, see Rotate.SigningInput
}

var rotateWire = []int{
	rotateOld - 1:   wireBytes,
	rotateNew - 1:   wireBytes,
	rotateProof - 1: wireBytes,
}

// Marshal encodes the rotation.
func (r Rotate) Marshal() []byte {
	n := sizeBytesField(len(r.Old)) + sizeBytesField(len(r.New)) + sizeBytesField(len(r.Proof))
	b := make([]byte, 0, n)
	b = appendBytesField(b, rotateOld, r.Old[:])
	b = appendBytesField(b, rotateNew, r.New[:])
	b = appendBytesField(b, rotateProof, r.Proof[:])
	return b
}

// UnmarshalRotate decodes a rotation payload.
func UnmarshalRotate(b []byte) (Rotate, error) {
	var r Rotate
	err := scan(KindRotate, b, rotateWire, func(num int, d *decoder) error {
		switch num {
		case rotateOld:
			return d.fixed(KindRotate, num, r.Old[:])
		case rotateNew:
			return d.fixed(KindRotate, num, r.New[:])
		case rotateProof:
			return d.fixed(KindRotate, num, r.Proof[:])
		}
		return nil
	})
	if err != nil {
		return Rotate{}, err
	}
	return r, nil
}

// SigningInput is what Proof covers: DomainRotate ‖ workspace ‖ old ‖ new.
//
// The workspace is in the input and not in the payload because the verifier
// already has it from the envelope. Leaving it out of the *signature* would
// make a proof of possession harvested from one workspace replayable in every
// other workspace the same device belongs to.
func (r Rotate) SigningInput(ws WorkspaceID) []byte {
	buf := make([]byte, 0, len(DomainRotate)+32*3)
	buf = append(buf, DomainRotate...)
	buf = append(buf, ws[:]...)
	buf = append(buf, r.Old[:]...)
	return append(buf, r.New[:]...)
}

// VerifyProof checks that the old key consented to the rotation.
func (r Rotate) VerifyProof(ws WorkspaceID) error {
	if !ed25519.Verify(ed25519.PublicKey(r.Old[:]), r.SigningInput(ws), r.Proof[:]) {
		return fmt.Errorf("%w: rotation is not signed by the old replica %s", ErrBadSignature, r.Old.Short())
	}
	return nil
}

// ── auth.transfer_owner ─────────────────────────────────────────────────────

// Transfer moves ownership (DESIGN.md §9.2, §9.3 rule 3, §9.6).
//
// "`Transfer` must carry a signature from the current owner" — and the current
// owner is also who signs the envelope, so PrevOwnerSig looks redundant until
// you ask where a chain is verified from. It is verified from
// `membership_history`, which retains a `cert` per row and not the envelope
// (0001_framework.sql:52); and it is verified during a governance fork, when
// two claimants' chains are compared side by side and the losing branch's
// operations may never have been applied here at all. A detached signature over
// (workspace, previous owner, new owner) makes a link in the chain checkable
// wherever it is copied to.
//
// Two concurrent transfers fork the chain. §9.6 contains the fork rather than
// preventing it, because it cannot be prevented; [ResolveOwner] implements the
// resolution and reports the fork.
type Transfer struct {
	NewOwner     SubjectKey // field 1
	PrevOwnerSig [64]byte   // field 2, ed25519 by the previous owner
}

var transferWire = []int{
	transferNewOwner - 1: wireBytes,
	transferPrevSig - 1:  wireBytes,
}

// Marshal encodes the transfer.
func (t Transfer) Marshal() []byte {
	n := sizeBytesField(len(t.NewOwner)) + sizeBytesField(len(t.PrevOwnerSig))
	b := make([]byte, 0, n)
	b = appendBytesField(b, transferNewOwner, t.NewOwner[:])
	b = appendBytesField(b, transferPrevSig, t.PrevOwnerSig[:])
	return b
}

// UnmarshalTransfer decodes a transfer payload.
func UnmarshalTransfer(b []byte) (Transfer, error) {
	var t Transfer
	err := scan(KindTransferOwner, b, transferWire, func(num int, d *decoder) error {
		switch num {
		case transferNewOwner:
			return d.fixed(KindTransferOwner, num, t.NewOwner[:])
		case transferPrevSig:
			return d.fixed(KindTransferOwner, num, t.PrevOwnerSig[:])
		}
		return nil
	})
	if err != nil {
		return Transfer{}, err
	}
	return t, nil
}

// SigningInput is what PrevOwnerSig covers: DomainTransfer ‖ workspace ‖
// previous owner ‖ new owner.
//
// The previous owner is in the input rather than in the payload because the
// verifier reads it from the envelope's replica_id. Signing it anyway is what
// stops the signature being lifted onto a transfer between two other keys.
func (t Transfer) SigningInput(ws WorkspaceID, prevOwner SubjectKey) []byte {
	buf := make([]byte, 0, len(DomainTransfer)+32*3)
	buf = append(buf, DomainTransfer...)
	buf = append(buf, ws[:]...)
	buf = append(buf, prevOwner[:]...)
	return append(buf, t.NewOwner[:]...)
}

// VerifyPrevOwner checks the detached signature against the key the caller
// believes was the owner.
func (t Transfer) VerifyPrevOwner(ws WorkspaceID, prevOwner SubjectKey) error {
	if !ed25519.Verify(ed25519.PublicKey(prevOwner[:]), t.SigningInput(ws, prevOwner), t.PrevOwnerSig[:]) {
		return fmt.Errorf("%w: transfer is not signed by %s", ErrBadSignature, prevOwner.Short())
	}
	return nil
}

// ── auth.enroll ─────────────────────────────────────────────────────────────

// Enroll is a device joining by redeeming an invitation (DESIGN.md §9.5).
//
// The envelope is signed by the joining replica's own fresh key, which proves
// possession of that key and nothing else — the device is not a member yet, so
// its signature carries no authority. The authority is InviteSig, made with the
// invite private key that travelled in the invitation URL. Any peer can then
// verify the pair: `sig_by_admin` on the invitation proves an admin authorised
// `invite_pub` at role R until `not_after`, and `invite_sig` here proves the
// enrolling device held the invitation. No admin needs to be online.
//
// The verifier needs the invitation itself to do that, and Enroll's four fields
// do not carry it — DESIGN.md §9.2 spells exactly these four. See
// [InviteLookup] and the report's note: how a third-party peer obtains the
// invitation is not specified anywhere in DESIGN, and this package refuses to
// invent a wire field for it.
type Enroll struct {
	InviteID  InviteID  // field 1
	ReplicaID ReplicaID // field 2, the joining device's new signing key
	UserID    UserID    // field 3, the human joining
	InviteSig [64]byte  // field 4, ed25519 by the invite key
}

var enrollWire = []int{
	enrollInviteID - 1: wireBytes,
	enrollReplica - 1:  wireBytes,
	enrollUser - 1:     wireBytes,
	enrollSig - 1:      wireBytes,
}

// Marshal encodes the enrollment.
func (e Enroll) Marshal() []byte {
	n := sizeBytesField(len(e.InviteID)) +
		sizeBytesField(len(e.ReplicaID)) +
		sizeBytesField(len(e.UserID)) +
		sizeBytesField(len(e.InviteSig))

	b := make([]byte, 0, n)
	b = appendBytesField(b, enrollInviteID, e.InviteID[:])
	b = appendBytesField(b, enrollReplica, e.ReplicaID[:])
	b = appendBytesField(b, enrollUser, e.UserID[:])
	b = appendBytesField(b, enrollSig, e.InviteSig[:])
	return b
}

// UnmarshalEnroll decodes an enrollment payload.
func UnmarshalEnroll(b []byte) (Enroll, error) {
	var e Enroll
	err := scan(KindEnroll, b, enrollWire, func(num int, d *decoder) error {
		switch num {
		case enrollInviteID:
			return d.fixed(KindEnroll, num, e.InviteID[:])
		case enrollReplica:
			return d.fixed(KindEnroll, num, e.ReplicaID[:])
		case enrollUser:
			return d.fixed(KindEnroll, num, e.UserID[:])
		case enrollSig:
			return d.fixed(KindEnroll, num, e.InviteSig[:])
		}
		return nil
	})
	if err != nil {
		return Enroll{}, err
	}
	return e, nil
}

// SigningInput is what InviteSig covers: DomainEnroll ‖ workspace ‖ invite_id ‖
// replica ‖ user. Field 4 is excluded because a signature cannot cover itself,
// and the workspace is included for the reason given on [Rotate.SigningInput].
func (e Enroll) SigningInput(ws WorkspaceID) []byte {
	buf := make([]byte, 0, len(DomainEnroll)+32+len(e.InviteID)+32+32)
	buf = append(buf, DomainEnroll...)
	buf = append(buf, ws[:]...)
	buf = append(buf, e.InviteID[:]...)
	buf = append(buf, e.ReplicaID[:]...)
	return append(buf, e.UserID[:]...)
}

// VerifyInviteSig checks the enrollment against the invitation's public key.
func (e Enroll) VerifyInviteSig(ws WorkspaceID, invitePub SubjectKey) error {
	if !ed25519.Verify(ed25519.PublicKey(invitePub[:]), e.SigningInput(ws), e.InviteSig[:]) {
		return fmt.Errorf("%w: enrollment is not signed by invite key %s", ErrBadSignature, invitePub.Short())
	}
	return nil
}

// ── auth.fork_resolved ──────────────────────────────────────────────────────

// ForkResolved clears a governance freeze (DESIGN.md §9.6).
//
// DESIGN describes the operation — "a human acknowledges, which emits
// `auth.fork_resolved` signed by the rule-determined winner; applying it clears
// the freeze mesh-wide" — and does not spell a payload, so these two fields are
// chosen here.
//
// Owner is the claimant [ResolveOwner] selected, and ChainHead is the operation
// id of the last transfer in that claimant's chain (zero when the winner is the
// workspace's original owner and no transfer applied). Together they name
// *which* fork this acknowledgement settles, so a second fork later is a second
// acknowledgement rather than a stale one being replayed to clear it.
//
// The losing branches are deliberately absent. Every transfer not on the
// winning chain is a losing branch and is derivable from the log, and DESIGN.md
// §9.6's grandfathering — capabilities granted under the losing branch remain
// valid — is a rule about what *not* to do, so it needs no list to act on. A
// field that could be derived is a field two implementations can derive
// differently.
//
// There is no signature field: the operation is "signed by the rule-determined
// winner" and the envelope signature is exactly that, checked against Owner.
type ForkResolved struct {
	Owner     SubjectKey // field 1
	ChainHead OpID       // field 2, zero when no transfer applied
}

var forkWire = []int{
	forkOwner - 1:     wireBytes,
	forkChainHead - 1: wireBytes,
}

// Marshal encodes the resolution.
func (f ForkResolved) Marshal() []byte {
	n := sizeBytesField(len(f.Owner)) + sizeBytesField(len(f.ChainHead))
	b := make([]byte, 0, n)
	b = appendBytesField(b, forkOwner, f.Owner[:])
	b = appendBytesField(b, forkChainHead, f.ChainHead[:])
	return b
}

// UnmarshalForkResolved decodes a resolution payload.
func UnmarshalForkResolved(b []byte) (ForkResolved, error) {
	var f ForkResolved
	err := scan(KindForkResolved, b, forkWire, func(num int, d *decoder) error {
		switch num {
		case forkOwner:
			return d.fixed(KindForkResolved, num, f.Owner[:])
		case forkChainHead:
			return d.fixed(KindForkResolved, num, f.ChainHead[:])
		}
		return nil
	})
	if err != nil {
		return ForkResolved{}, err
	}
	return f, nil
}
