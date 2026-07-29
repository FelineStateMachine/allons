package main

import (
	"context"
	"net/url"
	"testing"

	"github.com/FelineStateMachine/allons/examples/notes/gen/db"
	"github.com/FelineStateMachine/allons/examples/notes/gen/notes"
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
