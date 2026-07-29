package oplog

import "fmt"

// This file is the whole protobuf dependency: about a hundred lines of varint
// and length-delimited framing, hand-written.
//
// Why not google.golang.org/protobuf. CanonicalBody is a *signature input*
// (DESIGN.md §7.1) — the same envelope must produce the same bytes on every
// peer, forever, across every future release of every library we link. That
// library's MarshalOptions{Deterministic: true} promises stable *map* ordering;
// it does not promise stable *field* ordering across versions, and nothing in
// its compatibility policy stops it from changing. Depending on it would put a
// signature contract inside somebody else's release notes. Owning the encoder
// is DESIGN.md rule 3 (own what is durable) and rule 5 (generation over
// reflection). The wire-compatibility test proves the bytes are ordinary
// protobuf that any third-party decoder reads.
//
// The format, in full:
//
//	varint            base-128, little-endian groups, high bit = continuation
//	tag               varint of (field_number << 3) | wire_type
//	wire type 0       varint payload
//	wire type 2       varint length, then that many bytes
//
// Two rules this encoder holds that proto3's default marshaller does not:
//
//  1. Fields are emitted in ascending field-number order. Protobuf permits any
//     order; a signed format cannot.
//
//  2. NOTHING IS OMITTED. A zero-valued field is still emitted. proto3's
//     "skip if it equals the default" is exactly the sort of rule two
//     implementations diverge on — one of them decides a 32-byte all-zero
//     epoch_id is "empty", the other does not, and every signature they
//     exchange fails for a reason neither can see. Emitting unconditionally
//     costs a handful of bytes and removes the question.
//
// The decoder is the mirror image and is strict about both: fields must arrive
// in ascending order, exactly once each, with the expected wire type, with
// minimally-encoded varints and exact lengths for the fixed-width fields.
// Anything else is not something this encoder produced, so it is ErrMalformed
// rather than something to interpret generously. Being liberal here would mean
// two byte sequences decoding to one envelope, and an envelope whose bytes are
// not uniquely determined is an envelope whose op_id is a matter of opinion.

// Field numbers, frozen. DESIGN.md §7.1 assigns these; they are versioned by
// protocol version, never by schema version, which is what lets a peer that
// cannot interpret an operation still verify and forward it (DESIGN.md §10.2).
const (
	fieldOpID        = 1
	fieldWorkspaceID = 2
	fieldReplicaID   = 3
	fieldSeq         = 4
	fieldHLC         = 5
	fieldSchemaVer   = 6
	fieldEpochID     = 7
	fieldKind        = 8
	fieldPayload     = 9
	fieldSignature   = 10
)

const (
	wireVarint = 0
	wireBytes  = 2
)

// All ten field numbers are below 16, so every tag is a single byte. The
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
// input, so every caller that keeps one copies it first — an Envelope that
// aliased a reused read buffer would mutate under the reducer.
type decoder struct {
	b []byte
	i int
}

func (d *decoder) done() bool { return d.i >= len(d.b) }

// varint decodes one base-128 group sequence. It rejects non-minimal encodings
// — 0x80 0x00 also means zero, and accepting it would give one envelope two
// valid byte representations and therefore two op_ids.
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
