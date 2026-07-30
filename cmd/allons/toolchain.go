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

// frameworkVersion is the allons release a scaffolded go.mod requires.
//
// It is `version` and not a second constant holding the same fact. There were
// two, both reading "0.0.1", and they would have drifted the moment one was
// bumped — leaving `allons version` and the version a scaffold pins to disagree
// about what this binary is, with nothing to catch it. The repository is one
// module, so the CLI's version and the framework's version are the same number
// by construction.
const frameworkVersion = version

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
	_, _, adv := goToolchain()
	if adv == nil {
		return nil
	}
	return []advice{*adv}
}

// goToolchain reports the Go toolchain on PATH: where it is, which version it
// is, and the one piece of advice explaining why it is unusable when it is.
//
// One function with two callers, because the two disagree about severity and must
// not disagree about the facts. `allons new` prints this as advice and writes the
// project anyway; `allons doctor` reports it as a failed check and everything
// below it as unavailable, since without a toolchain there is nothing left to ask
// (DESIGN.md §17).
func goToolchain() (path, version string, adv *advice) {
	path, err := exec.LookPath("go")
	if err != nil {
		return "", "", &advice{
			Cause:  "no Go toolchain on PATH",
			Action: "Install Go " + minGo + " or newer from https://go.dev/dl, then run `allons dev`.",
		}
	}

	version, err = goVersion(path)
	if err != nil {
		return path, "", &advice{
			Cause:  fmt.Sprintf("cannot read the Go version from %s: %v", path, err),
			Action: "Check that `go version` runs, then run `allons dev`.",
		}
	}
	if olderThan(version, minGo) {
		return path, version, &advice{
			Cause:  fmt.Sprintf("Go %s is older than the %s this project declares", version, minGo),
			Action: "Install Go " + minGo + " or newer from https://go.dev/dl.",
		}
	}
	return path, version, nil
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
