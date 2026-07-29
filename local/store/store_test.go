package store_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/store"
)

// quiet keeps migration and checkpoint logging out of test output; the tests
// assert on returned errors, never on log lines.
func quiet() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// openTestDB opens a migrated database in a fresh temp directory.
func openTestDB(t *testing.T) *store.DB {
	t.Helper()
	db := openAt(t, filepath.Join(t.TempDir(), "app.db"))
	if _, err := db.Migrate(context.Background(), nil); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func openAt(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.Open(context.Background(), store.Options{Path: path, Logger: quiet()})
	if err != nil {
		t.Fatalf("Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = db.Close(context.Background()) })
	return db
}

func TestOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("creates missing parent directories", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "nested", "deeper", "app.db")
		db := openAt(t, path)
		if db.Path() != path {
			t.Errorf("Path() = %q, want %q", db.Path(), path)
		}
	})

	t.Run("path with URI metacharacters", func(t *testing.T) {
		t.Parallel()
		// A workspace directory can be named from user input, and ? # % are
		// all legal in a filename but syntax in a DSN.
		path := filepath.Join(t.TempDir(), "why? 100%#here", "app.db")
		db := openAt(t, path)
		if _, err := db.Migrate(ctx, nil); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
	})

	t.Run("empty path is an error", func(t *testing.T) {
		t.Parallel()
		if _, err := store.Open(ctx, store.Options{Logger: quiet()}); err == nil {
			t.Fatal("Open with empty path: want error")
		}
	})

	t.Run("reopen sees prior state", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "app.db")

		first, err := store.Open(ctx, store.Options{Path: path, Logger: quiet()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if _, err := first.Migrate(ctx, nil); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		if err := first.SetMeta(ctx, "framework_version", "0.0.1"); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		if err := first.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}

		second := openAt(t, path)
		applied, err := second.Migrate(ctx, nil)
		if err != nil {
			t.Fatalf("Migrate on reopen: %v", err)
		}
		if len(applied) != 0 {
			t.Errorf("Migrate on reopen applied %v, want none", applied)
		}
		v, ok, err := second.Meta(ctx, "framework_version")
		if err != nil || !ok || v != "0.0.1" {
			t.Errorf("Meta = (%q, %v, %v), want (\"0.0.1\", true, nil)", v, ok, err)
		}
	})
}

func TestClose(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("is idempotent", func(t *testing.T) {
		t.Parallel()
		db := openTestDB(t)
		if err := db.Close(ctx); err != nil {
			t.Fatalf("first Close: %v", err)
		}
		if err := db.Close(ctx); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})

	t.Run("subsequent calls report ErrClosed", func(t *testing.T) {
		t.Parallel()
		db := openTestDB(t)
		if err := db.Close(ctx); err != nil {
			t.Fatalf("Close: %v", err)
		}
		cases := map[string]func() error{
			"Write":          func() error { return db.Write(ctx, func(*sql.Tx) error { return nil }) },
			"Migrate":        func() error { _, err := db.Migrate(ctx, nil); return err },
			"QuickCheck":     func() error { return db.QuickCheck(ctx) },
			"IntegrityCheck": func() error { return db.IntegrityCheck(ctx) },
			"Checkpoint":     func() error { return db.Checkpoint(ctx) },
		}
		for name, call := range cases {
			t.Run(name, func(t *testing.T) {
				err := call()
				if !errors.Is(err, store.ErrClosed) {
					t.Errorf("%s after Close = %v, want ErrClosed", name, err)
				}
				if !strings.Contains(err.Error(), db.Path()) {
					t.Errorf("%s error %q does not name the database file", name, err)
				}
			})
		}
	})
}

func TestReadPoolIsQueryOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDB(t)

	// Something to overwrite, so the rejection below is the pragma and not a
	// missing row.
	if err := db.SetMeta(ctx, "protocol_version", "1"); err != nil {
		t.Fatalf("SetMeta: %v", err)
	}

	writes := map[string]string{
		"insert":       `INSERT INTO schema_meta (key, value) VALUES ('smuggled', 'x')`,
		"update":       `UPDATE schema_meta SET value = 'x' WHERE key = 'protocol_version'`,
		"delete":       `DELETE FROM schema_meta`,
		"create table": `CREATE TABLE sneaky (a TEXT) STRICT`,
		"drop table":   `DROP TABLE schema_meta`,
	}
	for name, stmt := range writes {
		t.Run(name, func(t *testing.T) {
			_, err := db.Read().ExecContext(ctx, stmt)
			if err == nil {
				t.Fatalf("%s through Read() succeeded, want a driver rejection", name)
			}
			// The rejection has to come from query_only (SQLITE_READONLY),
			// not from a missing table or a lock that a retry would clear.
			if !strings.Contains(err.Error(), "readonly") {
				t.Errorf("%s failed with %q, want a readonly rejection", name, err)
			}
		})
	}

	// The read pool still reads, and nothing above landed.
	var n int
	if err := db.Read().QueryRowContext(ctx, `SELECT count(*) FROM schema_meta`).Scan(&n); err != nil {
		t.Fatalf("read after rejected writes: %v", err)
	}
	if v, ok, err := db.Meta(ctx, "protocol_version"); err != nil || !ok || v != "1" {
		t.Errorf("Meta = (%q, %v, %v), want (\"1\", true, nil)", v, ok, err)
	}
	if _, ok, err := db.Meta(ctx, "smuggled"); err != nil || ok {
		t.Errorf("Meta(smuggled) = (_, %v, %v), want (false, nil)", ok, err)
	}
}

// TestPragmas reads back the settings DESIGN.md §6 names, on both pools and on
// every connection in the read pool. A DSN key the driver silently ignored
// would leave the database in rollback-journal mode with foreign keys off, and
// the first symptom would be a corrupt read model rather than an open error.
func TestPragmas(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const readers = 3
	db, err := store.Open(ctx, store.Options{
		Path:         filepath.Join(t.TempDir(), "app.db"),
		ReadPoolSize: readers,
		BusyTimeout:  1500 * time.Millisecond,
		Logger:       quiet(),
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close(ctx) })
	if _, err := db.Migrate(ctx, nil); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	const stmt = `SELECT (SELECT query_only    FROM pragma_query_only),
	                     (SELECT foreign_keys  FROM pragma_foreign_keys),
	                     (SELECT synchronous   FROM pragma_synchronous),
	                     (SELECT journal_mode  FROM pragma_journal_mode),
	                     (SELECT timeout       FROM pragma_busy_timeout)`

	type state struct {
		queryOnly, foreignKeys, synchronous, busyTimeout int
		journalMode                                      string
	}
	scan := func(row *sql.Row) (state, error) {
		var s state
		err := row.Scan(&s.queryOnly, &s.foreignKeys, &s.synchronous, &s.journalMode, &s.busyTimeout)
		return s, err
	}
	check := func(t *testing.T, s state, wantQueryOnly int) {
		t.Helper()
		if s.queryOnly != wantQueryOnly {
			t.Errorf("query_only = %d, want %d", s.queryOnly, wantQueryOnly)
		}
		if s.foreignKeys != 1 {
			t.Errorf("foreign_keys = %d, want 1", s.foreignKeys)
		}
		if s.synchronous != 1 { // 1 = NORMAL
			t.Errorf("synchronous = %d, want 1 (NORMAL)", s.synchronous)
		}
		if !strings.EqualFold(s.journalMode, "wal") {
			t.Errorf("journal_mode = %q, want wal", s.journalMode)
		}
		if s.busyTimeout != 1500 {
			t.Errorf("busy_timeout = %d, want 1500", s.busyTimeout)
		}
	}

	t.Run("write connection", func(t *testing.T) {
		if err := db.Write(ctx, func(tx *sql.Tx) error {
			s, err := scan(tx.QueryRowContext(ctx, stmt))
			if err != nil {
				return err
			}
			check(t, s, 0)
			return nil
		}); err != nil {
			t.Fatalf("Write: %v", err)
		}
	})

	t.Run("every read connection", func(t *testing.T) {
		// Held simultaneously, so the pool has to hand out a distinct
		// connection for each: one un-pragma'd connection in the pool is
		// enough to lose the guarantee.
		conns := make([]*sql.Conn, readers)
		for i := range conns {
			c, err := db.Read().Conn(ctx)
			if err != nil {
				t.Fatalf("Conn %d: %v", i, err)
			}
			conns[i] = c
		}
		defer func() {
			for _, c := range conns {
				_ = c.Close()
			}
		}()
		for i, c := range conns {
			s, err := scan(c.QueryRowContext(ctx, stmt))
			if err != nil {
				t.Fatalf("read connection %d: %v", i, err)
			}
			check(t, s, 1)
		}
	})
}

