package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

//go:embed migrations/0001_framework.sql migrations/0002_identity.sql
var frameworkFS embed.FS

// Migration is one numbered forward DDL step.
//
// Migrations are additive-only (DESIGN.md §5, §6.3): adding a table, a column,
// or an index. A rename or a drop would make an older binary reading a newer
// database an undefined failure instead of the non-event that quarantine
// (§10.2) turns it into, so the invariant is worth more than the convenience.
//
// SQL may contain several statements. It runs in one transaction, so a
// migration either lands whole or not at all.
type Migration struct {
	Number int
	Name   string
	SQL    string
}

// Version keys recorded in schema_meta (DESIGN.md §6.3). The two axes advance
// independently: framework migrations ship with the framework, application
// migrations with the application, and a shared counter would make every
// framework upgrade renumber the application's history.
const (
	// FrameworkVersionKey tracks the framework's own storage layout. This is
	// the db_migration_version of DESIGN.md §6.3; it never travels over the
	// wire.
	FrameworkVersionKey = "db_migration_version"

	// AppVersionKey tracks the application's local storage layout. It is not
	// app_schema_version — that is the semantic version of operations, which
	// HELLO negotiates (§8) and which only the application can set.
	AppVersionKey = "app_migration_version"
)

// Migration axes, as recorded in _allons_migrations.
const (
	axisFramework = "framework"
	axisApp       = "app"
)

// frameworkMigrations is the framework's own numbered history. Numbers here
// are in their own axis, so an application's migration 1 does not collide with
// this one.
var frameworkMigrations = []Migration{
	{Number: 1, Name: "framework", SQL: mustReadEmbedded("migrations/0001_framework.sql")},
	{Number: 2, Name: "identity", SQL: mustReadEmbedded("migrations/0002_identity.sql")},
}

func mustReadEmbedded(name string) string {
	b, err := frameworkFS.ReadFile(name)
	if err != nil {
		panic("store: embedded migration missing: " + err.Error())
	}
	return string(b)
}

// bookkeepingDDL records what has been applied and, per migration, the SHA-256
// of the SQL that was applied.
//
// The hash is what enforces the additive-only invariant. Editing a shipped
// migration in place produces a database whose schema does not match its
// recorded history on every machine that already ran the old text — a
// divergence no later migration can repair, and one that is otherwise
// completely silent.
const bookkeepingDDL = `
CREATE TABLE IF NOT EXISTS _allons_migrations (
  axis       TEXT NOT NULL,
  number     INTEGER NOT NULL,
  name       TEXT NOT NULL,
  sha256     TEXT NOT NULL,
  applied_at INTEGER NOT NULL,
  PRIMARY KEY (axis, number)
) STRICT;`

type appliedMigration struct {
	name   string
	sha256 string
}

// Migrate applies the framework migrations, then app, each inside its own
// transaction, and records the resulting version in schema_meta. It is
// idempotent: a second call with the same input applies nothing.
//
// The returned numbers are the migrations applied by this call, framework axis
// first. The two axes are numbered independently, so the same number can
// appear twice. An empty slice means the database was already current.
//
// Migrate refuses to start — applying nothing — if a migration that was
// already applied has different content now (see bookkeepingDDL), or if app is
// not strictly increasing from 1. If a migration fails while running, the
// numbers that landed before it are returned alongside the error, because the
// database really is at that version.
func (db *DB) Migrate(ctx context.Context, app []Migration) ([]int, error) {
	if err := validate(db.path, axisApp, app); err != nil {
		return nil, err
	}

	db.wmu.Lock()
	defer db.wmu.Unlock()
	if db.closed.Load() {
		return nil, fmt.Errorf("store: %s: migrate: %w", db.path, ErrClosed)
	}

	if err := db.writeLocked(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, bookkeepingDDL)
		return err
	}); err != nil {
		return nil, fmt.Errorf("store: %s: create migration bookkeeping table: %w", db.path, err)
	}

	var applied []int
	for _, axis := range []struct {
		name       string
		versionKey string
		list       []Migration
	}{
		{axisFramework, FrameworkVersionKey, frameworkMigrations},
		{axisApp, AppVersionKey, app},
	} {
		n, err := db.migrateAxis(ctx, axis.name, axis.versionKey, axis.list)
		if err != nil {
			return applied, err
		}
		applied = append(applied, n...)
	}
	return applied, nil
}

