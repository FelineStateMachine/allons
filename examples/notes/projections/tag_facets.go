// Package projections holds this application's derived read models.
//
// Nothing here travels over the wire. A projection is a purely local
// migration: no protocol bump, no peer coordination, no compatibility matrix
// — which is why the read model can be shaped freely while the write model
// stays a conservative wire contract (DESIGN.md §7.5).
//
// One import rule, checked by the generator rather than left to `go build`'s
// cycle diagnostics: this package may import gen/<model>, but never gen
// itself. The registry imports this package in order to register it, so the
// reverse direction cycles (DESIGN.md §5.1).
package projections

import (
	"database/sql"

	"github.com/FelineStateMachine/allons/local"
)

// TagFacets counts how many live notes carry each tag.
//
// It is a StateProjection because its value is a function of current state
// rather than of the order operations arrived in: two devices adding the same
// tag concurrently produce one count either way. That property is what lets it
// rebuild from converged state alone, with no log replay (DESIGN.md §7.5).
//
// Computing it on every request would be a correlated aggregate over the
// element table; maintaining it costs one small UPDATE per changed note. That
// ratio is the whole test for whether something deserves to be a projection.
type TagFacets struct{}

func (TagFacets) Name() string { return "tag_facets" }

// Version is bumped to drop and rebuild. A bug in the arithmetic below ships
// as a version bump rather than as a data migration, which is the point of
// rebuild being first-class.
func (TagFacets) Version() int { return 1 }

func (TagFacets) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS tag_facets (
			workspace_id BLOB NOT NULL,
			tag          TEXT NOT NULL,
			notes        INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, tag)
		) STRICT;

		CREATE INDEX IF NOT EXISTS tag_facets_by_count
			ON tag_facets(workspace_id, notes DESC);
	`)
	return err
}

// Refresh recomputes the counts.
//
// A nil changed slice means recompute everything, which is the rebuild path —
// and here the incremental path is the same statement scoped to the touched
// tags. Sharing one statement between the two is deliberate: a projection
// whose incremental result and rebuilt result can disagree looks correct until
// somebody rebuilds, and then quietly is not.
func (TagFacets) Refresh(tx *sql.Tx, changed []local.EntityRef) error {
	if len(changed) == 0 {
		if _, err := tx.Exec(`DELETE FROM tag_facets`); err != nil {
			return err
		}
	}

	// Recomputed from the live element table rather than adjusted by a delta,
	// so a re-applied operation cannot drift the count. The reducer's merge is
	// idempotent; an increment here would not be.
	_, err := tx.Exec(`
		INSERT INTO tag_facets (workspace_id, tag, notes)
		SELECT t.workspace_id, t.element, COUNT(DISTINCT t.id)
		  FROM notes_tags t
		  JOIN notes n ON n.workspace_id = t.workspace_id AND n.id = t.id
		 WHERE t.removed = 0 AND n.deleted = 0
		 GROUP BY t.workspace_id, t.element
		ON CONFLICT (workspace_id, tag) DO UPDATE SET notes = excluded.notes`)
	if err != nil {
		return err
	}

	// A tag whose last note was deleted or untagged has no row left in the
	// select above, so it would keep its stale count forever without this.
	_, err = tx.Exec(`
		DELETE FROM tag_facets
		 WHERE NOT EXISTS (
			SELECT 1 FROM notes_tags t
			  JOIN notes n ON n.workspace_id = t.workspace_id AND n.id = t.id
			 WHERE t.workspace_id = tag_facets.workspace_id
			   AND t.element = tag_facets.tag
			   AND t.removed = 0 AND n.deleted = 0)`)
	return err
}
