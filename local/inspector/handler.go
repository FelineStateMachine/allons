package inspector

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
)

// The HTTP surface (DESIGN.md §14.5): /_allons/dev, one URL per panel, and the
// correlation chain for a single request or operation id.
//
// Three properties are load-bearing.
//
// **GET only.** Anything else is 405. An inspector reads (§3.2a); a POST here
// would be a second path into state, and the framework has one reducer
// (DESIGN rule 2).
//
// **Every route also speaks JSON.** `allons explain <request-id|op-id>` prints
// the same chain from a terminal, so it works over SSH, in CI, and against a
// diagnostics bundle rather than only in a browser (§14.5, §14.4).
//
// **No inline script, no external asset.** The framework serves a CSP that
// forbids both (§11.1), which is deliberate: the WebView renders
// application-authored HTML and must not reach the network. So the panels are
// server-rendered HTML with one inline stylesheet — permitted — and a fragment
// URL per panel instead of client-side refresh. That is also why this package
// does not reuse web.Render and web.IsPartial: local/web imports local, local
// mounts the inspector, and the third edge would cycle. Distinct URLs for
// fragments mean the full-versus-partial discriminator needs no second reader
// here at all.

// Handler serves the inspector for src.
//
// A nil Source is tolerated: the page then says it has no source rather than
// panicking in the request path, because a mount bug must not present as a
// framework crash.
func Handler(src Source, opts Options) http.Handler {
	if src == nil {
		src = nilSource{}
	}
	h := &handler{src: src, opts: opts}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+inspectorPrefix, h.index)
	mux.HandleFunc("GET "+inspectorPrefix+"/", h.index)
	mux.HandleFunc("GET "+inspectorPrefix+"/panel/{panel}", h.panel)
	mux.HandleFunc("GET "+inspectorPrefix+"/explain/{id}", h.explain)
	mux.HandleFunc("GET "+inspectorPrefix+"/data", h.data)
	// A method that is not GET reaches the mux's own 405 only for a registered
	// path, so the fallback states the rule for every other one.
	mux.HandleFunc("/", h.notFound)
	return mux
}

type handler struct {
	src  Source
	opts Options
}

// panels is every panel name, in the order §14.5's table lists them. The order
// is the reading order of the six questions, not alphabetical.
var panels = []string{"last-command", "reduce", "queues", "peers", "quarantine",
	"members", "invites", "correlation", "vocabulary"}

func (h *handler) index(w http.ResponseWriter, r *http.Request) {
	snap := Collect(r.Context(), h.src, h.opts)
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, snap)
		return
	}
	page := page{
		Snapshot: snap,
		Panels:   panels,
		Prefix:   inspectorPrefix,
		Refresh:  refreshSeconds(r),
	}
	renderPage(w, page)
}

func (h *handler) panel(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("panel")
	if !validPanel(name) {
		// Naming the alternatives is the difference between a typo the developer
		// fixes in five seconds and one they go looking for in the source
		// (DESIGN.md §14.6).
		http.Error(w, "no panel named "+name+"\nknown panels: "+strings.Join(panels, " "),
			http.StatusNotFound)
		return
	}
	snap := Collect(r.Context(), h.src, h.opts)
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, snap)
		return
	}
	renderPanel(w, page{Snapshot: snap, Panels: panels, Prefix: inspectorPrefix}, name)
}

// explain serves the correlation chain for one request id or operation id — the
// browser half of `allons explain`.
func (h *handler) explain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap := Collect(r.Context(), h.src, h.opts)
	chains := matchChains(snap, id)

	if wantsJSON(r) {
		if len(chains) == 0 {
			writeJSON(w, http.StatusNotFound, map[string]any{
				"id":    id,
				"error": explainMiss(id),
			})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "chains": chains})
		return
	}
	if len(chains) == 0 {
		http.Error(w, explainMiss(id), http.StatusNotFound)
		return
	}
	snap.Chains = chains
	renderPanel(w, page{Snapshot: snap, Panels: panels, Prefix: inspectorPrefix, Focus: id}, "correlation")
}

func (h *handler) data(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, Collect(r.Context(), h.src, h.opts))
}

func (h *handler) notFound(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		// Spelled out rather than a bare 405: an inspector that appeared to
		// accept a write would be inviting exactly the second write path the
		// framework does not have.
		http.Error(w, "the inspector is read-only: it answers GET and nothing else"+
			"\n  Every panel is a SELECT against the query-only handle (DESIGN.md §3.2a).",
			http.StatusMethodNotAllowed)
		return
	}
	http.Error(w, "no such inspector route\n  Start at "+inspectorPrefix+
		" — panels: "+strings.Join(panels, " "), http.StatusNotFound)
}

// matchChains finds the chains for a request id or an operation id. Both are
// accepted because a developer has whichever one the report gave them: a request
// id from a browser's network tab, an op id from a log line or a peer.
func matchChains(snap Snapshot, id string) []Chain {
	var out []Chain
	for _, c := range snap.Chains {
		if c.Request == id {
			out = append(out, c)
			continue
		}
		for _, op := range c.Ops {
			if op.OpID == id || op.Short == id {
				out = append(out, c)
				break
			}
		}
	}
	return out
}

func explainMiss(id string) string {
	return "no recorded request or operation matches " + id +
		"\n  Chains are in memory and bounded, so a restart or " +
		strconv.Itoa(DefaultRing) + " later commands clears them; the operation " +
		"itself is still in the log."
}

func validPanel(name string) bool {
	for _, p := range panels {
		if p == name {
			return true
		}
	}
	return false
}

// wantsJSON accepts ?format=json and an Accept header asking for it, so the same
// URL serves a developer and `allons explain`.
func wantsJSON(r *http.Request) bool {
	if r.URL.Query().Get("format") == "json" {
		return true
	}
	accept := r.Header.Get("Accept")
	return strings.Contains(accept, "application/json") && !strings.Contains(accept, "text/html")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	// The inspector is a live view of a moving process; a cached panel would be
	// a lie with a timestamp on it.
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// refreshSeconds reads ?refresh=N. Auto-refresh is opt-in and implemented with a
// meta refresh rather than a script, because the framework's CSP forbids inline
// script (§11.1) and the inspector must not require the application to serve a
// JavaScript library it may not have.
func refreshSeconds(r *http.Request) int {
	n, err := strconv.Atoi(r.URL.Query().Get("refresh"))
	if err != nil || n <= 0 {
		return 0
	}
	if n > 3600 {
		n = 3600
	}
	return n
}

// ErrNoSource is returned by a Source that has nothing to inspect. It exists so
// that a mount with no application behind it fails with a sentence rather than a
// nil dereference.
var ErrNoSource = errors.New("inspector: no source")

// nilSource is what Handler falls back to when handed nothing, so a mount bug
// produces a page saying so rather than a panic in the request path.
type nilSource struct{}

func (nilSource) Process(context.Context) (Process, error)        { return Process{}, ErrNoSource }
func (nilSource) Workspaces(context.Context) ([]Workspace, error) { return nil, ErrNoSource }
func (nilSource) Recorded() Recorded                              { return Recorded{} }
