package codegen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// DESIGN.md §5.3 calls a non-SELECT sqlc query the most dangerous mistake
// available in the framework, and the reason is that it does not look like a
// mistake: the query runs, the row changes, and this replica's state moves
// while no peer's does. Nothing detects it short of a fingerprint mismatch in a
// test somebody happens to write.
//
// So the fence is tested from both sides. Rejecting a write is half of it; the
// other half is not rejecting a SELECT that merely contains the word, because a
// check with false positives is a check people turn off.

// noteWithDeprecated is a model carrying every column the fence has an opinion
// about: an lww register with its merge metadata, the structural clocks, and a
// deprecated field.
const noteWithDeprecated = `package schema

import "github.com/FelineStateMachine/allons/local"

type Note struct {
	ID    local.ID  ` + "`local:\"id\"`" + `
	Title string    ` + "`local:\"lww\"`" + `

	// +allons:deprecated
	Legacy string ` + "`local:\"lww\"`" + `

	Made local.HLC ` + "`local:\"created\"`" + `
	Seen local.HLC ` + "`local:\"updated\"`" + `
}
`

// queryProject stages a project with one queries/ file and returns its root.
func queryProject(t *testing.T, name, sql string) string {
	t.Helper()
	root := project(t, noteWithDeprecated)
	dir := filepath.Join(root, "queries")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(sql), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// fence runs one query file through a full generation and returns the
// diagnostic, if any. DryRun because the fence is what is under test and
// invoking sqlc is not.
func fence(t *testing.T, name, sql string) error {
	t.Helper()
	_, err := Generate(Options{Root: queryProject(t, name, sql), DryRun: true})
	return err
}

// Rule 1: every sqlc query must be a SELECT.
func TestTheFenceRejectsEveryWrite(t *testing.T) {
	for _, tc := range []struct {
		name string
		sql  string
		says string
	}{
		{"insert", "-- name: AddNote :exec\nINSERT INTO notes (id, title) VALUES (?, ?);", "an INSERT"},
		{"update", "-- name: Rename :exec\nUPDATE notes SET title = ? WHERE id = ?;", "an UPDATE"},
		{"delete", "-- name: Forget :exec\nDELETE FROM notes WHERE id = ?;", "a DELETE"},
		{"replace", "-- name: Swap :exec\nREPLACE INTO notes (id, title) VALUES (?, ?);", "a REPLACE"},
		{"drop", "-- name: Nuke :exec\nDROP TABLE notes;", "a DROP"},
		{"alter", "-- name: Widen :exec\nALTER TABLE notes ADD COLUMN extra TEXT;", "an ALTER"},
		{"create", "-- name: Side :exec\nCREATE TABLE side (a TEXT);", "a CREATE"},
		{"pragma", "-- name: Loosen :exec\nPRAGMA foreign_keys = OFF;", "a PRAGMA"},
		{"attach", "-- name: Elsewhere :exec\nATTACH DATABASE 'other.db' AS other;", "an ATTACH"},
		{"vacuum", "-- name: Tidy :exec\nVACUUM;", "a VACUUM"},
		{
			// A CTE in front of a write is still a write, and the preamble is
			// exactly what makes it easy to miss in review.
			"cte-insert",
			"-- name: Copy :exec\nWITH src AS (SELECT id FROM notes)\nINSERT INTO notes (id) SELECT id FROM src;",
			"an INSERT",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fence(t, "writes.sql", tc.sql)
			if err == nil {
				t.Fatalf("%s was accepted", tc.name)
			}
			msg := err.Error()
			if !strings.Contains(msg, "queries/writes.sql") {
				t.Errorf("the error does not name the file: %s", msg)
			}
			if !strings.Contains(msg, tc.says) {
				t.Errorf("the error does not say it is %s: %s", tc.says, msg)
			}
			if !strings.Contains(msg, "generated repositories") {
				t.Errorf("the error does not point at the generated repositories: %s", msg)
			}
		})
	}
}

// The error names the query, not just the file: a queries file holds several,
// and "one of these is an INSERT" is not an answer.
func TestTheFenceNamesTheOffendingQuery(t *testing.T) {
	err := fence(t, "mixed.sql", `-- name: ListNotes :many
SELECT id, title FROM notes_v;

-- name: TouchNote :exec
UPDATE notes SET title = 'x' WHERE id = ?;
`)
	if err == nil {
		t.Fatal("the write was accepted")
	}
	if !strings.Contains(err.Error(), "TouchNote") {
		t.Errorf("the error does not name the query: %s", err)
	}
	if strings.Contains(err.Error(), "ListNotes") {
		t.Errorf("the error blames the SELECT beside it: %s", err)
	}
}

