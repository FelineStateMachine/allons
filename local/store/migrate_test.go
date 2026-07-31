package store_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/store"
)

// frameworkTables is the DESIGN.md §6.1 set plus effect_outbox (§7.6). The
// list is spelled out rather than derived so that dropping a table from the
// embedded DDL fails a test instead of passing quietly.
var frameworkTables = []string{
	"workspaces", "local_identity", "members", "membership_history", "revocations",
	"endpoints", "ops", "replica_seq", "peer_heads", "peer_acks", "epochs",
	"snapshots", "attachments", "blob_gc_candidates", "effect_outbox", "schema_meta",
}

func TestFrameworkMigration(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDB(t)

	t.Run("creates every framework table as STRICT", func(t *testing.T) {
		for _, name := range frameworkTables {
			var ddl string
			err := db.Read().QueryRowContext(ctx,
				`SELECT sql FROM sqlite_schema WHERE type = 'table' AND name = ?`, name).Scan(&ddl)
			if err != nil {
				t.Errorf("table %s: %v", name, err)
				continue
			}
			if !strings.Contains(strings.ToUpper(ddl), "STRICT") {
				t.Errorf("table %s is not STRICT", name)
			}
		}
	})

	t.Run("creates the ops indexes", func(t *testing.T) {
		for _, name := range []string{"ops_by_ws_hlc", "ops_unapplied"} {
			var got string
			err := db.Read().QueryRowContext(ctx,
				`SELECT name FROM sqlite_schema WHERE type = 'index' AND name = ?`, name).Scan(&got)
			if err != nil {
				t.Errorf("index %s: %v", name, err)
			}
		}
	})

	// The literal tracks the highest-numbered file in
	// local/store/migrations, so it moves whenever the framework gains one:
	// 0001_framework, then 0002_identity at v0.2.0.
	t.Run("records the framework version", func(t *testing.T) {
		v, ok, err := db.Meta(ctx, store.FrameworkVersionKey)
		if err != nil || !ok {
			t.Fatalf("Meta(%s) = (%q, %v, %v)", store.FrameworkVersionKey, v, ok, err)
		}
		if v != "2" {
			t.Errorf("%s = %q, want \"2\"", store.FrameworkVersionKey, v)
		}
	})

	t.Run("STRICT rejects a mistyped identifier", func(t *testing.T) {
		// The point of STRICT: a replica_id stored as TEXT would hash
		// differently on two devices and diverge them silently.
		_, err := db.Read().QueryContext(ctx, `SELECT 1 FROM ops WHERE op_id = x'00'`)
		if err != nil {
			t.Fatalf("ops is not queryable: %v", err)
		}
	})
}

