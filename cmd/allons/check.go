package main

import (
	"context"
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/internal/codegen"
)

// `allons check` is the one command for editors and CI (DESIGN.md §17). Short
// commands are fast commands: people run the shortest thing repeatedly, so the
// shortest thing must reward the habit. Everything expensive — the full fault
// matrix, fuzzing, cross-compilation — lives behind separate verbs.
//
// It stops at the first failing step. `go vet` failing means `go test` is
// about to fail for the same reason, and printing both makes the developer
// read twice to learn once.

// checkStep is one gate and its outcome.
type checkStep struct {
	// Name is the stable key an editor branches on.
	Name string `json:"name"`
	// OK reports whether the step passed.
	OK bool `json:"ok"`
	// Detail is the one-line summary shown when the step passes.
	Detail string `json:"detail,omitempty"`
	// Output is the subprocess output, present only on failure.
	Output string `json:"output,omitempty"`
}

func cmdCheck(e *env, args []string) int {
	c := newFlags(e, "check")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	proj, err := c.project(e)
	if err != nil {
		return u.failWith(err, exitCodeFor(err))
	}

	ctx := context.Background()
	var steps []checkStep
	code := exitOK

	// Generation freshness first, and in memory: it is the cheapest gate and
	// the one most likely to be the real answer after a schema edit.
	res, genErr := codegen.Generate(codegen.Options{Root: proj.Root, DryRun: true})
	switch {
	case genErr != nil:
		steps = append(steps, checkStep{Name: "generate", Output: genErr.Error()})
		code = exitCodeFor(genErr)
	case res.Stale():
		stale := append(append([]string(nil), res.Written...), res.Removed...)
		steps = append(steps, checkStep{
			Name:   "generate",
			Output: plural(len(stale), "file") + " would change:\n  " + strings.Join(stale, "\n  ") + "\nRun `allons generate` and commit the result.",
		})
		code = exitFailed
	default:
		steps = append(steps, checkStep{Name: "generate", OK: true, Detail: "up to date"})
	}

	for _, verb := range []string{"vet", "test"} {
		if code != exitOK {
			break
		}
		out, err := runGo(ctx, proj.Root, verb, "./...")
		if err != nil {
			steps = append(steps, checkStep{Name: verb, Output: strings.TrimSpace(out)})
			code = exitFailed
			continue
		}
		steps = append(steps, checkStep{Name: verb, OK: true, Detail: "clean"})
	}

	if u.asJSON {
		u.emit("check", map[string]any{"ok": code == exitOK, "exit": code, "steps": steps})
		return code
	}
	reportSteps(u, steps, code)
	return code
}

// reportSteps prints one line on success and the failing step's output on
// failure. Passing steps are named but not narrated: an editor runs this on
// every save, and a five-line report for a clean tree is noise.
func reportSteps(u *ui, steps []checkStep, code int) {
	if code == exitOK {
		parts := []string{"checks passed"}
		for _, s := range steps {
			parts = append(parts, s.Name+" "+s.Detail)
		}
		u.note("check", map[string]any{"ok": true}, parts...)
		return
	}
	failed := steps[len(steps)-1]
	fmt.Fprintln(u.err, strings.Join([]string{"check failed", failed.Name}, sep))
	for _, line := range strings.Split(strings.TrimSpace(failed.Output), "\n") {
		fmt.Fprintln(u.err, "  "+line)
	}
}
