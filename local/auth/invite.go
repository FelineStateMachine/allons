package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"strings"
	"time"

	"lukechampine.com/blake3"
)

// Invitations (DESIGN.md §9.5).
//
// An invitation is a delegated capability *keypair*, not a token an admin must
// be online to validate. The admin signs "invite_pub may join at role R until
// not_after" and hands over the matching private key; the joining device signs
// its own enrollment with that private key. Any peer can then check both halves
// from bytes alone, which is the property the whole feature exists for: joining
// works when the person who invited you is asleep.
//
// The consequences DESIGN.md §9.5 says to document loudly, documented loudly:
//
//   - It is a **bearer capability**. Anyone who has the URL can join at role R
//     until it expires. There is no "only Dana can use this".
//   - **Single use is not enforceable.** MaxUses is advisory: peers refuse
//     enrollments beyond it once they have observed that many, which converges
//     but does not prevent a concurrent overuse across a partition. First-use
//     wins is unresolvable without an online authority, and there is not one.
//   - **Default expiry is 24 hours and default role is reader.** Admins opt
//     into longer or higher, deliberately, one call at a time.
//   - Revoking an invitation is an ordinary [Revoke] on its public key, which
//     invalidates future enrollments and nothing already applied.

// The token format, frozen at v0.2.0:
//
//	allons-invite:v1:<base32(Invite)>#<base32(invite_priv seed)>
//
// DESIGN.md §9.5 spells that string. local/pairing explains why v0.1.0 was not
// allowed to use it and left it unclaimed: a token under this name carrying
// different fields would be exactly the payload-semantics reuse
// local/vocabulary.go forbids. This is the definition it was reserved for.
const (
	// Scheme is the URI-ish prefix, so that a string in a chat log is
	// identifiable as an allons invitation without being decoded.
	Scheme = "allons-invite"
	// Version is this format's version. [ParseInvite] refuses any other, by
	// name, so a v0.3 token pasted into a v0.2 build says so instead of
	// failing as gibberish.
	Version = "v1"
)

const invitePrefix = Scheme + ":" + Version + ":"

// encoding is base32 without padding, matching the shape DESIGN.md §9.5 uses
// and local/pairing's choice for the same reasons: it survives being read
// aloud, double-clicked, and passed through a chat client that would eat a `+`
// or a `/`.
var encoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// MaxInviteLen bounds a pasted token before any decode. The input is untrusted
// and arrives before anything has been authenticated, so a hostile paste costs
// a length check rather than a base32 allocation.
const MaxInviteLen = 8 << 10

// MaxTicketLen bounds the transport ticket carried in an invitation. An iroh
// ticket with a relay URL and a handful of direct addresses is a few hundred
// bytes.
const MaxTicketLen = 2 << 10

// DefaultInviteLifetime is DESIGN.md §9.5's "default expiry is 24 hours": long
// enough for "I will set up the other laptop this evening" and short enough
// that a link forgotten in a message thread is dead before it is rediscovered.
const DefaultInviteLifetime = 24 * time.Hour

// DefaultCapabilityLifetime is DESIGN.md §9.4's "default 90 days, renewed
// automatically while healthy" — the bound on how long a stolen device keeps
// writing into a partition it controls, which is the only mitigation available
// when there is no online authority to ask.
//
// This package fixes the constant and evaluates the window. Nothing renews
// anything: DESIGN describes automatic renewal in one clause and specifies
// neither what "healthy" means, nor who signs a renewal, nor what happens to a
// device offline past ninety days. Shipping expiry without renewal would lock
// out the long-offline device that DESIGN.md §12.2 is explicitly careful about,
// so the two have to arrive together and neither is in this unit.
const DefaultCapabilityLifetime = 90 * 24 * time.Hour

// ── the invite id ───────────────────────────────────────────────────────────

// InviteID names one invitation. It appears in `Enroll.invite_id` and, per
// DESIGN.md §9.5, in the `membership_history` row of every enrollment, so that
// "who let this device in" is always answerable.
//
// It is *derived* from the invitation's public key rather than drawn at random.
// DESIGN.md §9.5 lists `invite_id` and `invite_pub` as separate fields and both
// are on the wire, but two independent values are two values that can disagree:
// an enrollment naming id X signed by the key of invitation Y is a question
// nobody should have to answer. Derivation makes that state unrepresentable —
// [Invite.Verify] recomputes it — and removes a random draw from the minting
// path.
type InviteID [16]byte

