// Package auth is the vocabulary of identity: roles, capability certificates,
// membership, invitations, and the payload formats of the seven frozen `auth.*`
// operation kinds (DESIGN.md §9).
//
// Everything here is pure. There is no SQL, no file, no socket and no clock:
// the package answers questions about bytes it is handed. That is not tidiness
// for its own sake — DESIGN.md §3.3 requires authorization to be "a pure
// function of (actor, op, membership snapshot at op.HLC)", and §9.4's
// re-evaluation pass replays that function over already-applied operations. A
// decision that consulted the wall clock or a connection would give a different
// answer on the replay than it gave on the first pass, and the two together are
// how a workspace diverges from itself.
//
// DESIGN.md §2's dependency table puts `auth` above `store`, `oplog` and
// `crdt`, and below `sync`; it must not import `transport`, `sync` or the
// `local` façade. `local` imports this package, so reaching back for its
// identifier types would close the cycle. The identifiers this package needs
// are `oplog`'s, aliased below rather than redeclared, for the reason given
// there.
//
// # The payload numbering is a one-way door
//
// The seven `auth.*` kind strings were frozen at v0.1.0
// (local/vocabulary.go), but their payloads have never existed: v0.2.0 is the
// release that puts those bytes in the field for the first time. DESIGN.md
// §10.2's rule — never reuse a `kind` string with changed payload semantics —
// therefore applies to every field number in payload.go, cert.go and invite.go
// from the moment one design partner's workspace holds one `auth.grant`. There
// is no migration for a signed format: a v0.3 build that renumbered a field
// would read a v0.2 grant as a different statement, and both would verify.
//
// So the numbering follows DESIGN.md §9.2 exactly where §9.2 spells it, and
// every departure is named at the definition with the reason it was necessary.
package auth

