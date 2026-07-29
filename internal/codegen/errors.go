package codegen

import (
	"fmt"
	"strings"
)

// Error is a generator diagnostic in the framework's house style: one sentence
// of cause, one of action, and — when the fault is in a file the author wrote —
// the exact file and line to open (DESIGN.md §14.6).
//
// The CLI renders these as `build failed · schema/note.go:17 · <cause>` with the
// action indented beneath, so neither half may be a paragraph.
type Error struct {
	// File is relative to the project root when the fault has a source
	// location, and empty when it does not.
	File string
	// Line is the 1-based line within File. Zero means "the file as a whole".
	Line int
	// Cause is one sentence naming what is wrong.
	Cause string
	// Action is one sentence naming what to do about it. It may span several
	// lines when it is a list, such as the set of valid CRDT kinds.
	Action string
}

func (e *Error) Error() string {
	var b strings.Builder
	if e.File != "" {
		b.WriteString(e.File)
		if e.Line > 0 {
			fmt.Fprintf(&b, ":%d", e.Line)
		}
		b.WriteString(": ")
	}
	b.WriteString(e.Cause)
	if e.Action != "" {
		b.WriteString("\n  ")
		// Indent continuation lines so a multi-line action still reads as one
		// block under the cause.
		b.WriteString(strings.ReplaceAll(e.Action, "\n", "\n  "))
	}
	return b.String()
}

// at builds a located diagnostic.
func at(file string, line int, cause, action string) *Error {
	return &Error{File: file, Line: line, Cause: cause, Action: action}
}

// errf builds an unlocated diagnostic, for faults that belong to the project
// rather than to one line of one file.
func errf(cause, action string) *Error {
	return &Error{Cause: cause, Action: action}
}
