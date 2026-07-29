// Package app holds the application's handlers. This is the whole application
// surface: no goroutine management, no channel plumbing, no protocol code
// (DESIGN.md §4.4).
package app

import (
	"net/http"
	"strings"

	"github.com/FelineStateMachine/allons/examples/notes/gen/db"
	"github.com/FelineStateMachine/allons/examples/notes/gen/notes"
	"github.com/FelineStateMachine/allons/examples/notes/views"
	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/web"
)

// Handlers holds whatever the application needs. It carries the *App because
// workspace creation and switching live there, which is why Config.Routes is a
// factory rather than a prebuilt handler (DESIGN.md §3.7).
type Handlers struct {
	App *local.App
}

// Routes is what Config.Routes returns. Routes are unprefixed because they
// operate on the active workspace — the one the window is showing and the
// event bridge is filtering on. A workspace switcher would use the explicit
// /w/{workspace}/… form; everything else does not pay for multi-workspace it
// is not using (DESIGN.md §4.4).
func Routes(h *Handlers) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /", web.Handler(h.ListNotes))
	mux.Handle("GET /notes", web.Handler(h.ListNotes))
	mux.Handle("POST /notes", web.Handler(h.CreateNote))
	mux.Handle("PUT /notes/{id}", web.Handler(h.UpdateNote))
	mux.Handle("DELETE /notes/{id}", web.Handler(h.DeleteNote))
	return mux
}

// NewNoteForm is bound by web.Bind. The `form:` tags are the field names in
// any validation failure, so a fragment can mark the exact input.
type NewNoteForm struct {
	Title string `form:"title" validate:"required,max=200"`
	Tags  string `form:"tags"`
}

// UpdateNoteForm is the edit form. Pinned is a checkbox: absent means false,
// which is how HTML actually posts an unchecked box.
type UpdateNoteForm struct {
	Title  string `form:"title" validate:"required,max=200"`
	Body   string `form:"body"`
	Pinned bool   `form:"pinned"`
}

func (h *Handlers) ListNotes(w http.ResponseWriter, r *http.Request) error {
	ws := local.WorkspaceFrom(r.Context())

	// Filter and order one model: the generated repository.
	list, err := notes.Of(ws).Query().
		Where(notes.Deleted.Eq(false)).
		OrderBy(notes.Pinned.Desc(), notes.UpdatedAt.Desc()).
		Limit(200).
		All(r.Context())
	if err != nil {
		return err
	}

	// An aggregate is the repository's declared limit, so it goes to a .sql
	// file and sqlc — one file, not a wall (DESIGN.md §7.5). It reads the
	// tag_facets projection rather than counting rows per request, which is
	// the whole reason that projection exists.
	facets, err := db.New(ws.Read()).TopTags(r.Context(), db.TopTagsParams{
		WorkspaceID: ws.ID(),
		Limit:       10,
	})
	if err != nil {
		return err
	}

	return web.Render(w, r, views.Shell, views.NoteList(list, facets))
}

func (h *Handlers) CreateNote(w http.ResponseWriter, r *http.Request) error {
	ws := local.WorkspaceFrom(r.Context())

	// Bind classifies for us: a validation failure becomes a 422 carrying the
	// fragment, a malformed request stays a 400. No errors.As in the handler.
	form, err := web.Bind[NewNoteForm](r, views.NoteErrors)
	if err != nil {
		return err
	}

	if _, err := notes.Of(ws).Create(r.Context(),
		notes.SetTitle(form.Title),
		notes.AddTags(splitTags(form.Tags)...),
	); err != nil {
		return err
	}

	// Re-render the whole list rather than the new card alone: the note's
	// position depends on the ordering, so appending it in the wrong place
	// would be visibly wrong until the next refresh.
	list, err := notes.Of(ws).Query().
		Where(notes.Deleted.Eq(false)).
		OrderBy(notes.Pinned.Desc(), notes.UpdatedAt.Desc()).
		Limit(200).
		All(r.Context())
	if err != nil {
		return err
	}
	return web.Fragment(w, r, views.NoteList(list, nil))
}

func (h *Handlers) UpdateNote(w http.ResponseWriter, r *http.Request) error {
	ws := local.WorkspaceFrom(r.Context())

	// An error rather than a mysterious 404: one extra line, a much better
	// failure (DESIGN.md §3.4).
	id, err := web.ParamID(r, "id")
	if err != nil {
		return err
	}
	form, err := web.Bind[UpdateNoteForm](r, views.NoteErrors)
	if err != nil {
		return err
	}

	// Update returns after commit, so the HTML rendered below is durable state.
	note, err := notes.Of(ws).Update(r.Context(), id,
		notes.SetTitle(form.Title),
		notes.SetBody(form.Body),
		notes.SetPinned(form.Pinned),
	)
	if err != nil {
		return err
	}
	return web.Fragment(w, r, views.NoteCard(note))
}

func (h *Handlers) DeleteNote(w http.ResponseWriter, r *http.Request) error {
	ws := local.WorkspaceFrom(r.Context())

	id, err := web.ParamID(r, "id")
	if err != nil {
		return err
	}
	// A tombstone, not a row removal. The card disappears; the record is
	// recoverable and converges (DESIGN.md §7.3).
	if _, err := notes.Of(ws).Update(r.Context(), id, notes.Delete()); err != nil {
		return err
	}
	// Nothing rendered, so the change event drives the list's refresh.
	return web.NoContent(w, r)
}

// splitTags turns "a, b ,c" into three tags. Empty entries are dropped rather
// than stored, because an ORSet element that is the empty string is
// indistinguishable from a bug.
func splitTags(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}