// NewInviteID derives the identifier of the invitation with this public key.
func NewInviteID(pub SubjectKey) InviteID {
	h := blake3.New(32, nil)
	h.Write([]byte(DomainInviteID))
	h.Write(pub[:])
	var id InviteID
	copy(id[:], h.Sum(nil))
	return id
}

// IsZero reports whether this is the zero value, which is never a real invite.
func (i InviteID) IsZero() bool { return i == InviteID{} }

// String returns the lower-case base32 form: short enough to name in a CLI
// argument, and the same alphabet as the token it came from.
func (i InviteID) String() string { return strings.ToLower(encoding.EncodeToString(i[:])) }

// ── options ─────────────────────────────────────────────────────────────────

// InviteOptions is the author-facing surface of `Workspace.Invite`
// (DESIGN.md §3.1). Its zero value is the safe invitation: a reader, for
// twenty-four hours, with no usage cap.
type InviteOptions struct {
	// Role the invitation confers. Zero is RoleReader, which is both the zero
	// value and DESIGN.md §9.5's default — an admin who forgets this field
	// gives away the least, not the most.
	Role Role
	// Expires is the lifetime; zero means DefaultInviteLifetime.
	Expires time.Duration
	// MaxUses is advisory (§9.5). Zero means unbounded, which is the honest
	// default: a cap that cannot be enforced across a partition should not be
	// the thing an admin quietly relies on.
	MaxUses int
	// Label is shown in `allons inspect invites`. It is local to the issuing
	// device and never travels: it is not in DESIGN.md §9.5's field list, and
	// "Dana's laptop" is a note to oneself, not a claim to replicate.
	Label string
}

// WithDefaults returns the options with DESIGN.md §9.5's defaults filled in.
func (o InviteOptions) WithDefaults() InviteOptions {
	if o.Expires == 0 {
		o.Expires = DefaultInviteLifetime
	}
	return o
}

// ── the invitation ──────────────────────────────────────────────────────────

// Invite is one invitation: DESIGN.md §9.5's seven fields, plus the two named
// below.
//
// Priv is the secret half and never crosses the wire in the encoded body — it
// travels after the URL fragment, which is the point of putting it there.
type Invite struct {
	Workspace  WorkspaceID // field 1
	ID         InviteID    // field 2, derived from Pub, see NewInviteID
	Pub        SubjectKey  // field 3, the delegated capability key
	Role       Role        // field 4
	NotAfter   HLC         // field 5, an invitation always expires
	IssuerCert []byte      // field 6, the issuing admin's own marshalled Cert
	AdminSig   [64]byte    // field 7, ed25519 by the admin over fields 1-6, 8, 9

	// MaxUses is field 8, and it is an eighth field on a payload DESIGN.md
	// §9.5 spells with seven. It is here because §9.5's own prose requires it
	// on the wire: "peers refuse enrollments beyond it once they have observed
	// that many, which converges but does not prevent a concurrent overuse."
	// A peer cannot refuse against a number it has never seen, and a cap kept
	// only on the issuing device converges on nothing — it is not even
	// checkable by the second device that redeems the link. Either the field
	// exists or the sentence is false. Zero means unbounded.
	MaxUses uint32

	// Ticket is field 9: the iroh ticket of the issuing device — endpoint id,
	// relay, direct addresses. DESIGN.md §9.5's format block lists it as part
	// of what is handed over ("+ iroh ticket … for the issuing device") and
	// §4.5, the compile-checked contract, states it outright: "the invite
	// carries both the capability and the iroh ticket (§9.5), so this is the
	// whole pairing flow." A joining device has nothing else to dial.
	//
	// It is inside the signature rather than beside it. An unsigned field in a
	// signed structure is precisely what local/oplog/wire.go refuses to accept
	// — it would let anyone who relays the link redirect the joiner to a host
	// of their choosing while the capability still verified. The cost is that
	// an invitation does not survive the issuer changing address, and with a
	// default lifetime of twenty-four hours that cost is small.
	//
	// It is a string rather than a transport.Ticket because DESIGN.md §2
	// forbids this package from importing `transport`.
	Ticket string

	// Priv is the invitation's private key. It is present on the device that
	// minted the invitation and on the device that parsed a URL carrying the
	// fragment, and absent everywhere else — a peer verifying somebody else's
	// enrollment needs Pub and nothing more.
	//
	// It is never marshalled. [Invite.URL] is the only method that emits it,
	// and [Invite.String] deliberately does not, so an invitation logged with
	// %v does not put a bearer credential in a log file.
	Priv ed25519.PrivateKey
}

