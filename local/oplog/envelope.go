// Package oplog owns the operation envelope: the exact bytes a replica signs,
// hashes into an op_id, writes to the log, and forwards to peers.
//
// Everything here is a wire contract (DESIGN.md §7.1). The field numbers are
// frozen, the byte order is frozen, and the two domain-separation strings are
// frozen. Changing any of them invalidates every signature ever produced by
// this project, so they are versioned by protocol version and never by schema
// version — which is precisely what lets a peer running an older schema verify
// and relay an operation it cannot interpret (DESIGN.md §10.2).
//
// The package imports stdlib, blake3, and ed25519, and nothing else — not even
// the local façade. DESIGN.md §2 puts oplog below local, and local builds
// envelopes, so borrowing local's identifier types here would close the cycle.
// The identifiers oplog needs are declared in id.go with the same underlying
// representations, which makes the boundary a type conversion in local.
package oplog

import (
	"crypto/ed25519"
	"crypto/subtle"
	"fmt"

	"lukechampine.com/blake3"
)

// Domain separation strings, frozen. Two different prefixes so that a value
// signed as an operation can never be replayed as a signature over anything
// else this project ever signs — invites, device records, snapshot manifests.
// Domain separation costs thirteen bytes and removes a whole class of
// cross-protocol confusion that is otherwise found by an auditor, not a test.
const (
	// DomainOpID prefixes the op_id hash input.
	DomainOpID = "allons.op.v1"
	// DomainSig prefixes the signature input.
	DomainSig = "allons.sig.v1"
)

// MaxPayload is the default ceiling on a payload. It mirrors the MaxOpPayload
// default in DESIGN.md §16.1 and is a constant rather than a reference to the
// configured Limits because the decoder must bound an allocation before
// anything has had the chance to configure it. Callers that know the
// workspace's configured value pass it to UnmarshalLimit.
const MaxPayload = 256 << 10

// MaxKind bounds the kind string. Kinds are identifiers chosen by the
// generator, not user input; anything longer is a decoder being fed garbage.
const MaxKind = 128

// Envelope is one operation as it exists on disk and on the wire
// (DESIGN.md §7.1). The field numbers in the comments are the protobuf field
// numbers and are part of the frozen format.
//
// The zero value is not a valid envelope; build one, then Sign it.
type Envelope struct {
	// OpID is BLAKE3(DomainOpID ‖ CanonicalBody()), field 1. Being a content
	// hash is what makes duplicate delivery free: the log's primary key is
	// this, so a redelivered operation is an INSERT OR IGNORE and not a
	// conflict to resolve.
	OpID OpID
	// WorkspaceID is field 2.
	WorkspaceID WorkspaceID
	// ReplicaID is field 3: the authoring device's ed25519 public key, which
	// in v1 is also its operation-signing key (DESIGN.md §9.1).
	ReplicaID ReplicaID
	// Seq is field 4: monotonic and gapless per (workspace, replica), which is
	// what lets a peer name its missing set as one contiguous range instead of
	// a set digest (DESIGN.md §19.2).
	Seq uint64
	// HLC is field 5, packed 48 bits of Unix milliseconds and a 16-bit counter
	// (DESIGN.md §7.2).
	HLC HLC
	// SchemaVer is field 6. Signed, so a peer cannot re-label an operation as
	// belonging to a schema version its reducer would interpret differently.
	SchemaVer uint32
	// EpochID is field 7: the epoch this operation was created under, which
	// step 4 of the apply path compares against the epoch floor to stop
	// compacted history from being resurrected (DESIGN.md §7.4, §12.1).
	EpochID [32]byte
	// Kind is field 8: "notes.update", "auth.grant". It selects the reducer
	// and, through Topic, the change event. Never reused with changed payload
	// semantics (DESIGN.md §10.2).
	Kind string
	// Payload is field 9: the deterministic encoding of the kind's own
	// message. This package does not interpret it.
	Payload []byte
	// Signature is field 10: ed25519 over DomainSig ‖ CanonicalBody().
	Signature [64]byte
}