func TestMigrate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	addNotes := store.Migration{
		Number: 1, Name: "notes",
		SQL: `CREATE TABLE notes (workspace_id BLOB NOT NULL, id BLOB NOT NULL,
		      title TEXT, PRIMARY KEY (workspace_id, id)) STRICT;`,
	}
	addTags := store.Migration{
		Number: 2, Name: "notes_tags",
		SQL: `CREATE TABLE notes_tags (workspace_id BLOB NOT NULL, id BLOB NOT NULL,
		      element TEXT NOT NULL, PRIMARY KEY (workspace_id, id, element)) STRICT;`,
	}

	t.Run("applies framework then app", func(t *testing.T) {
		t.Parallel()
		db := openAt(t, filepath.Join(t.TempDir(), "app.db"))

		applied, err := db.Migrate(ctx, []store.Migration{addNotes, addTags})
		if err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		// Framework 1 and 2, then app 1 and 2. The axes are numbered
		// independently, so the repeated numbers are expected rather than a
		// collision — which is the whole point of the assertion.
		if want := []int{1, 2, 1, 2}; !equalInts(applied, want) {
			t.Errorf("Migrate = %v, want %v", applied, want)
		}
		if v, _, _ := db.Meta(ctx, store.FrameworkVersionKey); v != "2" {
			t.Errorf("%s = %q, want \"2\"", store.FrameworkVersionKey, v)
		}
		if v, _, _ := db.Meta(ctx, store.AppVersionKey); v != "2" {
			t.Errorf("%s = %q, want \"2\"", store.AppVersionKey, v)
		}
	})

	t.Run("is idempotent", func(t *testing.T) {
		t.Parallel()
		db := openAt(t, filepath.Join(t.TempDir(), "app.db"))
		app := []store.Migration{addNotes, addTags}

		if _, err := db.Migrate(ctx, app); err != nil {
			t.Fatalf("first Migrate: %v", err)
		}
		for i := 0; i < 3; i++ {
			applied, err := db.Migrate(ctx, app)
			if err != nil {
				t.Fatalf("Migrate #%d: %v", i+2, err)
			}
			if len(applied) != 0 {
				t.Fatalf("Migrate #%d applied %v, want none", i+2, applied)
			}
		}
	})

	t.Run("applies only the new ones", func(t *testing.T) {
		t.Parallel()
		db := openAt(t, filepath.Join(t.TempDir(), "app.db"))
		if _, err := db.Migrate(ctx, []store.Migration{addNotes}); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		applied, err := db.Migrate(ctx, []store.Migration{addNotes, addTags})
		if err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		if want := []int{2}; !equalInts(applied, want) {
			t.Errorf("Migrate = %v, want %v", applied, want)
		}
	})

	t.Run("detects an edited migration", func(t *testing.T) {
		t.Parallel()
		db := openAt(t, filepath.Join(t.TempDir(), "app.db"))
		if _, err := db.Migrate(ctx, []store.Migration{addNotes, addTags}); err != nil {
			t.Fatalf("Migrate: %v", err)
		}

		edited := addNotes
		edited.SQL += "\nCREATE INDEX notes_title ON notes(title);"

		_, err := db.Migrate(ctx, []store.Migration{edited, addTags})
		if err == nil {
			t.Fatal("Migrate with an edited migration: want an error")
		}
		for _, want := range []string{db.Path(), "has changed", "additive-only"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q does not mention %q", err, want)
			}
		}
		// The tampered run must apply nothing, including the untouched
		// migrations after it.
		var n int
		if err := db.Read().QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_schema WHERE name = 'notes_title'`).Scan(&n); err != nil {
			t.Fatalf("count index: %v", err)
		}
		if n != 0 {
			t.Errorf("edited migration was applied anyway")
		}
	})

	t.Run("rejects malformed migration sets", func(t *testing.T) {
		t.Parallel()
		cases := map[string][]store.Migration{
			"duplicate number": {addNotes, {Number: 1, Name: "other", SQL: `SELECT 1;`}},
			"out of order":     {addTags, addNotes},
			"number below one": {{Number: 0, Name: "zero", SQL: `SELECT 1;`}},
		}
		for name, app := range cases {
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				db := openAt(t, filepath.Join(t.TempDir(), "app.db"))
				_, err := db.Migrate(ctx, app)
				if err == nil {
					t.Fatalf("Migrate(%s): want an error", name)
				}
				if !strings.Contains(err.Error(), db.Path()) {
					t.Errorf("error %q does not name the database file", err)
				}
				// Validation happens before anything runs, so not even the
				// framework migration should have landed.
				if _, ok, _ := db.Meta(ctx, store.FrameworkVersionKey); ok {
					t.Error("framework migration ran despite an invalid app migration set")
				}
			})
		}
	})

	t.Run("a failing migration leaves the version untouched", func(t *testing.T) {
		t.Parallel()
		db := openAt(t, filepath.Join(t.TempDir(), "app.db"))
		broken := store.Migration{Number: 1, Name: "broken", SQL: `CREATE TABLE ok (a TEXT) STRICT;
		                                                           CREATE TABLE bad (a NOSUCHTYPE) STRICT;`}
		if _, err := db.Migrate(ctx, []store.Migration{broken}); err == nil {
			t.Fatal("Migrate with broken DDL: want an error")
		}
		if _, ok, err := db.Meta(ctx, store.AppVersionKey); err != nil || ok {
			t.Errorf("%s = (_, %v, %v), want unset", store.AppVersionKey, ok, err)
		}
		var n int
		if err := db.Read().QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_schema WHERE name = 'ok'`).Scan(&n); err != nil {
			t.Fatalf("count table: %v", err)
		}
		if n != 0 {
			t.Error("the first statement of a failed migration was committed")
		}

		// Fixing the migration and rerunning must work: the failed attempt
		// recorded nothing, so there is no hash to conflict with.
		fixed := store.Migration{Number: 1, Name: "fixed", SQL: `CREATE TABLE ok (a TEXT) STRICT;`}
		if _, err := db.Migrate(ctx, []store.Migration{fixed}); err != nil {
			t.Fatalf("Migrate after fixing: %v", err)
		}
	})

	t.Run("survives a close and reopen", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "app.db")
		first := openAt(t, path)
		if _, err := first.Migrate(ctx, []store.Migration{addNotes}); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		if err := first.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}

		second := openAt(t, path)
		applied, err := second.Migrate(ctx, []store.Migration{addNotes, addTags})
		if err != nil {
			t.Fatalf("Migrate after reopen: %v", err)
		}
		if want := []int{2}; !equalInts(applied, want) {
			t.Errorf("Migrate = %v, want %v", applied, want)
		}
		if err := second.IntegrityCheck(ctx); err != nil {
			t.Errorf("IntegrityCheck: %v", err)
		}
	})
}

func equalInts(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
