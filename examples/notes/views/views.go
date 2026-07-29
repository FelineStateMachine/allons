// Package views holds the application's templates and the components that bind
// data to them. Templates are ordinary html/template — templ satisfies the same
// Component interface, so switching is a per-file decision rather than a
// framework one (DESIGN.md §3.4).
package views

import (
	"context"
	"embed"
	"html/template"
	"io"

	"github.com/FelineStateMachine/allons/examples/notes/gen/db"
	"github.com/FelineStateMachine/allons/examples/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/web"
)

//go:embed *.html
var files embed.FS

// Parsed at init so a broken template fails at startup rather than on the
// request that happens to reach it.
var tmpl = template.Must(template.ParseFS(files, "*.html"))

// Shell is the page layout. web.Render applies it to a full-page request and
// skips it for an htmx swap, which is what lets one handler serve a
// bookmarkable page and a fragment target (DESIGN.md §11.2).
//
// It is a function rather than a template with a body slot because
// html/template has no way to render a Component into a placeholder, and
// rendering the body to a string first would mean escaping it back out again.
// Writing head, body, tail in order costs one small function and keeps the
// body's own escaping intact.
func Shell(body web.Component) web.Component {
	return web.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if err := tmpl.ExecuteTemplate(w, "shell-head", nil); err != nil {
			return err
		}
		if err := body.Render(ctx, w); err != nil {
			return err
		}
		return tmpl.ExecuteTemplate(w, "shell-tail", nil)
	})
}

type listData struct {
	Notes  []notes.Note
	Facets []db.TopTagsRow
}

// NoteList renders the whole section, including the hx-trigger that refreshes
// it when a note changes anywhere.
//
// Facets come from the tag_facets projection through sqlc rather than from the
// repository: an aggregate is outside the single-model builder's declared
// scope, which is the boundary DESIGN.md §7.5's table draws.
func NoteList(list []notes.Note, facets []db.TopTagsRow) web.Component {
	return web.HTML(tmpl, "note-list", listData{Notes: list, Facets: facets})
}

// NoteCard renders one note, which is what an edit swaps into place.
func NoteCard(n notes.Note) web.Component {
	return web.HTML(tmpl, "note-card", n)
}

// NoteErrors is the 422 body for a failed create. It receives the framework's
// presentation-neutral *local.ValidationError and turns stable field codes into
// this application's wording — which is why the mapping lives here rather than
// in the framework (DESIGN.md §3.4).
func NoteErrors(err error) web.Component {
	ve, ok := err.(*local.ValidationError)
	if !ok {
		ve = &local.ValidationError{}
	}
	return web.HTML(tmpl, "note-errors", ve)
}
