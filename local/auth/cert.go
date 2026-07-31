package auth

import (
	"crypto/ed25519"
	"crypto/subtle"
	"fmt"
)

// A capability certificate is the signed statement "I, issuer, confer role R on
// subject S in workspace W for the window [not_before, not_after)".
//
// DESIGN.md §9.1 names it — "Capability | signed cert, not a key | until
// `not_after` or revocation | `auth.*` ops + invites" — and §9.2 carries it as
// `issuer_cert` in both `Grant` and `Invite` without spelling its fields, so
// the format below is chosen here and frozen by the same rule that froze the
// kind strings (DESIGN.md §10.2).
//
// # What it is for, and what it is not
//
// The cert is *not* how a role is looked up. That is the membership view, built
// from the log, and the log is the authority (DESIGN.md §9.2: "verified by the
// same pipeline"). The cert is what makes an issuer's authority checkable from
// the operation's own bytes: a grant carries the granter's cert, so a peer can
// see that the key which signed the envelope was itself given the authority it
// is exercising, without walking the whole chain first. `members.cert BLOB NOT
// NULL -- the signed capability, retained verbatim` (0001_framework.sql:38) is
// where it is kept, unaltered, so that an audit years later reads the bytes the
// issuer signed rather than this build's interpretation of them.
//
// # The root is self-signed by construction
//
// A trust chain has to start somewhere, and for a workspace created offline by
// one person there is nobody else to sign. So the first owner's cert has
// Issuer == Subject. That is not a special case to test for at every call site:
// it is checked in exactly one place, [Authorize], together with the two
// conditions that make it unforgeable — the grant carrying it must be operation
// 1 of that replica's log, and its subject must be its author. Anything else
// bearing a self-signed cert is refused there, once.
type Cert struct {
	// Workspace binds the capability to one workspace. Without it a cert
	// issued in a workspace an attacker owns would be presentable in one they
	// do not (field 1).
	Workspace WorkspaceID
	// Subject is the key this capability is about: a replica, or an invite
	// key (field 2). See [SubjectKey].
	Subject SubjectKey
	// SubjectUser is the human behind the subject key (field 3). It is
	// asserted by the issuer, not proved by the user's own key — see the
	// package report's note on §9.1's "signs device records".
	SubjectUser UserID
	// Role is what the subject may do (field 4).
	Role Role
	// NotBefore is the first HLC the capability covers (field 5).
	NotBefore HLC
	// NotAfter is the first HLC it does not cover — the window is half-open —
	// or zero for no expiry, matching `members.not_after INTEGER, NULL = no
	// expiry` (field 6).
	//
	// DESIGN.md §9.4 sets the default lifetime at 90 days and says it is
	// "renewed automatically while healthy". This package fixes the default
	// ([DefaultCapabilityLifetime]) and evaluates the window; nothing here
	// renews anything, and the renewal mechanism is not specified anywhere in
	// DESIGN.
	NotAfter HLC
	// Issuer is the key that signed this cert (field 7). It equals Subject
	// exactly for the self-signed root.
	Issuer SubjectKey
	// Signature is ed25519 by Issuer over DomainCert ‖ the canonical body
	// (field 8).
	Signature [64]byte
}

// certWire is the wire type per field number, for the decoder.
var certWire = []int{
	certWorkspace - 1:   wireBytes,
	certSubject - 1:     wireBytes,
	certSubjectUser - 1: wireBytes,
	certRole - 1:        wireVarint,
	certNotBefore - 1:   wireVarint,
	certNotAfter - 1:    wireVarint,
	certIssuer - 1:      wireBytes,
	certSignature - 1:   wireBytes,
}

// canonical is the signed byte sequence: fields 1 to 7 in ascending order, with
// field 8 omitted because a signature cannot cover itself. Same construction as
// oplog.Envelope.CanonicalBody and for the same reason.
func (c Cert) canonical() []byte {
	n := sizeBytesField(len(c.Workspace)) +
		sizeBytesField(len(c.Subject)) +
		sizeBytesField(len(c.SubjectUser)) +
		sizeVarintField(uint64(c.Role)) +
		sizeVarintField(uint64(c.NotBefore)) +
		sizeVarintField(uint64(c.NotAfter)) +
		sizeBytesField(len(c.Issuer))

	b := make([]byte, 0, n)
	b = appendBytesField(b, certWorkspace, c.Workspace[:])
	b = appendBytesField(b, certSubject, c.Subject[:])
	b = appendBytesField(b, certSubjectUser, c.SubjectUser[:])
	b = appendVarintField(b, certRole, uint64(c.Role))
	b = appendVarintField(b, certNotBefore, uint64(c.NotBefore))
	b = appendVarintField(b, certNotAfter, uint64(c.NotAfter))
	b = appendBytesField(b, certIssuer, c.Issuer[:])
	return b
}

