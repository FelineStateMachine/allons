package schema

import "github.com/FelineStateMachine/allons/local"

// The shapes Note does not have.
//
// Each of these exists because it produced code that parsed, gofmt'd, and did
// not compile. A model with only a counter references the replica but never the
// clock; a model with only a set is the mirror image; a model with only an
// identifier references neither — and Go does not tolerate an unused local, so
// the generator has to know which of the three it is emitting. Kinds covers the
// other axis: one field of every Go type a register accepts, so that a payload
// encoding nobody's example application exercises is still compiled.
//
// They earn their place by being built, not by being generated. The `--check`
// test proves the committed output is current and the test binary proves it
// compiles; a fixture that only reached gofmt would have passed for every defect
// in the list above.

// Tally has no clock and no register, so its merge names the replica and never
// the HLC.
type Tally struct {
	ID   local.ID `local:"id"`
	Hits int64    `local:"counter"`
}

// Bag is the mirror image: its merge names the HLC and never the replica.
type Bag struct {
	ID    local.ID `local:"id"`
	Items []string `local:"orset"`
}

// Ping is the degenerate model — an identifier and nothing else. A create for
// it carries no fields at all, which is still an operation: it is what brings
// the entity into existence.
type Ping struct {
	ID local.ID `local:"id"`
}

// Widget carries one field of every Go type an `lww` register accepts, so that
// each payload encoding and each range check is compiled rather than merely
// formatted.
type Widget struct {
	ID   local.ID   `local:"id"`
	Str  string     `local:"lww"`
	Flag bool       `local:"lww"`
	N    int        `local:"lww"`
	N8   int8       `local:"lww"`
	N16  int16      `local:"lww"`
	N32  int32      `local:"lww"`
	N64  int64      `local:"lww"`
	U8   uint8      `local:"lww"`
	U16  uint16     `local:"lww"`
	U32  uint32     `local:"lww"`
	F32  float32    `local:"lww"`
	F64  float64    `local:"lww"`
	Ref  local.ID   `local:"lww"`
	Seen local.HLC  `local:"lww"`
	Raw  []byte     `local:"lww"`
	Attn local.Blob `local:"blob"`

	Gone bool `local:"tombstone"`

	Born    local.HLC `local:"created"`
	Touched local.HLC `local:"updated"`
}
