package codegen_test

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand"
	"sort"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/db"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
)

// ROADMAP 0.0.3's exit criterion: a denormalized projection and an activity feed
// both rebuild from a snapshot.
//
// There is no snapshot machinery until 0.5.0, so the reachable form of the same
// claim is that both rebuild from what a snapshot would be taken over —
// converged state for the state-derived one, the operation log for the
// op-derived one — and that the result is the one incremental maintenance
// already produced.
//
// That last clause is the property that matters. A projection whose incremental
// path and rebuild path disagree is worse than one with no rebuild at all: it
// reads as correct for as long as nobody rebuilds, and then quietly changes what
// the application says without the data having changed (DESIGN.md §7.5).

// projectionTables dumps the two fixture projections as sorted text, so a
// disagreement is a diff a human can read rather than a boolean.
func projectionTables(t testing.TB, ws *local.Workspace) (facets, feed string) {
	t.Helper()
	return dumpQuery(t, ws, `SELECT tag, notes FROM tag_facets ORDER BY tag`),
		dumpQuery(t, ws, `SELECT hlc, hex(replica_id), seq, hex(op_id), kind, model
		                    FROM activity ORDER BY hlc, replica_id, seq`)
}

func dumpQuery(t testing.TB, ws *local.Workspace, query string) string {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(), query)
	if err != nil {
		t.Fatalf("read a projection: %v", err)
	}
	defer rows.Close()

	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	scan := make([]any, len(cols))
	holders := make([]sql.RawBytes, len(cols))
	for i := range scan {
		scan[i] = &holders[i]
	}

	var out []string
	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			t.Fatal(err)
		}
		parts := make([]string, len(cols))
		for i := range holders {
			parts[i] = fmt.Sprintf("%x", []byte(holders[i]))
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}

// tagWorkload edits tags in the ways a naive incremental refresh gets wrong: an
// element removed, an element re-added after removal, and an entity tombstoned
// while still carrying tags.
func tagWorkload(t testing.TB, ws *local.Workspace) {
	t.Helper()
	ctx := context.Background()

	ids := make([]local.ID, 6)
	for i := range ids {
		n, err := notes.Of(ws).Create(ctx,
			notes.SetTitle(fmt.Sprintf("n-%d", i)),
			notes.AddTags("all", []string{"inbox", "urgent", "later"}[i%3]))
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		ids[i] = n.ID()
	}
	// A removal has to decrement the tag it left, which is the case a refresh
	// that only looks at present elements misses.
	if _, err := notes.Of(ws).Update(ctx, ids[0], notes.RemoveTags("inbox")); err != nil {
		t.Fatal(err)
	}
	// Re-adding a removed element brings it back: the new add-tag is one the
	// earlier remove never observed.
	if _, err := notes.Of(ws).Update(ctx, ids[1], notes.RemoveTags("urgent"), notes.AddTags("urgent")); err != nil {
		t.Fatal(err)
	}
	// A tombstoned note keeps its tags and must stop being counted.
	if _, err := notes.Of(ws).Update(ctx, ids[2], notes.Delete()); err != nil {
		t.Fatal(err)
	}
	// And a restore has to bring it back into the counts.
	if _, err := notes.Of(ws).Update(ctx, ids[3], notes.Delete()); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Update(ctx, ids[3], notes.Restore()); err != nil {
		t.Fatal(err)
	}
}

func TestBothProjectionsRebuildToWhatIncrementalMaintenanceProduced(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ws, _ := workspace(t)

	tagWorkload(t, ws)

	facets, feed := projectionTables(t, ws)
	if facets == "" || feed == "" {
		t.Fatal("a projection is empty, so comparing it against a rebuild proves nothing")
	}
	// The counts are real, not a copy of the tag list: `all` is on every note
	// but the tombstoned one.
	if !strings.Contains(facets, fmt.Sprintf("%x|%x", "all", "5")) {
		t.Errorf("tag_facets does not count live notes as expected:\n%s", facets)
	}

	if err := ws.RebuildProjections(ctx); err != nil {
		t.Fatalf("RebuildProjections: %v", err)
	}
	rebuiltFacets, rebuiltFeed := projectionTables(t, ws)
	if rebuiltFacets != facets {
		t.Errorf("the denormalized projection's rebuild disagrees with its incremental path\n  incremental:\n%s\n  rebuilt:\n%s",
			facets, rebuiltFacets)
	}
	if rebuiltFeed != feed {
		t.Errorf("the activity feed's replay disagrees with its incremental path\n  incremental:\n%s\n  rebuilt:\n%s",
			feed, rebuiltFeed)
	}
}

