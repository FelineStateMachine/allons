package wire

import (
	"errors"
	"fmt"
)

// This file is the whole protobuf dependency for the replication protocol:
// varint and length-delimited framing, hand-written, in the same style as
// oplog/wire.go.
//
// Why a second copy rather than sharing oplog's helpers. DESIGN.md §2 puts
// `wire` and `oplog` side by side, both below everything else, and neither may
// import the other — an envelope is a *signed durable record* and a frame is a
// *transient protocol message*, and the two have deliberately different
// strictness rules (see below). A shared codec package would be a third thing
// to version, and the first time one side needed a rule the other did not, it
// would grow a flag. A hundred lines of varint is cheaper than that.
//
// Two rules this encoder shares with oplog's:
//
//  1. Fields are emitted in ascending field-number order.
//  2. Scalar fields are emitted even when zero-valued, so a frame's encoding is
//     determined by its contents and a round trip is exact.
//
// One rule it deliberately does NOT share: **unknown fields are skipped, not
// rejected.** oplog rejects them because an unknown field inside an envelope is
// bytes the signature did not cover, so accepting it would mean carrying
// attacker-controlled data alongside a verified operation. A frame is not
// signed and is not durable: an unknown field here is a peer running a later
// protocol version, and refusing it would make every additive protocol change a
// flag day across a mesh containing a laptop that has been shut for six weeks
// (DESIGN.md §10.1, where features are "strictly additive"). Skipping is what
// makes the negotiation in §10.1 mean anything.

var (
	// ErrMalformed means the bytes are not something this encoder produced and
	// cannot be interpreted. It is the cause behind every decode failure, so a
	// caller can tell a protocol violation from an I/O error.
	ErrMalformed = errors.New("wire: malformed frame")

	// ErrTooLarge means a frame exceeded the negotiated MaxFrame. It is
	// separate from ErrMalformed because the two carry different consequences:
	// oversize is a strike under DESIGN.md §8.4, malformed is a strike *and*
	// unreadable.
	ErrTooLarge = errors.New("wire: frame too large")
)

// Protobuf wire types. Only the four non-group types occur; groups (3 and 4)
// were removed from proto3 and a frame containing one was not produced here.
const (
	wireVarint = iota
	wireFixed64
	wireBytes
	_ // start group
	_ // end group
	wireFixed32
)

// tag composes a field number and wire type. It is a varint, not a byte: every
// field number this package assigns is below 16 and would fit in one, but the
// decoder must read what a *later* protocol version wrote, and a tag emitted as
// a bare byte for field 16 or above is a continuation byte that silently
// swallows the field after it.
func tag(field, wire int) uint64 { return uint64(field<<3 | wire) }

func (e *enc) tag(field, wire int) { e.b = appendVarint(e.b, tag(field, wire)) }

// ── encoding ────────────────────────────────────────────────────────────────

// enc accumulates one message body. It is a plain slice rather than a sized
// two-pass encoder because, unlike an envelope, a frame is never a signature
// input and is never stored — its cost is one allocation on a path that is
// about to do a network write.
type enc struct{ b []byte }

func appendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func (e *enc) varint(field int, v uint64) {
	e.tag(field, wireVarint)
	e.b = appendVarint(e.b, v)
}

func (e *enc) bool(field int, v bool) {
	var n uint64
	if v {
		n = 1
	}
	e.varint(field, n)
}

func (e *enc) bytes(field int, p []byte) {
	e.tag(field, wireBytes)
	e.b = appendVarint(e.b, uint64(len(p)))
	e.b = append(e.b, p...)
}

func (e *enc) str(field int, s string) {
	e.tag(field, wireBytes)
	e.b = appendVarint(e.b, uint64(len(s)))
	e.b = append(e.b, s...)
}

// sub writes a nested message, length-delimited. The body is built first
// because its length prefixes it, which is the one place protobuf's encoding
// costs an extra buffer.
func (e *enc) sub(field int, body []byte) { e.bytes(field, body) }

// ── decoding ────────────────────────────────────────────────────────────────

// dec walks a buffer without copying. Sub-slices it returns alias the input, so
// every caller that keeps one copies it first — a frame that aliased a reused
// read buffer would mutate under the session handling it.
type dec struct {
	b []byte
	i int
}

func (d *dec) done() bool { return d.i >= len(d.b) }

// varint decodes one base-128 group sequence, rejecting overlong encodings.
// Unlike oplog's it permits a non-minimal encoding, because a frame's bytes are
// not hashed into an identifier and a third-party encoder is allowed to be
// wasteful; what it does not permit is one that overflows 64 bits.
func (d *dec) varint() (uint64, error) {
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
			return v, nil
		}
		shift += 7
	}
}

// slice decodes a length-delimited field. The declared length is checked
// against what is actually left before any slicing, so a hostile length cannot
// drive an allocation or a panic — the single most valuable check in a decoder
// that reads from the network.
func (d *dec) slice() ([]byte, error) {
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

// copyOut returns an owned copy of a length-delimited field.
func (d *dec) copyOut() ([]byte, error) {
	p, err := d.slice()
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(p))
	copy(out, p)
	return out, nil
}

// key32 decodes one of the fixed 32-byte identifiers. The length is exact, not
// a maximum: a 31-byte replica_id that we zero-extended would name a key nobody
// holds, and the resulting handshake failure would be blamed on the network.
func (d *dec) key32(field int, dst *[32]byte) error {
	p, err := d.slice()
	if err != nil {
		return err
	}
	if len(p) != 32 {
		return fmt.Errorf("%w: field %d is %d bytes, want 32", ErrMalformed, field, len(p))
	}
	copy(dst[:], p)
	return nil
}

// field reads a tag and returns its field number and wire type.
func (d *dec) field() (num, wire int, err error) {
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

// skip advances past a field this build does not know about. This is the
// forward-compatibility rule from the top of the file; see there for why a
// frame skips what an envelope refuses.
func (d *dec) skip(wire int) error {
	switch wire {
	case wireVarint:
		_, err := d.varint()
		return err
	case wireFixed64:
		return d.advance(8)
	case wireBytes:
		_, err := d.slice()
		return err
	case wireFixed32:
		return d.advance(4)
	default:
		// Groups. proto3 does not emit them, so this is not a newer peer being
		// additive — it is bytes we cannot even measure, and skipping a length
		// we cannot compute is how a decoder loses framing.
		return fmt.Errorf("%w: wire type %d is not supported", ErrMalformed, wire)
	}
}

func (d *dec) advance(n int) error {
	if len(d.b)-d.i < n {
		return fmt.Errorf("%w: %d bytes required, %d remaining", ErrMalformed, n, len(d.b)-d.i)
	}
	d.i += n
	return nil
}

// uint32Field narrows a varint that the schema declares as uint32. A value that
// does not fit was not produced by this encoder, and truncating it silently
// would let a peer choose which of our checks its protocol_version faces.
func uint32Field(v uint64, field int) (uint32, error) {
	if v > 0xffff_ffff {
		return 0, fmt.Errorf("%w: field %d value %d does not fit in uint32", ErrMalformed, field, v)
	}
	return uint32(v), nil
}