// Header is an Envelope without its payload or its signature: everything a
// reducer, a policy check, or a projection needs in order to decide what to do,
// and nothing it needs in order to interpret the payload.
//
// The split is the point. A reducer receives a Header and the payload bytes as
// two arguments (DESIGN.md §7.5), so the reducer for one kind cannot casually
// read another kind's bytes, and a policy function cannot come to depend on
// payload contents that authorization is evaluated before decoding
// (DESIGN.md §7.4 step 5 precedes step 7).
type Header struct {
	OpID        OpID
	WorkspaceID WorkspaceID
	ReplicaID   ReplicaID
	Seq         uint64
	HLC         HLC
	SchemaVer   uint32
	EpochID     [32]byte
	Kind        string
}

// Header returns the envelope's header.
func (e Envelope) Header() Header {
	return Header{
		OpID:        e.OpID,
		WorkspaceID: e.WorkspaceID,
		ReplicaID:   e.ReplicaID,
		Seq:         e.Seq,
		HLC:         e.HLC,
		SchemaVer:   e.SchemaVer,
		EpochID:     e.EpochID,
		Kind:        e.Kind,
	}
}

// ── canonical bytes ─────────────────────────────────────────────────────────

// bodySize is the exact length of CanonicalBody, so the encoder allocates once.
func (e Envelope) bodySize() int {
	return sizeBytesField(len(e.WorkspaceID)) +
		sizeBytesField(len(e.ReplicaID)) +
		sizeVarintField(e.Seq) +
		sizeVarintField(uint64(e.HLC)) +
		sizeVarintField(uint64(e.SchemaVer)) +
		sizeBytesField(len(e.EpochID)) +
		sizeBytesField(len(e.Kind)) +
		sizeBytesField(len(e.Payload))
}

// appendBody writes fields 2 through 9 in ascending order. Every field is
// written, zero-valued or not; see the encoding rules in wire.go.
func (e Envelope) appendBody(b []byte) []byte {
	b = appendBytesField(b, fieldWorkspaceID, e.WorkspaceID[:])
	b = appendBytesField(b, fieldReplicaID, e.ReplicaID[:])
	b = appendVarintField(b, fieldSeq, e.Seq)
	b = appendVarintField(b, fieldHLC, uint64(e.HLC))
	b = appendVarintField(b, fieldSchemaVer, uint64(e.SchemaVer))
	b = appendBytesField(b, fieldEpochID, e.EpochID[:])
	b = appendBytesField(b, fieldKind, []byte(e.Kind))
	b = appendBytesField(b, fieldPayload, e.Payload)
	return b
}

// CanonicalBody is the signed byte sequence: protobuf in ascending tag order
// with fields 1 (op_id) and 10 (signature) omitted, because neither can cover
// itself (DESIGN.md §7.1).
//
// Because seq, hlc, epoch_id, and schema_ver are all inside it, a peer that
// relays an operation cannot re-sequence it, re-date it, move it to another
// epoch, or re-label its schema version without invalidating the signature.
// That is the whole reason forwarding through an untrusted third party is safe
// (DESIGN.md §7.1, §10.2).
func (e Envelope) CanonicalBody() []byte {
	return e.appendBody(make([]byte, 0, e.bodySize()))
}

// ComputeOpID is BLAKE3(DomainOpID ‖ CanonicalBody()).
func (e Envelope) ComputeOpID() OpID {
	h := blake3.New(32, nil)
	h.Write([]byte(DomainOpID))
	h.Write(e.CanonicalBody())
	var id OpID
	h.Sum(id[:0])
	return id
}

// ── signing ─────────────────────────────────────────────────────────────────

// Sign fills OpID and Signature in place.
//
// It also fills ReplicaID from the key when it is zero, and refuses when it is
// set to a different key. Signing with a key that is not the one named in the
// envelope produces something that will never verify anywhere, and the only
// place that failure would surface is a peer rejecting the operation hours
// later — a mistake worth catching at the one line that can still see both
// halves.
func (e *Envelope) Sign(priv ed25519.PrivateKey) error {
	if len(priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("%w: private key is %d bytes, want %d", ErrMalformed, len(priv), ed25519.PrivateKeySize)
	}
	if len(e.Payload) > MaxPayload {
		return fmt.Errorf("%w: %d bytes, limit %d", ErrPayloadTooBig, len(e.Payload), MaxPayload)
	}
	if len(e.Kind) > MaxKind {
		return fmt.Errorf("%w: %d bytes, limit %d", ErrBadKind, len(e.Kind), MaxKind)
	}

	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return fmt.Errorf("%w: private key has no ed25519 public half", ErrMalformed)
	}
	switch {
	case e.ReplicaID.IsZero():
		copy(e.ReplicaID[:], pub)
	case subtle.ConstantTimeCompare(e.ReplicaID[:], pub) != 1:
		return fmt.Errorf("%w: replica_id %s is not this signing key", ErrMalformed, e.ReplicaID.Short())
	}

	body := e.CanonicalBody()

	h := blake3.New(32, nil)
	h.Write([]byte(DomainOpID))
	h.Write(body)
	h.Sum(e.OpID[:0])

	copy(e.Signature[:], ed25519.Sign(priv, signingInput(body)))
	return nil
}