var inviteWire = []int{
	inviteWorkspace - 1: wireBytes,
	inviteID - 1:        wireBytes,
	invitePub - 1:       wireBytes,
	inviteRole - 1:      wireVarint,
	inviteNotAfter - 1:  wireVarint,
	inviteCert - 1:      wireBytes,
	inviteAdminSig - 1:  wireBytes,
	inviteMaxUses - 1:   wireVarint,
	inviteTicket - 1:    wireBytes,
}

// canonical is what AdminSig covers: every field except 7, in ascending order.
//
// Note what that means for field 8. `max_uses` has a higher field number than
// the signature that covers it, because it was added after §9.5's seven were
// numbered — and it is covered all the same, because the signed body is "every
// field but the signature" rather than "every field before the signature". A
// cap outside the signature would be a cap anyone relaying the link could
// raise. The same applies to the ticket at field 9.
func (i Invite) canonical() []byte {
	n := sizeBytesField(len(i.Workspace)) +
		sizeBytesField(len(i.ID)) +
		sizeBytesField(len(i.Pub)) +
		sizeVarintField(uint64(i.Role)) +
		sizeVarintField(uint64(i.NotAfter)) +
		sizeBytesField(len(i.IssuerCert)) +
		sizeVarintField(uint64(i.MaxUses)) +
		sizeBytesField(len(i.Ticket))

	b := make([]byte, 0, n)
	b = appendBytesField(b, inviteWorkspace, i.Workspace[:])
	b = appendBytesField(b, inviteID, i.ID[:])
	b = appendBytesField(b, invitePub, i.Pub[:])
	b = appendVarintField(b, inviteRole, uint64(i.Role))
	b = appendVarintField(b, inviteNotAfter, uint64(i.NotAfter))
	b = appendBytesField(b, inviteCert, i.IssuerCert)
	b = appendVarintField(b, inviteMaxUses, uint64(i.MaxUses))
	b = appendBytesField(b, inviteTicket, []byte(i.Ticket))
	return b
}

// Marshal encodes the invitation's public half — everything but Priv — in
// ascending field order. This is the body of the URL.
func (i Invite) Marshal() []byte {
	// Fields 1 to 6 come from canonical, then 7, then 8 and 9. Rebuilding
	// rather than splicing keeps the ascending-order rule visible in one
	// place: an encoder that emitted 8 before 7 would produce something this
	// package's own decoder refuses.
	n := sizeBytesField(len(i.Workspace)) +
		sizeBytesField(len(i.ID)) +
		sizeBytesField(len(i.Pub)) +
		sizeVarintField(uint64(i.Role)) +
		sizeVarintField(uint64(i.NotAfter)) +
		sizeBytesField(len(i.IssuerCert)) +
		sizeBytesField(len(i.AdminSig)) +
		sizeVarintField(uint64(i.MaxUses)) +
		sizeBytesField(len(i.Ticket))

	b := make([]byte, 0, n)
	b = appendBytesField(b, inviteWorkspace, i.Workspace[:])
	b = appendBytesField(b, inviteID, i.ID[:])
	b = appendBytesField(b, invitePub, i.Pub[:])
	b = appendVarintField(b, inviteRole, uint64(i.Role))
	b = appendVarintField(b, inviteNotAfter, uint64(i.NotAfter))
	b = appendBytesField(b, inviteCert, i.IssuerCert)
	b = appendBytesField(b, inviteAdminSig, i.AdminSig[:])
	b = appendVarintField(b, inviteMaxUses, uint64(i.MaxUses))
	b = appendBytesField(b, inviteTicket, []byte(i.Ticket))
	return b
}

