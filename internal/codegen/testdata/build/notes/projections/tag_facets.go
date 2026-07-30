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
	"sort"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// TagFacets counts the live notes carrying each tag.
//
// It is the shape a projection is for: an aggregate over a set's element table
// joined against the tombstone flag, which no single-model query builder can
// answer and which is too expensive to recompute per render.
//
// Two tables, and the second is the design. `tag_facets` holds the count a query
// reads; `tag_facets_members` holds one row per (note, tag) that currently
// counts, and the count moves by the difference between what a note's membership
// was and what it is. Recounting each affected tag instead — which is what this
// projection used to do — is O(notes carrying that tag), and that is a linearly
// growing row set however precise the changed set is (docs/gate-a.md §7.2).
type TagFacets struct{}

// Name identifies the projection in the registry and in rebuild bookkeeping.
func (TagFacets) Name() string { return "tag_facets" }

// Version is bumped to drop and rebuild.
//
// 2 is the membership table arriving. A database built by version 1 holds counts
// and no memberships, so adjusting against an empty membership set would count
// every tag twice the first time its note changed — a shape change is exactly
// what a version bump is for.
func (TagFacets) Version() int { return 2 }

// Migrate creates the two tables this projection owns and one index on a table it
// does not.
//
// The index on notes_tags is here because an index is local — no part of the wire
// contract (DESIGN.md §7.5) — and it exists for this projection, so it comes and
// goes with it. The generated notes_tags(workspace_id, id, element) cannot serve:
// a refresh is handed a *sql.Tx and entity refs, neither of which carries a
// workspace identifier, so its leading column cannot be bound and SQLite scans.
// tag_facets_members leads with `id` for the same reason — that is the one column
// a refresh has a value for — and carries workspace_id so that the identifier the
// framework did not supply arrives from the rows themselves. WITHOUT ROWID because
// the table is nothing but its key: with a rowid it would be two b-trees and every
// membership change would write both.
func (TagFacets) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS tag_facets (
			workspace_id BLOB    NOT NULL,
			tag          TEXT    NOT NULL,
			notes        INTEGER NOT NULL,
			PRIMARY KEY (workspace_id, tag)
		) STRICT;

		CREATE TABLE IF NOT EXISTS tag_facets_members (
			id           BLOB NOT NULL,
			tag          TEXT NOT NULL,
			workspace_id BLOB NOT NULL,
			PRIMARY KEY (id, tag, workspace_id)
		) STRICT, WITHOUT ROWID;

		CREATE INDEX IF NOT EXISTS tag_facets_live_by_note
			ON notes_tags(id, element, workspace_id) WHERE removed = 0;
	`)
	return err
}

// qualifyingMembership is what "this note counts towards this tag" means, as one
// statement shared verbatim by both paths — because two hand-maintained copies of
// a predicate is how an incremental result and a rebuilt result come to disagree.
//
// Every clause answers something the CRDT produces. `t.removed = 0` stops a tag a
// note left from counting while its row survives, which is what an observed-remove
// set is (DESIGN.md §7.3). `n.deleted = 0` stops a tombstoned note counting
// without any tag being touched, and because this is recomputed rather than
// accumulated, an undelete restores that note's memberships through the same
// statement that dropped them. DISTINCT is over the *element*, not the add-tag:
// two operations adding the same tag write one `element` and two `tag`s, and a
// membership keyed on the add-tag would count that note twice.
const qualifyingMembership = `
	SELECT DISTINCT t.workspace_id, t.id, t.element
	  FROM notes_tags t
	  JOIN notes n ON n.workspace_id = t.workspace_id AND n.id = t.id
	 WHERE t.removed = 0 AND n.deleted = 0`

// Refresh brings the counts into step with the notes this transaction changed, or
// rebuilds everything when the caller does not say what changed.
//
// Which path runs is decided here, from len(changed), and not inferred from what
// changedNotes returned. Those are two different questions: "nobody told me what
// moved" is a full recompute, and "nothing this projection reads moved" is no work
// at all. A batch of widget updates is the second, and answering it with the first
// would rebuild this projection on every such transaction — the same
// O(table)-per-transaction cost the scoping exists to remove.
func (TagFacets) Refresh(tx *sql.Tx, changed []local.EntityRef) error {
	if len(changed) == 0 {
		return rebuildFacets(tx)
	}
	ids := changedNotes(changed)
	if len(ids) == 0 {
		return nil
	}
	return adjustFacets(tx, ids)
}

// rebuildFacets recomputes both tables from converged state.
//
// The memberships come from the shared predicate and the counts then come from the
// memberships — not from state a second time. That is what makes "the incremental
// result and the rebuilt result are identical" a property of one definition rather
// than of two that happen to agree today.
func rebuildFacets(tx *sql.Tx) error {
	for _, stmt := range []string{
		`DELETE FROM tag_facets`,
		`DELETE FROM tag_facets_members`,
		`INSERT INTO tag_facets_members (workspace_id, id, tag)` + qualifyingMembership,
		`INSERT INTO tag_facets (workspace_id, tag, notes)
		 SELECT workspace_id, tag, COUNT(*)
		   FROM tag_facets_members
		  GROUP BY workspace_id, tag`,
	} {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	return nil
}

// adjustFacets moves each count by the difference between what the changed notes'
// memberships were and what they are.
//
// Why a delta is allowed here when the version this replaces refused one, saying
// an increment would not be idempotent. That objection is real and it is about a
// different delta: `notes = notes + 1` driven by an *operation* is not idempotent,
// because the same add-tag relayed by two peers, or drained out of quarantine
// after being applied, would increment twice with nothing to detect the drift.
//
// A delta driven by a *membership change* is idempotent, because membership is
// derived from current state rather than accumulated from history. The live set is
// recomputed; the recorded set is what this projection wrote last time; only the
// difference moves a count. Re-running the same refresh computes the same live
// set, finds no difference, and applies no delta. Nothing here counts events — it
// counts rows, and it counts them again every time it is asked.
//
// Two queries for the whole changed set rather than two per note: a 64-operation
// batch reports about 18 notes, and at that size the round trips cost more than
// the seeks they carry.
func adjustFacets(tx *sql.Tx, ids []any) error {
	holes := placeholders(len(ids))
	live, err := readMembership(tx, qualifyingMembership+` AND t.id IN (`+holes+`)`, ids)
	if err != nil {
		return err
	}
	recorded, err := readMembership(tx,
		`SELECT workspace_id, id, tag FROM tag_facets_members WHERE id IN (`+holes+`)`, ids)
	if err != nil {
		return err
	}

	for _, m := range missing(live, recorded) {
		if _, err := tx.Exec(
			`INSERT INTO tag_facets_members (workspace_id, id, tag) VALUES (?, ?, ?)`,
			[]byte(m.workspace), []byte(m.note), m.tag); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`INSERT INTO tag_facets (workspace_id, tag, notes) VALUES (?, ?, 1)
			 ON CONFLICT (workspace_id, tag) DO UPDATE SET notes = notes + 1`,
			[]byte(m.workspace), m.tag); err != nil {
			return err
		}
	}
	for _, m := range missing(recorded, live) {
		if _, err := tx.Exec(
			`DELETE FROM tag_facets_members WHERE workspace_id = ? AND id = ? AND tag = ?`,
			[]byte(m.workspace), []byte(m.note), m.tag); err != nil {
			return err
		}
		if _, err := tx.Exec(
			`UPDATE tag_facets SET notes = notes - 1 WHERE workspace_id = ? AND tag = ?`,
			[]byte(m.workspace), m.tag); err != nil {
			return err
		}
		// A count reaching zero loses its row: a tag whose last note was untagged
		// or deleted has to disappear rather than sit at zero, because a rebuild
		// derives the table from memberships and produces no row for it at all.
		if _, err := tx.Exec(
			`DELETE FROM tag_facets WHERE workspace_id = ? AND tag = ? AND notes <= 0`,
			[]byte(m.workspace), m.tag); err != nil {
			return err
		}
	}
	return nil
}

// facetMember is one membership: a note that currently counts towards a tag.
//
// The workspace is a field rather than a parameter because Refresh is not given
// one (docs/deferred.md, "A projection refresh cannot use any generated index").
// It is read back out of the rows being adjusted, which is what lets the
// statements above bind full primary keys.
type facetMember struct {
	workspace string // raw workspace_id bytes
	note      string // raw note id bytes
	tag       string
}

func readMembership(tx *sql.Tx, query string, args []any) (map[facetMember]bool, error) {
	rows, err := tx.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[facetMember]bool{}
	for rows.Next() {
		var workspace, note []byte
		var tag string
		if err := rows.Scan(&workspace, &note, &tag); err != nil {
			return nil, err
		}
		out[facetMember{workspace: string(workspace), note: string(note), tag: tag}] = true
	}
	return out, rows.Err()
}

// missing returns the members of a that b does not hold, in a fixed order.
//
// Sorted even though the deltas commute, because a projection that is a function
// of Go's map iteration order is one whose failures do not reproduce.
func missing(a, b map[facetMember]bool) []facetMember {
	var out []facetMember
	for m := range a {
		if !b[m] {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].workspace != out[j].workspace {
			return out[i].workspace < out[j].workspace
		}
		if out[i].note != out[j].note {
			return out[i].note < out[j].note
		}
		return out[i].tag < out[j].tag
	})
	return out
}

// changedNotes is the notes among the changed refs, as query arguments.
//
// An EntityRef also carries the field names that changed, and it is tempting to
// skip a note whose Fields name neither Tags nor Deleted. This deliberately does
// not: recomputing one note's membership costs a seek that finds no difference,
// while a field name such a filter failed to anticipate costs a permanently wrong
// count that nothing detects until somebody rebuilds.
func changedNotes(changed []local.EntityRef) []any {
	var ids []any
	for _, e := range changed {
		if e.Model == "notes" {
			ids = append(ids, e.ID)
		}
	}
	return ids
}

func placeholders(n int) string {
	if n == 0 {
		return ""
	}
	return strings.Repeat("?, ", n-1) + "?"
}
