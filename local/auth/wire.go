package auth

import "fmt"

// The encoder for every message in this package: the same hand-written varint
// and length-delimited framing local/oplog/wire.go uses, and the same two rules
// it holds that proto3's marshaller does not.
//
//  1. Fields are emitted in ascending field-number order. Protobuf permits any
//     order; a signed format cannot.
//
//  2. Nothing is omitted. A zero-valued field is still emitted, so two
//     implementations cannot disagree about whether an all-zero 32-byte key is
//     "empty" and watch every signature they exchange fail for a reason neither
//     can see.
//
// The decoder is the mirror image and is strict about both. Fields must arrive
// in ascending order, exactly once each, with the expected wire type,
// minimally-encoded varints, and exact lengths for the fixed-width fields.
// Anything else is ErrMalformed rather than something to interpret generously,
// because a message whose bytes are not uniquely determined is a message whose
// signature is a matter of opinion — and every message here is either signed or
// carries a signature.
//
// # Why this is copied rather than imported
//
// oplog's helpers are unexported, and they should stay that way: they are the
// envelope's private business, and exporting them would make the framing a
// dependency between two packages that must be free to be strict in different
// places (oplog bounds a payload, this package bounds a reason string). The
// duplication is thirty lines of arithmetic with a golden-vector test on each
// side. The alternative — a shared codec package — would put both the envelope
// format and the capability format behind one changeable seam, which is the
// coupling DESIGN.md §7.1 spends a page arguing against.

// Field numbers, frozen.
//
// DESIGN.md §9.2 spells the numbering for six of these messages and the numbers
// below match it byte for byte. Read §9.2 alongside this block; where a name
// differs, the Go name is the wider one and the comment says why.
//
// Three additions are named at their definitions with the reason each was
// unavoidable: Invite.max_uses (8), Invite.ticket (9), and the whole of Cert
// and ForkResolved, which DESIGN.md describes but does not spell.
const (
	// Grant (DESIGN.md §9.2), `auth.grant`.
	grantSubject     = 1 // §9.2 `subject_replica`
	grantSubjectUser = 2
	grantRole        = 3
	grantNotBefore   = 4
	grantNotAfter    = 5
	grantIssuerCert  = 6

	// Revoke (DESIGN.md §9.2), `auth.revoke`.
	revokeSubject   = 1 // §9.2 `subject_replica`; also an invite key, see SubjectKey
	revokeEffective = 2
	revokeReason    = 3

	// Retire (DESIGN.md §9.2), `auth.retire`.
	retireSubject   = 1
	retireEffective = 2

	// Rotate (DESIGN.md §9.2), `auth.rotate`.
	rotateOld   = 1
	rotateNew   = 2
	rotateProof = 3

	// Transfer (DESIGN.md §9.2), `auth.transfer_owner`.
	transferNewOwner = 1
	transferPrevSig  = 2

	// Enroll (DESIGN.md §9.2), `auth.enroll`.
	enrollInviteID = 1
	enrollReplica  = 2
	enrollUser     = 3
	enrollSig      = 4

	// ForkResolved, `auth.fork_resolved`. DESIGN.md §9.6 describes the
	// operation and does not spell a payload; these two are chosen here.
	forkOwner     = 1
	forkChainHead = 2

	// Cert, the capability certificate. DESIGN.md §9.1 names it ("signed
	// cert, not a key") and §9.2 carries it as `issuer_cert` without spelling
	// its fields; these seven plus the signature are chosen here.
	certWorkspace   = 1
	certSubject     = 2
	certSubjectUser = 3
	certRole        = 4
	certNotBefore   = 5
	certNotAfter    = 6
	certIssuer      = 7
	certSignature   = 8

	// Invite (DESIGN.md §9.5). Fields 1 to 7 are §9.5's, in its order.
	inviteWorkspace = 1
	inviteID        = 2
	invitePub       = 3
	inviteRole      = 4
	inviteNotAfter  = 5
	inviteCert      = 6
	inviteAdminSig  = 7
	inviteMaxUses   = 8
	inviteTicket    = 9
)

const (
	wireVarint = 0
	wireBytes  = 2
)

// Every field number here is below 16, so every tag is a single byte. The
// decoder relies on this only for its error messages, not for correctness.
func tag(field, wire int) byte { return byte(field<<3 | wire) }

// ── encoding ────────────────────────────────────────────────────────────────

func appendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func sizeVarint(v uint64) int {
	n := 1
	for v >= 0x80 {
		v >>= 7
		n++
	}
	return n
}

func appendVarintField(b []byte, field int, v uint64) []byte {
	b = append(b, tag(field, wireVarint))
	return appendVarint(b, v)
}

func appendBytesField(b []byte, field int, p []byte) []byte {
	b = append(b, tag(field, wireBytes))
	b = appendVarint(b, uint64(len(p)))
	return append(b, p...)
}

// Sizes for exact preallocation. Every tag here is one byte (see tag above).
func sizeVarintField(v uint64) int { return 1 + sizeVarint(v) }

func sizeBytesField(n int) int { return 1 + sizeVarint(uint64(n)) + n }

// ── decoding ────────────────────────────────────────────────────────────────

