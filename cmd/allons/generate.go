package main

import (
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/internal/codegen"
)

// `allons generate` is the whole of DESIGN.md §5.2 behind one verb, and
// `--check` is what makes committing gen/ safe: it fails CI when the checked-in
// output no longer matches schema/, which is the only thing standing between a
// reviewed schema hash and a build that silently misinterprets operations
// (DESIGN.md §5.3).

func cmdGenerate(e *env, args []string) int {
	c := newFlags(e, "generate")
	check := c.Bool("check", false, "fail if regeneration would change anything")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	// `allons generate ./...` is the spelling DESIGN.md §17 and the
	// //go:generate line both use. The generator works on the project root
	// rather than on a package pattern, so the argument is accepted and used
	// only to locate that root.
	proj, err := c.project(e)
	if err != nil {
		return u.failWith(err, exitCodeFor(err))
	}

	// sqlc is vendored through `go tool`, so the first invocation compiles it.
	// Saying so beats silence: a developer who thinks the generator has hung
	// reaches for Ctrl-C, and §17.2's whole point is that the tool is quiet when
	// things work and specific when they are slow or wrong.
	res, err := codegen.Generate(codegen.Options{
		Root:     proj.Root,
		DryRun:   *check,
		Progress: func(msg string) { u.detail("%s", msg) },
	})
	if err != nil {
		return u.fail(err)
	}

	if *check {
		return reportCheck(u, res)
	}
	reportGenerated(u, res)
	return exitOK
}

// reportGenerated prints the §17.2 summary line, plus the draft's state when
// there is one to say something about.
func reportGenerated(u *ui, res codegen.Result) {
	total := len(res.Written) + len(res.Unchanged)
	parts := []string{"generated", plural(total, "file")}
	if n := len(res.Written) + len(res.Removed); n > 0 {
		parts = append(parts, fmt.Sprintf("%d changed", n))
	}
	u.note("generated",
		map[string]any{
			"written": len(res.Written), "unchanged": len(res.Unchanged), "removed": len(res.Removed),
			"changes": changeFields(res.Changes),
		},
		parts...)
	for _, f := range res.Written {
		u.detail("+ %s", f)
	}
	for _, f := range res.Removed {
		u.detail("- %s", f)
	}
	reportSQLC(u, res.SQLC)
	reportDraft(u, res)
}

// reportSQLC says what happened to the read side.
//
// The fence runs whether or not sqlc is reachable, and that distinction has to
// be visible: an author whose queries were checked but whose gen/db is missing
// needs to know which half they have. A silent skip would look like a project
// with no queries.
func reportSQLC(u *ui, s codegen.SQLCStatus) {
	if len(s.Queries) == 0 {
		return
	}
	u.detail("checked %s", plural(len(s.Queries), "query file"))
	if s.Ran {
		u.detail("%s wrote gen/db", s.Command)
		return
	}
	u.advise(advice{
		Cause:  "the queries were checked, but sqlc did not run",
		Action: s.Skipped,
	})
}

// reportCheck renders the CI gate. Stale output is exit 1 — the checked
// condition failed — and the file list is on the default stream because it is
// the whole content of the answer.
func reportCheck(u *ui, res codegen.Result) int {
	if !res.Stale() {
		u.note("up_to_date", map[string]any{"files": len(res.Unchanged)},
			"generation up to date", plural(len(res.Unchanged), "file"))
		return exitOK
	}
	stale := append(append([]string(nil), res.Written...), res.Removed...)
	if u.asJSON {
		u.emit("stale", map[string]any{"files": stale, "exit": exitFailed})
		return exitFailed
	}
	fmt.Fprintln(u.err, strings.Join([]string{
		"generation is stale", plural(len(stale), "file") + " would change",
	}, sep))
	for _, f := range stale {
		fmt.Fprintln(u.err, "  "+f)
	}
	fmt.Fprintln(u.err, "  Run `allons generate` and commit the result.")
	return exitFailed
}

// reportDraft says what the unsealed draft now contains. A draft is normal
// during development, so this is one line rather than a warning; `schema seal`
// is where the decision to freeze it is made (DESIGN.md §6.4).
func reportDraft(u *ui, res codegen.Result) {
	if res.Draft == nil {
		return
	}
	d := res.Draft
	u.note("draft",
		map[string]any{
			"path": d.Path, "number": d.Number, "destructive": d.Destructive,
			"reasons": d.Reasons, "changes": changeFields(res.Changes),
		},
		"draft", d.Path, "seal it with: allons schema seal <name>")
	for _, ch := range res.Changes {
		u.detail("%s %s", ch.Target, ch.Detail)
	}
}

// changeFields renders schema changes for the JSON stream. Keys are stable
// because an editor extension keys on them.
func changeFields(changes []codegen.Change) []map[string]any {
	out := make([]map[string]any, 0, len(changes))
	for _, ch := range changes {
		out = append(out, map[string]any{
			"target": ch.Target, "field": ch.Field, "detail": ch.Detail,
			"severity": string(ch.Severity), "reason": ch.Reason, "suggest": ch.Suggest,
		})
	}
	return out
}

// packagePatternDir turns a Go package pattern into the directory it names.
// Only the prefix matters: `./...` and `./schema` both resolve inside the same
// project, and the generator reads the whole project either way.
func packagePatternDir(base, pattern string) string {
	pattern = strings.TrimSuffix(strings.TrimSuffix(pattern, "..."), "/")
	if pattern == "" || pattern == "." {
		return base
	}
	if strings.HasPrefix(pattern, "/") {
		return pattern
	}
	return base + "/" + pattern
}
