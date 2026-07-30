package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen"
	"github.com/FelineStateMachine/allons/local"
)

// The tests drive the CLI in-process through runIn, which takes the working
// directory as an argument. Chdir'ing the test process instead would make
// every one of these serial and would break under -race the moment two of them
// ran at once.

// result is one invocation's outcome.
type result struct {
	Code int
	Out  string
	Err  string
}

// cli runs one command in dir.
func cli(t *testing.T, dir string, args ...string) result {
	t.Helper()
	var out, errOut bytes.Buffer
	code := runIn(dir, args, &out, &errOut, nil)
	t.Logf("allons %s → %d\nstdout:\n%s\nstderr:\n%s",
		strings.Join(args, " "), code, out.String(), errOut.String())
	return result{Code: code, Out: out.String(), Err: errOut.String()}
}

// scaffold creates a project and points it at this working copy of the
// framework, which is the only way a scaffolded module can resolve an
// unpublished dependency.
func scaffold(t *testing.T, args ...string) string {
	t.Helper()
	root := t.TempDir()
	res := cli(t, root, append([]string{"new"}, args...)...)
	if res.Code != exitOK {
		t.Fatalf("allons new exited %d\n%s", res.Code, res.Err)
	}
	proj := filepath.Join(root, args[0])
	linkFramework(t, proj)
	return proj
}

// linkFramework rewrites the scaffolded go.mod to use this checkout and
// resolves the dependency graph. It is what `go mod tidy` inside `allons new`
// cannot do while the framework is unpublished.
func linkFramework(t *testing.T, proj string) {
	t.Helper()
	repo := repoRoot(t)
	mustRun(t, proj, "go", "mod", "edit", "-replace", "github.com/FelineStateMachine/allons="+repo)
	mustRun(t, proj, "go", "mod", "tidy")
}

// mustRun runs a subprocess and fails the test with its output.
func mustRun(t *testing.T, dir, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	// -mod=mod so `go mod tidy` may write the requirements it discovers.
	cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s %s in %s: %v\n%s", name, strings.Join(args, " "), dir, err, out)
	}
	return string(out)
}

// repoRoot finds this checkout, so the scaffolded module can replace the
// framework with the code under test rather than a published release.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// cmd/allons → the module root.
	return filepath.Dir(filepath.Dir(dir))
}

// ── the scaffold compiles ───────────────────────────────────────────────────

// A scaffold that does not compile is worse than no scaffold: it teaches a
// developer that the framework is broken on the first command they ever run.
// This is the test that matters most, and it runs the real toolchain.
func TestNewScaffoldCompiles(t *testing.T) {
	t.Parallel()
	proj := scaffold(t, "notes")

	for _, want := range []string{
		"go.mod", ".gitignore", ".gitattributes", "main.go",
		"schema/note.go", "app/notes.go", "views/views.go", "views/notes.html",
		"assets/app.css",
	} {
		if _, err := os.Stat(filepath.Join(proj, want)); err != nil {
			t.Errorf("scaffold is missing %s: %v", want, err)
		}
	}
	// DESIGN.md §5.1 is explicit: an empty directory teaches nothing and an
	// absent one costs nothing.
	for _, absent := range []string{"queries", "projections", "effects"} {
		if _, err := os.Stat(filepath.Join(proj, absent)); err == nil {
			t.Errorf("scaffold created an empty %s/ directory", absent)
		}
	}

	mustRun(t, proj, "go", "build", "./...")
	mustRun(t, proj, "go", "vet", "./...")
}

func TestNewMinimalCompiles(t *testing.T) {
	t.Parallel()
	proj := scaffold(t, "bare", "--minimal")

	if _, err := os.Stat(filepath.Join(proj, "schema", "note.go")); err == nil {
		t.Error("--minimal scaffolded the example domain model")
	}
	// The schema package still exists — the generator needs somewhere to look,
	// and an absent schema/ is a different project shape, not a smaller one.
	// What --minimal removes is the declaration.
	models, err := codegen.ParseDir(filepath.Join(proj, "schema"))
	if err != nil {
		t.Fatalf("--minimal left an unreadable schema package: %v", err)
	}
	if len(models) != 0 {
		t.Errorf("--minimal declared %d models", len(models))
	}

	mustRun(t, proj, "go", "build", "./...")
}

