// Package projections is the fixture's read model: one state-derived
// projection and one op-derived one, which is the pair DESIGN.md §7.5
// distinguishes.
//
// It is here so that the generator's discovery-by-method-set and the registry it
// emits are compiled and run rather than asserted on as text, and so that the
// runtime's two rebuild paths have something realistic to rebuild.
package projections

import (
	"database/sql"

	"github.com/FelineStateMachine/allons/local"
)

// TagFacets counts the live notes carrying each tag.
//
// It is the shape a projection is for: an aggregate over a set's element table
// joined against the tombstone flag, which no single-model query builder can
// answer and which is too expensive to recompute per render.
type TagFacets struct{}

// Name identifies the projection in the registry and in rebuild bookkeeping.
func (TagFacets) Name() string { return "tag_facets" }

// Version is bumped to drop and rebuild.
func (TagFacets) Version() int { return 1 }

// Migrate creates the facet table.
func (TagFacets) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tag_facets (
		workspace_id BLOB    NOT NULL,
		tag          TEXT    NOT NULL,
		notes        INTEGER NOT NULL,
		PRIMARY KEY (workspace_id, tag)
	) STRICT`)
	return err
}

// Refresh recomputes the tags the changed notes could have moved, or all of
// them when changed is empty.
//
// The two paths have to agree, and the place they can disagree is a removal:
// a note that loses a tag has to decrement the tag it left, not merely
// increment the one it joined. Deriving the affected set from notes_tags
// — which keeps removed elements rather than deleting them, because that is
// what an observed-remove set is — is what makes the incremental path
// complete.
func (TagFacets) Refresh(tx *sql.Tx, changed []local.EntityRef) error {
	tags, err := affectedTags(tx, changed)
	if err != nil {
		return err
	}
	if tags == nil {
		if _, err := tx.Exec(`DELETE FROM tag_facets`); err != nil {
			return err
		}
		_, err := tx.Exec(`
			INSERT INTO tag_facets (workspace_id, tag, notes)
			SELECT t.workspace_id, t.element, COUNT(DISTINCT t.id)
			  FROM notes_tags t
			  JOIN notes n ON n.workspace_id = t.workspace_id AND n.id = t.id
			 WHERE t.removed = 0 AND n.deleted = 0
			 GROUP BY t.workspace_id, t.element`)
		return err
	}
	for _, tag := range tags {
		if _, err := tx.Exec(`DELETE FROM tag_facets WHERE tag = ?`, tag); err != nil {
			return err
		}
		if _, err := tx.Exec(`
			INSERT INTO tag_facets (workspace_id, tag, notes)
			SELECT t.workspace_id, t.element, COUNT(DISTINCT t.id)
			  FROM notes_tags t
			  JOIN notes n ON n.workspace_id = t.workspace_id AND n.id = t.id
			 WHERE t.element = ? AND t.removed = 0 AND n.deleted = 0
			 GROUP BY t.workspace_id, t.element`, tag); err != nil {
			return err
		}
	}
	return nil
}

// affectedTags returns every tag the changed notes have ever carried, or nil
// when the caller asked for a full recompute.
func affectedTags(tx *sql.Tx, changed []local.EntityRef) ([]string, error) {
	var ids []any
	for _, e := range changed {
		if e.Model == "notes" {
			ids = append(ids, e.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}

	placeholders := "?"
	for range ids[1:] {
		placeholders += ", ?"
	}
	rows, err := tx.Query(
		`SELECT DISTINCT element FROM notes_tags WHERE id IN (`+placeholders+`)`, ids...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	// An empty non-nil slice is the honest answer for a note with no tags: the
	// caller asked about specific notes, and nil would silently mean "all".
	out := []string{}
	for rows.Next() {
		var tag string
		if err := rows.Scan(&tag); err != nil {
			return nil, err
		}
		out = append(out, tag)
	}
	return out, rows.Err()
}
