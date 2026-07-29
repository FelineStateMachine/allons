package codegen

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	_ "modernc.org/sqlite" // registered under the driver name "sqlite"
)

// The DDL is checked by running it. SQLite is the only authority on whether a
// STRICT table, a partial index, an external-content FTS5 table, or a trigger
// body is well formed, and every attempt to decide that by reading the emitted
// text has been wrong at least once.

// applyDDL opens an in-memory database and executes a script statement by
// statement, so a failure names the statement that caused it.
func applyDDL(t *testing.T, script string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	for _, stmt := range splitStatements(script) {
		if _, err := db.ExecContext(context.Background(), stmt); err != nil {
			t.Fatalf("SQLite rejected:\n%s\n\n%v", stmt, err)
		}
	}
	return db
}

func TestGeneratedDDLIsAcceptedBySQLite(t *testing.T) {
	for _, tc := range []struct{ fixture, table, textColumn string }{
		{"notes", "notes", "title"},
		{"minimal", "things", "label"},
		{"twomodels", "entries", "body"},
	} {
		t.Run(tc.fixture, func(t *testing.T) {
			root := copyFixture(t, tc.fixture)
			mustGenerate(t, root)
			script, err := os.ReadFile(filepath.Join(root, "gen", "schema.sql"))
			if err != nil {
				t.Fatal(err)
			}
			db := applyDDL(t, string(script))

			if _, err := db.Exec(`INSERT INTO ` + tc.table + ` (workspace_id, id) VALUES (x'00', x'01')`); err != nil {
				t.Fatalf("insert into %s: %v", tc.table, err)
			}
			// A STRICT table that accepted a value of the wrong storage class
			// would make the type mapping decorative.
			if _, err := db.Exec(`UPDATE ` + tc.table + ` SET ` + tc.textColumn + ` = x'ff'`); err == nil {
				t.Errorf("the STRICT TEXT column %s.%s accepted a blob", tc.table, tc.textColumn)
			}
		})
	}
}

// A field nobody wrote must read back as its Go zero, not NULL — the defect
// that made Pinned.Eq(false) match nothing. This is the DDL-level half of the
// check; runtime_test.go has the half that goes through generated Go.
func TestValueColumnsAreNotNullable(t *testing.T) {
	root := copyFixture(t, "notes")
	mustGenerate(t, root)
	script, _ := os.ReadFile(filepath.Join(root, "gen", "schema.sql"))
	db := applyDDL(t, string(script))

	if _, err := db.Exec(`INSERT INTO notes (workspace_id, id) VALUES (x'00', x'01')`); err != nil {
		t.Fatal(err)
	}
	var matched int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notes WHERE pinned = 0 AND title = '' AND rank = 0.0`).Scan(&matched); err != nil {
		t.Fatal(err)
	}
	if matched != 1 {
		t.Error("a row with no register written does not match its zero values — the columns are nullable again")
	}
	// The identifier's zero has to be sixteen bytes, or local.ID.Scan rejects it.
	var n int
	if err := db.QueryRow(`SELECT length(cover_hash) FROM notes`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("an unwritten blob hash is %d bytes, want the empty blob", n)
	}
}

// The read view is what sqlc targets, so it has to be a valid, queryable view:
// tombstoned rows hidden, counters folded, deprecated columns absent.
func TestTheReadViewHidesTombstonesAndFoldsCounters(t *testing.T) {
	root := copyFixture(t, "notes")
	mustGenerate(t, root)
	script, _ := os.ReadFile(filepath.Join(root, "gen", "schema.sql"))
	db := applyDDL(t, string(script))

	if _, err := db.Exec(`INSERT INTO notes (workspace_id, id, deleted) VALUES (x'00', x'01', 0), (x'00', x'02', 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO notes_views (workspace_id, id, replica_id, pos, neg) VALUES (x'00', x'01', x'aa', 5, 2)`); err != nil {
		t.Fatal(err)
	}

	var rows, views int
	if err := db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(views), 0) FROM notes_v`).Scan(&rows, &views); err != nil {
		t.Fatal(err)
	}
	if rows != 1 {
		t.Errorf("the view shows %d rows, want 1 — the tombstoned row is visible", rows)
	}
	if views != 3 {
		t.Errorf("folded counter = %d, want 3", views)
	}
	if err := db.QueryRow(`SELECT legacy FROM notes_v`).Scan(new(string)); err == nil {
		t.Error("a deprecated column is still in the read view")
	}
}

// A full-text index is a virtual table plus three triggers. The triggers carry
// semicolons inside their bodies, which is also the one place a naive statement
// splitter goes wrong — so this exercises both.
func TestFullTextIndexAndItsTriggers(t *testing.T) {
	root := project(t, "package schema\n\nimport \"github.com/FelineStateMachine/allons/local\"\n\n"+
		"type Note struct {\n"+
		"\tID    local.ID  `local:\"id\"`\n"+
		"\tTitle string    `local:\"lww\"`\n"+
		"\tBody  string    `local:\"lww\"`\n"+
		"\tSeen  local.HLC `local:\"updated\"`\n"+
		"}\n\n// +allons:index notes_fts(title, body) using fts5\n")
	mustGenerate(t, root)

	script, err := os.ReadFile(filepath.Join(root, "gen", "schema.sql"))
	if err != nil {
		t.Fatal(err)
	}
	db := applyDDL(t, string(script))

	if _, err := db.Exec(`INSERT INTO notes (workspace_id, id, title, body) VALUES (x'00', x'01', 'hello world', 'a body')`); err != nil {
		t.Fatal(err)
	}
	var found int
	if err := db.QueryRow(`SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH 'hello'`).Scan(&found); err != nil {
		t.Fatalf("the insert trigger did not keep the index in step: %v", err)
	}
	if found != 1 {
		t.Errorf("MATCH found %d rows, want 1", found)
	}

	if _, err := db.Exec(`UPDATE notes SET title = 'goodbye' WHERE id = x'01'`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH 'hello'`).Scan(&found); err != nil {
		t.Fatal(err)
	}
	if found != 0 {
		t.Error("the update trigger left the old text indexed")
	}

	if _, err := db.Exec(`DELETE FROM notes WHERE id = x'01'`); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM notes_fts WHERE notes_fts MATCH 'goodbye'`).Scan(&found); err != nil {
		t.Fatal(err)
	}
	if found != 0 {
		t.Error("the delete trigger left the row indexed")
	}
}

