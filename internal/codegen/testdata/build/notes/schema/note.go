// Package schema is the fixture whose generated output is committed under
// gen/ and compiled by the test binary.
//
// Compiling the emitted code is the point: a generated package that parses and
// formats but does not build is not a deliverable, and neither is one that
// builds but produces SQL SQLite rejects — so runtime_test.go runs the real
// statements against a real database.
package schema

import "github.com/FelineStateMachine/allons/local"

// Note mirrors the example application's model.
type Note struct {
	ID     local.ID `local:"id"`
	Title  string   `local:"lww"`
	Body   string   `local:"lww"`
	Tags   []string `local:"orset"`
	Pinned bool     `local:"lww"`
	Views  int64    `local:"counter"`

	Deleted bool `local:"tombstone"`

	CreatedAt local.HLC `local:"created"`
	UpdatedAt local.HLC `local:"updated"`
}

// +allons:index notes(pinned DESC, updated_hlc DESC) where deleted = 0
