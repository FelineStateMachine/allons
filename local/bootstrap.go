package local

import (
	"context"
	"fmt"
	"html"
	"net/http"
	"os"
	"strings"
)

// First launch is a real problem, not an edge case: there is no active
// workspace, so a route that requires one cannot serve the screen that creates
// one (DESIGN.md §11.1). Three strategies exist and the default costs the
// application nothing — `allons new` scaffolds AutoWorkspace, so the
// ten-minute path never sees this code.

func (a autoWorkspace) bootstrap(app *App) (WorkspaceID, error) {
	impl := app.impl
	if _, ok := impl.active(); ok {
		return impl.activeID, nil
	}
	// A device that already belongs to workspaces but has no active one — the
	// index was rebuilt, or the last active workspace was left — activates the
	// first rather than creating a duplicate "Personal" on every launch.
	if existing := impl.index.list(); len(existing) > 0 {
		id := existing[0].ID
		if err := impl.setActive(context.Background(), id); err != nil {
			return WorkspaceID{}, err
		}
		return id, nil
	}

	ws, err := impl.createWorkspace(context.Background(), a.name)
	if err != nil {
		return WorkspaceID{}, fmt.Errorf("local: bootstrap %q: %w", a.name, err)
	}
	if err := impl.setActive(context.Background(), ws.ID()); err != nil {
		return WorkspaceID{}, err
	}
	return ws.ID(), nil
}

// ── the built-in welcome screen ─────────────────────────────────────────────
//
// Deliberately unstyled beyond structure and deliberately minimal. It exists so
// that BuiltinWelcome is a working default rather than a promise, and it uses
// the application's own CSS by loading /static/app.css if present. An
// application that cares about this screen uses CustomBootstrap and owns it.

func (a *appImpl) serveWelcome(w http.ResponseWriter, r *http.Request) {
	var b strings.Builder
	b.WriteString(`<!doctype html><html lang="en"><head><meta charset="utf-8">`)
	b.WriteString(`<title>Welcome</title>`)
	b.WriteString(`<link rel="stylesheet" href="/static/app.css">`)
	b.WriteString(`<script src="/_allons/bridge.js" defer></script>`)
	b.WriteString(`</head><body class="allons-welcome"><main>`)
	b.WriteString(`<h1>Create a workspace</h1>`)
	b.WriteString(`<p>A workspace holds your data and syncs between your own devices.</p>`)
	b.WriteString(`<form method="post" action="/_allons/welcome">`)
	b.WriteString(`<label for="allons-ws-name">Name</label>`)
	b.WriteString(`<input id="allons-ws-name" name="name" value="Personal" required autofocus>`)
	b.WriteString(`<button type="submit">Create</button>`)
	b.WriteString(`</form>`)

	if existing := a.workspaces(); len(existing) > 0 {
		b.WriteString(`<h2>Or open an existing workspace</h2><ul>`)
		for _, ref := range existing {
			name := ref.Name
			if name == "" {
				name = ref.ID.Short()
			}
			fmt.Fprintf(&b, `<li><a href="/w/%s/">%s</a></li>`,
				html.EscapeString(ref.ID.String()), html.EscapeString(name))
		}
		b.WriteString(`</ul>`)
	}
	b.WriteString(`</main></body></html>`)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set(echoHeader, echoSuppress)
	_, _ = w.Write([]byte(b.String()))
}

func (a *appImpl) createFromWelcome(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "malformed form", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(r.FormValue("name"))
	if name == "" {
		name = "Personal"
	}

	ws, err := a.createWorkspace(r.Context(), name)
	if err != nil {
		a.log.Error("create workspace from welcome screen", "err", err)
		http.Error(w, "could not create the workspace", http.StatusInternalServerError)
		return
	}
	if err := a.setActive(r.Context(), ws.ID()); err != nil {
		a.log.Error("activate new workspace", "err", err)
		http.Error(w, "could not open the workspace", http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// deviceLabel names this machine in the members list and in invitation UI. The
// hostname is the only thing available without asking, and asking on first
// launch would put a dialog in front of the ten-minute path.
func deviceLabel() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return "this device"
}
