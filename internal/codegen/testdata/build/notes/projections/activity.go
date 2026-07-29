package projections

import (
	"database/sql"

	"github.com/FelineStateMachine/allons/local"
)

// ActivityFeed records every operation this replica applied, in the order the
// log holds them.
//
// It is the escape hatch of DESIGN.md §7.5: converged state cannot say who
// changed what, or when, or what happened while a device was away, because that
// is a function of the path rather than of the destination. Two caveats belong
// in the documentation of anything rendered from it:
//
// An operation from a long-offline peer lands in the middle of the feed rather
// than at the end, so a UI over it has to tolerate insertion-in-the-past.
//
// A rebuild reaches back only to the epoch floor. Below it the operations are
// gone, and Workspace.ProjectionHorizon is what a feed reads to say "history
// before X has been archived" instead of presenting a truncated list as the
// whole story.
type ActivityFeed struct{}

// Name identifies the projection in the registry and in rebuild bookkeeping.
func (ActivityFeed) Name() string { return "activity" }

// Version is bumped to drop and replay.
func (ActivityFeed) Version() int { return 1 }

// Migrate creates the feed table, keyed by the log's own total order so that a
// replay writes the same rows the incremental path did.
func (ActivityFeed) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS activity (
		workspace_id BLOB    NOT NULL,
		hlc          INTEGER NOT NULL,
		replica_id   BLOB    NOT NULL,
		seq          INTEGER NOT NULL,
		op_id        BLOB    NOT NULL,
		kind         TEXT    NOT NULL,
		model        TEXT    NOT NULL,
		PRIMARY KEY (workspace_id, hlc, replica_id, seq)
	) STRICT`)
	return err
}

// Apply folds one operation into the feed.
//
// The row carries no running counter, deliberately. A position assigned at
// insert time would depend on arrival order, so the incremental result and the
// replayed result would differ for any replica that ever received an operation
// out of order — which is every replica.
func (ActivityFeed) Apply(tx *sql.Tx, h local.OpHeader, payload []byte) error {
	_, err := tx.Exec(`
		INSERT OR REPLACE INTO activity
		  (workspace_id, hlc, replica_id, seq, op_id, kind, model)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		h.WorkspaceID, int64(h.HLC), h.ReplicaID, int64(h.Seq), h.OpID, h.Kind, h.Model())
	return err
}
