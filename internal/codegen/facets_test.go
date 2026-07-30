package codegen_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/widgets"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/projections"
	"github.com/FelineStateMachine/allons/local"
)

// What a state-derived projection is allowed to do with a changed set it does not
// care about.
//
// Now that reducers report the rows they wrote, a projection can be scoped — but
// scoping has a second half nobody thinks of, and getting it wrong reintroduces
// the cost the report exists to remove. `tag_facets` reads notes. A transaction
// that reduced only widget operations moved nothing it reads, and the correct
// answer there is *no work*. Answering it with a full recompute is the same
// O(table)-per-transaction shape as never scoping at all, and it is harder to see
// because the projection looks scoped.
//
// The trap is that "no ref I care about" and "nobody told me what changed" are
// easy to collapse into one nil. Only the second is a full recompute, and the
// distinction has to survive the helper that resolves refs to work.

// facetSentinel writes a tag_facets row for a tag no note carries.
//
// It is the discriminator: an incremental refresh recomputes named tags and
// leaves everything else alone, so the sentinel survives. A full recompute
// derives the whole table from state and sweeps it away. Nothing else about the
// projection distinguishes the two paths from outside.
func facetSentinel(t *testing.T, ws *local.Workspace) {
	t.Helper()
	if err := ws.Commit(context.Background(), func(tx *local.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO tag_facets (workspace_id, tag, notes) VALUES (?, 'zz-sentinel', 99)
			 ON CONFLICT (workspace_id, tag) DO UPDATE SET notes = 99`, ws.ID())
		return err
	}); err != nil {
		t.Fatalf("plant the sentinel: %v", err)
	}
	if !facetHasSentinel(t, ws) {
		t.Fatal("the sentinel was not written, so this test would pass for the wrong reason")
	}
}

func facetHasSentinel(t *testing.T, ws *local.Workspace) bool {
	t.Helper()
	var n int
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM tag_facets WHERE tag = 'zz-sentinel'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func TestAChangeToAnotherModelDoesNotRebuildTheTagProjection(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	// Something real for the projection to be maintaining, so the assertions
	// below are about scoping rather than about an empty table.
	if _, err := notes.Of(ws).Create(ctx, notes.AddTags("real")); err != nil {
		t.Fatal(err)
	}
	facetSentinel(t, ws)

	// A transaction whose reducers reported only widget rows.
	if _, err := widgets.Of(ws).Create(ctx, widgets.SetStr("unrelated")); err != nil {
		t.Fatal(err)
	}
	if !facetHasSentinel(t, ws) {
		t.Error("a transaction that touched only widgets rebuilt tag_facets in full — " +
			"\"no note among the changed refs\" was read as \"recompute everything\"")
	}

	// The same for an update, and for a batch of them: a catch-up delivering
	// operations for another model is the case this costs the most in.
	for i := 0; i < 3; i++ {
		if _, err := widgets.Of(ws).Create(ctx, widgets.SetN(i)); err != nil {
			t.Fatal(err)
		}
	}
	if !facetHasSentinel(t, ws) {
		t.Error("a batch of widget operations rebuilt tag_facets in full")
	}

	// And the projection is still live rather than merely untouched: a note
	// change recomputes the tags it names.
	if _, err := notes.Of(ws).Create(ctx, notes.AddTags("real")); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT notes FROM tag_facets WHERE tag = 'real'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Errorf("tag_facets says real=%d, want 2 — the incremental path is not maintaining it", count)
	}
	// Scoped, so the sentinel is still not its business.
	if !facetHasSentinel(t, ws) {
		t.Error("a note change swept a tag it was not told about")
	}

	// An explicit rebuild is the one thing that must sweep it. Without this the
	// assertions above would also pass for a projection that never refreshes.
	if err := ws.RebuildProjections(ctx, "tag_facets"); err != nil {
		t.Fatal(err)
	}
	if facetHasSentinel(t, ws) {
		t.Error("a full rebuild left a row no note supports, so the sentinel proves nothing")
	}
}

// The fixture's incremental path and its rebuild must agree, for the same reason
// the example's must: a refresh that recomputes only what it was told about is
// correct exactly insofar as it was told about every tag that moved — including
// the ones a note *left*.
func TestTheFixtureTagProjectionAgreesWithItsRebuild(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	tagWorkload(t, ws)

	// Plus the case a scoped refresh is most likely to miss: the last note
	// carrying a tag drops it, so the tag's row has to disappear rather than
	// keep a stale count.
	sole, err := notes.Of(ws).Create(ctx, notes.AddTags("only-here"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Update(ctx, sole.ID(), notes.RemoveTags("only-here")); err != nil {
		t.Fatal(err)
	}

	before := facetDump(t, ws)
	if before == "" {
		t.Fatal("tag_facets is empty, so comparing it against a rebuild proves nothing")
	}
	if strings.Contains(before, "only-here") {
		t.Error("a tag whose last note dropped it still has a row — the sweep is not scoped to it")
	}

	if err := ws.RebuildProjections(ctx, "tag_facets"); err != nil {
		t.Fatal(err)
	}
	if after := facetDump(t, ws); after != before {
		t.Errorf("the incremental path and the rebuild disagree\n  incremental:\n%s\n  rebuilt:\n%s",
			before, after)
	}
}

// Refreshing twice for the same changed set must not move a count.
//
// This is the property a projection owes its reader the moment it stops recounting
// and starts adjusting, and it is the objection the old comment raised against
// doing so. An increment driven by an *operation* fails here: the same add-tag
// relayed by two peers would be counted twice. A delta driven by a *membership
// change* cannot, because the second refresh recomputes the same live set, finds
// it equal to what the first recorded, and applies nothing.
//
// Refresh is called directly rather than by re-delivering an envelope, because the
// pipeline drops an op_id it has already applied — so the call this test is about
// would never be made. That is a good property of the pipeline and a bad way to
// test the projection.
func TestTheFixtureTagProjectionRefreshesIdempotently(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	tagWorkload(t, ws)

	before := facetDump(t, ws)
	if before == "" {
		t.Fatal("tag_facets is empty, so refreshing it twice proves nothing")
	}
	changed := everyNoteRef(t, ws)
	if len(changed) == 0 {
		t.Fatal("the changed set is empty, which is the rebuild path rather than the one under test")
	}

	for i := 1; i <= 3; i++ {
		if err := ws.Commit(ctx, func(tx *local.Tx) error {
			return projections.TagFacets{}.Refresh(tx.Read().(*sql.Tx), changed)
		}); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
		if got := facetDump(t, ws); got != before {
			t.Fatalf("refresh %d moved a count for a state that did not change\n  after one:\n%s\n  after %d:\n%s",
				i, before, i, got)
		}
	}
}

// Two operations adding the same tag must count it once.
//
// An observed-remove set records two independent adds as two element rows sharing
// one `element` and carrying two different add-tags (DESIGN.md §7.3). A membership
// keyed on the add-tag rather than on the element would count this note twice for
// one tag — and it would be wrong in precisely the case a local-first application
// exists for: two devices doing the same thing while neither can see the other.
func TestTwoOperationsAddingOneTagCountItOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ws := newReplicas(t, 3)
	a, b, receiver := ws[0], ws[1], ws[2]

	note, err := notes.Of(a).Create(ctx, notes.SetTitle("two devices"))
	if err != nil {
		t.Fatal(err)
	}
	// Both other replicas learn the entity exists, and nothing else. Everything
	// after this is authored in ignorance of the other side.
	for _, env := range operations(t, a) {
		deliver(t, b, env)
		deliver(t, receiver, env)
	}

	if _, err := notes.Of(a).Update(ctx, note.ID(), notes.AddTags("both")); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(b).Update(ctx, note.ID(), notes.AddTags("both")); err != nil {
		t.Fatal(err)
	}
	for _, env := range dedupe(append(operations(t, a), operations(t, b)...)) {
		deliver(t, receiver, env)
		deliver(t, a, env)
		deliver(t, b, env)
	}

	// The premise, asserted rather than assumed: if the reducer ever stopped
	// writing one row per add, this test would pass without testing anything.
	var rows int
	if err := receiver.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notes_tags WHERE element = 'both' AND removed = 0`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("the two concurrent adds produced %d element rows, want 2 — "+
			"the double-counting this test is about is no longer reachable", rows)
	}

	for name, w := range map[string]*local.Workspace{"receiver": receiver, "author a": a, "author b": b} {
		var count int
		if err := w.Read().QueryRowContext(ctx,
			`SELECT notes FROM tag_facets WHERE tag = 'both'`).Scan(&count); err != nil {
			t.Fatalf("%s: read the count: %v", name, err)
		}
		if count != 1 {
			t.Errorf("%s counts `both` on %d notes, want 1 — a membership keyed on the "+
				"add-tag rather than on the element counts a concurrent add twice", name, count)
		}
		// And the same claim from the other direction: one membership row, so a
		// later remove decrements to zero rather than to one.
		var members int
		if err := w.Read().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM tag_facets_members WHERE tag = 'both'`).Scan(&members); err != nil {
			t.Fatalf("%s: read the memberships: %v", name, err)
		}
		if members != 1 {
			t.Errorf("%s holds %d memberships for `both`, want 1", name, members)
		}

		incremental := facetDump(t, w)
		if err := w.RebuildProjections(ctx, "tag_facets"); err != nil {
			t.Fatalf("%s: RebuildProjections: %v", name, err)
		}
		if rebuilt := facetDump(t, w); rebuilt != incremental {
			t.Errorf("%s: the incremental path and the rebuild disagree after a concurrent add\n"+
				"  incremental:\n%s\n  rebuilt:\n%s", name, incremental, rebuilt)
		}
	}
}

// everyNoteRef is the changed set a transaction that touched every note would
// report.
//
// Read from the `notes` table rather than through the repository, because the
// repository's query hides tombstoned rows and a deleted note is exactly one whose
// memberships have to be refreshed.
func everyNoteRef(t *testing.T, ws *local.Workspace) []local.EntityRef {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(),
		`SELECT id FROM notes ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var out []local.EntityRef
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var id local.ID
		copy(id[:], raw)
		out = append(out, local.EntityRef{Model: "notes", ID: id, Fields: []string{"tags", "deleted"}})
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// facetDump renders the projection as readable text, so a disagreement is a diff
// a human reads rather than a boolean.
func facetDump(t *testing.T, ws *local.Workspace) string {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(),
		`SELECT tag, notes FROM tag_facets ORDER BY tag`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var tag string
		var n int64
		if err := rows.Scan(&tag, &n); err != nil {
			t.Fatal(err)
		}
		out = append(out, fmt.Sprintf("%s=%d", tag, n))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}
