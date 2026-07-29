package local

import (
	"context"

	"github.com/FelineStateMachine/allons/local/diag"
)

// Workspace owns one SQLite database, one operation log, one replica key, and
// (from v0.1.0) one sync engine. Every read and every write is a local
// transaction against it — replication is a background process that can be
// paused, partitioned, or removed entirely without changing what the user sees.
type Workspace struct{ impl *workspaceImpl }

// ID returns the workspace identifier.
func (w *Workspace) ID() WorkspaceID { return w.impl.id }

// Name returns the workspace's display name.
func (w *Workspace) Name() string { return w.impl.name }

// Read returns a query-only handle. There is no Exec, and the connections
// behind it are opened with PRAGMA query_only=ON (DESIGN.md §3.2a).
func (w *Workspace) Read() ReadDB { return w.impl.store.Read() }

// Status is this workspace's slice of the diagnostic model.
func (w *Workspace) Status() diag.WorkspaceStatus { return w.impl.status() }

// Close flushes and closes this workspace's database. The App closes every
// open workspace during its own shutdown, so applications rarely call this.
func (w *Workspace) Close(ctx context.Context) error { return w.impl.close(ctx) }

// Commit runs fn inside one SQLite transaction. Operations emitted by fn are
// signed, appended to the log, and reduced into materialized state before the
// transaction commits, so a Commit that returns has already fsynced.
//
// This is the transaction contract (DESIGN.md §3.2). Multi-model commands are
// the normal case rather than an escape hatch: every generated repository has
// an In(tx) constructor that joins the caller's transaction, and Of(ws) is
// sugar for opening one — which keeps a single code path.
//
// Returning an error from fn rolls the transaction back and emits nothing.
func (w *Workspace) Commit(ctx context.Context, fn func(tx *Tx) error) error {
	return w.impl.commit(ctx, fn)
}