// Verify checks the signature against the envelope's own replica_id and checks
// that op_id is the hash of the body.
//
// Both checks, always. A signature that verifies over a body whose hash is not
// the claimed op_id is a peer smuggling a second identity for one operation:
// the log would key it under an op_id nobody else derives, so the same
// operation would apply twice under two primary keys and the "duplicate
// delivery is free" property of DESIGN.md §7.1 would quietly stop holding.
//
// This is DESIGN.md §7.4 step 3, and it runs before any payload decode: an
// envelope from an unauthenticated stream must cost a hash and a curve
// operation, never a parse of attacker-chosen structure.
func (e Envelope) Verify() error {
	body := e.CanonicalBody()
	if !ed25519.Verify(ed25519.PublicKey(e.ReplicaID[:]), signingInput(body), e.Signature[:]) {
		return fmt.Errorf("%w: replica %s", ErrBadSignature, e.ReplicaID.Short())
	}

	h := blake3.New(32, nil)
	h.Write([]byte(DomainOpID))
	h.Write(body)
	var want OpID
	h.Sum(want[:0])
	if want != e.OpID {
		return fmt.Errorf("%w: claimed %s, computed %s", ErrOpIDMismatch, e.OpID.Short(), want.Short())
	}
	return nil
}

// signingInput is DomainSig ‖ body, built once so Sign and Verify cannot drift
// apart. ed25519.Sign takes a single slice, so the concatenation is real rather
// than a streaming prefix.
func signingInput(body []byte) []byte {
	buf := make([]byte, 0, len(DomainSig)+len(body))
	buf = append(buf, DomainSig...)
	return append(buf, body...)
}

// ── the full frame ──────────────────────────────────────────────────────────

// Marshal returns the complete envelope, op_id and signature included, in
// ascending field-number order. This is what goes in the ops table and on the
// wire; CanonicalBody is only ever the signature input.
func (e Envelope) Marshal() []byte {
	n := sizeBytesField(len(e.OpID)) + e.bodySize() + sizeBytesField(len(e.Signature))
	b := make([]byte, 0, n)
	b = appendBytesField(b, fieldOpID, e.OpID[:])
	b = e.appendBody(b)
	b = appendBytesField(b, fieldSignature, e.Signature[:])
	return b
}

// Unmarshal decodes a complete envelope under the default payload limit.
func Unmarshal(b []byte) (Envelope, error) { return UnmarshalLimit(b, MaxPayload) }

