// Package schema declares two models so that deleting one can be observed:
// the generated package for a model that no longer exists must be removed
// rather than left behind for the build to keep compiling (DESIGN.md §17.2).
package schema

import "github.com/FelineStateMachine/allons/local"

// Note is the model that stays.
type Note struct {
	ID    local.ID  `local:"id"`
	Title string    `local:"lww"`
	Seen  local.HLC `local:"updated"`
}

// Entry exercises the pluralisation rule's consonant-plus-y branch: the table
// is "entries", not "entrys".
type Entry struct {
	ID   local.ID `local:"id"`
	Body string   `local:"lww"`
}
