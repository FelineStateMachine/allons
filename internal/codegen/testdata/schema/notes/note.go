// Package schema is the generator's primary fixture: one model using every
// replicated type the generator supports, so that a change in emission shows up
// somewhere in this file's output rather than in a corner nothing covers.
package schema

import "github.com/FelineStateMachine/allons/local"

// Note exercises id, lww over three Go types, orset, counter, blob, tombstone,
// created, and updated.
type Note struct {
	ID     local.ID   `local:"id"`
	Title  string     `local:"lww"`
	Body   string     `local:"lww"`
	Tags   []string   `local:"orset"`
	Pinned bool       `local:"lww"`
	Rank   float64    `local:"lww"`
	Views  int64      `local:"counter"`
	Cover  local.Blob `local:"blob"`

	// Legacy is here to keep the deprecation path covered: the column survives
	// in SQLite, the field leaves the generated Go API.
	//
	// +allons:deprecated
	Legacy string `local:"lww"`

	Deleted bool `local:"tombstone"`

	CreatedAt local.HLC `local:"created"`
	UpdatedAt local.HLC `local:"updated"`
}

// +allons:index notes(pinned DESC, updated_hlc DESC) where deleted = 0
