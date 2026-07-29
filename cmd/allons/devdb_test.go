package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fsnotify/fsnotify"
)

// DESIGN.md §6.4 prints this block verbatim. A destructive draft change
// resetting the dev database is the framework deleting a developer's data on
// purpose, so the message that explains it is a contract, not formatting.
const designResetOutput = `schema changed · Note.Pinned bool → string
dev database reset · .allons/dev/alice/app.db
  backup: .allons/dev/alice/app.db.prev
  keep your data instead with: allons dev --keep-data
`

func TestResetMessageMatchesTheDesignDocument(t *testing.T) {
	t.Parallel()
	got := renderReset("Note.Pinned bool → string", []dbReset{{
		Path:   ".allons/dev/alice/app.db",
		Backup: ".allons/dev/alice/app.db.prev",
	}})
	if got != designResetOutput {
		t.Errorf("output drifted from DESIGN.md §6.4\n got:\n%s\nwant:\n%s", got, designResetOutput)
	}
}

// The database moves aside rather than being deleted, and only one generation
// of backup is kept: a directory filling with app.db.prev.prev would be worse
// than the problem it solves.
func TestResetKeepsOneGenerationOfBackup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := filepath.Join(dir, "workspaces", "ws1", devDBName)
	writeFile(t, db, "first")
	writeFile(t, db+"-wal", "wal")

	found, err := findDevDatabases(dir)
	if err != nil || len(found) != 1 || found[0] != db {
		t.Fatalf("findDevDatabases = %v, %v", found, err)
	}
	if _, err := resetDevDatabases(found); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Error("the database was not moved aside")
	}
	if got := readFile(t, db+backupSuffix); got != "first" {
		t.Errorf("backup holds %q", got)
	}
	// The WAL travels with the database: a stale WAL beside a fresh database
	// is a corrupt database, and a backup without its WAL is missing writes.
	if got := readFile(t, db+backupSuffix+"-wal"); got != "wal" {
		t.Errorf("the WAL did not move with the database, got %q", got)
	}

	writeFile(t, db, "second")
	if _, err := resetDevDatabases([]string{db}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, db+backupSuffix); got != "second" {
		t.Errorf("the second reset did not replace the backup, got %q", got)
	}
	if _, err := os.Stat(db + backupSuffix + backupSuffix); !os.IsNotExist(err) {
		t.Error("a second generation of backup accumulated")
	}
}

// --keep-data fails the regeneration instead of resetting, for when the dev
// database holds a reproduction worth more than the schema edit.
func TestKeepDataRefusesInsteadOfResetting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := filepath.Join(dir, "workspaces", "ws1", devDBName)
	writeFile(t, db, "precious")

	var out, errOut bytes.Buffer
	s := &devSession{
		u:        &ui{out: &out, err: &errOut},
		proj:     &project{Root: dir},
		tgt:      &target{DataDir: dir, Replica: defaultReplica},
		keepData: true,
	}
	if code := s.applyResetPolicy([]string{"Note.Pinned bool → string"}); code != exitFailed {
		t.Fatalf("exit %d, want %d", code, exitFailed)
	}
	if got := readFile(t, db); got != "precious" {
		t.Errorf("--keep-data reset the database anyway, it now holds %q", got)
	}
	if _, err := os.Stat(db + backupSuffix); err == nil {
		t.Error("--keep-data produced a backup, which means it reset something")
	}
	for _, want := range []string{"schema changed", "Note.Pinned bool → string", "--keep-data", "revert"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("the refusal is missing %q:\n%s", want, errOut.String())
		}
	}
}

// Without --keep-data the same change resets and says so, naming both paths.
func TestResetWithoutKeepDataSaysSo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	db := filepath.Join(dir, "workspaces", "ws1", devDBName)
	writeFile(t, db, "disposable")

	var out, errOut bytes.Buffer
	s := &devSession{
		u:    &ui{out: &out, err: &errOut},
		proj: &project{Root: dir},
		tgt:  &target{DataDir: dir, Replica: defaultReplica},
	}
	if code := s.applyResetPolicy([]string{"Note.Pinned bool → string"}); code != exitOK {
		t.Fatalf("exit %d, want %d", code, exitOK)
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Error("the database was not reset")
	}
	for _, want := range []string{"schema changed", "dev database reset", "backup:", "allons dev --keep-data"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the reset message is missing %q:\n%s", want, out.String())
		}
	}
}

// A replica that has never run has nothing to reset, and saying so would be
// noise on the first `allons dev` of every new project.
func TestResetIsSilentWhenThereIsNoDatabase(t *testing.T) {
	t.Parallel()
	var out, errOut bytes.Buffer
	s := &devSession{
		u:    &ui{out: &out, err: &errOut},
		proj: &project{Root: t.TempDir()},
		tgt:  &target{DataDir: filepath.Join(t.TempDir(), "never-run")},
	}
	if code := s.applyResetPolicy([]string{"Note.Pinned bool → string"}); code != exitOK {
		t.Fatalf("exit %d, want %d", code, exitOK)
	}
	if out.Len() != 0 || errOut.Len() != 0 {
		t.Errorf("said something about nothing:\n%s%s", out.String(), errOut.String())
	}
}

// The dev data directory is isolated from any real workspace: it lives under
// the project root, never under os.UserConfigDir() (DESIGN.md §6.4).
func TestDevDataDirectoryStaysInsideTheProject(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example.com/notes\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := newFlags(&env{Out: os.Stdout, Err: os.Stderr}, "dev")
	c.targeting()
	if !c.parse(nil) {
		t.Fatal("parse failed")
	}
	tgt, err := resolveTarget(c, &env{Dir: root, Out: os.Stdout, Err: os.Stderr})
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, manifestDir, "dev", defaultReplica)
	if tgt.DataDir != want {
		t.Errorf("data dir %s, want %s", tgt.DataDir, want)
	}
}

// The watcher's filter is what keeps an editor's swap files from triggering a
// rebuild on every keystroke.
func TestWatcherIgnoresNoise(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		want bool
	}{
		{"note.go", true},
		{"search.sql", true},
		{"notes.html", true},
		{"views.templ", true},
		{".note.go.swp", false},
		{"note.go~", false},
		{"README.md", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev := fsWrite(tc.name)
			if got := interesting(ev); got != tc.want {
				t.Errorf("interesting(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("cannot read %s: %v", path, err)
	}
	return string(b)
}

// fsWrite builds the watcher event an editor's save produces.
func fsWrite(name string) fsnotify.Event {
	return fsnotify.Event{Name: filepath.Join("schema", name), Op: fsnotify.Write}
}