// Rebuild starts from nothing, so dropping the tables by hand must change the
// answer not at all. This is the form DESIGN.md §7.5 calls a first-class
// operation rather than a recovery hack.
func TestProjectionsRebuildFromDroppedTables(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ws, _ := workspace(t)

	tagWorkload(t, ws)
	facets, feed := projectionTables(t, ws)

	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		if _, err := tx.Exec(`DROP TABLE tag_facets`); err != nil {
			return err
		}
		_, err := tx.Exec(`DROP TABLE activity`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := ws.RebuildProjections(ctx, "tag_facets", "activity"); err != nil {
		t.Fatalf("RebuildProjections: %v", err)
	}

	rebuiltFacets, rebuiltFeed := projectionTables(t, ws)
	if rebuiltFacets != facets {
		t.Errorf("the denormalized projection rebuilt from nothing produced\n%s\nwant\n%s", rebuiltFacets, facets)
	}
	if rebuiltFeed != feed {
		t.Errorf("the activity feed rebuilt from nothing produced\n%s\nwant\n%s", rebuiltFeed, feed)
	}
}

// The same property against operations that arrived from a peer in an arbitrary
// order, which is the case an op projection exists for and the one where a
// replay is most likely to disagree.
//
// A feed row carrying a position assigned at insert time would fail here and
// pass everywhere else.
func TestAnOpProjectionAgreesWithItsReplayAfterOutOfOrderDelivery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ws := newReplicas(t, 3)
	ops := authorOperations(t, ws[0], ws[1])

	receiver := ws[2]
	rng := rand.New(rand.NewSource(7))
	for _, env := range permute(rng, ops) {
		deliver(t, receiver, env)
	}

	facets, feed := projectionTables(t, receiver)
	if feed == "" {
		t.Fatal("the receiver's feed is empty")
	}
	before := fingerprint(t, receiver)

	if err := receiver.RebuildProjections(ctx); err != nil {
		t.Fatalf("RebuildProjections: %v", err)
	}
	rebuiltFacets, rebuiltFeed := projectionTables(t, receiver)
	if rebuiltFeed != feed {
		t.Errorf("the replayed feed disagrees with the one built as the operations arrived")
	}
	if rebuiltFacets != facets {
		t.Errorf("the denormalized projection's rebuild disagrees with its incremental path\n  incremental:\n%s\n  rebuilt:\n%s",
			facets, rebuiltFacets)
	}

	// And the two authors, which maintained their projections as they wrote,
	// agree with the receiver that only ever replayed.
	for i, w := range ws[:2] {
		for _, env := range ops {
			deliver(t, w, env)
		}
		gotFacets, gotFeed := projectionTables(t, w)
		if gotFacets != facets {
			t.Errorf("author %d's denormalized projection disagrees with the receiver's", i)
		}
		if gotFeed != feed {
			t.Errorf("author %d's feed disagrees with the receiver's", i)
		}
	}

	// The whole exercise must have left the write model exactly where it was.
	if after := fingerprint(t, receiver); after != before {
		t.Errorf("rebuilding the projections moved the write-model fingerprint\n  before: %s\n  after:  %s",
			local.FingerprintHex(before), local.FingerprintHex(after))
	}
}

// DESIGN.md §7.5's boundary, over the generated fingerprint rather than a
// hand-written one: the tables the convergence hash covers are emitted from the
// models, and no projection is among them.
func TestTheGeneratedFingerprintCoversNoProjection(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	covered := map[string]bool{}
	for _, tbl := range gen.Schema().Fingerprint {
		covered[tbl.Table] = true
	}
	for _, p := range []string{"tag_facets", "activity"} {
		if covered[p] {
			t.Errorf("the fingerprint covers the projection %s — a correct activity feed would "+
				"fail the convergence assertion for doing its job", p)
		}
	}

	// And it is not merely absent from the list: the value does not move when a
	// projection's contents do.
	tagWorkload(t, ws)
	before := fingerprint(t, ws)
	if err := ws.RebuildProjections(ctx); err != nil {
		t.Fatal(err)
	}
	if after := fingerprint(t, ws); after != before {
		t.Errorf("a rebuild moved the fingerprint: %s → %s",
			local.FingerprintHex(before), local.FingerprintHex(after))
	}
}