// UnmarshalLimit decodes a complete envelope, rejecting payloads above
// maxPayload. Callers that know the workspace's configured MaxOpPayload
// (DESIGN.md §16.1) pass it here, so the limit is enforced at the outermost
// layer that can see the bytes.
//
// It is strict on purpose: unknown field numbers, wrong wire types, fields out
// of ascending order, repeated fields, missing fields, wrong lengths for the
// fixed-width fields, non-minimal varints, and trailing bytes are all
// ErrMalformed rather than something to skip or default. An envelope carrying a
// field we do not understand is
// not an envelope we can verify — the unknown field was not covered by the
// signature we are about to check, so accepting it would mean accepting
// attacker-controlled bytes that travel alongside a valid operation. And
// because the strictness makes the encoding of an envelope unique, Marshal and
// Unmarshal are exact inverses, which is what lets the log store the frame and
// re-derive op_id from it later.
func UnmarshalLimit(b []byte, maxPayload int) (Envelope, error) {
	var e Envelope
	d := &decoder{b: b}
	last := 0
	var seen uint16

	for !d.done() {
		num, wire, err := d.field()
		if err != nil {
			return Envelope{}, err
		}
		if num <= last {
			return Envelope{}, fmt.Errorf("%w: field %d out of ascending order after field %d", ErrMalformed, num, last)
		}
		if num > fieldSignature {
			return Envelope{}, fmt.Errorf("%w: unknown field %d", ErrMalformed, num)
		}
		if w := expectedWire(num); wire != w {
			return Envelope{}, fmt.Errorf("%w: field %d has wire type %d, want %d", ErrMalformed, num, wire, w)
		}
		last = num
		seen |= 1 << uint(num)

		switch num {
		case fieldOpID:
			if err := decodeKey32(d, num, e.OpID[:]); err != nil {
				return Envelope{}, err
			}
		case fieldWorkspaceID:
			if err := decodeKey32(d, num, e.WorkspaceID[:]); err != nil {
				return Envelope{}, err
			}
		case fieldReplicaID:
			if err := decodeKey32(d, num, e.ReplicaID[:]); err != nil {
				return Envelope{}, err
			}
		case fieldSeq:
			if e.Seq, err = d.varint(); err != nil {
				return Envelope{}, err
			}
		case fieldHLC:
			v, err := d.varint()
			if err != nil {
				return Envelope{}, err
			}
			e.HLC = HLC(v)
		case fieldSchemaVer:
			v, err := d.varint()
			if err != nil {
				return Envelope{}, err
			}
			if v > 0xffff_ffff {
				return Envelope{}, fmt.Errorf("%w: schema_ver %d does not fit in uint32", ErrMalformed, v)
			}
			e.SchemaVer = uint32(v)
		case fieldEpochID:
			if err := decodeKey32(d, num, e.EpochID[:]); err != nil {
				return Envelope{}, err
			}
		case fieldKind:
			p, err := d.bytes()
			if err != nil {
				return Envelope{}, err
			}
			if len(p) > MaxKind {
				return Envelope{}, fmt.Errorf("%w: kind is %d bytes, limit %d", ErrBadKind, len(p), MaxKind)
			}
			e.Kind = string(p)
		case fieldPayload:
			p, err := d.bytes()
			if err != nil {
				return Envelope{}, err
			}
			if len(p) > maxPayload {
				return Envelope{}, fmt.Errorf("%w: %d bytes, limit %d", ErrPayloadTooBig, len(p), maxPayload)
			}
			// Copied, never aliased: the caller's buffer is usually a reused
			// read buffer and the envelope outlives it.
			e.Payload = make([]byte, len(p))
			copy(e.Payload, p)
		case fieldSignature:
			p, err := d.bytes()
			if err != nil {
				return Envelope{}, err
			}
			if len(p) != ed25519.SignatureSize {
				return Envelope{}, fmt.Errorf("%w: signature is %d bytes, want %d", ErrMalformed, len(p), ed25519.SignatureSize)
			}
			copy(e.Signature[:], p)
		}
	}

	// Every field, present. The encoder emits all ten unconditionally, so an
	// envelope missing one was not produced by this package — and defaulting
	// the absent field, which is what proto3 would do, would let a peer choose
	// which of our checks it faces: an absent epoch_id defaults past the epoch
	// floor, an absent seq defaults to a sequence number it never claimed.
	// A field that is not there was never signed.
	const allFields = (1 << (fieldSignature + 1)) - (1 << fieldOpID)
	if seen != allFields {
		return Envelope{}, fmt.Errorf("%w: missing field(s), present mask %#x of %#x", ErrMalformed, seen, allFields)
	}
	return e, nil
}

// expectedWire is the one place the field-number-to-wire-type mapping lives, so
// the decoder cannot disagree with the encoder about it.
func expectedWire(num int) int {
	switch num {
	case fieldSeq, fieldHLC, fieldSchemaVer:
		return wireVarint
	default:
		return wireBytes
	}
}

// decodeKey32 reads one of the four 32-byte identifiers. The length is exact,
// not a maximum: proto3 would happily encode a shorter "bytes" value, and a
// 31-byte replica_id that we zero-extended would verify against a key nobody
// holds.
func decodeKey32(d *decoder, num int, dst []byte) error {
	p, err := d.bytes()
	if err != nil {
		return err
	}
	if len(p) != 32 {
		return fmt.Errorf("%w: field %d is %d bytes, want 32", ErrMalformed, num, len(p))
	}
	copy(dst, p)
	return nil
}
