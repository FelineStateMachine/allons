package codegen

// The two files that make a repository's write an operation: codec.go, which
// owns the payload bytes, and reducer.go, which owns the merge.
//
// Both are held to a higher standard than "it compiles". codec.go produces a
// signature input (DESIGN.md §7.1), so a reader has to be able to see exactly
// which bytes an operation is; reducer.go is where a wrong merge semantic is
// diagnosed, so DESIGN.md §5.3 requires it to be readable and steppable rather
// than a table an interpreter walks.

const codecTemplate = generatedHeader + `

package {{.Package}}

import (
	"encoding/binary"
	"fmt"
	"math"

	"github.com/FelineStateMachine/allons/local"
)

// The operation payloads for {{.Type}}, and the exact bytes they occupy.
//
// # Why this is hand-written and not protobuf
//
// A payload is a signature input: DESIGN.md §7.1 signs over the envelope, and
// the envelope carries these bytes verbatim. The same operation must therefore
// produce the same bytes on every peer, forever, across every future release of
// every library the application happens to link. Owning the encoder is what
// keeps that promise out of somebody else's release notes, and it is the same
// argument local/oplog/wire.go makes for the envelope itself. The format is
// ordinary protobuf, so a third-party decoder reads it; what is not ordinary is
// that this encoder is the only one we depend on.
//
// # The format
//
//	varint       base-128, little-endian groups, high bit = continuation
//	tag          varint of (field_number << 3) | wire_type
//	wire type 0  varint payload
//	wire type 2  varint length, then that many bytes
//
// Fields are emitted in ascending field-number order.
//
// # Presence, and why it is not proto3's
//
// An absent field and a field set to its zero value are different operations.
// Clearing a title writes the empty string; not touching the title writes
// nothing, and the merge for a field nobody wrote must not run at all. So a
// field is emitted **only when the operation sets it**, and every value-carrying
// field of Payload is a pointer so that the distinction survives in Go as well
// as on the wire. That is the opposite of the rule local/oplog/wire.go holds for
// the envelope, where every field is emitted unconditionally — an envelope has
// no optional fields, and a payload is almost entirely optional fields.
//
// # Strictness
//
// The decoder refuses anything this encoder would not have produced: an unknown
// field number, a wrong wire type, a repeated scalar, fields out of ascending
// order, a non-minimal varint, a length that overruns the buffer, or a fixed
// width that is not exact. None of it is skipped and none of it is defaulted.
// A payload carrying a field we do not understand is a payload we cannot claim
// to have applied, and a decoder that guessed would make two replicas' idea of
// the same operation differ with nothing to detect it. Every failure here
// reaches the pipeline as local.ReasonMalformedPayload.

// The operation kinds this model emits.
//
// A kind is a permanent, cross-version identifier. DESIGN.md §10.2 forbids ever
// reusing one with changed payload semantics — the successor to ` + "`" + `{{.KindUpdate}}` + "`" + ` is
// ` + "`" + `{{.KindUpdate}}.v2` + "`" + `, never a redefinition — because a peer that has been shut
// for six weeks will interpret the old meaning and no negotiation can reach it.
const (
	// KindCreate brings a {{.Type}} into existence and fixes its creation clock.
	// It is idempotent: the row is materialized with INSERT … ON CONFLICT DO
	// NOTHING, so the same operation arriving twice is a no-op rather than a
	// duplicate (DESIGN.md §7.1).
	KindCreate = {{quote .KindCreate}}

	// KindUpdate writes the fields its payload carries and nothing else. A
	// field the payload omits keeps its own clock, so a partial write cannot
	// make a field nobody changed look newer than it is.
	KindUpdate = {{quote .KindUpdate}}
{{if .OpTombstone}}
	// KindDelete sets the delete flag. It is a separate operation from an
	// update rather than a field of one, so that a field edit racing a delete
	// orders independently of it — which is what lets an undelete restore a
	// merged record instead of the record as it stood when the delete was
	// issued (DESIGN.md §7.3).
	KindDelete = {{quote .KindDelete}}
{{end}})

// Payload field numbers, frozen.
//
// Numbers follow the order the fields were declared in schema/, skipping the
// identifier (always field 1), the two clocks (derived from the envelope's HLC,
// never carried), and the delete flag (its own operation). Appending a field
// therefore leaves every existing number alone. Reordering the struct does not,
// which is why the assignment below is mixed into the schema hash: two builds
// that number a payload differently hard-reject each other rather than reading
// one another's fields through the wrong names (DESIGN.md §10.2).
const (
	fieldID = 1
{{range .Ops}}{{if .IsSet}}
	// fieldAdd{{.Name}} carries one added element; fieldRemove{{.Name}} carries one
	// element with the add-tags its remover had observed.
	fieldAdd{{.Name}} = {{.Num}}
	fieldRemove{{.Name}} = {{.RemoveNum}}
{{else}}	field{{.Name}} = {{.Num}}
{{end}}{{end}})
{{if .OpTombstone}}
// The delete payload numbers its own fields. It is a different message under a
// different kind, so it shares no numbering with the create and update payloads
// and never has to.
const (
	fieldDeleteID = 1
	fieldDeleted  = 2
)
{{end}}{{if .OpSets}}
// Field numbers inside one SetRemoval.
const (
	fieldRemovalElement = 1
	fieldRemovalTag     = 2
)
{{end}}
// Protobuf wire types. Only these two occur: everything is a varint or a
// length-delimited blob, so there is no fixed-width type to disagree about
// endianness on.
const (
	wireVarint = 0
	wireBytes  = 2
)

// Payload is the create and update operations' message.
//
// The two kinds share it because they merge identically — the only difference is
// that a create also fixes the creation clock — and one message means one
// encoder, one decoder, and one place a field can be forgotten.
type Payload struct {
	// ID names the entity. It is the only field an operation must carry: a
	// payload without one names nothing and is malformed.
	ID local.ID
{{range .Ops}}{{if .IsSet}}
	// Add{{.Name}} lists the elements this operation adds to {{$.Type}}.{{.Name}}.
	// The add-tag is not carried: the reducer derives it from the operation's
	// own content hash, so every replica mints the same tag for the same add
	// (DESIGN.md §7.3).
	Add{{.Name}} []{{.Elem}}

	// Remove{{.Name}} names, per element, the add-tags this replica had observed
	// when the operation was authored. A remove marks tags, never elements —
	// an add that had not arrived here is not named, so it survives and the
	// element stays present. That is what add-wins means.
	Remove{{.Name}} []SetRemoval
{{else if .IsCounter}}
	// {{.Name}} is the amount this operation adds to {{$.Type}}.{{.Name}}, which
	// may be negative. Nil means the operation does not touch the counter.
	// There is no absolute value to carry: assigning a counter is not
	// commutative, so the type has no Set (DESIGN.md §7.3).
	{{.Name}} {{.PayloadType}}
{{else}}
	// {{.Name}} is set when this operation writes {{$.Type}}.{{.Name}}, whose
	// replicated type is ` + "`" + `{{.Kind}}` + "`" + `. Nil means the operation leaves the field
	// alone — which is a different thing from writing its zero value.{{if .Deprecated}}
	//
	// The field is +allons:deprecated: it has left the Go API but not the wire.
	// A peer still running a build that can write it will keep sending these,
	// and a reducer that ignored them would diverge from that peer with nothing
	// to detect it (DESIGN.md §5.3).{{end}}
	{{.Name}} {{.PayloadType}}
{{end}}{{end}}}
{{if .OpSets}}
// SetRemoval is one element together with the add-tags a remover had observed
// for it.
//
// Carrying the tags rather than the element is the entire difference between an
// observed-remove set and a broken one: a remove keyed on the element would also
// delete a concurrent add nobody could see, silently discarding a write
// (DESIGN.md §7.3).
type SetRemoval struct {
	// Element is the set member being removed.
	Element string
	// Tags are the add-tags the removing replica held for Element.
	Tags [][]byte
}

func (r SetRemoval) encode() []byte {
	var b []byte
	b = appendStringField(b, fieldRemovalElement, r.Element)
	for _, tag := range r.Tags {
		b = appendBytesField(b, fieldRemovalTag, tag)
	}
	return b
}

func decodeSetRemoval(buf []byte) (SetRemoval, error) {
	var r SetRemoval
	d := &decoder{b: buf}
	last, seenElement := 0, false
	for !d.done() {
		num, wire, err := d.field()
		if err != nil {
			return SetRemoval{}, err
		}
		if num < last {
			return SetRemoval{}, malformed("field %d follows field %d", num, last)
		}
		last = num
		if wire != wireBytes {
			return SetRemoval{}, malformed("field %d has wire type %d, want %d", num, wire, wireBytes)
		}
		switch num {
		case fieldRemovalElement:
			if seenElement {
				return SetRemoval{}, malformed("field %d appears twice", num)
			}
			seenElement = true
			if r.Element, err = d.string(); err != nil {
				return SetRemoval{}, err
			}
		case fieldRemovalTag:
			raw, err := d.bytes()
			if err != nil {
				return SetRemoval{}, err
			}
			r.Tags = append(r.Tags, append([]byte(nil), raw...))
		default:
			return SetRemoval{}, malformed("unknown field %d in a set removal", num)
		}
	}
	if !seenElement {
		return SetRemoval{}, malformed("a set removal names no element")
	}
	return r, nil
}
{{end}}
// Encode returns the payload's bytes. They travel verbatim inside the envelope
// and are covered by its signature, so this function's output is a wire
// contract and not an implementation detail.
func (p Payload) Encode() []byte {
	var b []byte
	b = appendBytesField(b, fieldID, p.ID[:])
{{range .Ops}}{{if .IsSet}}	for _, element := range p.Add{{.Name}} {
		b = appendStringField(b, fieldAdd{{.Name}}, element)
	}
	for _, removal := range p.Remove{{.Name}} {
		b = appendBytesField(b, fieldRemove{{.Name}}, removal.encode())
	}
{{else}}	if p.{{.Name}} != nil {
		b = {{.Encode}}
	}
{{end}}{{end}}	return b
}

// DecodePayload reads a create or update payload. Every failure is a refusal
// rather than a best effort; see the strictness note at the top of this file.
func DecodePayload(b []byte) (Payload, error) {
	var p Payload
	d := &decoder{b: b}
	last, seenID := 0, false

	for !d.done() {
		num, wire, err := d.field()
		if err != nil {
			return Payload{}, err
		}
		if num < last {
			return Payload{}, malformed("field %d follows field %d", num, last)
		}
		last = num

		switch num {
		case fieldID:
			if seenID {
				return Payload{}, malformed("field %d appears twice", num)
			}
			seenID = true
			if wire != wireBytes {
				return Payload{}, malformed("field %d has wire type %d, want %d", num, wire, wireBytes)
			}
			raw, err := d.fixed(16)
			if err != nil {
				return Payload{}, err
			}
			copy(p.ID[:], raw)
{{range .Ops}}{{if .IsSet}}		case fieldAdd{{.Name}}:
			if wire != wireBytes {
				return Payload{}, malformed("field %d has wire type %d, want %d", num, wire, wireBytes)
			}
			element, err := d.string()
			if err != nil {
				return Payload{}, err
			}
			p.Add{{.Name}} = append(p.Add{{.Name}}, element)
		case fieldRemove{{.Name}}:
			if wire != wireBytes {
				return Payload{}, malformed("field %d has wire type %d, want %d", num, wire, wireBytes)
			}
			raw, err := d.bytes()
			if err != nil {
				return Payload{}, err
			}
			removal, err := decodeSetRemoval(raw)
			if err != nil {
				return Payload{}, err
			}
			p.Remove{{.Name}} = append(p.Remove{{.Name}}, removal)
{{else}}		case field{{.Name}}:
			if p.{{.Name}} != nil {
				return Payload{}, malformed("field %d appears twice", num)
			}
			if wire != {{.Wire}} {
				return Payload{}, malformed("field %d has wire type %d, want %d", num, wire, {{.Wire}})
			}
{{range .Decode}}			{{.}}
{{end}}{{end}}{{end}}		default:
			return Payload{}, malformed("unknown field %d", num)
		}
	}
	if !seenID {
		return Payload{}, malformed("no entity id")
	}
	return p, nil
}
{{if .OpTombstone}}
// DeletePayload is the delete operation's message: an entity and the value the
// flag takes. Restoring is the same operation with the flag false, because the
// flag is an LWW register over a boolean and not a one-way door — an undelete
// has to be orderable against the delete it reverses (DESIGN.md §7.3).
type DeletePayload struct {
	// ID names the entity.
	ID local.ID
	// Deleted is the value the flag takes: true tombstones, false restores.
	Deleted bool
}

// Encode returns the delete payload's bytes.
func (p DeletePayload) Encode() []byte {
	var b []byte
	b = appendBytesField(b, fieldDeleteID, p.ID[:])
	b = appendBoolField(b, fieldDeleted, p.Deleted)
	return b
}

// DecodeDeletePayload reads a delete payload. Both fields are required: a
// delete that omitted the flag would default to something the author did not
// sign.
func DecodeDeletePayload(b []byte) (DeletePayload, error) {
	var p DeletePayload
	d := &decoder{b: b}
	last := 0
	var seenID, seenDeleted bool

	for !d.done() {
		num, wire, err := d.field()
		if err != nil {
			return DeletePayload{}, err
		}
		if num < last {
			return DeletePayload{}, malformed("field %d follows field %d", num, last)
		}
		last = num

		switch num {
		case fieldDeleteID:
			if seenID {
				return DeletePayload{}, malformed("field %d appears twice", num)
			}
			seenID = true
			if wire != wireBytes {
				return DeletePayload{}, malformed("field %d has wire type %d, want %d", num, wire, wireBytes)
			}
			raw, err := d.fixed(16)
			if err != nil {
				return DeletePayload{}, err
			}
			copy(p.ID[:], raw)
		case fieldDeleted:
			if seenDeleted {
				return DeletePayload{}, malformed("field %d appears twice", num)
			}
			seenDeleted = true
			if wire != wireVarint {
				return DeletePayload{}, malformed("field %d has wire type %d, want %d", num, wire, wireVarint)
			}
			if p.Deleted, err = d.bool(); err != nil {
				return DeletePayload{}, err
			}
		default:
			return DeletePayload{}, malformed("unknown field %d", num)
		}
	}
	switch {
	case !seenID:
		return DeletePayload{}, malformed("no entity id")
	case !seenDeleted:
		return DeletePayload{}, malformed("no delete flag")
	}
	return p, nil
}
{{end}}
// ── the encoder ─────────────────────────────────────────────────────────────
//
// A hundred lines of varint framing, generated into each model's package
// because generated code lives in the application's own module and so cannot
// reach an internal helper. The alternative — exporting these from local —
// would put the payload format in the framework's public API, where changing it
// becomes somebody else's compile error rather than a regeneration.

func appendVarint(b []byte, v uint64) []byte {
	for v >= 0x80 {
		b = append(b, byte(v)|0x80)
		v >>= 7
	}
	return append(b, byte(v))
}

func appendTag(b []byte, num, wire int) []byte {
	return appendVarint(b, uint64(num)<<3|uint64(wire))
}

func appendVarintField(b []byte, num int, v uint64) []byte {
	return appendVarint(appendTag(b, num, wireVarint), v)
}

// appendSignedField zigzags before it encodes, so that a small negative number
// costs one byte rather than ten.
func appendSignedField(b []byte, num int, v int64) []byte {
	return appendVarintField(b, num, uint64(v<<1)^uint64(v>>63))
}

func appendBoolField(b []byte, num int, v bool) []byte {
	n := uint64(0)
	if v {
		n = 1
	}
	return appendVarintField(b, num, n)
}

func appendBytesField(b []byte, num int, p []byte) []byte {
	b = appendVarint(appendTag(b, num, wireBytes), uint64(len(p)))
	return append(b, p...)
}

func appendStringField(b []byte, num int, s string) []byte {
	b = appendVarint(appendTag(b, num, wireBytes), uint64(len(s)))
	return append(b, s...)
}

// appendFloatField writes the IEEE-754 bits big-endian in a length-delimited
// field. The bits rather than a decimal rendering, because a float that
// round-trips through text is a float that does not always come back; and
// big-endian in an explicit eight bytes rather than protobuf's fixed64, because
// this encoder has exactly two wire types and adding a third to save one byte
// would be a third thing two implementations could disagree about.
func appendFloatField(b []byte, num int, v float64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], math.Float64bits(v))
	return appendBytesField(b, num, buf[:])
}

// ── the decoder ─────────────────────────────────────────────────────────────

// decoder walks a buffer without copying. Every sub-slice it returns aliases
// the input, so a caller that keeps one copies it first.
type decoder struct {
	b []byte
	i int
}

func (d *decoder) done() bool { return d.i >= len(d.b) }

// varint rejects non-minimal encodings: 0x80 0x00 also means zero, and
// accepting it would give one payload two byte representations and therefore two
// op_ids for one operation.
func (d *decoder) varint() (uint64, error) {
	var v uint64
	var shift uint
	start := d.i
	for {
		if d.i >= len(d.b) {
			return 0, malformed("truncated varint at offset %d", start)
		}
		c := d.b[d.i]
		d.i++
		n := d.i - start
		if n > 10 {
			return 0, malformed("varint longer than 10 bytes at offset %d", start)
		}
		if n == 10 && c > 1 {
			return 0, malformed("varint overflows 64 bits at offset %d", start)
		}
		v |= uint64(c&0x7f) << shift
		if c < 0x80 {
			if n > 1 && c == 0 {
				return 0, malformed("non-minimal varint at offset %d", start)
			}
			return v, nil
		}
		shift += 7
	}
}

func (d *decoder) signed() (int64, error) {
	v, err := d.varint()
	if err != nil {
		return 0, err
	}
	return int64(v>>1) ^ -int64(v&1), nil
}

// bool refuses anything but 0 and 1. proto3 would read 2 as true, which would
// make two byte sequences mean one operation.
func (d *decoder) bool() (bool, error) {
	v, err := d.varint()
	if err != nil {
		return false, err
	}
	if v > 1 {
		return false, malformed("boolean is %d, want 0 or 1", v)
	}
	return v == 1, nil
}

// bytes checks the declared length against what is actually left before any
// slicing, so a hostile length cannot drive an allocation or a panic.
func (d *decoder) bytes() ([]byte, error) {
	n, err := d.varint()
	if err != nil {
		return nil, err
	}
	if n > uint64(len(d.b)-d.i) {
		return nil, malformed("length %d overruns the %d bytes remaining", n, len(d.b)-d.i)
	}
	p := d.b[d.i : d.i+int(n)]
	d.i += int(n)
	return p, nil
}

func (d *decoder) string() (string, error) {
	p, err := d.bytes()
	if err != nil {
		return "", err
	}
	return string(p), nil
}

// fixed reads a length-delimited field whose width is exact rather than a
// maximum. A 15-byte identifier that we zero-extended would name an entity
// nobody else can address.
func (d *decoder) fixed(n int) ([]byte, error) {
	p, err := d.bytes()
	if err != nil {
		return nil, err
	}
	if len(p) != n {
		return nil, malformed("field is %d bytes, want %d", len(p), n)
	}
	return p, nil
}

func (d *decoder) float() (float64, error) {
	p, err := d.fixed(8)
	if err != nil {
		return 0, err
	}
	return math.Float64frombits(binary.BigEndian.Uint64(p)), nil
}

func (d *decoder) field() (num, wire int, err error) {
	t, err := d.varint()
	if err != nil {
		return 0, 0, err
	}
	num, wire = int(t>>3), int(t&7)
	if num == 0 {
		return 0, 0, malformed("field number 0 is not valid")
	}
	return num, wire, nil
}

// malformed is every decode failure. The pipeline turns it into
// local.ReasonMalformedPayload, so the reason a support bundle greps for is one
// value rather than a family of prose (DESIGN.md §14.2).
func malformed(format string, args ...any) error {
	return fmt.Errorf("{{.Package}}: malformed payload: "+format, args...)
}
`