// decoder walks a buffer without copying. Sub-slices it returns alias the
// input, so every caller that keeps one copies it first — a Grant that aliased
// a reused read buffer would mutate under the reducer.
type decoder struct {
	b []byte
	i int
}

func (d *decoder) done() bool { return d.i >= len(d.b) }

// varint decodes one base-128 group sequence. It rejects non-minimal encodings
// — 0x80 0x00 also means zero, and accepting it would give one message two
// valid byte representations and therefore two signatures over what a reader
// would call the same statement.
func (d *decoder) varint() (uint64, error) {
	var v uint64
	var shift uint
	start := d.i
	for {
		if d.i >= len(d.b) {
			return 0, fmt.Errorf("%w: truncated varint at offset %d", ErrMalformed, start)
		}
		c := d.b[d.i]
		d.i++
		n := d.i - start
		if n > 10 {
			return 0, fmt.Errorf("%w: varint longer than 10 bytes at offset %d", ErrMalformed, start)
		}
		if n == 10 && c > 1 {
			return 0, fmt.Errorf("%w: varint overflows 64 bits at offset %d", ErrMalformed, start)
		}
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			if n > 1 && c == 0 {
				return 0, fmt.Errorf("%w: non-minimal varint at offset %d", ErrMalformed, start)
			}
			return v, nil
		}
		shift += 7
	}
}

// bytes decodes a length-delimited field. The declared length is checked
// against what is actually left before any slicing, so a hostile length cannot
// drive an allocation or a panic.
func (d *decoder) bytes() ([]byte, error) {
	n, err := d.varint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(d.b)-d.i) {
		return nil, fmt.Errorf("%w: length %d overruns the %d bytes remaining", ErrMalformed, n, len(d.b)-d.i)
	}
	p := d.b[d.i : d.i+int(n)]
	d.i += int(n)
	return p, nil
}

// field reads a tag and returns its field number and wire type.
func (d *decoder) field() (num, wire int, err error) {
	t, err := d.varint()
	if err != nil {
		return 0, 0, err
	}
	num, wire = int(t>>3), int(t&7)
	if num == 0 {
		return 0, 0, fmt.Errorf("%w: field number 0 is not valid", ErrMalformed)
	}
	return num, wire, nil
}

// fixed decodes a length-delimited field into dst, refusing any other length.
// Used for the 32-byte keys and the 64-byte signatures: a key that arrives 31
// bytes long is not a key to left-pad, it is a message from something that is
// not this encoder.
func (d *decoder) fixed(what string, num int, dst []byte) error {
	p, err := d.bytes()
	if err != nil {
		return err
	}
	if len(p) != len(dst) {
		return fmt.Errorf("%w: %s field %d is %d bytes, want %d", ErrMalformed, what, num, len(p), len(dst))
	}
	copy(dst, p)
	return nil
}

// role decodes a role, refusing one this build does not define. See maxRole.
func (d *decoder) role(what string, num int) (Role, error) {
	v, err := d.varint()
	if err != nil {
		return 0, err
	}
	if v > uint64(maxRole) {
		return 0, fmt.Errorf("%w: %s field %d is role %d, and this build defines %d..%d",
			ErrMalformed, what, num, v, RoleReader, maxRole)
	}
	return Role(v), nil
}

// scan walks a complete message and enforces the framing rules the encoder
// holds: ascending order, no repeats, no unknown fields, the declared wire type
// per field, and — because nothing is omitted — every field present.
//
// wire is indexed by field number minus one, so its length is the message's
// highest field number, and every one of them is required — the encoder emits
// them all. The one message with a gap, an invitation's signed body, is never
// decoded: only the complete invitation is, and the signature is checked by
// re-encoding what was decoded.
//
// The last-resort property this buys: because every legal encoding of a message
// is unique, Marshal and Unmarshal are exact inverses, and a signature over the
// marshalled bytes is a signature over the struct.
func scan(what string, b []byte, wire []int, set func(num int, d *decoder) error) error {
	d := &decoder{b: b}
	last := 0
	var seen uint64

	for !d.done() {
		num, w, err := d.field()
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if num <= last {
			return fmt.Errorf("%w: %s field %d is out of ascending order after field %d",
				ErrMalformed, what, num, last)
		}
		if num > len(wire) {
			return fmt.Errorf("%w: %s has unknown field %d", ErrMalformed, what, num)
		}
		if w != wire[num-1] {
			return fmt.Errorf("%w: %s field %d has wire type %d, want %d",
				ErrMalformed, what, num, w, wire[num-1])
		}
		last = num
		seen |= 1 << uint(num)
		if err := set(num, d); err != nil {
			return err
		}
	}

	// Every field, present. The encoder emits all of them unconditionally, so
	// a message missing one was not produced by this package — and defaulting
	// the absent field, which is what proto3 would do, would let a sender
	// choose which of our checks it faces: an absent not_after defaults to "no
	// expiry", an absent role defaults to reader on a grant and to a lockout
	// on a revoke. A field that is not there was never signed.
	want := uint64(1)<<uint(len(wire)+1) - 2
	if seen != want {
		return fmt.Errorf("%w: %s is missing field(s), present mask %#x of %#x",
			ErrMalformed, what, seen, want)
	}
	return nil
}
