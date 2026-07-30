package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/internal/packaging"
	"github.com/FelineStateMachine/allons/local/store"
)

// `doctor` is tested through the real command, on the real machine, because
// almost everything it reports is a fact about that machine. What is asserted is
// never the wording — it is the two properties that make the output worth
// reading: the exit code follows the failures and nothing else, and **every
// failure carries a cause and a command to type**.

// doctorChecks runs `doctor --json` and returns the checklist.
func doctorChecks(t *testing.T, dir string, args ...string) (result, []packaging.Check) {
	t.Helper()
	res := cli(t, dir, append([]string{"doctor", "--json"}, args...)...)
	var payload struct {
		Event  string            `json:"event"`
		OK     bool              `json:"ok"`
		Exit   int               `json:"exit"`
		Checks []packaging.Check `json:"checks"`
	}
	if err := json.Unmarshal([]byte(firstJSONLine(t, res.Out)), &payload); err != nil {
		t.Fatalf("doctor --json is not decodable: %v\n%s", err, res.Out)
	}
	if payload.Event != "doctor" {
		t.Fatalf("event %q, want %q", payload.Event, "doctor")
	}
	if len(payload.Checks) == 0 {
		t.Fatal("doctor reported no checks at all")
	}
	// The exit code and the machine-readable verdict must not be able to
	// disagree: an editor branches on one and a CI job on the other.
	if (payload.Exit == exitOK) != payload.OK || payload.Exit != res.Code {
		t.Errorf("ok=%v exit=%v and the process exited %d", payload.OK, payload.Exit, res.Code)
	}
	return res, payload.Checks
}

// firstJSONLine returns the first newline-delimited object on a stream.
func firstJSONLine(t *testing.T, s string) string {
	t.Helper()
	for _, line := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "{") {
			return line
		}
	}
	t.Fatalf("no JSON object on the stream:\n%s", s)
	return ""
}

// The invariant, at the level a developer actually meets it.
func TestDoctorFailuresNameACauseAndAFix(t *testing.T) {
	t.Parallel()
	_, checks := doctorChecks(t, generatedProject(t))

	for _, c := range checks {
		switch c.State {
		case packaging.Fail:
			if c.Cause == "" || c.Action == "" {
				t.Errorf("%s failed with cause %q and action %q — a bare FAIL leaves the developer stuck",
					c.Name, c.Cause, c.Action)
			}
		case packaging.Pass:
			if c.Detail == "" {
				t.Errorf("%s passed with no evidence", c.Name)
			}
		case packaging.Unavailable:
			if c.Cause == "" {
				t.Errorf("%s is unavailable and does not say why", c.Name)
			}
		default:
			t.Errorf("%s has state %q", c.Name, c.State)
		}
	}
}

// DESIGN.md §11.1 makes the same demand of the framework's own diagnostic routes:
// `doctor` must work when nothing is open, because that is exactly when it is
// wanted. Outside a project the project-shaped checks report unavailable, and the
// command still answers.
func TestDoctorRunsOutsideAProject(t *testing.T) {
	t.Parallel()
	res, checks := doctorChecks(t, t.TempDir())

	if res.Code != exitOK && res.Code != exitFailed {
		t.Fatalf("exit %d outside a project — it must run and report, not refuse", res.Code)
	}
	byName := index(checks)
	for _, want := range []string{"go", "cgo", "loopback", "database"} {
		if _, ok := byName[want]; !ok {
			t.Errorf("the checklist has no %q check", want)
		}
	}
	if got := byName["database"].State; got != packaging.Unavailable {
		t.Errorf("the database check is %v with no project, want %v: %+v",
			got, packaging.Unavailable, byName["database"])
	}
	// A build with no iroh in it is not a broken machine, so the dial that cannot
	// run must not be the reason `doctor` exits non-zero.
	if got := byName["loopback"].State; got == packaging.Fail {
		t.Errorf("the loopback check failed rather than reporting no native transport: %+v",
			byName["loopback"])
	}
}

// The human rendering is the command's result, so it goes to stdout with every
// row present — including the failing ones, whose fix must be visible without
// asking for --json.
func TestDoctorPrintsEveryRowWithItsVerdict(t *testing.T) {
	t.Parallel()
	dir := generatedProject(t)
	_, checks := doctorChecks(t, dir)

	res := cli(t, dir, "doctor")
	for _, c := range checks {
		if !strings.Contains(res.Out, c.Name) {
			t.Errorf("the checklist does not mention %q:\n%s", c.Name, res.Out)
		}
		if c.State == packaging.Fail && c.Action != "" {
			// The action can wrap, so the assertion is on its first words rather
			// than the whole sentence.
			head := firstWords(c.Action, 4)
			if !strings.Contains(flatten(res.Out), head) {
				t.Errorf("the fix for %s never reached stdout (%q):\n%s", c.Name, head, res.Out)
			}
		}
	}
	if !strings.Contains(res.Out, "doctor") {
		t.Errorf("there is no summary line:\n%s", res.Out)
	}
}

