package codegen_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
)

// The generated code is exercised by running it, not by asserting on the SQL it
// contains. Both defects found in this package during 0.0.1 — a subquery
// correlated against a table the enclosing statement did not name, and a
// nullable register column that made `Pinned.Eq(false)` match nothing — produce
// emitted text that reads as obviously correct and fails the moment SQLite sees
// it. A string assertion would have passed for both.
//
// The fixture under testdata/build/notes is generated output, committed and
// compiled by this test binary. codegen_test.go asserts it is current, so a
// change in emission either shows up here as a compile error or there as a
// stale-output failure.

func workspace(t *testing.T) (*local.Workspace, context.Context) {
	t.Helper()
	ctx := context.Background()
	app, err := local.Open(ctx, local.Config{
		AppID:   "dev.allons.codegen.fixture",
		DataDir: t.TempDir(),
		Schema:  gen.Schema(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("open the fixture application: %v", err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })

	ws, ok := app.Active()
	if !ok {
		t.Fatal("the default bootstrap should have created and activated a workspace")
	}
	return ws, ctx
}

func TestCreateReadUpdateDelete(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	note, err := notes.Of(ws).Create(ctx, notes.SetTitle("draft"), notes.AddTags("urgent", "inbox"))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if note.Title() != "draft" {
		t.Errorf("Title = %q, want %q", note.Title(), "draft")
	}
	// A set materializes from its element table, so this is the only honest
	// check that the adds landed — and it must come back sorted, or every
	// template diff and every test that renders it is flaky.
	if got := note.Tags(); len(got) != 2 || got[0] != "inbox" || got[1] != "urgent" {
		t.Errorf("Tags = %v, want [inbox urgent]", got)
	}

	updated, err := notes.Of(ws).Update(ctx, note.ID(), notes.SetTitle("final"), notes.SetPinned(true))
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Title() != "final" || !updated.Pinned() {
		t.Errorf("update did not persist: title=%q pinned=%v", updated.Title(), updated.Pinned())
	}
	if updated.UpdatedAt() <= note.UpdatedAt() {
		t.Error("UpdatedAt did not advance, so ordering by recency would be a no-op")
	}
	if updated.CreatedAt() != note.CreatedAt() {
		t.Error("CreatedAt moved; it is set once, from the creating operation's clock")
	}

	if _, err := notes.Of(ws).Update(ctx, note.ID(), notes.Delete()); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	// A tombstone flags the row; it does not remove it, and it does not clear
	// the other columns — an undelete has to restore a merged record
	// (DESIGN.md §7.3).
	tombstoned, err := notes.Of(ws).Get(ctx, note.ID())
	if err != nil {
		t.Fatalf("a tombstoned note must still be readable: %v", err)
	}
	if !tombstoned.Deleted() {
		t.Error("Deleted() is false after a delete")
	}
	if tombstoned.Title() != "final" {
		t.Errorf("Title = %q — a tombstone must not clear the record", tombstoned.Title())
	}

	live, err := notes.Of(ws).Query().Where(notes.Deleted.Eq(false)).Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if live != 0 {
		t.Errorf("%d notes still live after a delete, want 0", live)
	}
}

// A register nobody has written must still answer its Go zero value.
//
// This is the regression test for the NULL bug: when the value column was
// nullable, an unwritten `pinned` stored NULL, `pinned = 0` evaluated to NULL
// rather than true, and a query that reads as obviously correct returned
// nothing at all.
func TestUnwrittenRegisterMatchesItsZeroValue(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	for _, title := range []string{"a", "b"} {
		if _, err := notes.Of(ws).Create(ctx, notes.SetTitle(title)); err != nil {
			t.Fatal(err)
		}
	}

	n, err := notes.Of(ws).Query().Where(notes.Pinned.Eq(false)).Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("Pinned.Eq(false) matched %d of 2 notes — an unwritten register is not answering its zero", n)
	}

	// The same defect on a TEXT column, and on the read path rather than the
	// predicate: an unwritten string must scan as "" rather than fail.
	blank, err := notes.Of(ws).Create(ctx, notes.AddTags("x"))
	if err != nil {
		t.Fatal(err)
	}
	if blank.Title() != "" || blank.Body() != "" {
		t.Errorf("unwritten registers read back as %q/%q, want empty", blank.Title(), blank.Body())
	}
	empties, err := notes.Of(ws).Query().Where(notes.Title.Eq("")).Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if empties != 1 {
		t.Errorf("Title.Eq(\"\") matched %d rows, want 1", empties)
	}
}

// Set predicates are correlated subqueries against the table the enclosing
// statement selects from. If those two names ever disagree, SQLite reports "no
// such column" — which is only reachable by executing the statement.
func TestSetPredicatesRunAgainstARealDatabase(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	if _, err := notes.Of(ws).Create(ctx, notes.SetTitle("tagged"), notes.AddTags("urgent", "inbox")); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Create(ctx, notes.SetTitle("other"), notes.AddTags("inbox")); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Create(ctx, notes.SetTitle("bare")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		pred notes.Predicate
		want int64
	}{
		{"has", notes.Tags.Has("urgent"), 1},
		{"has-none", notes.Tags.Has("missing"), 0},
		{"has-any", notes.Tags.HasAny("urgent", "inbox"), 2},
		{"has-all", notes.Tags.HasAll("urgent", "inbox"), 1},
		{"empty", notes.Tags.Empty(), 1},
		{"combined", notes.Or(notes.Tags.Has("urgent"), notes.Pinned.Eq(true)), 1},
	} {
		got, err := notes.Of(ws).Query().Where(tc.pred).Count(ctx)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s matched %d rows, want %d", tc.name, got, tc.want)
		}
	}
}