// The horizon is what lets a feed say where its own history stops rather than
// present a truncated list as the whole story.
func TestTheHorizonNamesTheOldestOperationTheFeedCanReach(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	tagWorkload(t, ws)
	horizon, err := ws.ProjectionHorizon(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var oldest int64
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT MIN(hlc) FROM ops WHERE workspace_id = ?`, ws.ID()).Scan(&oldest); err != nil {
		t.Fatal(err)
	}
	if horizon != local.HLC(oldest) {
		t.Errorf("the horizon is %s, want the oldest operation's clock", horizon)
	}

	// The feed starts exactly there, which is what makes the claim checkable
	// rather than decorative.
	var first int64
	if err := ws.Read().QueryRowContext(ctx, `SELECT MIN(hlc) FROM activity`).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if first != oldest {
		t.Errorf("the feed's oldest entry is %d and the horizon is %d", first, oldest)
	}
}

// The registry is generated from projections/ by method set. Both flavours have
// to be in it, and in a fixed order — two projections writing one table is
// already a bug, and making the outcome depend on link order would make it an
// intermittent one.
func TestTheGeneratedRegistryHoldsBothFlavours(t *testing.T) {
	t.Parallel()

	var names []string
	for _, p := range gen.Schema().Projections {
		names = append(names, p.Name())
	}
	if !sort.StringsAreSorted(names) {
		t.Errorf("the registry is not in name order: %v", names)
	}
	if len(names) != 2 || names[0] != "activity" || names[1] != "tag_facets" {
		t.Fatalf("the registry holds %v, want [activity tag_facets]", names)
	}

	var state, op int
	for _, p := range gen.Schema().Projections {
		if _, ok := p.(local.StateProjection); ok {
			state++
		}
		if _, ok := p.(local.OpProjection); ok {
			op++
		}
	}
	if state != 1 || op != 1 {
		t.Errorf("the registry holds %d state and %d op projections, want one of each", state, op)
	}
}

// ── the read side ───────────────────────────────────────────────────────────

// The generated query interface has to accept the query-only handle.
//
// local.ReadDB has no ExecContext and no PrepareContext, deliberately: DESIGN.md
// §3.2a makes a write outside the operation log impossible to type rather than
// merely discouraged. sqlc's stock DBTX carries both, so the read-side generator
// would be unusable from the read-side handle — precisely backwards. The
// generator narrows it, and this is the assertion that keeps someone from
// widening it back.
//
// It is sound because of the fence: every query in queries/ is verified to be a
// SELECT before sqlc sees it (DESIGN.md §5.3), so nothing generated can call the
// methods that were removed.
var _ db.DBTX = local.ReadDB(nil)

// And the whole path runs: a projection maintained by the reducer, read back
// through a generated sqlc method, over the query-only handle.
//
// A statement that compiles and that SQLite refuses is the failure this package
// has found twice; asserting on emitted text would pass for both.
func TestTheGeneratedQueriesRunAgainstAProjection(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)
	tagWorkload(t, ws)

	q := db.New(ws.Read())

	live, err := q.CountLiveNotes(ctx, ws.ID())
	if err != nil {
		t.Fatalf("CountLiveNotes: %v", err)
	}
	if live != 5 {
		t.Errorf("CountLiveNotes = %d, want 5", live)
	}

	facets, err := q.TopTags(ctx, db.TopTagsParams{WorkspaceID: ws.ID(), Limit: 3})
	if err != nil {
		t.Fatalf("TopTags: %v", err)
	}
	if len(facets) == 0 || facets[0].Tag != "all" || facets[0].Notes != 5 {
		t.Errorf("TopTags = %+v, want `all` first with 5 notes", facets)
	}

	feed, err := q.RecentActivity(ctx, db.RecentActivityParams{WorkspaceID: ws.ID(), Limit: 5})
	if err != nil {
		t.Fatalf("RecentActivity: %v", err)
	}
	if len(feed) == 0 {
		t.Error("RecentActivity returned nothing, though the workload emitted operations")
	}
}