// A missing Go toolchain must not stop the scaffold from landing on disk
// (DESIGN.md §17): blocking checks belong to `dev` and `doctor`.
func TestNewReportsToolchainAsAdvice(t *testing.T) {
	// Not parallel: it edits PATH, which is process-wide.
	t.Setenv("PATH", t.TempDir())

	root := t.TempDir()
	res := cli(t, root, "new", "notes")
	if res.Code != exitOK {
		t.Fatalf("new exited %d with no toolchain; the files must land anyway", res.Code)
	}
	if _, err := os.Stat(filepath.Join(root, "notes", "main.go")); err != nil {
		t.Fatalf("scaffold did not reach disk: %v", err)
	}
	if !strings.Contains(res.Err, "advice") || !strings.Contains(res.Err, "no Go toolchain on PATH") {
		t.Errorf("expected toolchain advice, got stderr:\n%s", res.Err)
	}
}

// ── -C ──────────────────────────────────────────────────────────────────────

// A project need not be a module of its own. examples/notes is exactly this
// shape, and DESIGN.md §4.5 requires CI to build and vet it.
func TestChdirIntoNestedProject(t *testing.T) {
	t.Parallel()
	outer := t.TempDir()
	if err := os.WriteFile(filepath.Join(outer, "go.mod"), []byte("module example.com/outer\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	nested := filepath.Join(outer, "examples", "notes")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	writeSchema(t, nested, defaultNoteSchema)

	// Without -C the walk finds the outer module and reports its missing
	// schema/, which is the correct answer to a question nobody asked.
	if res := cli(t, nested, "generate"); res.Code == exitOK {
		t.Error("generate resolved a project the caller never named")
	}

	res := cli(t, nested, "-C", nested, "generate")
	if res.Code != exitOK {
		t.Fatalf("-C generate exited %d\n%s", res.Code, res.Err)
	}
	if _, err := os.Stat(filepath.Join(nested, "gen", "registry.go")); err != nil {
		t.Errorf("-C generated into the wrong directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outer, "gen")); err == nil {
		t.Error("-C generated into the enclosing module")
	}

	// The flag is spelled the same after the verb as before it.
	if res := cli(t, outer, "generate", "-C", nested); res.Code != exitOK {
		t.Errorf("generate -C exited %d\n%s", res.Code, res.Err)
	}
}

// ── exit codes ──────────────────────────────────────────────────────────────

func TestExitCodes(t *testing.T) {
	t.Parallel()
	project := generatedProject(t)

	cases := []struct {
		name string
		dir  string
		args []string
		want int
	}{
		{"no arguments", project, nil, exitUsage},
		{"unknown command", project, []string{"nonesuch"}, exitUsage},
		{"unimplemented command", project, []string{"compact"}, exitUsage},
		{"missing argument", project, []string{"new"}, exitUsage},
		{"unknown flag", project, []string{"generate", "--nonesuch"}, exitUsage},
		{"outside a project", t.TempDir(), []string{"generate"}, exitUsage},
		{"nothing to seal", sealedProject(t), []string{"schema", "seal", "again"}, exitFailed},
		{"stale generation", staleProject(t), []string{"generate", "--check"}, exitFailed},
		{"unreadable schema", brokenProject(t), []string{"generate"}, exitFailed},
		{"success", project, []string{"version"}, exitOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cli(t, tc.dir, tc.args...).Code; got != tc.want {
				t.Errorf("exit %d, want %d", got, tc.want)
			}
		})
	}
}

// Every documented-but-unimplemented verb names the milestone that brings it.
// A silent "unknown command" for something DESIGN.md §17 describes sends the
// developer looking for a typo they did not make.
func TestStubsNameTheirMilestone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, p := range pendingCommands() {
		res := cli(t, dir, p.Name)
		if res.Code != exitUsage {
			t.Errorf("%s exited %d, want %d", p.Name, res.Code, exitUsage)
		}
		if !strings.Contains(res.Err, "is not implemented yet") || !strings.Contains(res.Err, p.Arrives) {
			t.Errorf("%s did not name its milestone: %q", p.Name, res.Err)
		}
	}
}

// ── --json ──────────────────────────────────────────────────────────────────

func TestJSONCarriesStableKeys(t *testing.T) {
	t.Parallel()
	project := generatedProject(t)

	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"version", []string{"version", "--json"}, []string{"event", "version"}},
		{"generate", []string{"generate", "--json"}, []string{"event", "written", "unchanged", "removed"}},
		{"generate --check", []string{"generate", "--check", "--json"}, []string{"event"}},
		{"explain", []string{"schema", "explain", "Note.Tags", "--json"}, []string{"event", "suggested", "why", "instead", "also"}},
		{"schema status", []string{"schema", "seal", "--status", "--json"}, []string{"event"}},
		{"protocol-check", []string{"protocol-check", "--json"}, []string{"event", "changes", "forbidden"}},
		{"protocol-check --vocabulary", []string{"protocol-check", "--vocabulary", "--json"},
			[]string{"event", "kinds", "features", "reserved", "verbs", "frozen_at"}},
		{"doctor", []string{"doctor", "--json"},
			[]string{"event", "ok", "exit", "platform", "checks"}},
		// The two inspector verbs address a running replica (DESIGN.md §14.5),
		// and this project has none — which is their common case, so it is the
		// one whose keys have to be stable. The success shapes are asserted in
		// inspect_dev_test.go, against a replica that is actually running.
		{"inspect with no replica", []string{"inspect", "--json"},
			[]string{"event", "cause", "action", "exit"}},
		{"explain with no replica", []string{"explain", "req_9f4c", "--json"},
			[]string{"event", "cause", "action", "exit"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := cli(t, project, tc.args...)
			obj := firstJSON(t, res.Out)
			for _, key := range tc.want {
				if _, ok := obj[key]; !ok {
					t.Errorf("missing key %q in %v", key, obj)
				}
			}
		})
	}
}

