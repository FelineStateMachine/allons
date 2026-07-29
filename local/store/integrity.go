package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Corruption checks, per DESIGN.md §16.3: quick_check at every startup because
// it is cheap, integrity_check weekly or on demand because it is not. Both
// report every problem they find rather than the first, because "which pages"
// is what decides between rebuilding the read model from the op log and
// resyncing the log itself.

// maxReportedProblems bounds the error message. A database corrupt enough to
// produce more than this is going to be rebuilt from the log regardless of
// what the other lines say.
const maxReportedProblems = 20

// QuickCheck runs PRAGMA quick_check. It skips the cross-page index checks
// that make integrity_check slow, which is what makes it affordable on every
// startup.
func (db *DB) QuickCheck(ctx context.Context) error {
	if db.closed.Load() {
		return fmt.Errorf("store: %s: quick_check: %w", db.path, ErrClosed)
	}
	problems, err := checkPragma(ctx, db.read, `PRAGMA quick_check`)
	if err != nil {
		return fmt.Errorf("store: %s: quick_check: %w", db.path, err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("store: %s: quick_check found %d problem(s): %s",
			db.path, len(problems), strings.Join(problems, "; "))
	}
	return nil
}

// IntegrityCheck runs the full PRAGMA integrity_check followed by
// PRAGMA foreign_key_check.
//
// The second is not redundant: integrity_check validates the B-tree and index
// structure, and says nothing about whether a row still points at a parent
// that exists. A dangling reference from ops to a compacted epoch is exactly
// the kind of damage a partial recovery leaves behind.
func (db *DB) IntegrityCheck(ctx context.Context) error {
	if db.closed.Load() {
		return fmt.Errorf("store: %s: integrity_check: %w", db.path, ErrClosed)
	}

	problems, err := checkPragma(ctx, db.read, `PRAGMA integrity_check`)
	if err != nil {
		return fmt.Errorf("store: %s: integrity_check: %w", db.path, err)
	}
	if len(problems) > 0 {
		return fmt.Errorf("store: %s: integrity_check found %d problem(s): %s",
			db.path, len(problems), strings.Join(problems, "; "))
	}

	violations, err := foreignKeyViolations(ctx, db.read)
	if err != nil {
		return fmt.Errorf("store: %s: foreign_key_check: %w", db.path, err)
	}
	if len(violations) > 0 {
		return fmt.Errorf("store: %s: foreign_key_check found %d violation(s): %s",
			db.path, len(violations), strings.Join(violations, "; "))
	}
	return nil
}

// checkPragma runs an integrity pragma and returns the rows that are not the
// single literal "ok" SQLite emits for a clean database.
func checkPragma(ctx context.Context, h *sql.DB, pragma string) ([]string, error) {
	rows, err := h.QueryContext(ctx, pragma)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var problems []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		if strings.EqualFold(strings.TrimSpace(line), "ok") {
			continue
		}
		if len(problems) < maxReportedProblems {
			problems = append(problems, line)
		}
	}
	return problems, rows.Err()
}

// foreignKeyViolations reports each row PRAGMA foreign_key_check returns:
// child table, child rowid, parent table, and the index of the constraint.
func foreignKeyViolations(ctx context.Context, h *sql.DB) ([]string, error) {
	rows, err := h.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var child, parent string
		var rowID sql.NullInt64
		var fkID int64
		if err := rows.Scan(&child, &rowID, &parent, &fkID); err != nil {
			return nil, err
		}
		if len(out) < maxReportedProblems {
			out = append(out, fmt.Sprintf("%s rowid %d -> %s (constraint %d)", child, rowID.Int64, parent, fkID))
		}
	}
	return out, rows.Err()
}

// Checkpoint runs PRAGMA wal_checkpoint(TRUNCATE), moving every committed page
// into the main database file and resetting the WAL to zero length.
//
// TRUNCATE rather than PASSIVE: the point of checkpointing on demand is to
// leave a file that can be copied, exported, or opened by an older binary
// without a stale WAL beside it. It waits for readers, so it reports rather
// than swallows the case where one was still running.
func (db *DB) Checkpoint(ctx context.Context) error {
	db.wmu.Lock()
	defer db.wmu.Unlock()
	if db.closed.Load() {
		return fmt.Errorf("store: %s: checkpoint: %w", db.path, ErrClosed)
	}
	return db.checkpointLocked(ctx)
}

func (db *DB) checkpointLocked(ctx context.Context) error {
	var busy, walPages, movedPages sql.NullInt64
	err := db.write.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &walPages, &movedPages)
	if err != nil {
		return fmt.Errorf("store: %s: wal_checkpoint(TRUNCATE): %w", db.path, err)
	}
	if busy.Int64 != 0 {
		return fmt.Errorf("store: %s: wal_checkpoint(TRUNCATE) blocked by an active reader", db.path)
	}
	return nil
}