// Removing an element leaves the add-tags alone that this replica has not
// observed, so the value is the fold of what survives rather than a stored list.
func TestSetAddAndRemove(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	note, err := notes.Of(ws).Create(ctx, notes.AddTags("a", "b", "c"))
	if err != nil {
		t.Fatal(err)
	}
	after, err := notes.Of(ws).Update(ctx, note.ID(), notes.RemoveTags("b"))
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Tags(); len(got) != 2 || got[0] != "a" || got[1] != "c" {
		t.Errorf("Tags = %v, want [a c]", got)
	}
	// Re-adding a removed element brings it back: the new add-tag is one the
	// earlier remove never observed.
	back, err := notes.Of(ws).Update(ctx, note.ID(), notes.AddTags("b"))
	if err != nil {
		t.Fatal(err)
	}
	if got := back.Tags(); len(got) != 3 {
		t.Errorf("Tags = %v, want three elements after re-adding", got)
	}
}

// A counter accumulates per replica and folds on read, so the value has to
// survive a round trip through both the projection and a predicate.
func TestCounterFoldsThroughProjectionAndPredicate(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	note, err := notes.Of(ws).Create(ctx, notes.SetTitle("counted"), notes.IncViews(3))
	if err != nil {
		t.Fatal(err)
	}
	if note.Views() != 3 {
		t.Errorf("Views = %d, want 3", note.Views())
	}
	after, err := notes.Of(ws).Update(ctx, note.ID(), notes.IncViews(-1))
	if err != nil {
		t.Fatal(err)
	}
	if after.Views() != 2 {
		t.Errorf("Views = %d after decrement, want 2", after.Views())
	}
	n, err := notes.Of(ws).Query().Where(notes.Views.Gte(2)).Count(ctx)
	if err != nil {
		t.Fatalf("a predicate over a counter must run: %v", err)
	}
	if n != 1 {
		t.Errorf("Views.Gte(2) matched %d rows, want 1", n)
	}
}

// Keyset pagination must visit every row exactly once. Offset pagination gets
// this wrong the moment a row is inserted mid-walk, which is why the cursor
// carries the ordering key instead (DESIGN.md §5.1).
func TestKeysetPaginationCoversEveryRowOnce(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	const total = 7
	for i := 0; i < total; i++ {
		if _, err := notes.Of(ws).Create(ctx, notes.SetTitle(string(rune('a'+i)))); err != nil {
			t.Fatal(err)
		}
	}

	seen := map[local.ID]bool{}
	var cursor notes.Cursor
	for pages := 0; ; pages++ {
		if pages > total {
			t.Fatal("pagination did not terminate")
		}
		page, err := notes.Of(ws).Query().OrderBy(notes.Title.Asc()).Page(ctx, cursor, 3)
		if err != nil {
			t.Fatalf("Page: %v", err)
		}
		for _, n := range page.Items {
			if seen[n.ID()] {
				t.Errorf("note %s appeared on two pages", n.ID())
			}
			seen[n.ID()] = true
		}
		if !page.More {
			break
		}
		cursor = page.Next
	}
	if len(seen) != total {
		t.Errorf("paged over %d notes, want %d", len(seen), total)
	}
}