// The vocabulary listing answers without a project.
//
// It is the reference an author consults *before* naming a table — often before
// there is a project at all — and it describes the framework rather than any
// application, so requiring a module root would make it useless exactly when it
// is most wanted.
func TestVocabularyNeedsNoProject(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "protocol-check", "--vocabulary")
	if res.Code != exitOK {
		t.Fatalf("exited %d outside a project\n%s", res.Code, res.Err)
	}
	for _, want := range append(local.FrameworkKinds,
		"auth, epoch, data, policy, sync, blob", // the reserved list, so a rename is possible
		local.VocabularyFrozenAt,                // the freeze is dated
		"v0.2.0",                                // and unimplemented kinds name their milestone
	) {
		if !strings.Contains(res.Out, want) {
			t.Errorf("listing omits %q:\n%s", want, res.Out)
		}
	}
}

// firstJSON decodes the first newline-delimited object on a stream.
func firstJSON(t *testing.T, s string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil && err != io.EOF {
		t.Fatalf("output is not JSON: %v\n%s", err, s)
	}
	if obj == nil {
		t.Fatalf("no JSON object on the stream:\n%s", s)
	}
	return obj
}

// ── check ───────────────────────────────────────────────────────────────────

func TestCheckPassesOnAFreshScaffold(t *testing.T) {
	t.Parallel()
	proj := scaffold(t, "notes")

	res := cli(t, proj, "check")
	if res.Code != exitOK {
		t.Fatalf("check exited %d on a fresh scaffold\n%s%s", res.Code, res.Out, res.Err)
	}
	if !strings.Contains(res.Out, "checks passed") {
		t.Errorf("unexpected output: %q", res.Out)
	}
}

func TestCheckFailsOnStaleGeneration(t *testing.T) {
	t.Parallel()
	proj := scaffold(t, "notes")
	writeSchema(t, proj, pinnedNoteSchema)

	res := cli(t, proj, "check")
	if res.Code != exitFailed {
		t.Fatalf("check exited %d on stale generation, want %d\n%s%s", res.Code, exitFailed, res.Out, res.Err)
	}
	if !strings.Contains(res.Err, "allons generate") {
		t.Errorf("the failure does not say what to run:\n%s", res.Err)
	}

	var buf bytes.Buffer
	code := runIn(proj, []string{"check", "--json"}, &buf, io.Discard, nil)
	obj := firstJSON(t, buf.String())
	if code != exitFailed || obj["ok"] != false {
		t.Errorf("--json disagreed with the exit code: %v (exit %d)", obj, code)
	}
}

// ── ambiguous targeting ─────────────────────────────────────────────────────