// A missing toolchain is the first thing `doctor` exists to catch, and it must say
// what to install rather than reporting eight consequences of one cause.
func TestDoctorWithoutAGoToolchain(t *testing.T) {
	// Not parallel: it edits PATH, which is process-wide.
	t.Setenv("PATH", t.TempDir())

	res, checks := doctorChecks(t, t.TempDir())
	if res.Code != exitFailed {
		t.Fatalf("exit %d with no Go toolchain, want %d", res.Code, exitFailed)
	}
	byName := index(checks)
	if byName["go"].State != packaging.Fail {
		t.Errorf("the go check is %v with no toolchain: %+v", byName["go"].State, byName["go"])
	}
	if !strings.Contains(byName["go"].Action, "go.dev") {
		t.Errorf("the failure does not say where to get Go: %q", byName["go"].Action)
	}
	// One cause, one failure. The checks that can only ask the toolchain report
	// unavailable, or the report is eight lines about one missing binary.
	for _, name := range []string{"cgo", "native-module"} {
		if got := byName[name].State; got != packaging.Unavailable {
			t.Errorf("%s is %v with no toolchain, want %v: %+v", name, got, packaging.Unavailable, byName[name])
		}
	}
}

// The §16.3 corruption check, both ways round: a database that opens cleanly
// passes, and one that does not fails with somewhere to go.
func TestDoctorChecksTheDevDatabase(t *testing.T) {
	t.Parallel()
	dir := generatedProject(t)
	path := filepath.Join(dir, manifestDir, "dev", defaultReplica, "app.db")

	db, err := store.Open(context.Background(), store.Options{Path: path})
	if err != nil {
		t.Fatalf("cannot create a dev database to check: %v", err)
	}
	if err := db.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	_, checks := doctorChecks(t, dir)
	if got := index(checks)["database"]; got.State != packaging.Pass {
		t.Fatalf("a freshly created database is %v: %+v", got.State, got)
	}

	// Not a valid SQLite file at all, which is the cheapest way to be the thing
	// quick_check exists for.
	if err := os.WriteFile(path, []byte("this is not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	res, checks := doctorChecks(t, dir)
	got := index(checks)["database"]
	if got.State != packaging.Fail {
		t.Fatalf("a corrupt database is %v: %+v", got.State, got)
	}
	if !strings.Contains(got.Cause, path) {
		t.Errorf("the failure does not name the file it is about: %q", got.Cause)
	}
	if got.Action == "" {
		t.Error("a corrupt database with no suggested recovery")
	}
	if res.Code != exitFailed {
		t.Errorf("exit %d with a corrupt database, want %d", res.Code, exitFailed)
	}

	// The same failure, rendered for a human: the verdict is the one word the
	// reader must not skim past, and the fix has to be on the default stream
	// rather than behind --json.
	human := cli(t, dir, "doctor")
	if !strings.Contains(human.Out, strings.ToUpper(string(packaging.Fail))) {
		t.Errorf("the checklist does not mark the failure:\n%s", human.Out)
	}
	if head := firstWords(got.Action, 4); !strings.Contains(flatten(human.Out), head) {
		t.Errorf("the fix (%q) never reached stdout:\n%s", head, human.Out)
	}
	if !strings.Contains(human.Err, "doctor failed") {
		t.Errorf("the verdict is not on stderr where a script looks for it:\n%s", human.Err)
	}
}

// `--rebuild` is documented in DESIGN.md §17 and arrives with ROADMAP 0.6.0.
// Accepting the flag and naming the milestone is the honest answer; rejecting it
// as unknown would send a developer looking for a typo they did not make.
func TestDoctorRebuildNamesItsMilestone(t *testing.T) {
	t.Parallel()
	res := cli(t, generatedProject(t), "doctor", "--rebuild")
	if res.Code != exitUsage {
		t.Fatalf("exit %d, want %d", res.Code, exitUsage)
	}
	for _, want := range []string{"not implemented yet", "v0.6.0"} {
		if !strings.Contains(res.Err, want) {
			t.Errorf("the refusal omits %q: %q", want, res.Err)
		}
	}
}

// index keys a checklist by name, for assertions about one row.
func index(checks []packaging.Check) map[string]packaging.Check {
	out := make(map[string]packaging.Check, len(checks))
	for _, c := range checks {
		out[c.Name] = c
	}
	return out
}

// flatten collapses the wrapping the checklist applies, so an assertion is about
// the sentence that was printed rather than about where the column happened to
// break it.
func flatten(s string) string { return strings.Join(strings.Fields(s), " ") }

// firstWords returns the first n whitespace-separated words of s.
func firstWords(s string, n int) string {
	fields := strings.Fields(s)
	if len(fields) > n {
		fields = fields[:n]
	}
	return strings.Join(fields, " ")
}
