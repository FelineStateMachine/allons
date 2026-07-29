package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/FelineStateMachine/allons/internal/codegen"
)

// Output discipline is a requirement rather than polish (DESIGN.md §17.2):
// quiet when things work, specific when they do not. Everything a developer
// needs on the default stream is a single `·`-joined line; per-file
// generation, op ids, and peer transitions are `--verbose` or `--json` only.
//
// One type owns both renderings so that a command cannot accidentally print
// a human line under `--json` and corrupt an editor's parse.

// sep joins the tokens of a status line. It is U+00B7 MIDDLE DOT, not a
// hyphen: it reads as a separator at a glance without looking like a range.
const sep = " · "

// failIndent is the column DESIGN.md §17.2 renders a diagnostic's action
// block at. It sits past the widest status prefix, so a wrapped action can
// never be mistaken for a second status line.
const failIndent = 17

// ui writes everything the CLI says. Commands hold one and never touch
// os.Stdout directly, which is what lets the tests drive every command
// in-process and assert on exact bytes.
type ui struct {
	out     io.Writer
	err     io.Writer
	verbose bool
	asJSON  bool
}

// note prints one status line. parts are joined with sep for a human; under
// --json the same event is emitted as one object carrying event plus fields.
//
// The two renderings are passed separately on purpose. A machine wants
// `{"event":"ready","url":"…","replicas":1}`; a human wants the sentence. Deriving
// one from the other would make both worse.
func (u *ui) note(event string, fields map[string]any, parts ...string) {
	if u.asJSON {
		u.emit(event, fields)
		return
	}
	fmt.Fprintln(u.out, strings.Join(parts, sep))
}

// detail prints only under --verbose. Per-file generation and process
// lifecycle go here so the default stream stays readable during a long dev
// session.
func (u *ui) detail(format string, args ...any) {
	if u.asJSON || !u.verbose {
		return
	}
	fmt.Fprintf(u.out, "  "+format+"\n", args...)
}

// advise prints something the developer should know that must not stop the
// command — a missing toolchain after `allons new` wrote the project, for
// instance. It goes to stderr so that a script capturing stdout gets only the
// command's result (DESIGN.md §17).
func (u *ui) advise(a advice) {
	if u.asJSON {
		u.emit("advice", map[string]any{"cause": a.Cause, "action": a.Action})
		return
	}
	fmt.Fprintln(u.err, "advice"+sep+a.Cause)
	if a.Action != "" {
		fmt.Fprintln(u.err, "  "+a.Action)
	}
}

// emit writes one JSON object to stdout. Output is newline-delimited rather
// than a single document because `allons dev` streams events for as long as it
// runs, and an editor should see the first one immediately.
func (u *ui) emit(event string, fields map[string]any) {
	obj := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		obj[k] = v
	}
	// Written last so a caller can never shadow the discriminator.
	obj["event"] = event
	b, err := json.Marshal(obj)
	if err != nil {
		// A field that will not marshal is a programming error in this
		// package, and swallowing it would make the stream silently lossy.
		fmt.Fprintf(u.err, "allons: cannot encode %s event: %v\n", event, err)
		return
	}
	fmt.Fprintln(u.out, string(b))
}

// fail renders err in the framework's house style — one sentence of cause, one
// of action (DESIGN.md §14.6) — and returns the exit code the caller should
// use. Identifiers and file locations appear only under --verbose, except for
// a generator diagnostic whose location *is* the cause.
func (u *ui) fail(err error) int {
	return u.failWith(err, exitCodeFor(err))
}

// failWith renders err and returns code, for the callers that know better than
// exitCodeFor what class of failure they are in.
func (u *ui) failWith(err error, code int) int {
	var ge *codegen.Error
	if errors.As(err, &ge) {
		u.failGenerator(ge, code)
		return code
	}
	if u.asJSON {
		u.emit("error", map[string]any{"message": err.Error(), "exit": code})
		return code
	}
	fmt.Fprintf(u.err, "error: %s\n", err.Error())
	return code
}

// failGenerator renders the `build failed · file:line · cause` form. The
// generator's diagnostics already carry a location and a one-sentence action,
// so the CLI's job is only to lay them out.
func (u *ui) failGenerator(ge *codegen.Error, code int) {
	if u.asJSON {
		u.emit("build_failed", map[string]any{
			"file": ge.File, "line": ge.Line,
			"cause": ge.Cause, "action": ge.Action, "exit": code,
		})
		return
	}
	parts := []string{"build failed"}
	if loc := location(ge); loc != "" {
		parts = append(parts, loc)
	}
	parts = append(parts, ge.Cause)
	fmt.Fprintln(u.err, strings.Join(parts, sep))
	if ge.Action != "" {
		pad := strings.Repeat(" ", failIndent)
		for _, line := range strings.Split(ge.Action, "\n") {
			fmt.Fprintln(u.err, pad+line)
		}
	}
}

// location renders a generator diagnostic's file:line, or "" when the fault
// belongs to the project rather than to one line of one file.
func location(ge *codegen.Error) string {
	switch {
	case ge.File == "":
		return ""
	case ge.Line > 0:
		return fmt.Sprintf("%s:%d", ge.File, ge.Line)
	default:
		return ge.File
	}
}

// exitCodeFor classifies an error into the documented codes. A generator
// diagnostic with a source location is the author's change (1); one without is
// the project failing to be readable at all (3).
func exitCodeFor(err error) int {
	var ge *codegen.Error
	if errors.As(err, &ge) {
		if ge.File == "" {
			return exitProject
		}
		return exitFailed
	}
	var ue *usageError
	if errors.As(err, &ue) {
		return exitUsage
	}
	return exitFailed
}

// usageError is a malformed invocation: a missing argument, an unknown
// command, or ambiguous targeting. It exits 2 rather than 1 so that a script
// can tell "you called this wrong" from "the answer is no".
type usageError struct {
	// Cause is one sentence naming what is wrong with the invocation.
	Cause string
	// Action is one sentence, or a short list, naming what to type instead.
	Action string
}

func (e *usageError) Error() string {
	if e.Action == "" {
		return e.Cause
	}
	return e.Cause + "\n  " + strings.ReplaceAll(e.Action, "\n", "\n  ")
}

// usagef builds a usageError with no action clause.
func usagef(format string, args ...any) error {
	return &usageError{Cause: fmt.Sprintf(format, args...)}
}