// Marshal returns the complete certificate, signature included. This is what
// goes in `Grant.issuer_cert`, in `Invite.issuer_cert`, and in `members.cert`.
func (c Cert) Marshal() []byte {
	b := c.canonical()
	return appendBytesField(b, certSignature, c.Signature[:])
}

// UnmarshalCert decodes a certificate. It is strict for the reasons in wire.go:
// the bytes are about to be checked against a signature, and a decoder that
// accepted two spellings of one certificate would be checking the signature
// over bytes the issuer might never have produced.
func UnmarshalCert(b []byte) (Cert, error) {
	var c Cert
	err := scan("cert", b, certWire, func(num int, d *decoder) error {
		switch num {
		case certWorkspace:
			return d.fixed("cert", num, c.Workspace[:])
		case certSubject:
			return d.fixed("cert", num, c.Subject[:])
		case certSubjectUser:
			return d.fixed("cert", num, c.SubjectUser[:])
		case certRole:
			r, err := d.role("cert", num)
			c.Role = r
			return err
		case certNotBefore:
			v, err := d.varint()
			c.NotBefore = HLC(v)
			return err
		case certNotAfter:
			v, err := d.varint()
			c.NotAfter = HLC(v)
			return err
		case certIssuer:
			return d.fixed("cert", num, c.Issuer[:])
		case certSignature:
			return d.fixed("cert", num, c.Signature[:])
		}
		return nil
	})
	if err != nil {
		return Cert{}, err
	}
	return c, nil
}

// Sign fills Issuer and Signature in place.
//
// Like oplog.Envelope.Sign it fills Issuer from the key when it is zero and
// refuses when it is set to a different key. Signing with a key that is not the
// one named in the certificate produces something that will never verify
// anywhere, and the only place that failure would surface is a peer refusing a
// grant hours later.
func (c *Cert) Sign(priv ed25519.PrivateKey) error {
	if len(priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("%w: private key is %d bytes, want %d", ErrMalformed, len(priv), ed25519.PrivateKeySize)
	}
	if !c.Role.Valid() {
		return fmt.Errorf("%w: cannot sign a certificate for %s", ErrMalformed, c.Role)
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("%w: private key has no ed25519 public half", ErrMalformed)
	}
	switch {
	case c.Issuer.IsZero():
		copy(c.Issuer[:], pub)
	case subtle.ConstantTimeCompare(c.Issuer[:], pub) != 1:
		return fmt.Errorf("%w: issuer %s is not this signing key", ErrMalformed, c.Issuer.Short())
	}
	copy(c.Signature[:], ed25519.Sign(priv, certSigningInput(c.canonical())))
	return nil
}

// Verify checks the signature against the certificate's own issuer key.
//
// It says nothing about whether the issuer held the authority it exercised —
// that is a question for the membership view at the operation's HLC, and this
// package answers it in [Authorize]. Verify is the cheap check that comes
// first: it costs one curve operation and it is what an unauthenticated stream
// must pay before anything more interesting happens.
func (c Cert) Verify() error {
	if !ed25519.Verify(ed25519.PublicKey(c.Issuer[:]), certSigningInput(c.canonical()), c.Signature[:]) {
		return fmt.Errorf("%w: certificate issued by %s", ErrBadSignature, c.Issuer.Short())
	}
	return nil
}

// SelfSigned reports whether the issuer is the subject: the root of a trust
// chain, and nowhere else legitimate. See the type comment.
func (c Cert) SelfSigned() bool { return c.Issuer == c.Subject }

// ValidAt reports whether the capability's window covers at.
//
// DESIGN.md §9.3 rule 5: "Expiry is evaluated at op HLC, not wall clock. A
// capability that expired yesterday still validates ops authored the day
// before." That property is the whole reason a forwarded operation stays
// verifiable after its author disconnects (§9.2) — a receiver that consulted
// its own clock would refuse a perfectly good operation for having been relayed
// slowly, and two receivers would refuse different ones.
//
// So `at` is always an operation's HLC. There is no time.Time anywhere in this
// package's authorization path, which is the enforcement.
func (c Cert) ValidAt(at HLC) bool {
	if at < c.NotBefore {
		return false
	}
	return c.NotAfter == 0 || at < c.NotAfter
}

// certSigningInput is DomainCert ‖ body, built once so Sign and Verify cannot
// drift apart. ed25519.Sign takes a single slice, so the concatenation is real
// rather than a streaming prefix.
func certSigningInput(body []byte) []byte {
	buf := make([]byte, 0, len(DomainCert)+len(body))
	buf = append(buf, DomainCert...)
	return append(buf, body...)
}
