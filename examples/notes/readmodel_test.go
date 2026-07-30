package main

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/examples/notes/gen/db"
	"github.com/FelineStateMachine/allons/examples/notes/gen/notes"
	"github.com/FelineStateMachine/allons/examples/notes/projections"
	"github.com/FelineStateMachine/allons/local"
)

// The four read paths of DESIGN.md §7.5's table, exercised end to end against
// one workspace: the generated repository, a sqlc aggregate over a state
// projection, and the op projection's feed. If any link in that chain is
// wrong the numbers disagree, which no unit test of a single layer catches.
func TestEveryReadPathAgrees(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ws := c.ws()

	for _, tags := range []string{"work, urgent", "work", "home"} {
		if rec := c.do("POST", "/notes", url.Values{"title": {"n"}, "tags": {tags}}, true); rec.Code != 200 {
			t.Fatalf("create: %d", rec.Code)
		}
	}

	// Path 1: the generated repository.
	live, err := notes.Of(ws).Query().Where(notes.Deleted.Eq(false)).Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if live != 3 {
		t.Fatalf("repository counts %d live notes, want 3", live)
	}

	q := db.New(ws.Read())

	// Path 2: a sqlc aggregate over the read view.
	total, err := q.CountLiveNotes(ctx, ws.ID())
	if err != nil {
		t.Fatal(err)
	}
	if total != live {
		t.Errorf("sqlc counts %d, repository counts %d — the read view and the base table disagree", total, live)
	}

	// Path 3: a sqlc aggregate over the state projection, which is maintained
	// incrementally rather than computed here.
	facets, err := q.TopTags(ctx, db.TopTagsParams{WorkspaceID: ws.ID(), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]int64{}
	for _, f := range facets {
		got[f.Tag] = f.Notes
	}
	for tag, want := range map[string]int64{"work": 2, "urgent": 1, "home": 1} {
		if got[tag] != want {
			t.Errorf("tag_facets says %s=%d, want %d (all facets: %v)", tag, got[tag], want, got)
		}
	}

	// A tombstone must reach the projection: the count is over *live* notes,
	// so deleting one has to decrement it. This is the step that fails if the
	// projection is only refreshed on inserts.
	list, _ := notes.Of(ws).Query().Where(notes.Tags.Has("work")).All(ctx)
	if len(list) == 0 {
		t.Fatal("no note tagged work")
	}
	if _, err := notes.Of(ws).Update(ctx, list[0].ID(), notes.Delete()); err != nil {
		t.Fatal(err)
	}
	facets, err = q.TopTags(ctx, db.TopTagsParams{WorkspaceID: ws.ID(), Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	got = map[string]int64{}
	for _, f := range facets {
		got[f.Tag] = f.Notes
	}
	if got["work"] != 1 {
		t.Errorf("after deleting one work note, tag_facets says work=%d, want 1", got["work"])
	}

	// Path 4: the op projection saw every operation that produced the above.
	var acts int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM activity WHERE workspace_id = ?`, ws.ID()).Scan(&acts); err != nil {
		t.Fatal(err)
	}
	if acts < 4 {
		t.Errorf("activity feed holds %d rows, want at least the 3 creates and the delete", acts)
	}
}

// The projection's incremental path and its rebuild must produce identical
// tables.
//
// This is the property tag_facets's own doc comment claims, and it is the one a
// *scoped* refresh can quietly lose. A refresh that recomputes only the tags it
// was told about is correct exactly insofar as it was told about every tag that
// moved — including the ones a note left, which no operation names. A rebuild is
// the oracle: it derives the whole table from converged state with no changed set
// at all, so a disagreement is the incremental path having missed something.
//
// A projection whose two paths disagree reads as correct for as long as nobody
// rebuilds, and then changes what the application says without the data having
// changed (DESIGN.md §7.5).
func TestTagFacetsIncrementalPathAgreesWithItsRebuild(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ws := c.ws()

	// The edits a naive scoped refresh gets wrong, in order.
	ids := make([]local.ID, 0, 5)
	for _, tags := range []string{"all, work", "all, work", "all, home", "all, solo", "all"} {
		n, err := notes.Of(ws).Create(ctx, notes.SetTitle("n"), notes.AddTags(splitTags(tags)...))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, n.ID())
	}

	// A note leaves a tag that other notes still carry: the tag it left has to
	// be decremented, and the operation says only that `Tags` changed.
	if _, err := notes.Of(ws).Update(ctx, ids[0], notes.RemoveTags("work")); err != nil {
		t.Fatal(err)
	}
	// The last note carrying a tag leaves it: the row has to disappear rather
	// than keep a stale count. This is what the delete-before-insert is for.
	if _, err := notes.Of(ws).Update(ctx, ids[3], notes.RemoveTags("solo")); err != nil {
		t.Fatal(err)
	}
	// Re-adding a removed element brings it back — the new add-tag is one the
	// earlier remove never observed.
	if _, err := notes.Of(ws).Update(ctx, ids[0], notes.AddTags("work")); err != nil {
		t.Fatal(err)
	}
	// A tombstone decrements every tag the note carries without touching them.
	if _, err := notes.Of(ws).Update(ctx, ids[1], notes.Delete()); err != nil {
		t.Fatal(err)
	}
	// And a restore puts them back.
	if _, err := notes.Of(ws).Update(ctx, ids[2], notes.Delete()); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Update(ctx, ids[2], notes.Restore()); err != nil {
		t.Fatal(err)
	}
	// An edit that touches no tag must leave the projection exactly as it was.
	if _, err := notes.Of(ws).Update(ctx, ids[4], notes.SetTitle("renamed")); err != nil {
		t.Fatal(err)
	}

	incremental := facetDump(t, ws)
	if incremental == "" {
		t.Fatal("tag_facets is empty, so comparing it against a rebuild proves nothing")
	}
	// Spot-checked against the workload, so that two paths agreeing on a wrong
	// answer still fails.
	for _, want := range []string{"all=4", "work=1", "home=1"} {
		if !strings.Contains(incremental, want) {
			t.Errorf("tag_facets does not contain %s:\n%s", want, incremental)
		}
	}
	if strings.Contains(incremental, "solo") {
		t.Errorf("the tag whose last note dropped it still has a row:\n%s", incremental)
	}

	if err := ws.RebuildProjections(ctx, "tag_facets"); err != nil {
		t.Fatalf("RebuildProjections: %v", err)
	}
	if rebuilt := facetDump(t, ws); rebuilt != incremental {
		t.Errorf("the incremental path and the rebuild disagree\n  incremental:\n%s\n  rebuilt:\n%s",
			incremental, rebuilt)
	}
}

// A transaction that changed no note must not rebuild tag_facets.
//
// The example has one model, so there is no second model to touch — but a
// commit that emits no operation at all is the same shape, and it is what an
// update carrying nothing produces. The sentinel is the discriminator: an
// incremental refresh recomputes named tags and leaves everything else alone, so
// a row no note supports survives it and a full recompute sweeps it away.
func TestATransactionThatChangedNoNoteDoesNotRebuildTagFacets(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ws := c.ws()

	first, err := notes.Of(ws).Create(ctx, notes.AddTags("real"))
	if err != nil {
		t.Fatal(err)
	}
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO tag_facets (workspace_id, tag, notes) VALUES (?, 'zz-sentinel', 99)
			 ON CONFLICT (workspace_id, tag) DO UPDATE SET notes = 99`, ws.ID())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(facetDump(t, ws), "zz-sentinel") {
		t.Fatal("the sentinel was not written, so this test would pass for the wrong reason")
	}

	// An update that carries nothing is not an operation, so nothing is reduced
	// and nothing should be refreshed.
	if _, err := notes.Of(ws).Update(ctx, first.ID()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(facetDump(t, ws), "zz-sentinel") {
		t.Error("a transaction that reduced nothing rebuilt tag_facets in full")
	}

	// A note change recomputes the tags it names and nothing else.
	if _, err := notes.Of(ws).Create(ctx, notes.AddTags("real")); err != nil {
		t.Fatal(err)
	}
	got := facetDump(t, ws)
	if !strings.Contains(got, "real=2") {
		t.Errorf("tag_facets says %q, want real=2 — the incremental path is not maintaining it", got)
	}
	if !strings.Contains(got, "zz-sentinel") {
		t.Error("a note change swept a tag it was not told about")
	}

	// And an explicit rebuild does sweep it, or the assertions above would pass
	// for a projection that never refreshes at all.
	if err := ws.RebuildProjections(ctx, "tag_facets"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(facetDump(t, ws), "zz-sentinel") {
		t.Error("a full rebuild left a row no note supports, so the sentinel proves nothing")
	}
}

// Refreshing twice for the same changed set must not move a count.
//
// This is the property the projection owes its reader now that it adjusts a count
// instead of recounting one, and it is the objection the previous version's comment
// raised against ever doing so. The answer is in `adjustFacets`: an increment
// driven by an *operation* would fail here, because the same add-tag relayed by two
// peers would be counted twice, while a delta driven by a *membership change*
// cannot, because the second refresh recomputes the same live set, finds it equal
// to what the first recorded, and applies nothing.
//
// Refresh is called directly rather than by replaying anything, because the
// pipeline drops an operation it has already applied — so the call this test is
// about would never be made.
func TestTagFacetsRefreshIsIdempotent(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ws := c.ws()

	ids := make([]local.ID, 0, 4)
	for _, tags := range []string{"all, work", "all, work", "all, home", "all"} {
		n, err := notes.Of(ws).Create(ctx, notes.SetTitle("n"), notes.AddTags(splitTags(tags)...))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, n.ID())
	}
	// A removal and a tombstone, so the state being refreshed twice includes the
	// two cases whose membership is absent rather than present.
	if _, err := notes.Of(ws).Update(ctx, ids[0], notes.RemoveTags("work")); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Update(ctx, ids[2], notes.Delete()); err != nil {
		t.Fatal(err)
	}

	before := facetDump(t, ws)
	if before == "" {
		t.Fatal("tag_facets is empty, so refreshing it twice proves nothing")
	}

	changed := make([]local.EntityRef, 0, len(ids))
	for _, id := range ids {
		changed = append(changed, local.EntityRef{
			Model: "notes", ID: id, Fields: []string{"tags", "deleted"}})
	}
	for i := 1; i <= 3; i++ {
		if err := ws.Commit(ctx, func(tx *local.Tx) error {
			return projections.TagFacets{}.Refresh(tx.Read().(*sql.Tx), changed)
		}); err != nil {
			t.Fatalf("refresh %d: %v", i, err)
		}
		if got := facetDump(t, ws); got != before {
			t.Fatalf("refresh %d moved a count for a state that did not change\n  once:\n%s\n  %d times:\n%s",
				i, before, i, got)
		}
	}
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

func splitTags(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