func TestUpdateOfAnAbsentEntityIsNotFound(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	_, err := notes.Of(ws).Update(ctx, local.NewID(), notes.SetTitle("x"))
	if !errors.Is(err, local.ErrNotFound) {
		t.Fatalf("Update of an unknown id = %v, want local.ErrNotFound", err)
	}
	if _, err := notes.Of(ws).Get(ctx, local.NewID()); !errors.Is(err, local.ErrNotFound) {
		t.Fatalf("Get of an unknown id = %v, want local.ErrNotFound", err)
	}
}

// The With callback's error is the caller's own and must arrive unwrapped, so a
// domain sentinel can be compared directly — and the transaction it aborted must
// have written nothing.
func TestWithCallbackAbortsTheTransaction(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	note, err := notes.Of(ws).Create(ctx, notes.SetTitle("keep"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = notes.Of(ws).Update(ctx, note.ID(),
		notes.SetTitle("changed"),
		notes.With(func(u *notes.NoteUpdate) error {
			if u.Current().Title() == "keep" {
				return errRejected
			}
			return nil
		}),
	)
	if err != errRejected {
		t.Fatalf("Update = %v, want the callback's own error", err)
	}
	again, err := notes.Of(ws).Get(ctx, note.ID())
	if err != nil {
		t.Fatal(err)
	}
	if again.Title() != "keep" {
		t.Errorf("Title = %q — the aborted update was applied anyway", again.Title())
	}
}

// When exists so that a conditional edit needs no XxxIf variant per field.
func TestWhenAppliesOnlyWhenTheConditionHolds(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	note, err := notes.Of(ws).Create(ctx,
		notes.SetTitle("base"),
		notes.When(false, notes.SetBody("skipped")),
		notes.When(true, notes.SetPinned(true)),
	)
	if err != nil {
		t.Fatal(err)
	}
	if note.Body() != "" {
		t.Errorf("Body = %q, want empty — When(false) applied its options", note.Body())
	}
	if !note.Pinned() {
		t.Error("When(true) did not apply its options")
	}
}

// Several models, or several rows, in one transaction is the normal case rather
// than an escape hatch: In(tx) joins the caller's transaction and Of(ws) is
// sugar for opening one, so there is a single write path (DESIGN.md §3.2).
func TestInTxJoinsTheCallersTransaction(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		if _, err := notes.In(tx).Create(notes.SetTitle("first")); err != nil {
			return err
		}
		_, err := notes.In(tx).Create(notes.SetTitle("second"))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if n, _ := notes.Of(ws).Query().Count(ctx); n != 2 {
		t.Fatalf("got %d notes, want 2", n)
	}

	err := ws.Commit(ctx, func(tx *local.Tx) error {
		if _, err := notes.In(tx).Create(notes.SetTitle("third")); err != nil {
			return err
		}
		return errRejected
	})
	if err != errRejected {
		t.Fatalf("Commit = %v, want the caller's own error", err)
	}
	if n, _ := notes.Of(ws).Query().Count(ctx); n != 2 {
		t.Errorf("got %d notes, want 2 — the aborted commit was not rolled back", n)
	}
}

// One and All read the same rows through the same builder, so the ordering a
// caller asks for has to reach the statement.
func TestOrderingAndOne(t *testing.T) {
	t.Parallel()
	ws, ctx := workspace(t)

	for _, title := range []string{"b", "c", "a"} {
		if _, err := notes.Of(ws).Create(ctx, notes.SetTitle(title)); err != nil {
			t.Fatal(err)
		}
	}
	all, err := notes.Of(ws).Query().OrderBy(notes.Title.Asc()).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Title() != "a" || all[2].Title() != "c" {
		t.Fatalf("ordering not applied: %v", titles(all))
	}
	first, err := notes.Of(ws).Query().OrderBy(notes.Title.Desc()).One(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if first.Title() != "c" {
		t.Errorf("One = %q, want %q", first.Title(), "c")
	}
	if _, err := notes.Of(ws).Query().Where(notes.Title.Eq("nothing")).One(ctx); !errors.Is(err, local.ErrNotFound) {
		t.Errorf("One with no match = %v, want local.ErrNotFound", err)
	}
}

func titles(ns []notes.Note) []string {
	out := make([]string, len(ns))
	for i, n := range ns {
		out[i] = n.Title()
	}
	return out
}

type testError string

func (e testError) Error() string { return string(e) }

const errRejected = testError("rejected by a domain rule")