// UnmarshalInvite decodes an invitation body. It does not verify it; see
// [Invite.Verify].
func UnmarshalInvite(b []byte) (Invite, error) {
	var i Invite
	err := scan("invite", b, inviteWire, func(num int, d *decoder) error {
		switch num {
		case inviteWorkspace:
			return d.fixed("invite", num, i.Workspace[:])
		case inviteID:
			return d.fixed("invite", num, i.ID[:])
		case invitePub:
			return d.fixed("invite", num, i.Pub[:])
		case inviteRole:
			r, err := d.role("invite", num)
			i.Role = r
			return err
		case inviteNotAfter:
			v, err := d.varint()
			i.NotAfter = HLC(v)
			return err
		case inviteCert:
			p, err := d.bytes()
			if err != nil {
				return err
			}
			if len(p) > MaxCert {
				return fmt.Errorf("%w: invite issuer_cert is %d bytes, limit %d",
					ErrMalformed, len(p), MaxCert)
			}
			i.IssuerCert = append([]byte(nil), p...)
			return nil
		case inviteAdminSig:
			return d.fixed("invite", num, i.AdminSig[:])
		case inviteMaxUses:
			v, err := d.varint()
			if err != nil {
				return err
			}
			if v > 0xffff_ffff {
				return fmt.Errorf("%w: invite max_uses %d does not fit in uint32", ErrMalformed, v)
			}
			i.MaxUses = uint32(v)
			return nil
		case inviteTicket:
			p, err := d.bytes()
			if err != nil {
				return err
			}
			if len(p) > MaxTicketLen {
				return fmt.Errorf("%w: invite ticket is %d bytes, limit %d",
					ErrMalformed, len(p), MaxTicketLen)
			}
			i.Ticket = string(p)
			return nil
		}
		return nil
	})
	if err != nil {
		return Invite{}, err
	}
	return i, nil
}

// Mint builds and signs an invitation.
//
// notAfter is an HLC and not a duration because this package has no clock, by
// design: expiry is compared against operation HLCs (DESIGN.md §9.3 rule 5) and
// a lifetime in wall-clock seconds has to be turned into one by whoever owns
// the workspace's clock. [InviteOptions.WithDefaults] supplies the duration
// half of that conversion.
//
// issuerCert is the minting admin's own capability. It is carried so that a
// peer can see the admin held the authority it delegated without walking the
// log first, and its subject must be the signing key — an admin cannot delegate
// with somebody else's certificate in hand.
//
// ticket is the issuing device's transport ticket (field 9). It is a separate
// argument rather than a member of InviteOptions because DESIGN.md §3.1 spells
// InviteOptions with four fields and none of them is reachability: asking an
// author to supply a ticket would be asking them to know about the transport,
// which `Workspace.Invite` exists to spare them.
func Mint(ws WorkspaceID, o InviteOptions, notAfter HLC, ticket string, issuerCert Cert, adminPriv ed25519.PrivateKey) (Invite, error) {
	if ws.IsZero() {
		return Invite{}, fmt.Errorf("auth: cannot mint an invitation for the zero workspace")
	}
	if notAfter == 0 {
		return Invite{}, fmt.Errorf("auth: an invitation with no expiry is a permanent bearer " +
			"credential — DESIGN.md §9.5 gives it 24 hours by default and requires an admin to opt into longer")
	}
	if !o.Role.Valid() {
		return Invite{}, fmt.Errorf("auth: cannot mint an invitation at %s", o.Role)
	}
	if o.MaxUses < 0 || int64(o.MaxUses) > 0xffff_ffff {
		return Invite{}, fmt.Errorf("auth: max_uses %d is out of range", o.MaxUses)
	}
	if len(ticket) > MaxTicketLen {
		return Invite{}, fmt.Errorf("auth: the transport ticket is %d bytes, over the %d-byte limit",
			len(ticket), MaxTicketLen)
	}
	if len(adminPriv) != ed25519.PrivateKeySize {
		return Invite{}, fmt.Errorf("%w: admin key is %d bytes, want %d",
			ErrMalformed, len(adminPriv), ed25519.PrivateKeySize)
	}
	if issuerCert.Role < o.Role {
		return Invite{}, fmt.Errorf("auth: an %s cannot invite at %s — a delegated capability "+
			"cannot exceed the one it is delegated from", issuerCert.Role, o.Role)
	}
	// Signing with a key that is not the certificate's subject mints an
	// invitation that verifies nowhere, and the only place that would surface
	// is the joining device failing to enrol tomorrow.
	if pub, ok := adminPriv.Public().(ed25519.PublicKey); !ok || SubjectKey(pub) != issuerCert.Subject {
		return Invite{}, fmt.Errorf("%w: the signing key is not the subject of the issuer certificate",
			ErrMalformed)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		// A capability keypair drawn from a broken RNG is a capability
		// somebody else can also derive. Refusing beats minting one.
		return Invite{}, fmt.Errorf("auth: generate the invitation keypair: %w", err)
	}

	inv := Invite{
		Workspace:  ws,
		Pub:        SubjectKey(pub),
		Role:       o.Role,
		NotAfter:   notAfter,
		IssuerCert: issuerCert.Marshal(),
		MaxUses:    uint32(o.MaxUses),
		Ticket:     ticket,
		Priv:       priv,
	}
	inv.ID = NewInviteID(inv.Pub)
	copy(inv.AdminSig[:], ed25519.Sign(adminPriv, inviteSigningInput(inv.canonical())))
	return inv, nil
}

