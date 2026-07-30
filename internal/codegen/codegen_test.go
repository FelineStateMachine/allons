package codegen

import (
	"encoding/json"
	"fmt"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
)

// ── fixtures ────────────────────────────────────────────────────────────────

// project creates a throwaway project root holding one schema file.
func project(t *testing.T, source string) string {
	t.Helper()
	root := t.TempDir()
	writeSchema(t, root, source)
	return root
}

func writeSchema(t *testing.T, root, source string) {
	t.Helper()
	dir := filepath.Join(root, "schema")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "note.go"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
}

// copyFixture stages one of the committed schema fixtures in a temp root, so a
// test can mutate it without touching testdata.
func copyFixture(t *testing.T, name string) string {
	t.Helper()
	root := t.TempDir()
	src := filepath.Join("testdata", "schema", name)
	dst := filepath.Join(root, "schema")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func mustGenerate(t *testing.T, root string) Result {
	t.Helper()
	res, err := Generate(Options{Root: root})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	return res
}

// drafts lists the unsealed migrations on disk.
func drafts(t *testing.T, root string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(root, "migrations", "*_draft.sql"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// snapshot records every generated file's bytes and modification time.
func snapshot(t *testing.T, root string) map[string]struct {
	Bytes []byte
	MTime time.Time
} {
	t.Helper()
	out := map[string]struct {
		Bytes []byte
		MTime time.Time
	}{}
	err := filepath.WalkDir(filepath.Join(root, "gen"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		out[filepath.ToSlash(rel)] = struct {
			Bytes []byte
			MTime time.Time
		}{b, info.ModTime()}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

const noteV1 = `package schema

import "github.com/FelineStateMachine/allons/local"

type Note struct {
	ID    local.ID  ` + "`local:\"id\"`" + `
	Title string    ` + "`local:\"lww\"`" + `
	Seen  local.HLC ` + "`local:\"updated\"`" + `
}
`

// renamed produces the same model with Title spelled differently.
func renamed(field string) string {
	return strings.Replace(noteV1, "Title string", field+" string", 1)
}

// ── the milestone's exit criterion ──────────────────────────────────────────

// Renaming a field twice must produce ONE migration, not two.
//
// The draft is not a log of edits — it is recomputed on every regeneration as
// the difference between the last sealed migration and what schema/ asks for
// right now. Nothing accumulates, so nothing has to be un-accumulated
// (DESIGN.md §6.4).
func TestRenamingAFieldTwiceProducesOneMigration(t *testing.T) {
	root := project(t, noteV1)

	mustGenerate(t, root)
	if got := drafts(t, root); len(got) != 1 {
		t.Fatalf("first generate produced %d drafts, want 1: %v", len(got), got)
	}

	writeSchema(t, root, renamed("Heading"))
	mustGenerate(t, root)

	writeSchema(t, root, renamed("Caption"))
	res := mustGenerate(t, root)

	got := drafts(t, root)
	if len(got) != 1 {
		t.Fatalf("after two renames there are %d drafts, want exactly 1: %v", len(got), got)
	}
	if filepath.Base(got[0]) != "0001_draft.sql" {
		t.Errorf("draft is %s, want 0001_draft.sql — the number must not advance on a rewrite", got[0])
	}

	body, err := os.ReadFile(got[0])
	if err != nil {
		t.Fatal(err)
	}
	sql := string(body)
	if !strings.Contains(sql, "caption") {
		t.Errorf("the draft does not reflect the final state:\n%s", sql)
	}
	for _, gone := range []string{"title", "heading"} {
		if strings.Contains(sql, gone) {
			t.Errorf("the draft still carries the intermediate column %q, so the rename accumulated:\n%s", gone, sql)
		}
	}
	if res.Draft == nil || res.Draft.Number != 1 {
		t.Errorf("Result.Draft = %+v, want draft 1", res.Draft)
	}
}

// ── sealing ─────────────────────────────────────────────────────────────────

func TestSealFreezesTheDraftAndRecordsItsHash(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)

	if err := Seal(root, "Initial Schema!"); err != nil {
		t.Fatalf("Seal: %v", err)
	}

	if got := drafts(t, root); len(got) != 0 {
		t.Errorf("the draft survived the seal: %v", got)
	}
	sealed := filepath.Join(root, "migrations", "0001_initial_schema.sql")
	body, err := os.ReadFile(sealed)
	if err != nil {
		t.Fatalf("sealed migration: %v", err)
	}
	if strings.Contains(string(body), "Draft.") {
		t.Error("the sealed migration still carries the draft header")
	}

	lock, err := readLock(filepath.Join(root, "migrations", "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(lock.Migrations) != 1 {
		t.Fatalf("lock.json has %d entries, want 1", len(lock.Migrations))
	}
	e := lock.Migrations[0]
	if e.Number != 1 || e.Name != "initial_schema" {
		t.Errorf("lock entry = %+v, want number 1 named initial_schema", e)
	}
	if e.SHA256 != sha256Hex(body) {
		t.Errorf("lock records %s but the file hashes to %s", e.SHA256, sha256Hex(body))
	}
	if e.AppSchemaVersion != 1 {
		t.Errorf("app_schema_version = %d, want 1 — the first migration is semantic", e.AppSchemaVersion)
	}
	if e.Released {
		t.Error("a freshly sealed migration must not be marked released")
	}

	// Sealing leaves the schema in step, so regenerating produces no draft.
	res := mustGenerate(t, root)
	if res.Draft != nil {
		t.Errorf("regenerating after a seal produced a draft: %+v", res.Draft)
	}
	if got := drafts(t, root); len(got) != 0 {
		t.Errorf("regenerating after a seal left a draft on disk: %v", got)
	}
}

// lock.json is one line per migration, sorted by number, so two branches that
// each seal one merge textually instead of conflicting (DESIGN.md §6.5).
func TestLockFileIsOneLinePerMigration(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}
	writeSchema(t, root, strings.Replace(noteV1, "Seen  local.HLC", "Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1))
	mustGenerate(t, root)
	if err := Seal(root, "add_body"); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(filepath.Join(root, "migrations", "lock.json"))
	if err != nil {
		t.Fatal(err)
	}
	var entries int
	var last int
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(line), ","))
		if !strings.HasPrefix(line, "{\"number\"") {
			continue
		}
		entries++
		var e lockEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("entry line is not self-contained JSON: %q", line)
		}
		if e.Number <= last {
			t.Errorf("entries are not sorted by number: %d after %d", e.Number, last)
		}
		last = e.Number
	}
	if entries != 2 {
		t.Fatalf("found %d one-line entries, want 2:\n%s", entries, raw)
	}

	// The second migration adds a field, so the version moves with it.
	lock, _ := readLock(filepath.Join(root, "migrations", "lock.json"))
	if v := lock.appSchemaVersion(); v != 2 {
		t.Errorf("app_schema_version = %d after a second semantic migration, want 2", v)
	}
}

func TestSealWithoutADraftIsRefused(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}
	err := Seal(root, "again")
	if err == nil {
		t.Fatal("sealing with nothing to seal should fail")
	}
	if !strings.Contains(err.Error(), "no draft migration to seal") {
		t.Errorf("error = %v, want it to say there is nothing to seal", err)
	}
}

// ── additive-only enforcement ───────────────────────────────────────────────

func TestRemovingASealedFieldIsRefusedAndNamesDeprecated(t *testing.T) {
	root := project(t, strings.Replace(noteV1, "Seen  local.HLC",
		"Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1))
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}

	writeSchema(t, root, noteV1) // Body is gone
	_, err := Generate(Options{Root: root})
	if err == nil {
		t.Fatal("removing a sealed field must be refused")
	}
	msg := err.Error()
	if !strings.Contains(msg, "+allons:deprecated") {
		t.Errorf("the error does not name the alternative:\n%s", msg)
	}
	if !strings.Contains(msg, "Body") {
		t.Errorf("the error does not name the field:\n%s", msg)
	}
	if !strings.Contains(msg, "additive-only") {
		t.Errorf("the error does not say why:\n%s", msg)
	}
}

// A refused change must also leave the previous generation untouched.
func TestARefusedChangeWritesNothing(t *testing.T) {
	root := project(t, strings.Replace(noteV1, "Seen  local.HLC",
		"Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1))
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, root)

	writeSchema(t, root, noteV1)
	if _, err := Generate(Options{Root: root}); err == nil {
		t.Fatal("expected a refusal")
	}
	assertSnapshotUnchanged(t, before, snapshot(t, root))
}

// Deprecating a field is the supported alternative: the column stays, the Go
// API loses it, and nothing is refused (DESIGN.md §5.3).
func TestDeprecatingAFieldKeepsTheColumnAndDropsTheAccessor(t *testing.T) {
	source := strings.Replace(noteV1, "Seen  local.HLC",
		"Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1)
	root := project(t, source)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}

	writeSchema(t, root, strings.Replace(source, "\tBody  string", "\t// +allons:deprecated\n\tBody  string", 1))
	res := mustGenerate(t, root)

	ddl, err := os.ReadFile(filepath.Join(root, "gen", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ddl), "body") {
		t.Error("the deprecated column left the DDL; migrations are additive-only")
	}
	repo, err := os.ReadFile(filepath.Join(root, "gen", "notes", "repo.go"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(repo), "func (n Note) Body()") {
		t.Error("a deprecated field still has an accessor")
	}
	for _, c := range res.Changes {
		if c.Severity == Forbidden {
			t.Errorf("deprecating a field was classified %s: %+v", c.Severity, c)
		}
	}
}

// A hand-edited migration containing a destructive statement is caught on
// replay, which is the other half of the additive-only rule.
func TestAHandEditedDropIsRejectedOnReplay(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "migrations", "0001_init.sql")
	body, _ := os.ReadFile(path)
	edited := string(body) + "\nALTER TABLE notes DROP COLUMN title;\n"
	if err := os.WriteFile(path, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Generate(Options{Root: root})
	if err == nil {
		t.Fatal("a DROP COLUMN in a migration must be rejected")
	}
	if !strings.Contains(err.Error(), "+allons:deprecated") {
		t.Errorf("the error does not name the alternative:\n%v", err)
	}
}

// ── protocol check ──────────────────────────────────────────────────────────

func TestProtocolCheckForbidsAChangedKindOnAReleasedField(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}
	markReleased(t, root)

	writeSchema(t, root, strings.Replace(noteV1, "Title string    `local:\"lww\"`",
		"Title []string  `local:\"orset\"`", 1))

	changes, err := ProtocolCheck(root)
	if err != nil {
		t.Fatalf("ProtocolCheck reports rather than fails: %v", err)
	}
	var found *Change
	for i, c := range changes {
		if c.Field == "Title" && strings.Contains(c.Detail, "lww → orset") {
			found = &changes[i]
		}
	}
	if found == nil {
		t.Fatalf("no change reported for the kind swap: %+v", changes)
	}
	if found.Severity != Forbidden {
		t.Errorf("severity = %s, want %s", found.Severity, Forbidden)
	}
	if !strings.Contains(found.Reason, "released") {
		t.Errorf("reason = %q, want it to say the field has shipped", found.Reason)
	}
	if !strings.Contains(found.Suggest, "new field") {
		t.Errorf("suggestion = %q, want it to name the alternative", found.Suggest)
	}

	// Generate refuses what ProtocolCheck merely reports.
	if _, err := Generate(Options{Root: root}); err == nil {
		t.Error("Generate accepted a forbidden change")
	}
}

func TestProtocolCheckCallsAnAddedFieldCompatible(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}
	writeSchema(t, root, strings.Replace(noteV1, "Seen  local.HLC",
		"Tags  []string  `local:\"orset\"`\n\tSeen  local.HLC", 1))

	changes, err := ProtocolCheck(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range changes {
		if c.Field != "Tags" {
			continue
		}
		if c.Severity != Compatible {
			t.Errorf("adding a field is %s, want %s", c.Severity, Compatible)
		}
		if !strings.Contains(c.Detail, "+Tags []string orset") {
			t.Errorf("detail = %q, want the §6.4 console shape", c.Detail)
		}
		return
	}
	t.Errorf("no change reported for the added field: %+v", changes)
}

// markReleased flips lock.json's entries to released, which is what makes a
// migration's number and its fields' wire meaning immutable (DESIGN.md §6.5).
func markReleased(t *testing.T, root string) {
	t.Helper()
	path := filepath.Join(root, "migrations", "lock.json")
	lock, err := readLock(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range lock.Migrations {
		lock.Migrations[i].Released = true
	}
	b, err := renderLock(lock)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// ── destructive draft changes ───────────────────────────────────────────────

// A change to something the draft already created means the dev database was
// built from a shape the code no longer matches. The generator reports it and
// prints nothing; the CLI turns it into the reset message (DESIGN.md §6.4).
func TestADestructiveDraftChangeIsReportedNotPrinted(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)

	writeSchema(t, root, strings.Replace(noteV1, "Title string", "Title int64 ", 1))
	res := mustGenerate(t, root)

	if res.Draft == nil {
		t.Fatal("no draft after a type change")
	}
	if !res.Draft.Destructive {
		t.Fatalf("a type change inside a draft must be reported as destructive: %+v", res.Draft)
	}
	joined := strings.Join(res.Draft.Reasons, "; ")
	if !strings.Contains(joined, "Title") {
		t.Errorf("reasons do not name the field: %q", joined)
	}
}

func TestAnAdditiveDraftChangeIsNotDestructive(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)

	writeSchema(t, root, strings.Replace(noteV1, "Seen  local.HLC",
		"Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1))
	res := mustGenerate(t, root)

	if res.Draft == nil || res.Draft.Destructive {
		t.Errorf("adding a field to a draft is not destructive: %+v", res.Draft)
	}
}

// ── output discipline ───────────────────────────────────────────────────────

// Regenerating an unchanged schema must not touch a single file, mtimes
// included: otherwise every save invalidates gopls, `go test` caching, and
// every file watcher over the whole gen/ tree (DESIGN.md §17.2).
func TestRegeneratingAnUnchangedSchemaTouchesNothing(t *testing.T) {
	root := copyFixture(t, "notes")
	first := mustGenerate(t, root)
	if len(first.Written) == 0 {
		t.Fatal("the first generation wrote nothing")
	}
	before := snapshot(t, root)

	// Modification time granularity is coarse on some filesystems, so a pause
	// makes an accidental rewrite visible rather than indistinguishable.
	time.Sleep(20 * time.Millisecond)

	second := mustGenerate(t, root)
	if len(second.Written) != 0 {
		t.Errorf("regeneration rewrote %v", second.Written)
	}
	if len(second.Removed) != 0 {
		t.Errorf("regeneration removed %v", second.Removed)
	}
	if len(second.Unchanged) != len(first.Written) {
		t.Errorf("reported %d unchanged files, want %d", len(second.Unchanged), len(first.Written))
	}
	assertSnapshotUnchanged(t, before, snapshot(t, root))
}

func assertSnapshotUnchanged(t *testing.T, before, after map[string]struct {
	Bytes []byte
	MTime time.Time
}) {
	t.Helper()
	if len(before) != len(after) {
		t.Fatalf("the generated tree has %d files, want %d", len(after), len(before))
	}
	for path, was := range before {
		now, ok := after[path]
		if !ok {
			t.Errorf("%s disappeared", path)
			continue
		}
		if string(was.Bytes) != string(now.Bytes) {
			t.Errorf("%s changed contents", path)
		}
		if !was.MTime.Equal(now.MTime) {
			t.Errorf("%s was rewritten with identical contents: mtime moved %v → %v", path, was.MTime, now.MTime)
		}
	}
}

// A typo in schema/ must leave the previously generated code — and the app
// running on it — completely intact (DESIGN.md §17.2).
func TestABrokenSchemaLeavesThePreviousGenerationIntact(t *testing.T) {
	root := copyFixture(t, "notes")
	mustGenerate(t, root)
	before := snapshot(t, root)

	time.Sleep(20 * time.Millisecond)
	writeSchema(t, root, "package schema\n\ntype Broken struct {\n")

	if _, err := Generate(Options{Root: root}); err == nil {
		t.Fatal("a syntax error in schema/ must fail generation")
	}
	assertSnapshotUnchanged(t, before, snapshot(t, root))
}

// --check reports what would change and writes nothing, which is what makes
// committing generated code safe (DESIGN.md §5.3).
func TestDryRunReportsWithoutWriting(t *testing.T) {
	root := copyFixture(t, "notes")

	res, err := Generate(Options{Root: root, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Stale() {
		t.Error("a project with no gen/ is stale")
	}
	if _, err := os.Stat(filepath.Join(root, "gen")); !os.IsNotExist(err) {
		t.Error("--check wrote something")
	}

	mustGenerate(t, root)
	res, err = Generate(Options{Root: root, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Stale() {
		t.Errorf("--check reports a freshly generated project as stale: written=%v removed=%v", res.Written, res.Removed)
	}
}

// Deleting a model must take its generated package with it, or the build keeps
// compiling against something the schema no longer declares.
func TestADeletedModelLeavesNoOrphans(t *testing.T) {
	root := copyFixture(t, "twomodels")
	mustGenerate(t, root)
	if _, err := os.Stat(filepath.Join(root, "gen", "entries", "repo.go")); err != nil {
		t.Fatalf("the second model's package was not generated: %v", err)
	}

	src, err := os.ReadFile(filepath.Join(root, "schema", "models.go"))
	if err != nil {
		t.Fatal(err)
	}
	trimmed := string(src)[:strings.Index(string(src), "// Entry exercises")]
	if err := os.WriteFile(filepath.Join(root, "schema", "models.go"), []byte(trimmed), 0o644); err != nil {
		t.Fatal(err)
	}

	res := mustGenerate(t, root)
	if len(res.Removed) == 0 {
		t.Fatal("nothing was removed after deleting a model")
	}
	if _, err := os.Stat(filepath.Join(root, "gen", "entries")); !os.IsNotExist(err) {
		t.Error("the deleted model's package survived")
	}
	if _, err := os.Stat(filepath.Join(root, "gen", "notes", "repo.go")); err != nil {
		t.Errorf("the surviving model's package was removed too: %v", err)
	}
}

// The orphan sweep only ever removes files it can prove it wrote.
func TestTheSweepLeavesFilesItDidNotWrite(t *testing.T) {
	root := copyFixture(t, "minimal")
	mustGenerate(t, root)

	stray := filepath.Join(root, "gen", "notes.md")
	if err := os.WriteFile(stray, []byte("hand-written\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGenerate(t, root)
	if _, err := os.Stat(stray); err != nil {
		t.Errorf("the sweep removed a file without the generated marker: %v", err)
	}
}

// ── the emitted Go ──────────────────────────────────────────────────────────

// Every emitted file must parse and already be gofmt-clean. The stronger check
// — that it also compiles and its statements run — is runtime_test.go, which
// imports the committed fixture under testdata/build.
func TestEveryEmittedGoFileParsesAndIsFormatted(t *testing.T) {
	for _, fixture := range []string{"notes", "minimal", "twomodels"} {
		t.Run(fixture, func(t *testing.T) {
			root := copyFixture(t, fixture)
			mustGenerate(t, root)

			var seen int
			err := filepath.WalkDir(filepath.Join(root, "gen"), func(path string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") {
					return err
				}
				seen++
				src, err := os.ReadFile(path)
				if err != nil {
					return err
				}
				rel, _ := filepath.Rel(root, path)
				if _, err := parser.ParseFile(token.NewFileSet(), path, src, parser.ParseComments); err != nil {
					t.Errorf("%s does not parse: %v", rel, err)
					return nil
				}
				formatted, err := format.Source(src)
				if err != nil {
					t.Errorf("%s does not format: %v", rel, err)
					return nil
				}
				if string(formatted) != string(src) {
					t.Errorf("%s is not gofmt-clean as emitted", rel)
				}
				if !strings.HasPrefix(string(src), generatedHeader) {
					t.Errorf("%s does not open with the generated marker", rel)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if seen == 0 {
				t.Fatal("no Go files were emitted")
			}
		})
	}
}

// The committed fixture under testdata/build is what runtime_test.go compiles
// and runs. If emission changes, this fails and says so, rather than leaving a
// stale package to compile against.
func TestTheCommittedFixtureIsCurrent(t *testing.T) {
	res, err := Generate(Options{Root: filepath.Join("testdata", "build", "notes"), DryRun: true})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if res.Stale() {
		t.Errorf("testdata/build/notes is stale — regenerate it.\n  would write:  %v\n  would remove: %v",
			res.Written, res.Removed)
	}
	if res.Draft != nil {
		t.Errorf("the committed fixture carries a draft: %+v", res.Draft)
	}
}

// The registry bakes the hash in as a literal so a change to it appears in
// review. It has to move when the schema does, and stay put when it does not.
func TestTheSchemaHashTracksTheSchema(t *testing.T) {
	root := project(t, noteV1)
	first := mustGenerate(t, root)
	again := mustGenerate(t, root)
	if first.Hash != again.Hash {
		t.Error("the hash changed without the schema changing")
	}

	writeSchema(t, root, strings.Replace(noteV1, "Seen  local.HLC",
		"Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1))
	third := mustGenerate(t, root)
	if third.Hash == first.Hash {
		t.Error("the hash did not move when a field was added")
	}

	registry, err := os.ReadFile(filepath.Join(root, "gen", "registry.go"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(registry), hashLiteral(third.Hash)) {
		t.Error("registry.go does not carry the reported hash")
	}
	if !strings.Contains(string(registry), "draft = true") {
		t.Error("a build with an unsealed draft must say so, or it could claim a sealed peer's hash")
	}
}

// A generated file that parses is not the same as one that compiles, and the
// gap between them is where a real bug lived: scan<Type> took a parameter
// named s, which for any model whose name begins with S is also the receiver
// letter. Session, Setting, Story, Subscription — every one of them produced a
// gen/ that gofmt accepted and the compiler rejected.
//
// The fix was one identifier. This test is here because the class of mistake
// is not: a template that derives an identifier from the model name can
// collide with anything else in scope, and only a real build finds it.
func TestGeneratedCodeCompilesForAwkwardModelNames(t *testing.T) {
	t.Parallel()

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		"Session", // receiver s collides with the scan parameter
		"Row",     // near the rowScanner vocabulary
		"Update",  // near the update verbs
		"Field",   // near the query field types
		"Note",    // the ordinary case, as a control
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			root := project(t, fmt.Sprintf(`package schema

import "github.com/FelineStateMachine/allons/local"

type %s struct {
	ID      local.ID `+"`"+`local:"id"`+"`"+`
	Title   string   `+"`"+`local:"lww"`+"`"+`
	Tags    []string `+"`"+`local:"orset"`+"`"+`
	Hits    int64    `+"`"+`local:"counter"`+"`"+`
	Deleted bool     `+"`"+`local:"tombstone"`+"`"+`
}
`, name))

			gomod := fmt.Sprintf("module awkward\n\ngo 1.25\n\nrequire github.com/FelineStateMachine/allons v0.0.2\n\nreplace github.com/FelineStateMachine/allons => %s\n", repoRoot)
			if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(gomod), 0o644); err != nil {
				t.Fatal(err)
			}
			mustGenerate(t, root)

			cmd := exec.Command("go", "build", "./...")
			cmd.Dir = root
			cmd.Env = append(os.Environ(), "GOFLAGS=-mod=mod")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generated code for model %s does not compile:\n%s", name, out)
			}
		})
	}
}

// A model that shares a name with something the generated package declares is
// refused at generate time, because the alternative is a package with two
// declarations of one name — output that gofmt accepts and the compiler
// rejects, reported against a file the author did not write.
func TestReservedModelNamesAreRefused(t *testing.T) {
	t.Parallel()

	for name, why := range reservedModelNames {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := project(t, fmt.Sprintf(`package schema

import "github.com/FelineStateMachine/allons/local"

type %s struct {
	ID    local.ID `+"`"+`local:"id"`+"`"+`
	Title string   `+"`"+`local:"lww"`+"`"+`
}
`, name))

			_, err := Generate(Options{Root: root})
			if err == nil {
				t.Fatalf("model %s was accepted; it collides with %s", name, why)
			}
			msg := err.Error()
			for _, want := range []string{name, "Rename", "+allons:model"} {
				if !strings.Contains(msg, want) {
					t.Errorf("error should mention %q so the fix is in the message:\n%s", want, msg)
				}
			}
			if !strings.Contains(msg, "schema/note.go:") {
				t.Errorf("error should name the file and line:\n%s", msg)
			}
		})
	}
}

// A model may not claim one of the six namespaces the wire vocabulary froze at
// v0.1.0.
//
// This failure mode is worse than the name collision above, which is why it gets
// its own check: a model in the `auth` namespace generates `auth.create` and
// `auth.delete`, which compile fine and travel fine, and mean something else on
// every peer. The generator is the only place that can catch it, because by the
// time the operation is on the wire the name is already ambiguous.
func TestReservedNamespacesAreRefusedByTheGenerator(t *testing.T) {
	t.Parallel()

	for _, ns := range local.ReservedNamespaces() {
		t.Run(ns, func(t *testing.T) {
			t.Parallel()
			root := project(t, fmt.Sprintf(`package schema

import "github.com/FelineStateMachine/allons/local"

// +allons:model table=%s
type Thing struct {
	ID    local.ID `+"`"+`local:"id"`+"`"+`
	Title string   `+"`"+`local:"lww"`+"`"+`
}
`, ns))

			_, err := Generate(Options{Root: root})
			if err == nil {
				t.Fatalf("table %q was accepted; its operations would collide with framework vocabulary", ns)
			}
			msg := err.Error()
			for _, want := range []string{ns, ns + ".create", "+allons:model table="} {
				if !strings.Contains(msg, want) {
					t.Errorf("error should mention %q so the collision and the fix are both visible:\n%s", want, msg)
				}
			}
			if !strings.Contains(msg, "schema/note.go:") {
				t.Errorf("error should name the file and line:\n%s", msg)
			}
		})
	}

	// The check must be an exact match on the namespace, not a prefix: `authors`
	// is a perfectly ordinary model and `authors.create` collides with nothing.
	t.Run("authors is allowed", func(t *testing.T) {
		t.Parallel()
		root := project(t, "package schema\n\n"+
			"import \"github.com/FelineStateMachine/allons/local\"\n\n"+
			"type Author struct {\n"+
			"\tID   local.ID `local:\"id\"`\n"+
			"\tName string   `local:\"lww\"`\n"+
			"}\n")
		if _, err := Generate(Options{Root: root}); err != nil {
			t.Fatalf("model Author (table authors) should generate: %v", err)
		}
	})
}

// A hand-edited sealed migration is caught, because nothing downstream can tell
// that it happened.
//
// Sealed SQL is replayed to build the baseline the next draft diffs against, its
// descriptor block is the baseline model set, and it feeds the schema hash peers
// compare during HELLO (DESIGN.md §10.2). An edit therefore does not conflict
// with anything — it silently produces a checkout whose generated code, database
// shape and schema hash disagree with every other developer's. The digest was
// recorded at seal time from the first release and never verified on read, which
// meant the one file the compatibility story rests on was protected by
// discipline alone.
func TestAHandEditedSealedMigrationIsRefused(t *testing.T) {
	t.Parallel()
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}

	// Regenerating an untouched project is the control: the check must not fire
	// on the digest it just wrote.
	mustGenerate(t, root)

	sealed := filepath.Join(root, "migrations", "0001_init.sql")
	body, err := os.ReadFile(sealed)
	if err != nil {
		t.Fatal(err)
	}

	// The edit is deliberately harmless-looking and syntactically valid SQL. A
	// check that only caught corruption would miss exactly the case that matters,
	// which is somebody making a small considered change by hand.
	edited := append(body, []byte("\n-- widen this later\n")...)
	if err := os.WriteFile(sealed, edited, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err = Generate(Options{Root: root})
	if err == nil {
		t.Fatal("a hand-edited sealed migration was accepted")
	}
	msg := err.Error()
	for _, want := range []string{
		"0001_init.sql",      // which file
		sha256Hex(body),      // what was recorded
		sha256Hex(edited),    // what is there now
		"version control",    // the fix
		"+allons:deprecated", // and the legitimate way to change a schema
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error should mention %q so the cause and the fix are both visible:\n%s", want, msg)
		}
	}

	// Restoring the file restores the project, rather than requiring a reseal.
	if err := os.WriteFile(sealed, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(Options{Root: root}); err != nil {
		t.Errorf("restoring the file should restore the project: %v", err)
	}
}
