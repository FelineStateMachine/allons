// Package schema is the fixture whose generated output is committed under
// gen/ and compiled by the test binary.
//
// Compiling the emitted code is the point: a generated package that parses and
// formats but does not build is not a deliverable, and neither is one that
// builds but produces SQL SQLite rejects — so runtime_test.go runs the real
// statements against a real database.
//
// The model uses every replicated type the generator supports, including the
// two that have no analogue in the example application — a REAL register and an
// attachment reference — and one deprecated field. Each of those is a distinct
// payload encoding and a distinct merge, and a fixture that omitted them would
// leave the codec for a float or a content hash checked only by gofmt.
package schema

import "github.com/FelineStateMachine/allons/local"

// Note mirrors the example application's model, widened to cover the kinds the
// example has no use for.
type Note struct {
	ID     local.ID   `local:"id"`
	Title  string     `local:"lww"`
	Body   string     `local:"lww"`
	Tags   []string   `local:"orset"`
	Pinned bool       `local:"lww"`
	Rank   float64    `local:"lww"`
	Views  int64      `local:"counter"`
	Cover  local.Blob `local:"blob"`

	// Legacy keeps the deprecation path covered: the column survives in
	// SQLite, the field leaves the generated Go API, and the payload still
	// carries it — a peer running the build that can still write it keeps
	// sending these, and a reducer that ignored them would diverge from that
	// peer with nothing to detect it (DESIGN.md §5.3).
	//
	// +allons:deprecated
	Legacy string `local:"lww"`

	Deleted bool `local:"tombstone"`

	CreatedAt local.HLC `local:"created"`
	UpdatedAt local.HLC `local:"updated"`
}

// +allons:index notes(pinned DESC, updated_hlc DESC) where deleted = 0