// ── replaying migrations ────────────────────────────────────────────────────

// Replaying the sealed history must reproduce exactly the shape the schema
// asks for. If it does not, every subsequent diff is computed against a fiction.
func TestReplayingTheSealedHistoryReproducesTheDesiredShape(t *testing.T) {
	root := copyFixture(t, "notes")
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}

	models, p, err := load(root)
	if err != nil {
		t.Fatal(err)
	}
	stmts, removals := diffImages(p.baseline, desiredImage(models))
	if len(stmts) != 0 || len(removals) != 0 {
		t.Errorf("replaying the sealed migration leaves a diff:\n  add: %v\n  remove: %v", stmts, removals)
	}
	if canonicalModels(p.BaselineModels) != canonicalModels(models) {
		t.Error("the migration's descriptor block does not round-trip the model descriptor")
	}
}

// The second migration must be an ALTER, not another CREATE: that is what
// additive means in practice.
func TestAddingAFieldAfterASealEmitsAnAlter(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}

	writeSchema(t, root, strings.Replace(noteV1, "Seen  local.HLC",
		"Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1))
	mustGenerate(t, root)

	body, err := os.ReadFile(filepath.Join(root, "migrations", "0002_draft.sql"))
	if err != nil {
		t.Fatalf("the second draft takes the next number: %v", err)
	}
	sql := string(body)
	if !strings.Contains(sql, "ALTER TABLE notes ADD COLUMN body TEXT NOT NULL DEFAULT ''") {
		t.Errorf("the draft does not add the column additively:\n%s", sql)
	}
	if strings.Contains(sql, "CREATE TABLE notes ") {
		t.Errorf("the draft recreates a table that already exists:\n%s", sql)
	}
	// Adding a field changes the view's projection, and a view can only be
	// replaced.
	if !strings.Contains(sql, "DROP VIEW IF EXISTS notes_v") || !strings.Contains(sql, "CREATE VIEW notes_v") {
		t.Errorf("the read view was not replaced:\n%s", sql)
	}

	// The whole history must still apply cleanly, in order, to an empty
	// database — which is what a peer joining tomorrow does.
	var whole strings.Builder
	for _, name := range []string{"0001_init.sql", "0002_draft.sql"} {
		b, err := os.ReadFile(filepath.Join(root, "migrations", name))
		if err != nil {
			t.Fatal(err)
		}
		whole.Write(b)
		whole.WriteString("\n")
	}
	applyDDL(t, whole.String())
}

func TestSplitStatementsKeepsTriggerBodiesWhole(t *testing.T) {
	script := "CREATE TABLE t (a TEXT);\n" +
		"CREATE TRIGGER t_ai AFTER INSERT ON t BEGIN\n  INSERT INTO u VALUES (1);\n  INSERT INTO u VALUES (2);\nEND;\n" +
		"CREATE INDEX t_a ON t(a);\n"
	got := splitStatements(script)
	if len(got) != 3 {
		t.Fatalf("split into %d statements, want 3: %q", len(got), got)
	}
	if !strings.HasPrefix(got[1], "CREATE TRIGGER") || !strings.HasSuffix(got[1], "END") {
		t.Errorf("the trigger body was cut short: %q", got[1])
	}
}

func TestSplitStatementsIgnoresSemicolonsInLiteralsAndComments(t *testing.T) {
	script := "-- a comment; with a semicolon\nINSERT INTO t VALUES ('a;b', 'it''s fine');\nSELECT 1;\n"
	got := splitStatements(script)
	if len(got) != 2 {
		t.Fatalf("split into %d statements, want 2: %q", len(got), got)
	}
	if !strings.Contains(got[0], "'a;b'") {
		t.Errorf("a semicolon inside a literal split the statement: %q", got[0])
	}
}

// Two drafts would mean two answers to "what has not been sealed yet".
func TestTwoDraftsAreRefused(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	extra := filepath.Join(root, "migrations", "0009_draft.sql")
	if err := os.WriteFile(extra, []byte("-- allons migration 0009_draft\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(Options{Root: root}); err == nil {
		t.Fatal("two drafts must be refused")
	} else if !strings.Contains(err.Error(), "exactly one may exist") {
		t.Errorf("diagnostic = %v", err)
	}
}

// A draft whose number has moved on — because a branch sealed that number
// first — must not be left behind next to the new one.
func TestAStaleDraftIsSweptUp(t *testing.T) {
	root := project(t, noteV1)
	mustGenerate(t, root)
	if err := Seal(root, "init"); err != nil {
		t.Fatal(err)
	}
	writeSchema(t, root, strings.Replace(noteV1, "Seen  local.HLC",
		"Body  string    `local:\"lww\"`\n\tSeen  local.HLC", 1))
	mustGenerate(t, root)

	got := drafts(t, root)
	if len(got) != 1 || filepath.Base(got[0]) != "0002_draft.sql" {
		t.Fatalf("drafts on disk = %v, want only 0002_draft.sql", got)
	}
}
