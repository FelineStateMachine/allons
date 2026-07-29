package main

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
)

// Toolchain checks are advice here and blocking in `dev` and `doctor`
// (DESIGN.md §17). The split matters: a developer on a fresh machine should
// end up with a project on disk and a sentence telling them what to install,
// not an empty directory and a refusal.

// minGo is the language version the framework requires. It is the same value
// the scaffolded go.mod declares, so a project that builds here builds there.
const minGo = "1.25"

// frameworkVersion is the allons release a scaffolded go.mod requires. v0.0.x
// is internal and makes no compatibility promise, which is why the scaffold
// pins a version rather than tracking a branch.
const frameworkVersion = "0.0.1"

// advice is one thing the developer should know but which must not stop the
// command. Cause and Action are one sentence each, per DESIGN.md §14.6.
type advice struct {
	// Cause is what was found.
	Cause string
	// Action is what to do about it.
	Action string
}

// toolchainAdvice reports what is missing or too old to build the project it
// just wrote. It never returns an error: being unable to check is itself only
// worth a sentence.
func toolchainAdvice() []advice {
	var out []advice

	path, err := exec.LookPath("go")
	if err != nil {
		return append(out, advice{
			Cause:  "no Go toolchain on PATH",
			Action: "Install Go " + minGo + " or newer from https://go.dev/dl, then run `allons dev`.",
		})
	}

	ver, err := goVersion(path)
	if err != nil {
		return append(out, advice{
			Cause:  fmt.Sprintf("cannot read the Go version from %s: %v", path, err),
			Action: "Check that `go version` runs, then run `allons dev`.",
		})
	}
	if olderThan(ver, minGo) {
		out = append(out, advice{
			Cause:  fmt.Sprintf("Go %s is older than the %s this project declares", ver, minGo),
			Action: "Install Go " + minGo + " or newer from https://go.dev/dl.",
		})
	}
	return out
}

// goVersion returns the "1.25.0"-shaped version of the toolchain at path.
func goVersion(path string) (string, error) {
	cmd := exec.Command(path, "env", "GOVERSION")
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimPrefix(strings.TrimSpace(out.String()), "go"), nil
}

// olderThan compares two dotted numeric versions. Anything it cannot parse
// counts as new enough: refusing to build over an unparsed suffix like
// "1.26rc1" would be exactly the wrong tradeoff for advice.
func olderThan(have, want string) bool {
	h, w := versionParts(have), versionParts(want)
	for i := 0; i < len(w); i++ {
		if i >= len(h) {
			return true
		}
		if h[i] != w[i] {
			return h[i] < w[i]
		}
	}
	return false
}

// versionParts splits a dotted version into its leading numeric components,
// stopping at the first component that is not a plain number.
func versionParts(v string) []int {
	var out []int
	for _, part := range strings.Split(v, ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			break
		}
		out = append(out, n)
	}
	return out
}

// goCommand builds a `go` invocation rooted at dir. It is one helper rather
// than three call sites so that every subprocess the CLI starts inherits the
// same environment and cancellation.
func goCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "go", args...)
	cmd.Dir = dir
	return cmd
}

// runGo runs a `go` subcommand and returns its combined output. The output is
// returned rather than streamed because the CLI decides whether it belongs on
// the default stream or behind --verbose.
func runGo(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := goCommand(ctx, dir, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}
