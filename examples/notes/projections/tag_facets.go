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
	"sort"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// TagFacets counts how many live notes carry each tag.
//
// It is a StateProjection because its value is a function of current state
// rather than of the order operations arrived in: two devices adding the same
// tag concurrently produce one count either way. That property is what lets it
// rebuild from converged state alone, with no log replay (DESIGN.md §7.5).
//
// Computing it on every request would be a correlated aggregate over every
// tagged note; maintaining it costs one small lookup per note the transaction
// changed, and nothing at all for a transaction that changed no note. That ratio
// is the whole test for whether something deserves to be a projection — and
// getting it wrong is not a slow projection but a slow *replica*, because a
// refresh runs inside the transaction that reduced the operation. A refresh whose
// cost is O(table) makes catch-up quadratic in the size of the backlog
// (docs/gate-a.md §4.4).
//
// Achieving that ratio takes two tables rather than one, and the second is the
// whole design. `tag_facets` holds the count a query reads. `tag_facets_members`
// holds one row per (note, tag) that currently counts, and the count moves by the
// difference between what a note's membership *was* and what it *is*. The obvious
// alternative — recount each affected tag from live state — is what this
// projection used to do, and it is O(notes carrying that tag): a tag like `inbox`
// carries most of the table, so an "incremental" refresh still visited a linearly
// growing row set however precise the changed set was (docs/gate-a.md §7.2).
type TagFacets struct{}

func (TagFacets) Name() string { return "tag_facets" }

// Version is bumped to drop and rebuild. A bug in the arithmetic below ships
// as a version bump rather than as a data migration, which is the point of
// rebuild being first-class.
//
// 2 is the membership table arriving. A database built by version 1 holds counts
// and no memberships, so adjusting a count against an empty membership set would
// count every tag a second time the first time its note changed. A projection
// whose *shape* changes is exactly what a version bump is for; shipping this at
// version 1 would be a silent doubling instead of a rebuild.
func (TagFacets) Version() int { return 2 }

// Migrate creates the two tables this projection owns, the index a query reads
// the counts by, and one index on a table it does not own.
//
// That last one is on notes_tags, which the domain schema owns, and it is here on
// purpose. An index is local — no part of the wire contract, no cost in protocol
// compatibility (DESIGN.md §7.5) — and it exists for this projection, so it
// should come and go with it. Migrate runs on every open for exactly this reason:
// a projection can add an index without a version bump.
//
// Why the generated one does not serve. The schema emits
// notes_tags(workspace_id, id, element) WHERE removed = 0, whose leading column a
// refresh cannot bind: a StateProjection is handed a plain *sql.Tx and a list of
// entity refs, and no workspace identifier appears in either. SQLite then
// degrades to a scan of the element table, which is O(table) per transaction
// whatever the changed set says. Verified with EXPLAIN QUERY PLAN rather than
// assumed — SCAN before this index existed, SEARCH after.
//
// tag_facets_members is keyed with `id` first for the same reason: it is the one
// column a refresh has a value for. Everything else it needs it reads back out of
// the rows themselves, which is why workspace_id is in the table at all — the
// identifier the framework did not supply arrives from the data, and every
// statement below therefore seeks by a primary key rather than scanning.
//
// WITHOUT ROWID because the table is nothing but its key: with a rowid it would
// be two b-trees, one keyed by a rowid nothing queries and one by the primary key
// everything queries, and every membership change would write both. Measured at a
// 160,000-operation backlog it is 7.6 MiB smaller on disk and no faster than a
// rowid table by more than the run-to-run noise, so the honest claim is the
// storage one.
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
// statement shared verbatim by both paths.
//
// One string, shared, because a projection whose incremental result and rebuilt
// result can disagree looks correct until somebody rebuilds and then quietly is
// not — and two hand-maintained copies of a predicate is how they come to
// disagree. The incremental path appends one predicate to it and nothing else, so
// the two agree by construction rather than by inspection.
//
// Every clause is load-bearing against something the CRDT actually produces.
// `t.removed = 0` is what stops a tag a note *left* from counting while its row
// survives — an observed-remove set keeps that row rather than deleting it
// (DESIGN.md §7.3), so it is still here and it must not count. `n.deleted = 0` is
// what stops a tombstoned note counting without any tag having been touched, and
// because this is recomputed rather than accumulated, an undelete restores every
// one of that note's memberships through the same statement that dropped them.
// DISTINCT is over the *element*, not the add-tag: two operations adding the same
// tag concurrently write two notes_tags rows with one `element` and two `tag`s,
// which is how an OR-Set records two independent adds, and a membership keyed on
// the add-tag would count that note twice for one tag.
const qualifyingMembership = `
	SELECT DISTINCT t.workspace_id, t.id, t.element
	  FROM notes_tags t
	  JOIN notes n ON n.workspace_id = t.workspace_id AND n.id = t.id
	 WHERE t.removed = 0 AND n.deleted = 0`