func (db *DB) migrateAxis(ctx context.Context, axis, versionKey string, list []Migration) ([]int, error) {
	if len(list) == 0 {
		return nil, nil
	}

	prior, err := db.appliedIn(ctx, axis)
	if err != nil {
		return nil, err
	}

	// Every hash is checked before the first statement runs, so a tampered
	// migration halfway down the list stops the run instead of leaving the
	// database at an intermediate version.
	present := make(map[int]struct{}, len(list))
	for _, m := range list {
		present[m.Number] = struct{}{}
		was, ok := prior[m.Number]
		if !ok {
			continue
		}
		if got := sum(m.SQL); got != was.sha256 {
			return nil, fmt.Errorf(
				"store: %s: %s migration %d (%s) has changed since it was applied: recorded sha256 %s, now %s; "+
					"migrations are additive-only (DESIGN.md §6.3) — add a new migration instead of editing this one",
				db.path, axis, m.Number, m.Name, was.sha256[:12], got[:12])
		}
	}
	for number, was := range prior {
		if _, ok := present[number]; !ok {
			db.log.Warn("applied migration is no longer in the migration set",
				"db", db.path, "axis", axis, "number", number, "name", was.name)
		}
	}

	var applied []int
	for _, m := range list {
		if _, ok := prior[m.Number]; ok {
			continue
		}
		if err := db.applyOne(ctx, axis, versionKey, m); err != nil {
			return applied, err
		}
		applied = append(applied, m.Number)
		db.log.Info("applied migration", "db", db.path, "axis", axis, "number", m.Number, "name", m.Name)
	}
	return applied, nil
}

// applyOne runs one migration, its bookkeeping row, and the schema_meta bump
// in a single transaction, so a crash mid-migration leaves the database at the
// previous version rather than at a version it only half is.
func (db *DB) applyOne(ctx context.Context, axis, versionKey string, m Migration) error {
	err := db.writeLocked(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, m.SQL); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO _allons_migrations (axis, number, name, sha256, applied_at) VALUES (?, ?, ?, ?, ?)`,
			axis, m.Number, m.Name, sum(m.SQL), time.Now().UnixMilli(),
		); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO schema_meta (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			versionKey, fmt.Sprint(m.Number))
		return err
	})
	if err != nil {
		return fmt.Errorf("store: %s: apply %s migration %d (%s): %w", db.path, axis, m.Number, m.Name, err)
	}
	return nil
}

func (db *DB) appliedIn(ctx context.Context, axis string) (map[int]appliedMigration, error) {
	rows, err := db.write.QueryContext(ctx,
		`SELECT number, name, sha256 FROM _allons_migrations WHERE axis = ?`, axis)
	if err != nil {
		return nil, fmt.Errorf("store: %s: read applied %s migrations: %w", db.path, axis, err)
	}
	defer rows.Close()

	out := make(map[int]appliedMigration)
	for rows.Next() {
		var n int
		var rec appliedMigration
		if err := rows.Scan(&n, &rec.name, &rec.sha256); err != nil {
			return nil, fmt.Errorf("store: %s: read applied %s migrations: %w", db.path, axis, err)
		}
		out[n] = rec
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: %s: read applied %s migrations: %w", db.path, axis, err)
	}
	return out, nil
}

// validate rejects the shapes that would make the applied set ambiguous:
// duplicate numbers (two different migrations claiming one slot) and
// out-of-order numbers (a migration that would be skipped on a database
// already past it).
func validate(path, axis string, list []Migration) error {
	last := 0
	for _, m := range list {
		if m.Number < 1 {
			return fmt.Errorf("store: %s: %s migration %q has number %d, want >= 1", path, axis, m.Name, m.Number)
		}
		if m.Number == last {
			return fmt.Errorf("store: %s: duplicate %s migration number %d", path, axis, m.Number)
		}
		if m.Number < last {
			return fmt.Errorf("store: %s: %s migration %d (%s) is out of order, follows %d",
				path, axis, m.Number, m.Name, last)
		}
		last = m.Number
	}
	return nil
}

func sum(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// ── schema_meta ─────────────────────────────────────────────────────────────

// Meta reads one schema_meta value. The bool is false when the key is absent,
// which is a normal state for a version that has never been set — not an
// error.
func (db *DB) Meta(ctx context.Context, key string) (string, bool, error) {
	var value string
	err := db.read.QueryRowContext(ctx, `SELECT value FROM schema_meta WHERE key = ?`, key).Scan(&value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("store: %s: read schema_meta[%s]: %w", db.path, key, err)
	}
	return value, true, nil
}

// SetMeta writes one schema_meta value, replacing any previous one.
func (db *DB) SetMeta(ctx context.Context, key, value string) error {
	err := db.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`INSERT INTO schema_meta (key, value) VALUES (?, ?)
			 ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
		return err
	})
	if err != nil {
		return fmt.Errorf("store: %s: write schema_meta[%s]: %w", db.path, key, err)
	}
	return nil
}