import (
	"encoding/hex"
	"errors"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// ── identifiers ─────────────────────────────────────────────────────────────

// The identifiers an operation carries are `oplog`'s, aliased and not
// redeclared. An alias is the same type, so an `oplog.Header` passes straight
// into the functions here with no conversion and no risk of a caller converting
// the wrong 32 bytes. `oplog` declares them for itself because it sits below
// `local`; this package sits above `oplog`, so it can simply use them.
type (
	// WorkspaceID is the BLAKE3 hash of a workspace's genesis operation.
	WorkspaceID = oplog.WorkspaceID
	// ReplicaID is one device's operation-signing ed25519 public key.
	ReplicaID = oplog.ReplicaID
	// OpID is the BLAKE3 content hash of an operation's canonical body.
	OpID = oplog.OpID
	// HLC is a hybrid logical clock reading (DESIGN.md §7.2).
	HLC = oplog.HLC
)

// SubjectKey is the 32-byte ed25519 public key a capability is about.
//
// It is an alias for [ReplicaID], not a distinct type, and that is a decision
// rather than laziness. DESIGN.md §9.5 says "revoking an invite is a `Revoke`
// on `invite_pub`", while `Revoke`'s only subject field is `subject_replica`
// (§9.2) and `MembershipView.RevokedAt` takes a `ReplicaID` (§3.3). A replica
// id and an invite public key are the same 32 bytes of the same algorithm, and
// revocation means the same thing for both: nothing signed by this key counts
// from `effective_hlc` onward. Making them distinct Go types would force a
// conversion at every call and would invite a discriminator field on the wire,
// and a discriminator is a thing two implementations can disagree about. The
// name exists to say *which* meaning is in play at a given call site; the type
// exists to say they are one lookup.
type SubjectKey = ReplicaID

// UserID is a human identity's ed25519 root public key (DESIGN.md §9.1). One
// user has many replicas: the user key signs device records and lives for
// years, the replica key signs operations and lives as long as the device.
//
// Declared here rather than aliased because `oplog` has no use for it — an
// envelope names the replica that signed it, never the human behind it.
type UserID [32]byte

// IsZero reports whether this is the zero value, which is never a real user.
func (u UserID) IsZero() bool { return u == UserID{} }

// String returns the 64-character hexadecimal form.
func (u UserID) String() string { return hex.EncodeToString(u[:]) }

// Short returns the first four bytes in hexadecimal, which is what belongs in a
// log line.
func (u UserID) Short() string { return hex.EncodeToString(u[:4]) }

// Identity is who this installation is (DESIGN.md §3.1, `App.Identity`).
//
// Two of DESIGN.md §9.1's five identities are visible to an application: the
// human and the device. The iroh endpoint key is deliberately absent — it
// authenticates a *connection*, not a member, and surfacing it here would
// invite an author to treat reachability as membership, which is the confusion
// §9.1's table exists to prevent.
type Identity struct {
	// UserID is the human's root public key, one per installation.
	UserID UserID
	// ReplicaID is this device's operation-signing key for the workspace in
	// hand. It is per-workspace: a device that belongs to two workspaces is
	// two members, and revoking it from one says nothing about the other.
	ReplicaID ReplicaID
	// Device is the human-readable label shown in the members list and in
	// `allons inspect` — "Dana's laptop". It is local, never signed, and never
	// authoritative.
	Device string
}

// ── domain separation ───────────────────────────────────────────────────────

// Domain separation strings, frozen with the payload formats.
//
// `oplog` establishes the pattern and the reason (DESIGN.md §7.1): a value
// signed as one kind of statement must never be replayable as another. Each
// string below prefixes exactly one signature input, so a capability
// certificate cannot be presented as an invitation, an invitation cannot be
// presented as an enrollment, and none of them can be presented as an
// operation envelope — `oplog.DomainSig` is a fourth, disjoint prefix.
//
// Changing any of these invalidates every signature this package has produced.
const (
	// DomainCert prefixes a capability certificate's signature input.
	DomainCert = "allons.cert.v1"

	// DomainInvite prefixes the `sig_by_admin` input over an invitation
	// (DESIGN.md §9.5).
	DomainInvite = "allons.invite.v1"

	// DomainEnroll prefixes the `invite_sig` input over an enrollment. It is
	// signed by the invite key, never by an admin, which is what lets a join
	// succeed with no admin online (DESIGN.md §9.5).
	DomainEnroll = "allons.enroll.v1"

	// DomainRotate prefixes the `proof_of_possession` input over a key
	// rotation. The proof is signed by the *old* key: local/vocabulary.go's
	// KindAuthRotate says the operation carries "proof of possession of the old
	// one", so the new key announces itself in the envelope and the old key
	// consents in the payload.
	DomainRotate = "allons.rotate.v1"

	// DomainTransfer prefixes the `prev_owner_sig` input over an ownership
	// transfer (DESIGN.md §9.3 rule 3).
	DomainTransfer = "allons.transfer.v1"

	// DomainInviteID prefixes the derivation of an invite id from its public
	// key. See [NewInviteID].
	DomainInviteID = "allons.invite.id.v1"
)

// ── operation kinds ─────────────────────────────────────────────────────────

// The `auth.*` kind strings, frozen at v0.1.0.
//
// local/vocabulary.go is the authority for these and carries the reasoning;
// they are repeated here because this package sits below `local` and cannot
// import it, and because the functions in policy.go must branch on them. Two
// spellings of a frozen string are a risk a comment cannot remove — a test in
// package `local`, which can see both, should assert they are equal, and does
// not exist yet because nothing in `local` imports this package until the apply
// path lands.
const (
	KindGrant         = "auth.grant"
	KindRevoke        = "auth.revoke"
	KindRetire        = "auth.retire"
	KindRotate        = "auth.rotate"
	KindTransferOwner = "auth.transfer_owner"
	KindEnroll        = "auth.enroll"
	KindForkResolved  = "auth.fork_resolved"
)

// authKinds is the set the payload decoder and the policy switch on. A map
// rather than a prefix test where the exact kind matters: `auth.grant.v2` has
// the prefix and is not one of these.
var authKinds = map[string]bool{
	KindGrant:         true,
	KindRevoke:        true,
	KindRetire:        true,
	KindRotate:        true,
	KindTransferOwner: true,
	KindEnroll:        true,
	KindForkResolved:  true,
}

// IsAuthKind reports whether a kind is one of the seven membership operations.
func IsAuthKind(kind string) bool { return authKinds[kind] }

// ── errors ──────────────────────────────────────────────────────────────────

// The error vocabulary is four words wide, and each one is a different decision
// for whoever catches it: malformed bytes never made it far enough to attribute
// to anyone, a bad signature is an attack or a corrupt peer, an expired
// capability was legitimate yesterday, and a forbidden action was made by
// someone who exists and may not do that.
var (
	// ErrMalformed means the bytes are not the message they claim to be: bad
	// framing, an unknown field, the wrong wire type, a field out of order, a
	// repeated field, a missing field, or trailing data. Wrap it with detail;
	// match on it.
	ErrMalformed = errors.New("auth: malformed message")

	// ErrBadSignature means an ed25519 signature does not verify under the key
	// the message itself names. It is distinguishable from ErrMalformed
	// because a decode failure is a broken pipe and this is a broken claim.
	ErrBadSignature = errors.New("auth: signature does not verify")

	// ErrExpired means a capability's window does not cover the moment being
	// asked about. That moment is an operation's HLC, never the wall clock
	// (DESIGN.md §9.3 rule 5).
	ErrExpired = errors.New("auth: the capability does not cover that moment")

	// ErrForbidden means the actor exists, is not revoked, and may not do this
	// — and no operation that could later arrive would change the answer. It
	// is the one policy failure [Authorize] turns into a hard refusal rather
	// than a quarantine; see [Decision].
	ErrForbidden = errors.New("auth: forbidden")

	// ErrNotPermitted means the actor's role does not reach this operation.
	// Unlike ErrForbidden it is provisional: a grant raising the actor's role,
	// authored before this operation and not yet delivered, would make the
	// same call succeed. That is why it quarantines.
	ErrNotPermitted = errors.New("auth: this role may not emit that kind")
)
