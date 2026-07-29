// Package store owns the SQLite database behind one workspace: opening it with
// the right pragmas, applying migrations, serializing writes, and checking
// integrity.
//
// It is the only package that holds a write-capable *sql.DB. Everything above
// it gets either a query-only handle (DESIGN.md §3.2a) or a *sql.Tx scoped to
// one Write call, so a write that bypasses the operation log has to be typed
// deliberately rather than reached for by accident.
//
// store deliberately does not import the local package. Per DESIGN.md §2's
// dependency table `local` imports everything below it, so the arrow can only
// point one way; the few types they share are declared here and adapted there.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // registered under the driver name "sqlite"
)

// Defaults applied to the zero value of the corresponding Options field.
const (
	// DefaultReadPoolSize is sized for a desktop app: enough concurrency for a
	// page render that fans out into several fragment queries, small enough
	// that a checkpoint is not permanently blocked by an idle reader.
	DefaultReadPoolSize = 4

	// DefaultBusyTimeout is the value DESIGN.md §6 names. It is long enough to
	// absorb a checkpoint and short enough that a genuine deadlock surfaces as
	// an error rather than a hang.
	DefaultBusyTimeout = 5 * time.Second
)

// ErrClosed is returned by every method called after Close.
var ErrClosed = errors.New("store is closed")

// Options configures Open. Only Path is required.
type Options struct {
	// Path is the location of app.db. Missing parent directories are created
	// with 0700, matching the key material rules in DESIGN.md §16.2.
	Path string

	// ReadPoolSize is the number of query-only connections. Zero means
	// DefaultReadPoolSize.
	ReadPoolSize int

	// BusyTimeout is how long a statement waits for a lock before failing.
	// Zero means DefaultBusyTimeout.
	BusyTimeout time.Duration

	// Logger receives migration and checkpoint events. Nil means
	// slog.Default().
	Logger *slog.Logger
}

func (o Options) withDefaults() Options {
	if o.ReadPoolSize <= 0 {
		o.ReadPoolSize = DefaultReadPoolSize
	}
	if o.BusyTimeout <= 0 {
		o.BusyTimeout = DefaultBusyTimeout
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return o
}

// DB is one workspace's SQLite database: a single-connection write pool and a
// query-only read pool over the same file.
//
// The split is the storage half of DESIGN.md §3.2a. The read pool's
// connections are opened with PRAGMA query_only=ON, so a write that reaches
// them through reflection, a raw string, or generated code fails at the driver
// rather than diverging this replica in silence.
type DB struct {
	path string
	log  *slog.Logger

	read  *sql.DB
	write *sql.DB

	// wmu serializes Write, Migrate, Checkpoint and Close. SetMaxOpenConns(1)
	// already limits the writer to one connection, but the pool would hand
	// that connection to whichever caller arrives first with no ordering and
	// no way to exclude a checkpoint from running mid-transaction. The mutex
	// makes the queue explicit, which is what keeps concurrent commits off
	// SQLITE_BUSY.
	wmu    sync.Mutex
	closed atomic.Bool
}

// Open prepares the database at opts.Path and returns both pools ready for
// use. It does not apply migrations — call Migrate.
func Open(ctx context.Context, opts Options) (*DB, error) {
	if strings.TrimSpace(opts.Path) == "" {
		return nil, errors.New("store: open: no database path")
	}
	opts = opts.withDefaults()

	path, err := filepath.Abs(opts.Path)
	if err != nil {
		return nil, fmt.Errorf("store: %s: resolve path: %w", opts.Path, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("store: %s: create parent directory: %w", path, err)
	}

	busyMS := int(opts.BusyTimeout / time.Millisecond)
	if busyMS < 1 {
		busyMS = 1
	}

	write, err := sql.Open("sqlite", writeDSN(path, busyMS))
	if err != nil {
		return nil, fmt.Errorf("store: %s: open write pool: %w", path, err)
	}
	// One connection, kept forever: journal mode and foreign_keys are
	// per-connection state that a recycled connection would have to re-apply,
	// and a desktop app has exactly one writer for its whole lifetime.
	write.SetMaxOpenConns(1)
	write.SetMaxIdleConns(1)
	write.SetConnMaxLifetime(0)
	write.SetConnMaxIdleTime(0)

	// Ping first: it materializes the file and runs the DSN pragmas, so the
	// read pool below opens against a database that is already in WAL mode.
	if err := write.PingContext(ctx); err != nil {
		write.Close()
		return nil, fmt.Errorf("store: %s: open write pool: %w", path, err)
	}

	db := &DB{path: path, log: opts.Logger, write: write}

	if err := db.verifyPragmas(ctx); err != nil {
		write.Close()
		return nil, err
	}

	read, err := sql.Open("sqlite", readDSN(path, busyMS))
	if err != nil {
		write.Close()
		return nil, fmt.Errorf("store: %s: open read pool: %w", path, err)
	}
	read.SetMaxOpenConns(opts.ReadPoolSize)
	read.SetMaxIdleConns(opts.ReadPoolSize)
	read.SetConnMaxLifetime(0)
	read.SetConnMaxIdleTime(0)
	if err := read.PingContext(ctx); err != nil {
		read.Close()
		write.Close()
		return nil, fmt.Errorf("store: %s: open read pool: %w", path, err)
	}
	db.read = read

	return db, nil
}

// Read returns the query-only pool.
//
// Its connections carry PRAGMA query_only=ON, so an INSERT, UPDATE, DELETE or
// DDL statement issued here fails at the driver (DESIGN.md §3.2a). The
// returned handle satisfies the local package's ReadDB interface, which is the
// form callers above see; the *sql.DB is exposed only so store's own consumers
// can build one.
func (db *DB) Read() *sql.DB { return db.read }

// Write runs fn inside a transaction on the single writer connection and
// commits it. Calls queue on a mutex rather than contending for the write
// lock, so concurrent commits never see SQLITE_BUSY.
//
// The transaction begins IMMEDIATE, so a read-then-write handler takes the
// write lock up front instead of discovering halfway through that another
// transaction beat it there.
//
// fn's error is returned unwrapped. It is the caller's error — a validation
// failure on its way to a 422, most often — and prefixing it with the database
// path would put a filesystem location in a user-facing response. Failures
// that genuinely belong to the store name the file.
//
// A panic inside fn rolls back and then continues unwinding: the rollback is
// deferred, so the panic reaches the caller with no transaction left open.
func (db *DB) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	db.wmu.Lock()
	defer db.wmu.Unlock()
	// Checked under the lock, not before it: Close holds the same lock while
	// it closes the pools, so a call that queued behind a shutdown gets
	// ErrClosed rather than the driver's "database is closed".
	if db.closed.Load() {
		return fmt.Errorf("store: %s: write: %w", db.path, ErrClosed)
	}
	return db.writeLocked(ctx, fn)
}

func (db *DB) writeLocked(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := db.write.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: %s: begin write transaction: %w", db.path, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: %s: commit: %w", db.path, err)
	}
	committed = true
	return nil
}

