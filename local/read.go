package local

import (
	"context"
	"database/sql"
)

// ReadDB exposes queries and nothing else.
//
// A write that bypasses the operation log changes local state without
// producing an operation: the replica diverges silently, no error is raised,
// and nothing detects it short of a fingerprint mismatch in testing. It is the
// most damaging single line an author can write, so it is blocked three ways
// (DESIGN.md §3.2a):
//
//  1. this interface has no Exec, so ws.Read().ExecContext(...) does not compile;
//  2. the read pool opens connections with PRAGMA query_only=ON, so a write
//     reaching them through any path fails at the driver;
//  3. the generator rejects non-SELECT sqlc queries at build time.
//
// Unrestricted handles stay internal to local/store. Nothing in the public API
// hands out a write-capable *sql.DB.
type ReadDB interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ReadTx is a query-only handle scoped to an open transaction, so a validation
// read inside Commit observes that transaction's uncommitted writes.
type ReadTx interface{ ReadDB }

// compile-time proof that the standard handles satisfy the read interfaces,
// which is what lets store hand them out directly rather than wrapping.
var (
	_ ReadDB = (*sql.DB)(nil)
	_ ReadTx = (*sql.Tx)(nil)
)