const reducerTemplate = generatedHeader + `

package {{.Package}}

import (
{{if .OpSets}}	"encoding/binary"
{{end}}	"fmt"

	"github.com/FelineStateMachine/allons/local"
)

// The merge, one reducer per operation kind.
//
// This is code to read and to step through in a debugger, not table-driven
// interpretation (DESIGN.md §5.3). If two devices disagree about what happened
// to a {{.Type}}, the answer is in this file: every statement that can run is a
// literal below, and every bind is beside it.
//
// A reducer is called for local and remote operations alike — DESIGN.md §7.4
// has exactly one apply path, and a repository reaches it through Emit rather
// than writing rows itself. It may also be called again for an operation that
// already landed, so every statement here is idempotent, commutative, and
// associative, which is the definition of convergence for these types.
//
// Every Apply returns what it wrote. On the local path a repository also reports
// the same rows through tx.Notify, but there is no repository call behind a peer's
// operation — so without the report a state-derived projection would be handed an
// empty set on every remote apply, and its contract reads that as *recompute
// everything*. That is what made catch-up quadratic, and it is why the report is a
// return value: forgetting it does not compile (see local.Touched).
//
// Determinism is a hard requirement (DESIGN.md §19.1): no wall clock, no
// randomness, no map iteration reaching the output, no floating-point
// comparison. Everything ordered here is ordered by the payload's own sequence
// or by a column the database sorts.

// The merge statements, built at generate time from local/crdt so that what
// ships is a literal rather than a call into a builder. Each one's bind order
// is documented on the builder that produced it.
const (
	// materializeStmt writes the skeleton row every merge lands on. It runs
	// first in every reducer because an update for an entity can arrive before
	// the create that made it: DESIGN.md §7.4 applies what has been received in
	// the order it was received. The skeleton carries a zero clock in every
	// metadata column, so the create wins every column against it when it
	// eventually lands.
	materializeStmt = {{quote .MaterializeStmt}}
{{if .CreatedStmt}}
	// createdStmt fixes the creation clock. See ops.go in the generator for why
	// the guard takes the earliest create rather than the latest.
	createdStmt = {{quote .CreatedStmt}}
{{end}}{{if .UpdatedStmt}}
	// updatedStmt advances the update clock, which is the maximum HLC of every
	// operation applied to the entity. MAX is a lattice join, which is why it
	// can run from every reducer without anyone tracking what was latest.
	updatedStmt = {{quote .UpdatedStmt}}
{{end}}{{range .OpRegisters}}
	// {{.StmtConst}} merges {{$.Type}}.{{.Name}} (` + "`" + `{{.Kind}}` + "`" + `). The WHERE clause is
	// the (hlc, replica) comparison of DESIGN.md §7.3; being a strict ` + "`" + `<` + "`" + ` is what
	// makes a redelivered operation touch no rows.
	{{.StmtConst}} = {{quote .Stmt}}
{{end}}{{with .OpTombstone}}
	// {{.StmtConst}} merges the delete flag. The flag sits in the middle of the
	// sort key, which is the whole of DESIGN.md §7.3's exception: on an exact
	// HLC tie a delete beats a concurrent restore.
	//
	// It sets a flag and nothing else. Every other column keeps its value, so a
	// field update that raced the delete still lands on its own column and an
	// undelete carrying a later HLC restores a merged record.
	{{.StmtConst}} = {{quote .Stmt}}
{{end}}{{range .OpSets}}
	// {{.StmtConst}} adds one (element, tag) pair to {{$.Type}}.{{.Name}}. One row
	// per add, not per element: that is what a later concurrent remove cannot
	// know about, and what makes add-wins work.
	{{.StmtConst}} = {{quote .Stmt}}

	// {{.RemoveStmtConst}} marks one add-tag removed. Keyed on the tag, never on
	// the element — a remove keyed on the element would also delete a
	// concurrent add the remover never saw.
	{{.RemoveStmtConst}} = {{quote .RemoveStmt}}
{{end}}{{range .OpCounters}}
	// {{.StmtConst}} accumulates {{$.Type}}.{{.Name}} for one replica. It is not
	// idempotent on its own and does not need to be: op_id is a content hash and
	// the primary key of the log, so DESIGN.md §7.4 step 2 returns
	// AlreadyApplied before this statement is reached a second time.
	{{.StmtConst}} = {{quote .Stmt}}
{{end}})

// Reducers returns this model's reducers, one per operation kind.
//
// The two versions are passed in rather than read from gen/, because gen/
// imports this package and the reverse would cycle. They are the values
// gen/registry.go advertises: an operation whose schema version is above what a
// reducer declares readable is quarantined and forwarded rather than guessed at
// (DESIGN.md §10.2).
//
// Used by generated code.
func Reducers(schemaVersion, minReadable uint32) []local.Reducer {
	return []local.Reducer{
		createReducer{schemaVersion: schemaVersion, minReadable: minReadable},
		updateReducer{schemaVersion: schemaVersion, minReadable: minReadable},
{{if .OpTombstone}}		deleteReducer{schemaVersion: schemaVersion, minReadable: minReadable},
{{end}}	}
}

// createReducer applies ` + "`" + `{{.KindCreate}}` + "`" + `.
type createReducer struct{ schemaVersion, minReadable uint32 }

// Kind is the operation kind this reduces.
func (r createReducer) Kind() string { return KindCreate }

// SchemaVersion is the app schema version that introduced this kind.
func (r createReducer) SchemaVersion() uint32 { return r.schemaVersion }

// MinReadable is the oldest app schema version whose payloads this build reads.
func (r createReducer) MinReadable() uint32 { return r.minReadable }

// Apply materializes the entity and merges whatever the create wrote.
//
// It is idempotent because materializeStmt is, and because every merge below
// compares clocks. Two replicas cannot concurrently create one entity — that
// would need them to have chosen the same identifier — so the only way this runs
// twice for one id is redelivery, which the comparison absorbs.
//
// The row it reports is the entity itself, even for a create carrying no fields:
// materializeStmt wrote a row, so a projection keyed on this model has something
// new to account for.
func (r createReducer) Apply(tx *local.Tx, h local.OpHeader, payload []byte) (local.Touched, error) {
	p, err := DecodePayload(payload)
	if err != nil {
		return local.TouchedEverything(), local.Reject(local.ReasonMalformedPayload, err.Error())
	}
	if err := merge(tx, h, p); err != nil {
		return local.TouchedEverything(), err
	}
{{if .CreatedStmt}}	if _, err := tx.Exec(createdStmt, int64(h.HLC), h.WorkspaceID, p.ID, int64(h.HLC)); err != nil {
		return local.TouchedEverything(), fmt.Errorf("{{.Package}}: merge the creation clock: %w", err)
	}
{{end}}	return local.TouchedRows(local.EntityRef{Model: table, ID: p.ID, Fields: {{if .Ops}}touchedFields(p){{else}}nil{{end}}}), nil
}

// updateReducer applies ` + "`" + `{{.KindUpdate}}` + "`" + `.
type updateReducer struct{ schemaVersion, minReadable uint32 }

// Kind is the operation kind this reduces.
func (r updateReducer) Kind() string { return KindUpdate }

// SchemaVersion is the app schema version that introduced this kind.
func (r updateReducer) SchemaVersion() uint32 { return r.schemaVersion }

// MinReadable is the oldest app schema version whose payloads this build reads.
func (r updateReducer) MinReadable() uint32 { return r.minReadable }

// Apply merges the fields the update carries.
//
// It materializes the row first, exactly as the create does: delivery order is
// not causal order, and an update whose create has not arrived yet must land on
// something rather than be dropped (DESIGN.md §7.4).
func (r updateReducer) Apply(tx *local.Tx, h local.OpHeader, payload []byte) (local.Touched, error) {
	p, err := DecodePayload(payload)
	if err != nil {
		return local.TouchedEverything(), local.Reject(local.ReasonMalformedPayload, err.Error())
	}
	if err := merge(tx, h, p); err != nil {
		return local.TouchedEverything(), err
	}
	return local.TouchedRows(local.EntityRef{Model: table, ID: p.ID, Fields: {{if .Ops}}touchedFields(p){{else}}nil{{end}}}), nil
}
{{if .OpTombstone}}
// deleteReducer applies ` + "`" + `{{.KindDelete}}` + "`" + `.
type deleteReducer struct{ schemaVersion, minReadable uint32 }

// Kind is the operation kind this reduces.
func (r deleteReducer) Kind() string { return KindDelete }

// SchemaVersion is the app schema version that introduced this kind.
func (r deleteReducer) SchemaVersion() uint32 { return r.schemaVersion }

// MinReadable is the oldest app schema version whose payloads this build reads.
func (r deleteReducer) MinReadable() uint32 { return r.minReadable }

// Apply sets the delete flag, and touches nothing else.
//
// Not a DELETE, and not a clear: the row and every value in it stay. A title
// edit that raced this delete still merges into its own column, so a later
// restore returns the merged record rather than the one that existed when the
// delete was issued — "I deleted it, Bob edited the title, I restored it, Bob's
// title is there" (DESIGN.md §7.3).
func (r deleteReducer) Apply(tx *local.Tx, h local.OpHeader, payload []byte) (local.Touched, error) {
	p, err := DecodeDeletePayload(payload)
	if err != nil {
		return local.TouchedEverything(), local.Reject(local.ReasonMalformedPayload, err.Error())
	}
	ws, hlc, rep := h.WorkspaceID, int64(h.HLC), h.ReplicaID

	if _, err := tx.Exec(materializeStmt, ws, p.ID); err != nil {
		return local.TouchedEverything(), fmt.Errorf("{{.Package}}: materialize %s: %w", p.ID, err)
	}
	if _, err := tx.Exec({{.OpTombstone.StmtConst}}, {{.OpTombstone.Bind}}); err != nil {
		return local.TouchedEverything(), fmt.Errorf("{{.Package}}: merge {{.OpTombstone.Name}}: %w", err)
	}
{{if .UpdatedStmt}}	if _, err := tx.Exec(updatedStmt, hlc, ws, p.ID); err != nil {
		return local.TouchedEverything(), fmt.Errorf("{{.Package}}: advance the update clock: %w", err)
	}
{{end}}	// The one field a delete writes, spelled as the repository's own change feed
	// spells it — the Go field name, not the column.
	return local.TouchedRows(local.EntityRef{Model: table, ID: p.ID, Fields: []string{ {{quote .OpTombstone.Name}} }}), nil
}
{{end}}
// merge is the create and update reducers' shared body. The two kinds merge
// identically; a create additionally fixes the creation clock, which is the
// only reason they are two kinds and not one.
func merge(tx *local.Tx, h local.OpHeader, p Payload) error {
	ws{{if or .MergeNeedsHLC .MergeNeedsRep}}, hlc, rep{{end}} := h.WorkspaceID{{if or .MergeNeedsHLC .MergeNeedsRep}}, int64(h.HLC), h.ReplicaID{{end}}
{{if and .MergeNeedsHLC (not .MergeNeedsRep)}}	_ = rep
{{end}}{{if and .MergeNeedsRep (not .MergeNeedsHLC)}}	_ = hlc
{{end}}
	if _, err := tx.Exec(materializeStmt, ws, p.ID); err != nil {
		return fmt.Errorf("{{.Package}}: materialize %s: %w", p.ID, err)
	}
{{range .OpRegisters}}
	if p.{{.Name}} != nil {
		if _, err := tx.Exec({{.StmtConst}}, {{.Bind}}); err != nil {
			return fmt.Errorf("{{$.Package}}: merge {{.Name}}: %w", err)
		}
	}
{{end}}
{{- range .OpSets}}
	for i, element := range p.Add{{.Name}} {
		if _, err := tx.Exec({{.StmtConst}}, ws, p.ID, element, addTag(h.OpID, fieldAdd{{.Name}}, i), hlc); err != nil {
			return fmt.Errorf("{{$.Package}}: add {{.Name}}: %w", err)
		}
	}
	for _, removal := range p.Remove{{.Name}} {
		// Only the tags this operation's author had observed.
		for _, tag := range removal.Tags {
			if _, err := tx.Exec({{.RemoveStmtConst}}, ws, p.ID, removal.Element, tag, hlc); err != nil {
				return fmt.Errorf("{{$.Package}}: remove {{.Name}}: %w", err)
			}
		}
		// Plus the tags this same operation minted for that element, which the
		// author observed by definition — Add and Remove of one element in one
		// call means "end up without it", and no other reading of that call is
		// available to somebody who wrote it.
		for i, element := range p.Add{{.Name}} {
			if element != removal.Element {
				continue
			}
			if _, err := tx.Exec({{.RemoveStmtConst}}, ws, p.ID, element, addTag(h.OpID, fieldAdd{{.Name}}, i), hlc); err != nil {
				return fmt.Errorf("{{$.Package}}: remove {{.Name}}: %w", err)
			}
		}
	}
{{end}}
{{- range .OpCounters}}
	if p.{{.Name}} != nil {
		// A decrement accumulates in neg, never as a negative pos: both halves
		// must grow monotonically for the merge to be a lattice join.
		pos, neg := *p.{{.Name}}, int64(0)
		if pos < 0 {
			pos, neg = 0, -*p.{{.Name}}
		}
		if _, err := tx.Exec({{.StmtConst}}, ws, p.ID, rep, pos, neg); err != nil {
			return fmt.Errorf("{{$.Package}}: accumulate {{.Name}}: %w", err)
		}
	}
{{end}}
{{- if .UpdatedStmt}}
	if _, err := tx.Exec(updatedStmt, hlc, ws, p.ID); err != nil {
		return fmt.Errorf("{{.Package}}: advance the update clock: %w", err)
	}
{{end}}	return nil
}
{{if .Ops}}
// touchedFields names the {{.Type}} fields this payload carried. It is what the
// reducer reports having written, and therefore what a state-derived projection
// refreshes for rather than recomputing itself whole (DESIGN.md §7.5).
//
// The names are Go field names, not column names, and they are the same names the
// generated repository reports through tx.Notify on the local path. That is not a
// coincidence to be maintained by hand: a local write and a remote write of one
// operation must hand a projection the same changed set, or DESIGN.md rule 2's
// single reducer has stopped being true of the read model. A set reports its own
// field name for an add or a remove, because the entity a projection keys on is
// the parent — the side table is where the element rows live, not what changed.
//
// The order is the payload's field-number order: a literal sequence of appends,
// never an iteration over a map. A reducer whose output order came from map
// iteration is non-deterministic in exactly the way DESIGN.md §19.1 forbids.
func touchedFields(p Payload) []string {
	fields := make([]string, 0, {{len .Ops}})
{{range .Ops}}{{if .IsSet}}	if len(p.Add{{.Name}}) > 0 || len(p.Remove{{.Name}}) > 0 {
		fields = append(fields, {{quote .Name}})
	}
{{else}}	if p.{{.Name}} != nil {
		fields = append(fields, {{quote .Name}})
	}
{{end}}{{end}}	return fields
}
{{end}}{{if .OpSets}}
// addTag builds the tag that identifies one add: the operation's content hash,
// the payload field the add belongs to, and the add's index within that field.
//
// Deriving it rather than carrying it in the payload is what makes it the same
// on every replica — op_id is a content hash, so every peer that holds the
// operation computes the identical tag without anybody transmitting it. Two
// adds of the same element by different operations get different tags, which is
// exactly the distinction a remove needs in order to leave alone an add it never
// saw (DESIGN.md §7.3).
func addTag(op local.OpID, field, index int) []byte {
	tag := make([]byte, 40)
	copy(tag, op[:])
	binary.BigEndian.PutUint32(tag[32:36], uint32(field))
	binary.BigEndian.PutUint32(tag[36:40], uint32(index))
	return tag
}
{{end}}`