// Path returns the absolute location of the database file, which is what every
// error message about it names and what `allons inspect` reports.
func (db *DB) Path() string { return db.path }

// Close checkpoints the WAL and closes both pools. It is safe to call twice.
//
// Order is read pool, then checkpoint, then write pool: a TRUNCATE checkpoint
// waits for every reader, so checkpointing before the readers are gone is the
// one way to make shutdown hang. DESIGN.md §16.4 is explicit that a desktop
// app which hangs on quit is worse than one that skips a checkpoint, so a
// blocked checkpoint is logged and shutdown continues.
func (db *DB) Close(ctx context.Context) error {
	db.wmu.Lock()
	defer db.wmu.Unlock()
	if db.closed.Swap(true) {
		return nil
	}

	var errs []error
	if err := db.read.Close(); err != nil {
		errs = append(errs, fmt.Errorf("store: %s: close read pool: %w", db.path, err))
	}
	if err := db.checkpointLocked(ctx); err != nil {
		db.log.Warn("skipped wal checkpoint on close", "db", db.path, "err", err)
	}
	if err := db.write.Close(); err != nil {
		errs = append(errs, fmt.Errorf("store: %s: close write pool: %w", db.path, err))
	}
	return errors.Join(errs...)
}

// ── connection strings ──────────────────────────────────────────────────────

// The pragmas are the set DESIGN.md §6 names. busy_timeout is applied before
// every other pragma by the driver, which matters because journal_mode=WAL is
// itself a statement that can hit a lock.

func writeDSN(path string, busyMS int) string {
	return "file:" + escapeURIPath(path) +
		fmt.Sprintf("?_pragma=busy_timeout(%d)", busyMS) +
		"&_pragma=journal_mode(WAL)" +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_txlock=immediate"
}

func readDSN(path string, busyMS int) string {
	// query_only is set through the driver's dedicated key rather than
	// _pragma: the driver applies that key last, after every other pragma, so
	// nothing in the list can fail for want of write access.
	return "file:" + escapeURIPath(path) +
		fmt.Sprintf("?_pragma=busy_timeout(%d)", busyMS) +
		"&_pragma=foreign_keys(ON)" +
		"&_pragma=synchronous(NORMAL)" +
		"&_query_only=1"
}

// escapeURIPath percent-encodes the three characters that would otherwise be
// read as URI syntax by both the driver's DSN splitter and SQLite's own URI
// parser. A workspace directory named from user input can contain any of them.
func escapeURIPath(p string) string {
	if !strings.ContainsAny(p, "%?#") {
		return p
	}
	var b strings.Builder
	b.Grow(len(p) + 6)
	for i := 0; i < len(p); i++ {
		switch c := p[i]; c {
		case '%', '?', '#':
			fmt.Fprintf(&b, "%%%02X", c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// verifyPragmas reads back the settings that the DSN is supposed to have
// applied. A driver that quietly ignored a pragma would leave the database in
// rollback-journal mode with foreign keys off, and the first symptom would be
// a corrupt read model rather than an open error.
func (db *DB) verifyPragmas(ctx context.Context) error {
	var journal string
	if err := db.write.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&journal); err != nil {
		return fmt.Errorf("store: %s: read journal_mode: %w", db.path, err)
	}
	if !strings.EqualFold(journal, "wal") {
		return fmt.Errorf("store: %s: journal_mode is %q, want wal", db.path, journal)
	}
	var fk int
	if err := db.write.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil {
		return fmt.Errorf("store: %s: read foreign_keys: %w", db.path, err)
	}
	if fk != 1 {
		return fmt.Errorf("store: %s: foreign_keys is off", db.path)
	}
	return nil
}
