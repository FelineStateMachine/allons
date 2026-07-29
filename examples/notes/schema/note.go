// Package schema declares the application's data model. Nothing here is ever
// instantiated at runtime — the structs are read once, at build time, by
// `allons generate`, which emits the typed repositories in gen/ that the
// application actually uses (DESIGN.md §5.1).
package schema

import "github.com/FelineStateMachine/allons/local"

//go:generate allons generate ./...

// Note is the example application's one model.
//
// The `local:` tags are the whole schema language, and the choice each one
// makes is how two concurrent edits merge. Title and Body are `lww` because a
// scalar has one value and the later write should win. Tags is `orset` because
// two devices adding different tags offline must both survive — `lww` there
// would replace the whole slice and lose one device's additions. Views is a
// `counter` because increments commute; it has no Set verb, and that is the
// point.
//
// Getting these right before shipping matters: changing a field's kind after
// release is a versioned migration of everyone's data, and the generator
// refuses it (DESIGN.md §6.4). `allons schema explain schema.Note.Tags` says
// which kind fits and what the alternatives cost.
type Note struct {
	ID     local.ID `local:"id"`
	Title  string   `local:"lww"`
	Body   string   `local:"lww"`
	Tags   []string `local:"orset"`
	Pinned bool     `local:"lww"`
	Views  int64    `local:"counter"`

	// A tombstone, not a delete. The row stays, flagged, so that an undelete
	// restores a *merged* record rather than a stale one — which is what a
	// user means by "I deleted it, Bob edited the title, I restored it"
	// (DESIGN.md §7.3).
	Deleted bool `local:"tombstone"`

	CreatedAt local.HLC `local:"created"`
	UpdatedAt local.HLC `local:"updated"`
}

// +allons:index notes(pinned DESC, updated_hlc DESC) where deleted = 0
