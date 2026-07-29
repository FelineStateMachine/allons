package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/examples/notes/app"
	"github.com/FelineStateMachine/allons/examples/notes/gen"
	"github.com/FelineStateMachine/allons/examples/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
)

// This is milestone 0.0.1's acceptance test: a notes application doing local
// CRUD through the framework's real handler, with the fragment-versus-page
// split and the change events that drive htmx swaps.
//
// It exercises the production path rather than a test double — the same
// Config, the same handler chain, the same generated repository the handlers
// call — which is the property that makes a passing test mean something
// (DESIGN.md §13.5).

type client struct {
	t       *testing.T
	app     *local.App
	handler http.Handler
}

func newClient(t *testing.T) *client {
	t.Helper()
	a, err := local.Open(context.Background(), local.Config{
		AppID:   "dev.example.notes.test",
		DataDir: t.TempDir(),
		Schema:  gen.Schema(),
		Assets:  assets,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Routes: func(a *local.App) http.Handler {
			return app.Routes(&app.Handlers{App: a})
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { a.Close(context.Background()) })
	return &client{t: t, app: a, handler: a.Handler()}
}

func (c *client) do(method, path string, form url.Values, partial bool) *httptest.ResponseRecorder {
	c.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	r := httptest.NewRequest(method, path, body)
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if partial {
		r.Header.Set("HX-Request", "true")
	}
	rec := httptest.NewRecorder()
	c.handler.ServeHTTP(rec, r)
	return rec
}

func (c *client) ws() *local.Workspace {
	c.t.Helper()
	ws, ok := c.app.Active()
	if !ok {
		c.t.Fatal("AutoWorkspace should have created and activated a workspace")
	}
	return ws
}

func TestCreateReadUpdateDelete(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)

	// Create.
	rec := c.do("POST", "/notes", url.Values{"title": {"draft"}, "tags": {"inbox, urgent"}}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status = %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "draft") {
		t.Errorf("create response does not show the new note: %s", rec.Body.String())
	}

	list, err := notes.Of(c.ws()).Query().Where(notes.Deleted.Eq(false)).All(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("got %d notes, want 1", len(list))
	}
	note := list[0]
	if note.Title() != "draft" {
		t.Errorf("Title = %q, want %q", note.Title(), "draft")
	}
	// An ORSet field materializes from its element table, so a round trip
	// through storage is the only honest check that adds landed.
	if got := note.Tags(); len(got) != 2 {
		t.Errorf("Tags = %v, want two elements", got)
	}

	// Update. The response is the card, already committed state.
	rec = c.do("PUT", "/notes/"+note.ID().String(),
		url.Values{"title": {"final"}, "body": {"a body"}, "pinned": {"on"}}, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status = %d: %s", rec.Code, rec.Body.String())
	}
	updated, err := notes.Of(c.ws()).Get(ctx, note.ID())
	if err != nil {
		t.Fatal(err)
	}
	if updated.Title() != "final" || updated.Body() != "a body" || !updated.Pinned() {
		t.Errorf("update did not persist: %+v", updated)
	}
	// The clock must have advanced, or ordering by recency would be a no-op.
	if updated.UpdatedAt() <= note.UpdatedAt() {
		t.Error("UpdatedAt did not advance across an update")
	}

	// Delete is a tombstone: the row survives so that an undelete restores a
	// merged record rather than a stale one (DESIGN.md §7.3).
	rec = c.do("DELETE", "/notes/"+note.ID().String(), nil, true)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("delete status = %d, want 204", rec.Code)
	}
	remaining, err := notes.Of(c.ws()).Query().Where(notes.Deleted.Eq(false)).Count(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if remaining != 0 {
		t.Errorf("%d notes still visible after delete", remaining)
	}
	// The row is still there and still readable. It has to be: an undelete has
	// to restore a merged record, and the With callback's Current().Deleted()
	// check in DESIGN.md §5.1 is only possible if a tombstoned entity can be
	// fetched at all.
	tombstoned, err := notes.Of(c.ws()).Get(ctx, note.ID())
	if err != nil {
		t.Fatalf("a tombstoned note must still be readable: %v", err)
	}
	if !tombstoned.Deleted() {
		t.Error("Deleted() is false after a delete")
	}
	if tombstoned.Title() != "final" {
		t.Errorf("Title = %q — a tombstone must not clear the record", tombstoned.Title())
	}
}

// The same handler serves a bookmarkable page and an htmx swap target, which
// is what keeps view-source, back/forward, and a hard reload working
// (DESIGN.md §11.2).
func TestFullPageAndFragmentFromOneHandler(t *testing.T) {
	c := newClient(t)

	full := c.do("GET", "/notes", nil, false)
	if full.Code != http.StatusOK {
		t.Fatalf("status = %d", full.Code)
	}
	if !strings.Contains(full.Body.String(), "<!doctype html>") {
		t.Error("a plain navigation must render the whole page")
	}

	frag := c.do("GET", "/notes", nil, true)
	if strings.Contains(frag.Body.String(), "<!doctype html>") {
		t.Error("an htmx request must render the fragment alone")
	}
	if !strings.Contains(frag.Body.String(), `id="notes"`) {
		t.Errorf("fragment is missing the swap target: %s", frag.Body.String())
	}
	if !strings.Contains(full.Header().Get("Vary"), "HX-Request") {
		t.Error("the response varies by request type and must say so")
	}
}

// A window that mutated must not also refresh from its own change event: the
// response already rendered committed state, and refreshing would cost a
// redundant round trip and a visible flicker (DESIGN.md §11.3).
func TestEchoVerdicts(t *testing.T) {
	c := newClient(t)

	created := c.do("POST", "/notes", url.Values{"title": {"x"}}, true)
	if got := created.Header().Get("X-Allons-Echo"); got != "suppress" {
		t.Errorf("a rendering response echo = %q, want suppress", got)
	}

	list, _ := notes.Of(c.ws()).Query().All(context.Background())
	deleted := c.do("DELETE", "/notes/"+list[0].ID().String(), nil, true)
	if got := deleted.Header().Get("X-Allons-Echo"); got != "dispatch" {
		t.Errorf("a 204 echo = %q, want dispatch — nothing was rendered, so the event must drive the refresh", got)
	}
}

func TestValidationRendersAFragmentNotAnError(t *testing.T) {
	c := newClient(t)

	rec := c.do("POST", "/notes", url.Values{"title": {""}}, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 — a well-formed request with bad values is not a 400", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), `data-error="title"`) {
		t.Errorf("422 body should mark the failing field: %s", rec.Body.String())
	}

	// A malformed identifier is a different failure and gets a different
	// status, rather than degrading into a mysterious 404.
	if rec := c.do("PUT", "/notes/not-an-id", url.Values{"title": {"x"}}, true); rec.Code != http.StatusBadRequest {
		t.Errorf("malformed id status = %d, want 400", rec.Code)
	}
	// A well-formed identifier that does not exist is a 404.
	if rec := c.do("PUT", "/notes/"+local.NewID().String(), url.Values{"title": {"x"}}, true); rec.Code != http.StatusNotFound {
		t.Errorf("unknown id status = %d, want 404", rec.Code)
	}
}

// Changing several models, or several rows, in one transaction is the normal
// case rather than an escape hatch (DESIGN.md §3.2). Either all of it lands or
// none of it does.
func TestMultiWriteCommitIsAtomic(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ws := c.ws()

	err := ws.Commit(ctx, func(tx *local.Tx) error {
		if _, err := notes.In(tx).Create(notes.SetTitle("first")); err != nil {
			return err
		}
		_, err := notes.In(tx).Create(notes.SetTitle("second"))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := notes.Of(ws).Query().Count(ctx); n != 2 {
		t.Fatalf("got %d notes, want 2", n)
	}

	sentinel := errNoteRejected
	err = ws.Commit(ctx, func(tx *local.Tx) error {
		if _, err := notes.In(tx).Create(notes.SetTitle("third")); err != nil {
			return err
		}
		return sentinel
	})
	if err != sentinel {
		t.Fatalf("Commit = %v, want the handler's own error", err)
	}
	if n, _ := notes.Of(ws).Query().Count(ctx); n != 2 {
		t.Errorf("got %d notes, want 2 — the aborted commit was not rolled back", n)
	}
}

// The mutation callback returns error, so a domain rule that needs the
// pre-mutation entity aborts the whole transaction rather than half-applying
// (DESIGN.md §3.2).
func TestWithCallbackCanAbort(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ws := c.ws()

	note, err := notes.Of(ws).Create(ctx, notes.SetTitle("keep"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = notes.Of(ws).Update(ctx, note.ID(),
		notes.SetTitle("changed"),
		notes.With(func(u *notes.NoteUpdate) error {
			if u.Current().Title() == "keep" {
				return errNoteRejected
			}
			return nil
		}),
	)
	if err != errNoteRejected {
		t.Fatalf("Update = %v, want the callback's error", err)
	}
	again, err := notes.Of(ws).Get(ctx, note.ID())
	if err != nil {
		t.Fatal(err)
	}
	if again.Title() != "keep" {
		t.Errorf("Title = %q — the aborted update was applied anyway", again.Title())
	}
}

type noteError string

func (e noteError) Error() string { return string(e) }

const errNoteRejected = noteError("note rejected by a domain rule")

// A set predicate is a correlated subquery against the element table, so it is
// the one query shape that can be emitted with a table name that does not
// match the statement's FROM clause. That failure is invisible to any test
// that asserts on generated SQL text — it only appears when the statement runs
// — so it is checked here, against a real database.
func TestSetPredicatesRunAgainstARealDatabase(t *testing.T) {
	ctx := context.Background()
	c := newClient(t)
	ws := c.ws()

	if _, err := notes.Of(ws).Create(ctx, notes.SetTitle("a"), notes.AddTags("urgent", "inbox")); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Create(ctx, notes.SetTitle("b"), notes.AddTags("inbox")); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Create(ctx, notes.SetTitle("c")); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		pred notes.Predicate
		want int64
	}{
		{"Has", notes.Tags.Has("urgent"), 1},
		{"HasAny", notes.Tags.HasAny("urgent", "inbox"), 2},
		{"HasAll", notes.Tags.HasAll("urgent", "inbox"), 1},
		{"HasAll unmatched", notes.Tags.HasAll("urgent", "missing"), 0},
		{"Empty", notes.Tags.Empty(), 1},
		{"combined", notes.And(notes.Tags.Has("inbox"), notes.Pinned.Eq(false)), 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := notes.Of(ws).Query().Where(tc.pred).Count(ctx)
			if err != nil {
				t.Fatalf("query failed: %v", err)
			}
			if got != tc.want {
				t.Errorf("count = %d, want %d", got, tc.want)
			}
		})
	}

	// A removed element must stop matching, or a concurrent remove would be
	// invisible to every query.
	list, _ := notes.Of(ws).Query().Where(notes.Tags.Has("urgent")).All(ctx)
	if len(list) != 1 {
		t.Fatalf("setup: got %d notes tagged urgent", len(list))
	}
	if _, err := notes.Of(ws).Update(ctx, list[0].ID(), notes.RemoveTags("urgent")); err != nil {
		t.Fatal(err)
	}
	if n, err := notes.Of(ws).Query().Where(notes.Tags.Has("urgent")).Count(ctx); err != nil || n != 0 {
		t.Errorf("after RemoveTags: count = %d (err %v), want 0", n, err)
	}
}