// The other half. A check that fires on a SELECT is a check people disable, and
// a disabled check is worse than none because it is believed to be running.
func TestTheFenceAcceptsSelects(t *testing.T) {
	for _, tc := range []struct{ name, sql string }{
		{"plain", "-- name: ListNotes :many\nSELECT id, title FROM notes_v ORDER BY updated_hlc DESC;"},
		{
			"cte",
			"-- name: Recent :many\nWITH recent AS (SELECT id FROM notes_v ORDER BY updated_hlc DESC LIMIT 10)\n" +
				"SELECT n.id, n.title FROM notes_v n JOIN recent r ON r.id = n.id;",
		},
		{
			"recursive-cte",
			"-- name: Countdown :many\nWITH RECURSIVE n(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM n WHERE x < 5)\n" +
				"SELECT x FROM n;",
		},
		{
			// The literal that makes people turn a naive check off.
			"insert-in-a-literal",
			"-- name: Kinded :many\nSELECT id FROM notes_v WHERE title = 'insert' OR title LIKE '%update%';",
		},
		{
			// And the identifier. `inserted_at` is a column, not a statement.
			"insert-in-an-identifier",
			"-- name: Subquery :many\nSELECT id FROM notes_v WHERE id IN (SELECT id FROM notes_v WHERE title = 'x');",
		},
		{
			// The structural clocks are in the generated read view and ordering
			// by recency is the most common query anyone writes.
			"structural-clocks",
			"-- name: Newest :one\nSELECT id, created_hlc, updated_hlc FROM notes_v ORDER BY updated_hlc DESC LIMIT 1;",
		},
		{
			"comments",
			"-- name: Commented :many\n-- an INSERT mentioned in prose\n/* and in a block: UPDATE notes */\nSELECT id FROM notes_v;",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := fence(t, "reads.sql", tc.sql); err != nil {
				t.Errorf("a SELECT was rejected: %v", err)
			}
		})
	}
}

// Rule 2: queries may target projections and views, not raw CRDT metadata.
func TestTheFenceRejectsMergeMetadata(t *testing.T) {
	for _, tc := range []struct{ name, sql, column string }{
		{"hlc", "-- name: Racy :many\nSELECT id, title_hlc FROM notes;", "title_hlc"},
		{"rep", "-- name: Author :many\nSELECT id, title_rep FROM notes;", "title_rep"},
		{"qualified", "-- name: Racy :many\nSELECT n.title_hlc FROM notes n;", "title_hlc"},
		{
			// A quoted identifier is still an identifier.
			"quoted", "-- name: Racy :many\nSELECT \"title_hlc\" FROM notes;", "title_hlc",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := fence(t, "meta.sql", tc.sql)
			if err == nil {
				t.Fatalf("a query reading %s was accepted", tc.column)
			}
			msg := err.Error()
			if !strings.Contains(msg, tc.column) {
				t.Errorf("the error does not name the column: %s", msg)
			}
			if !strings.Contains(msg, "_v view") {
				t.Errorf("the error does not point at the read view: %s", msg)
			}
		})
	}
}

// A deprecated column stays in SQLite forever, because migrations are
// additive-only and an older binary has to keep reading the database. It has
// left the Go API, though, and the fence is what keeps it out of generated code
// without anyone maintaining a suppression list (DESIGN.md §5.3).
func TestTheFenceRejectsADeprecatedColumn(t *testing.T) {
	err := fence(t, "dead.sql", "-- name: Old :many\nSELECT id, legacy FROM notes;")
	if err == nil {
		t.Fatal("a query reading a deprecated column was accepted")
	}
	if !strings.Contains(err.Error(), "legacy") || !strings.Contains(err.Error(), "deprecated") {
		t.Errorf("the error does not explain what legacy is: %v", err)
	}
}

// The configuration is generated so that nothing hand-written has to be kept in
// step with the schema, and it lands under gen/ so `rm -rf gen` stays safe.
func TestTheSQLCConfigIsGeneratedBesideTheSchema(t *testing.T) {
	root := queryProject(t, "reads.sql", "-- name: ListNotes :many\nSELECT id FROM notes_v;")
	if _, err := Generate(Options{Root: root}); err != nil {
		t.Fatalf("Generate: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(root, "gen", "sqlc.yaml"))
	if err != nil {
		t.Fatalf("gen/sqlc.yaml was not written: %v", err)
	}
	cfg := string(b)
	for _, want := range []string{"engine: sqlite", "schema: schema.sql", "queries: queries", "out: db"} {
		if !strings.Contains(cfg, want) {
			t.Errorf("gen/sqlc.yaml is missing %q:\n%s", want, cfg)
		}
	}
	// Deprecated columns are recorded there too, so a reader can see which
	// columns exist in SQLite and not in Go without diffing two files.
	if !strings.Contains(cfg, "deprecated: notes.legacy") {
		t.Errorf("gen/sqlc.yaml does not record the deprecated column:\n%s", cfg)
	}
}

// A project with no queries/ is the normal state until the first query is
// written, and it must not acquire a configuration file for a directory that
// does not exist (DESIGN.md §5.1).
func TestNoQueriesMeansNoConfig(t *testing.T) {
	root := project(t, noteWithDeprecated)
	res, err := Generate(Options{Root: root})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if len(res.SQLC.Queries) != 0 {
		t.Errorf("the fence reported %v with no queries directory", res.SQLC.Queries)
	}
	if _, err := os.Stat(filepath.Join(root, "gen", "sqlc.yaml")); err == nil {
		t.Error("gen/sqlc.yaml was written for a project with no queries")
	}
}