// Two candidates and no flag produces a list and a non-zero exit, not a coin
// flip (DESIGN.md §17.1).
func TestAmbiguousTargetingIsAnError(t *testing.T) {
	t.Parallel()
	proj := generatedProject(t)
	writeManifestJSON(t, proj, `{"app_id":"dev.example.notes","data_dir":".allons/dev","replicas":["alice","bob"]}`)

	res := cli(t, proj, "dev")
	if res.Code == exitOK {
		t.Fatal("dev picked a replica when two were available")
	}
	for _, want := range []string{"2 replicas", "--replica", "alice", "bob"} {
		if !strings.Contains(res.Err, want) {
			t.Errorf("the ambiguity message is missing %q:\n%s", want, res.Err)
		}
	}

	// Naming one resolves it; naming a replica that does not exist does not.
	if res := cli(t, proj, "dev", "--replica", "carol"); res.Code == exitOK {
		t.Error("dev accepted a replica this project does not have")
	}
}

func TestPickResolvesTheUnambiguousCases(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		explicit   string
		candidates []string
		want       string
		wantErr    bool
	}{
		{"none declared", "", nil, "", false},
		{"exactly one", "", []string{"alice"}, "alice", false},
		{"explicit wins", "bob", []string{"alice", "bob"}, "bob", false},
		{"two and no flag", "", []string{"alice", "bob"}, "", true},
		{"explicit is unknown", "carol", []string{"alice"}, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pick("replica", tc.explicit, tc.candidates)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// ── fixtures ────────────────────────────────────────────────────────────────

const defaultNoteSchema = `package schema

import "github.com/FelineStateMachine/allons/local"

type Note struct {
	ID        local.ID  ` + "`local:\"id\"`" + `
	Title     string    ` + "`local:\"lww\"`" + `
	Tags      []string  ` + "`local:\"orset\"`" + `
	Views     int64     ` + "`local:\"counter\"`" + `
	Cover     local.Blob ` + "`local:\"blob\"`" + `
	Deleted   bool      ` + "`local:\"tombstone\"`" + `
	CreatedAt local.HLC ` + "`local:\"created\"`" + `
	UpdatedAt local.HLC ` + "`local:\"updated\"`" + `
}
`

// pinnedNoteSchema adds a field, which is the ordinary additive change.
const pinnedNoteSchema = defaultNoteSchema + `
type Pin struct {
	ID    local.ID ` + "`local:\"id\"`" + `
	Label string   ` + "`local:\"lww\"`" + `
}
`

// generatedProject is a project whose gen/ is in step with its schema/. It is
// not compiled, so it costs a few milliseconds rather than a toolchain run.
func generatedProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/notes\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSchema(t, dir, defaultNoteSchema)
	if res := cli(t, dir, "generate"); res.Code != exitOK {
		t.Fatalf("fixture generation exited %d\n%s", res.Code, res.Err)
	}
	return dir
}

// sealedProject has no draft left, so there is nothing more to seal.
func sealedProject(t *testing.T) string {
	t.Helper()
	dir := generatedProject(t)
	if res := cli(t, dir, "schema", "seal", "init"); res.Code != exitOK {
		t.Fatalf("fixture seal exited %d\n%s", res.Code, res.Err)
	}
	return dir
}

// staleProject has generated output that no longer matches its schema.
func staleProject(t *testing.T) string {
	t.Helper()
	dir := generatedProject(t)
	writeSchema(t, dir, pinnedNoteSchema)
	return dir
}

// brokenProject has a schema/ the generator cannot read.
func brokenProject(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/broken\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSchema(t, dir, "package schema\n\ntype Note struct {\n\tTitle string `local:\"set\"`\n}\n")
	return dir
}

func writeSchema(t *testing.T, root, body string) {
	t.Helper()
	dir := filepath.Join(root, "schema")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeManifestJSON(t *testing.T, root, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, manifestDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath(root), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// An editor asks for JSON even from a command that does not exist yet, and
// getting a bare sentence back on stderr breaks its parse.
func TestStubsHonourJSON(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "compact", "--json")
	obj := firstJSON(t, res.Out)
	if obj["event"] != "not_implemented" || obj["command"] != "compact" {
		t.Errorf("unexpected object: %v", obj)
	}
	if res.Code != exitUsage {
		t.Errorf("exit %d, want %d", res.Code, exitUsage)
	}
}

// The exit-code table is a contract, so the constants must stay distinct and
// keep the values documented in exit.go.
func TestExitCodeValues(t *testing.T) {
	t.Parallel()
	for name, pair := range map[string][2]int{
		"success": {exitOK, 0},
		"failed":  {exitFailed, 1},
		"usage":   {exitUsage, 2},
		"project": {exitProject, 3},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s is %d, want %d", name, pair[0], pair[1])
		}
	}
}
