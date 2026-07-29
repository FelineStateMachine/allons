package projections

import (
	"database/sql"

	"github.com/FelineStateMachine/allons/local"
)

// Activity is a feed of what happened, in the order this replica learned it.
//
// It is an OpProjection because converged state cannot express it. State says
// what a note's title *is*; only the operation log says that Bob changed it,
// when, and what it was before. Activity feeds, audit trails, per-author
// attribution, and "what changed while I was away" all live here (DESIGN.md
// §7.5).
//
// Two caveats belong in any UI built over this, because discovering them in
// production is expensive:
//
// A retroactively-arriving operation from a long-offline peer lands in the
// *middle* of the feed, not at the end. Its HLC is older than rows already
// shown, and that is correct — the work genuinely happened then. A feed that
// assumes append-only will render it in the wrong place or not at all.
//
// Rebuild reaches back only as far as the operation log does, which after
// compaction is the epoch floor. The truncation is surfaced rather than
// smoothed over: ask the workspace for its projection horizon and say "history
// before <date> has been archived" instead of presenting a partial feed as
// though it were complete.
//
// Because it is order-dependent by construction, it must never enter the
// fingerprint — which is exactly why the fingerprint covers the write model
// only (DESIGN.md §7.5, §13.3). A perfectly correct feed would otherwise fail
// every convergence assertion for doing its job.
type Activity struct{}

func (Activity) Name() string { return "activity" }

func (Activity) Version() int { return 1 }

func (Activity) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS activity (
			workspace_id BLOB NOT NULL,
			op_id        BLOB NOT NULL,
			hlc          INTEGER NOT NULL,
			replica_id   BLOB NOT NULL,
			kind         TEXT NOT NULL,
			entity       BLOB,
			PRIMARY KEY (workspace_id, op_id)
		) STRICT;

		-- Ordered by HLC rather than by arrival, so a late operation from an
		-- offline peer sorts into its real place rather than onto the end.
		CREATE INDEX IF NOT EXISTS activity_by_time
			ON activity(workspace_id, hlc DESC);
	`)
	return err
}

// Apply folds one operation into the feed.
//
// The primary key is the operation's content hash, so a duplicate delivery is
// a no-op without any bookkeeping of its own — the same property that makes
// duplicate delivery free at the log level (DESIGN.md §7.1).
func (Activity) Apply(tx *sql.Tx, h local.OpHeader, payload []byte) error {
	// The entity is read from the payload's first field, which every generated
	// payload carries as the identifier. A feed that could not name the row it
	// refers to would not be much of a feed, but this projection deliberately
	// does not decode further: interpreting the rest is the reducer's job, and
	// duplicating it here would mean two places to fix when a kind changes.
	var entity []byte
	if id, ok := payloadEntityID(payload); ok {
		entity = id
	}

	_, err := tx.Exec(
		`INSERT INTO activity (workspace_id, op_id, hlc, replica_id, kind, entity)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT (workspace_id, op_id) DO NOTHING`,
		h.WorkspaceID, h.OpID, int64(h.HLC), h.ReplicaID, h.Kind, entity)
	return err
}

// payloadEntityID reads field 1 of a generated payload, which is always the
// entity identifier as a length-delimited field.
//
// Hand-decoded rather than routed through the generated codec because this
// package must not import gen — the registry imports this package, so the
// reverse direction cycles (DESIGN.md §5.1). Sixteen bytes at a known offset
// is a fair price for keeping the import graph acyclic.
func payloadEntityID(payload []byte) ([]byte, bool) {
	// tag byte for field 1, wire type 2 (length-delimited)
	if len(payload) < 2 || payload[0] != 0x0a {
		return nil, false
	}
	n := int(payload[1])
	if n == 0 || len(payload) < 2+n {
		return nil, false
	}
	out := make([]byte, n)
	copy(out, payload[2:2+n])
	return out, true
}