func TestWriteConcurrency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDB(t)

	if err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE counter (n INTEGER NOT NULL) STRICT`)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO counter (n) VALUES (0)`)
		return err
	}); err != nil {
		t.Fatalf("setup: %v", err)
	}

	const (
		goroutines = 16
		perG       = 25
	)
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*perG)
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perG; i++ {
				// Read-modify-write, so a lost update or an unserialized
				// transaction shows up in the total rather than only in a
				// timing-dependent error.
				err := db.Write(ctx, func(tx *sql.Tx) error {
					var n int
					if err := tx.QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n); err != nil {
						return err
					}
					_, err := tx.ExecContext(ctx, `UPDATE counter SET n = ?`, n+1)
					return err
				})
				if err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		if strings.Contains(strings.ToUpper(err.Error()), "BUSY") {
			t.Fatalf("concurrent Write hit SQLITE_BUSY: %v", err)
		}
		t.Fatalf("concurrent Write: %v", err)
	}

	var n int
	if err := db.Read().QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n); err != nil {
		t.Fatalf("read counter: %v", err)
	}
	if want := goroutines * perG; n != want {
		t.Errorf("counter = %d, want %d: writes were not serialized", n, want)
	}
}

func TestWriteRollback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	setup := func(t *testing.T) *store.DB {
		t.Helper()
		db := openTestDB(t)
		if err := db.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `CREATE TABLE t (a TEXT NOT NULL) STRICT`)
			return err
		}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		return db
	}

	rows := func(t *testing.T, db *store.DB) int {
		t.Helper()
		var n int
		if err := db.Read().QueryRowContext(ctx, `SELECT count(*) FROM t`).Scan(&n); err != nil {
			t.Fatalf("count: %v", err)
		}
		return n
	}

	t.Run("error rolls back", func(t *testing.T) {
		t.Parallel()
		db := setup(t)
		sentinel := errors.New("handler said no")

		err := db.Write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO t (a) VALUES ('one')`); err != nil {
				return err
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("Write = %v, want the handler's own error unwrapped", err)
		}
		if n := rows(t, db); n != 0 {
			t.Errorf("rows after rollback = %d, want 0", n)
		}
		// The writer is still usable: a failed transaction must not wedge the
		// single connection.
		if err := db.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO t (a) VALUES ('two')`)
			return err
		}); err != nil {
			t.Fatalf("Write after rollback: %v", err)
		}
		if n := rows(t, db); n != 1 {
			t.Errorf("rows after recovery write = %d, want 1", n)
		}
	})

	t.Run("panic rolls back and keeps unwinding", func(t *testing.T) {
		t.Parallel()
		db := setup(t)

		func() {
			defer func() {
				if r := recover(); r != "boom" {
					t.Errorf("recover() = %v, want the original panic value", r)
				}
			}()
			_ = db.Write(ctx, func(tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, `INSERT INTO t (a) VALUES ('one')`); err != nil {
					return err
				}
				panic("boom")
			})
			t.Error("Write returned; want the panic to propagate")
		}()

		if n := rows(t, db); n != 0 {
			t.Errorf("rows after panic = %d, want 0", n)
		}
		if err := db.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO t (a) VALUES ('after')`)
			return err
		}); err != nil {
			t.Fatalf("Write after panic: %v", err)
		}
	})

	t.Run("constraint violation rolls back the whole statement batch", func(t *testing.T) {
		t.Parallel()
		db := setup(t)
		err := db.Write(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO t (a) VALUES ('kept')`); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO t (a) VALUES (NULL)`)
			return err
		})
		if err == nil {
			t.Fatal("Write: want a NOT NULL violation")
		}
		if n := rows(t, db); n != 0 {
			t.Errorf("rows after constraint failure = %d, want 0", n)
		}
	})
}

func TestIntegrity(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDB(t)

	checks := map[string]func(context.Context) error{
		"QuickCheck":     db.QuickCheck,
		"IntegrityCheck": db.IntegrityCheck,
		"Checkpoint":     db.Checkpoint,
	}
	for name, check := range checks {
		t.Run(name, func(t *testing.T) {
			if err := check(ctx); err != nil {
				t.Errorf("%s on a fresh database: %v", name, err)
			}
		})
	}

	t.Run("checkpoint after writes", func(t *testing.T) {
		for i := 0; i < 50; i++ {
			if err := db.SetMeta(ctx, "churn", strings.Repeat("x", i)); err != nil {
				t.Fatalf("SetMeta: %v", err)
			}
		}
		if err := db.Checkpoint(ctx); err != nil {
			t.Fatalf("Checkpoint: %v", err)
		}
		if err := db.QuickCheck(ctx); err != nil {
			t.Fatalf("QuickCheck after checkpoint: %v", err)
		}
	})
}

func TestMetaRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := openTestDB(t)

	cases := []struct{ key, value string }{
		{"app_schema_version", "3"},
		{"app_schema_min_readable", "1"},
		{"app_schema_hash", "b3:0000deadbeef"},
		{"protocol_version", "1"},
		{"empty_value", ""},
		{"unicode", "café ☕"},
	}
	for _, c := range cases {
		t.Run(c.key, func(t *testing.T) {
			if err := db.SetMeta(ctx, c.key, c.value); err != nil {
				t.Fatalf("SetMeta: %v", err)
			}
			got, ok, err := db.Meta(ctx, c.key)
			if err != nil {
				t.Fatalf("Meta: %v", err)
			}
			if !ok || got != c.value {
				t.Fatalf("Meta = (%q, %v), want (%q, true)", got, ok, c.value)
			}
			if err := db.SetMeta(ctx, c.key, c.value+"-again"); err != nil {
				t.Fatalf("SetMeta overwrite: %v", err)
			}
			if got, _, _ := db.Meta(ctx, c.key); got != c.value+"-again" {
				t.Fatalf("Meta after overwrite = %q, want %q", got, c.value+"-again")
			}
		})
	}

	t.Run("missing key", func(t *testing.T) {
		got, ok, err := db.Meta(ctx, "no_such_key")
		if err != nil {
			t.Fatalf("Meta: %v", err)
		}
		if ok || got != "" {
			t.Errorf("Meta = (%q, %v), want (\"\", false)", got, ok)
		}
	})
}

// TestOpenRelativePath is not parallel: t.Chdir cannot be used from a parallel
// test, and every error message about the database has to name a path the user
// can act on, which a relative one is not.
func TestOpenRelativePath(t *testing.T) {
	ctx := context.Background()
	t.Chdir(t.TempDir())

	db, err := store.Open(ctx, store.Options{Path: "app.db", Logger: quiet()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close(ctx)

	if !filepath.IsAbs(db.Path()) {
		t.Errorf("Path() = %q, want absolute", db.Path())
	}
}