// Verify checks everything about an invitation that can be checked from its own
// bytes: the issuing admin's certificate, the admin's signature over the body,
// the derivation of the id from the public key, and the delegation rule that an
// invitation cannot confer more than the admin holds.
//
// It says nothing about whether the admin still holds that role — that is a
// question for the membership view at the *enrolling operation's* HLC, and it
// is answered in [Authorize]. Nor does it check expiry, for the reason
// local/pairing gives: "this one died yesterday" is the most useful sentence
// the CLI prints, and a decoder that refused would collapse it into "this is
// not an invitation", which sends the reader looking for a typo.
func (i Invite) Verify() error {
	cert, err := UnmarshalCert(i.IssuerCert)
	if err != nil {
		return fmt.Errorf("invitation issuer_cert: %w", err)
	}
	if err := cert.Verify(); err != nil {
		return fmt.Errorf("invitation issuer_cert: %w", err)
	}
	if cert.Workspace != i.Workspace {
		return fmt.Errorf("%w: the issuer's certificate is for workspace %s and the invitation is for %s",
			ErrMalformed, cert.Workspace.Short(), i.Workspace.Short())
	}
	if i.ID != NewInviteID(i.Pub) {
		return fmt.Errorf("%w: the invitation's id is not derived from its public key", ErrMalformed)
	}
	if i.NotAfter == 0 {
		return fmt.Errorf("%w: the invitation has no expiry", ErrMalformed)
	}
	if i.Role > cert.Role {
		return fmt.Errorf("%w: the invitation confers %s and its issuer holds %s",
			ErrForbidden, i.Role, cert.Role)
	}
	if !ed25519.Verify(ed25519.PublicKey(cert.Subject[:]), inviteSigningInput(i.canonical()), i.AdminSig[:]) {
		return fmt.Errorf("%w: invitation is not signed by %s", ErrBadSignature, cert.Subject.Short())
	}
	return nil
}

// ValidAt reports whether the invitation may still be redeemed at the given
// HLC. Rule 5 again: the moment is an operation's HLC, never the wall clock, so
// that an enrollment authored before the deadline stays valid however long it
// takes to reach the peer verifying it.
func (i Invite) ValidAt(at HLC) bool { return i.NotAfter == 0 || at < i.NotAfter }

// Issuer returns the admin key that signed the invitation, read from the
// carried certificate. It is the subject of that certificate: the admin's own
// capability names the admin.
func (i Invite) Issuer() (SubjectKey, error) {
	cert, err := UnmarshalCert(i.IssuerCert)
	if err != nil {
		return SubjectKey{}, err
	}
	return cert.Subject, nil
}

// URL is the pasteable invitation, secret half included:
//
//	allons-invite:v1:<base32(body)>#<base32(invite_priv seed)>
//
// The fragment is where the secret goes because a fragment is not sent to a
// server by any browser — DESIGN.md §9.5 puts it there and that is the reason.
// The seed is thirty-two bytes rather than the expanded private key, since the
// expansion is deterministic and a seed is what every other tool imports.
//
// An invitation with no private half encodes without the fragment, which is the
// form to show a third party.
func (i Invite) URL() string {
	s := invitePrefix + strings.ToLower(encoding.EncodeToString(i.Marshal()))
	if len(i.Priv) == ed25519.PrivateKeySize {
		seed := i.Priv.Seed()
		s += "#" + strings.ToLower(encoding.EncodeToString(seed))
	}
	return s
}

// String is the invitation with its secret half redacted, so that logging one
// by accident does not hand out a bearer credential. [Invite.URL] is the method
// that emits the real thing, and it is named so that emitting it is a choice.
func (i Invite) String() string {
	s := invitePrefix + strings.ToLower(encoding.EncodeToString(i.Marshal()))
	if len(i.Priv) == ed25519.PrivateKeySize {
		s += "#<redacted>"
	}
	return s
}