// Refresh brings the counts into step with the notes this transaction changed, or
// rebuilds the whole projection when the caller does not say what changed.
//
// An empty changed slice is the rebuild path: nothing told us what moved, so
// everything is recomputed. Anything else is scoped, and the scoping is the point
// — a refresh runs inside the transaction that reduced the operation, so one that
// recomputed everything would make applying a backlog quadratic in the size of
// that backlog rather than linear (DESIGN.md §7.5, docs/gate-a.md §4.4).
//
// A changed set that names no note is *no work*, and that is a third case rather
// than a variant of the first. "Nobody told me what moved" is a full recompute;
// "nothing this projection reads moved" is nothing. Collapsing them would make
// every transaction that touched some other model rebuild this projection in
// full — the same defect as never scoping at all, and harder to see because the
// projection looks scoped.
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
// The membership table comes from the shared predicate and the counts then come
// from the membership table — not from state a second time. That is what makes
// "the incremental result and the rebuilt result are identical" a property of one
// definition rather than of two that happen to agree today. The count a rebuild
// writes is `COUNT(*)` over rows this projection owns, and the count a refresh
// adjusts is the same number moved by the change in those rows.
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
// Why this is allowed to adjust a count by a delta when the version it replaces
// refused to, in a comment that said an increment here would not be idempotent.
// That objection is real and it is about a different delta. `notes = notes + 1`
// driven by an *operation* is not idempotent: the same add-tag relayed by two
// peers, or drained out of quarantine after being applied, would increment twice
// and nothing would ever detect the drift.
//
// A delta driven by a *membership change* is idempotent, because membership is
// derived from current state rather than accumulated from history. The live set
// below is recomputed from notes_tags joined to notes; the recorded set is what
// this projection wrote last time; only the difference moves a count. Re-running
// the same refresh computes the same live set, finds no difference, and applies no
// delta. Applying the same operation twice reaches the same state and therefore
// the same set. Nothing here counts events; it counts rows, and it counts them
// again every time it is asked.
//
// Two queries for the whole changed set rather than two per note. A 64-operation
// batch reports about 18 notes, and at that size the round trips are most of the
// cost — the work each one does is a handful of b-tree seeks.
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
		// A count reaching zero loses its row, which is what the recounting
		// version's delete-before-insert was for: a tag whose last note was
		// untagged or deleted has to disappear rather than sit at zero. A rebuild
		// derives the table from memberships and produces no row for such a tag at
		// all, and the two results have to be identical.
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
// one — see `docs/deferred.md`, "A projection refresh cannot use any generated
// index". It is read back out of the rows being adjusted, and carrying it is what
// lets every statement above bind a full primary key instead of scanning a table
// for want of its leading column.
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
// Sorted even though the deltas commute — a count reaches the same value whatever
// order they are applied in — because a projection that is nonetheless a function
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
// not. The asymmetry of the two mistakes is the argument: recomputing one note's
// membership costs a b-tree seek and finds no difference, while a field name such
// a filter failed to anticipate costs a permanently wrong count that nothing
// detects until somebody rebuilds.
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