// ParseInvite decodes and verifies a pasted invitation.
//
// It verifies signatures and refuses anything that does not check out, because
// a corrupted paste and a forged invitation are the same bytes to a decoder and
// only one of them is worth a helpful message. It does *not* check expiry: see
// [Invite.Verify].
//
// Every failure wraps [ErrMalformed] or [ErrBadSignature] and also says which
// part failed, because the two audiences differ — a caller branches on the
// sentinel and a human needs to know whether the paste was truncated or was
// never an invitation at all (DESIGN.md §14.6).
func ParseInvite(s string) (Invite, error) {
	s = strings.TrimSpace(s)
	if len(s) > MaxInviteLen {
		return Invite{}, fmt.Errorf("%w: it is %d characters, over the %d-character limit",
			ErrMalformed, len(s), MaxInviteLen)
	}
	// The prefix is matched case-insensitively for the same reason the body is
	// upper-cased below: a token that survived a chat client's autocapitalise
	// is still the token that was minted.
	if len(s) < len(invitePrefix) || !strings.EqualFold(s[:len(invitePrefix)], invitePrefix) {
		if v, ok := otherVersion(s); ok {
			return Invite{}, fmt.Errorf("%w: it is an %s:%s invitation and this build reads %s:%s",
				ErrMalformed, Scheme, v, Scheme, Version)
		}
		return Invite{}, fmt.Errorf("%w: it does not begin with %q", ErrMalformed, invitePrefix)
	}

	rest := s[len(invitePrefix):]
	body, secret, hasSecret := strings.Cut(rest, "#")

	raw, err := encoding.DecodeString(strings.ToUpper(body))
	if err != nil {
		return Invite{}, fmt.Errorf("%w: the body is not base32 — the paste is probably incomplete",
			ErrMalformed)
	}
	inv, err := UnmarshalInvite(raw)
	if err != nil {
		return Invite{}, err
	}
	if err := inv.Verify(); err != nil {
		return Invite{}, err
	}

	if hasSecret {
		seed, err := encoding.DecodeString(strings.ToUpper(secret))
		if err != nil {
			return Invite{}, fmt.Errorf("%w: the secret after the # is not base32", ErrMalformed)
		}
		if len(seed) != ed25519.SeedSize {
			return Invite{}, fmt.Errorf("%w: the secret after the # is %d bytes, want %d",
				ErrMalformed, len(seed), ed25519.SeedSize)
		}
		priv := ed25519.NewKeyFromSeed(seed)
		// A private half that does not match the public half is not a usable
		// invitation, and it is the shape a truncated-and-repaired paste
		// takes. Catching it here beats an enrollment that verifies nowhere.
		if SubjectKey(priv.Public().(ed25519.PublicKey)) != inv.Pub {
			return Invite{}, fmt.Errorf("%w: the secret after the # is not the invitation's key",
				ErrMalformed)
		}
		inv.Priv = priv
	}
	return inv, nil
}

// otherVersion recognises an invitation of a different version, so the error
// can say so by name instead of "that is not an invitation".
func otherVersion(s string) (string, bool) {
	if !strings.HasPrefix(strings.ToLower(s), Scheme+":") {
		return "", false
	}
	rest := s[len(Scheme)+1:]
	v, _, ok := strings.Cut(rest, ":")
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// inviteSigningInput is DomainInvite ‖ body, built once so signing and
// verification cannot drift apart.
func inviteSigningInput(body []byte) []byte {
	buf := make([]byte, 0, len(DomainInvite)+len(body))
	buf = append(buf, DomainInvite...)
	return append(buf, body...)
}

// ── the observable half ─────────────────────────────────────────────────────

// InviteRef is one live invitation as `Workspace.Invites` and `allons inspect
// invites` show it (DESIGN.md §3.1, §9.5). It is the invitation without its
// capability: no public key to enrol with, no private key at all, so a list of
// these can be rendered into a page without handing out what it describes.
type InviteRef struct {
	ID       InviteID
	Role     Role
	NotAfter HLC
	// MaxUses is the advisory cap, zero for unbounded, and Uses is how many
	// enrollments against this invitation this replica has *observed*. §9.5's
	// enforcement rule is written in terms of observation for a reason: a
	// partitioned peer will see fewer, and the honest number is the one we
	// have rather than a total nobody can know.
	MaxUses uint32
	Uses    int
	// Label is local to the issuing device (see InviteOptions.Label), so it is
	// empty on every replica but the one that minted the invitation.
	Label string
	// IssuedBy is the admin key that signed it and IssuedHLC is when.
	IssuedBy  SubjectKey
	IssuedHLC HLC
	// Revoked reports whether an `auth.revoke` naming this invitation's public
	// key has been observed (DESIGN.md §9.5).
	Revoked bool
}
