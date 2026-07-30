package local

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local/diag"
)

// The framework wraps the application's handler rather than replacing it
// (DESIGN.md §11.1). Two ways to reach a workspace exist and the short one is
// the default: unprefixed routes resolve App.Active(), and /w/{workspace}/…
// resolves the segment explicitly. Both put a *Workspace in the request
// context, so handlers are identical either way.

func (a *appImpl) buildHandler() http.Handler {
	var routes http.Handler = http.NotFoundHandler()
	if a.cfg.Routes != nil {
		routes = a.cfg.Routes(a.pub)
	}

	mux := http.NewServeMux()

	// Framework routes never require a workspace. Status, diagnostics, and the
	// inspector must work when nothing is open — that is exactly when they are
	// needed.
	mux.Handle("/_allons/", a.internalRoutes())

	// The developer inspector (DESIGN.md §14.5), mounted at /_allons/dev behind
	// the `dev`/`allons_dev` build tag. Its patterns are more specific than
	// "/_allons/", so ServeMux prefers them and neither registration needs to
	// know about the other. In a release build newDevKit is a struct with no
	// members, mount installs a handler that says the inspector was compiled out,
	// and trace is the identity wrapper — see inspector_release.go.
	//
	// It is kept on the appImpl because the same kit owns the localhost listener
	// App.Start binds and App.Close closes (devserver_dev.go): the mount and the
	// port are one thing, and a release build has neither.
	a.dev = a.newDevKit()
	a.dev.mount(mux)

	if a.cfg.Assets != nil {
		if sub, err := fs.Sub(a.cfg.Assets, "assets"); err == nil {
			mux.Handle("/static/", http.StripPrefix("/static/", http.FileServerFS(sub)))
		} else {
			mux.Handle("/static/", http.StripPrefix("/static/", http.FileServerFS(a.cfg.Assets)))
		}
	}

	mux.Handle("/w/{workspace}/", a.explicitWorkspace(routes))
	mux.Handle("/", a.activeWorkspace(routes))

	return chain(mux,
		a.withApp,
		requestIDMW,
		// Immediately inside requestIDMW, because the correlation chain is keyed
		// on the id that middleware sets — and outside everything else, so a
		// panic or a refused write is still a recorded request rather than a gap
		// in the record. It is the identity wrapper in a release build.
		a.dev.trace,
		recoverMW(a.log),
		slogRequestMW(a.log),
		a.readOnlyGuard,
		cspMW,
	)
}

// ── workspace resolution ────────────────────────────────────────────────────

// activeWorkspace resolves App.Active() into the request context. A request
// arriving with no active workspace still reaches the handler: the application
// may well be serving its own welcome screen, and RequireWorkspace is the
// explicit opt-in for routes that cannot.
func (a *appImpl) activeWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if ws, ok := a.active(); ok {
			r = r.WithContext(WithWorkspace(r.Context(), ws))
		}
		next.ServeHTTP(w, r)
	})
}

// explicitWorkspace resolves the {workspace} path segment, for switchers and
// cross-workspace views. Unlike the active form it fails loudly: an explicit
// identifier that does not resolve is a broken link, not a first launch.
//
// It also strips the /w/<id> prefix before delegating, so that the application
// mounts one set of routes and both forms reach them — which is the whole
// point of DESIGN.md §11.1's claim that handlers are identical either way.
// http.StripPrefix cannot do this: it takes a literal, and the prefix here is
// only known once the pattern has matched.
func (a *appImpl) explicitWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.PathValue("workspace")
		id, err := ParseWorkspaceID(raw)
		if err != nil {
			http.Error(w, "not a workspace identifier", http.StatusBadRequest)
			return
		}
		ws, err := a.openWorkspace(r.Context(), id)
		if err != nil {
			http.Error(w, "no such workspace", http.StatusNotFound)
			return
		}

		prefix := "/w/" + raw
		inner := r.Clone(WithWorkspace(r.Context(), ws))
		inner.URL.Path = strings.TrimPrefix(r.URL.Path, prefix)
		if inner.URL.Path == "" {
			inner.URL.Path = "/"
		}
		inner.URL.RawPath = strings.TrimPrefix(r.URL.RawPath, prefix)
		// Reset the pattern match so the inner router does its own routing
		// rather than inheriting this one's {workspace} binding.
		inner.Pattern = ""
		next.ServeHTTP(w, inner)
	})
}

// RequireWorkspace redirects rather than erroring, because a route needing a
// workspace on first launch is an expected state rather than a failure. For a
// partial request it emits HX-Redirect so htmx follows it; for a full request
// it is a 303 (DESIGN.md §11.1).
func RequireWorkspace(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := TryWorkspace(r.Context()); ok {
			next.ServeHTTP(w, r)
			return
		}
		to := welcomePathFrom(r)
		if isPartialRequest(r) {
			w.Header().Set("HX-Redirect", to)
			w.Header().Set(echoHeader, echoDispatch)
			w.WriteHeader(http.StatusOK)
			return
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
	})
}

// ── middleware ──────────────────────────────────────────────────────────────

func chain(h http.Handler, mw ...func(http.Handler) http.Handler) http.Handler {
	// Applied in reverse so that the first entry is the outermost wrapper,
	// which is the order the list reads in.
	for i := len(mw) - 1; i >= 0; i-- {
		h = mw[i](h)
	}
	return h
}

// requestHeader is the correlation identifier the bridge JS reads off every
// response to decide whether an event it received was caused by this window
// (DESIGN.md §11.3).
const requestHeader = "X-Allons-Request"

const (
	echoHeader   = "X-Allons-Echo"
	echoSuppress = "suppress"
	echoDispatch = "dispatch"
)

func requestIDMW(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get(requestHeader)
		if id == "" {
			var b [8]byte
			if _, err := rand.Read(b[:]); err != nil {
				// A correlation identifier is diagnostics, not correctness.
				// Falling back to the clock keeps the request served.
				id = fmt.Sprintf("req_%x", time.Now().UnixNano())
			} else {
				id = "req_" + hex.EncodeToString(b[:])
			}
		}
		w.Header().Set(requestHeader, id)
		next.ServeHTTP(w, r.WithContext(WithRequestID(r.Context(), id)))
	})
}

func recoverMW(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				if v := recover(); v != nil {
					log.Error("panic serving request",
						slog.String("path", r.URL.Path),
						slog.String("request", RequestIDFrom(r.Context())),
						slog.Any("panic", v))
					// Refreshing is safer than showing stale data, so an error
					// path always tells the bridge to dispatch.
					w.Header().Set(echoHeader, echoDispatch)
					http.Error(w, "internal error", http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, r)
		})
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

func slogRequestMW(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			rec := &statusRecorder{ResponseWriter: w}
			next.ServeHTTP(rec, r)

			level := slog.LevelDebug
			if rec.status >= 500 {
				level = slog.LevelError
			}
			log.Log(r.Context(), level, "request",
				slog.String("method", r.Method),
				slog.String("path", r.URL.Path),
				slog.Int("status", rec.status),
				slog.Duration("took", time.Since(start)),
				slog.String("request", RequestIDFrom(r.Context())))
		})
	}
}

// readOnlyGuard serves an explanation rather than a 500 while the store is
// recovering (DESIGN.md §11.1). A user whose database is being repaired needs
// to be told that, not handed a stack of failed requests.
func (a *appImpl) readOnlyGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		ws, ok := a.active()
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if st := ws.Status(); st.Storage == diag.Recovering {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set(echoHeader, echoDispatch)
			w.WriteHeader(http.StatusServiceUnavailable)
			fmt.Fprintf(w, `<div class="allons-error" data-state="recovering">`+
				`<p>This workspace's database is being repaired. Your data is safe; `+
				`changes are paused until the check finishes.</p></div>`)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// cspMW blocks every remote origin. The WebView renders application-authored
// HTML, so there is no legitimate reason for it to reach the network — and
// forbidding it is what stops a template injection from becoming an
// exfiltration channel for a local-first database.
func cspMW(next http.Handler) http.Handler {
	const policy = "default-src 'self'; " +
		"img-src 'self' data: blob:; " +
		"style-src 'self' 'unsafe-inline'; " +
		"script-src 'self'; " +
		"connect-src 'self'; " +
		"frame-ancestors 'none'; " +
		"base-uri 'none'; " +
		"form-action 'self'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", policy)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		next.ServeHTTP(w, r)
	})
}

// ── framework routes ────────────────────────────────────────────────────────

func (a *appImpl) internalRoutes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_allons/bridge.js", a.serveBridgeJS)
	mux.HandleFunc("GET /_allons/status", a.serveStatus)
	mux.HandleFunc("GET /_allons/workspaces", a.serveWorkspaces)
	mux.HandleFunc("GET /_allons/welcome", a.serveWelcome)
	mux.HandleFunc("POST /_allons/welcome", a.createFromWelcome)
	return mux
}

func (a *appImpl) serveBridgeJS(w http.ResponseWriter, r *http.Request) {
	active := ""
	if ws, ok := a.active(); ok {
		active = ws.ID().String()
	}
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	// The bridge embeds the active workspace, so it must never be cached
	// across a workspace switch.
	w.Header().Set("Cache-Control", "no-store")
	w.Write(bridgeJS(a.cfg.Schema.Topics(), active))
}

func (a *appImpl) serveStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(a.status())
}

func (a *appImpl) serveWorkspaces(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(a.workspaces())
}

// ── helpers ─────────────────────────────────────────────────────────────────

// isPartialRequest mirrors web.IsPartial, which local cannot import without
// cycling (DESIGN.md §2). Keep the two in step: web.IsPartial is the reference,
// and TestIsPartialMatchesWebPackage asserts they agree.
//
// DESIGN.md §11.2 names HX-Request-Type, which no released htmx sends; HX-Request
// and HX-Boosted are what actually arrive. See local/web/web.go for the full note.
func isPartialRequest(r *http.Request) bool {
	switch strings.ToLower(r.Header.Get("HX-Request-Type")) {
	case "full":
		return false
	case "":
	default:
		return true
	}
	if !strings.EqualFold(r.Header.Get("HX-Request"), "true") {
		return false
	}
	return !strings.EqualFold(r.Header.Get("HX-Boosted"), "true")
}

// withApp puts the App in the request context. RequireWorkspace is a
// package-level func(http.Handler) http.Handler so that applications can mount
// it inside their own route groups (DESIGN.md §11.1), which means it has no
// receiver to read the configured welcome path from — this is how it gets one.
func (a *appImpl) withApp(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := withApp(r.Context(), a.pub)
		// The form binder and the upload reader in local/web read their
		// ceilings from here, which is how Config.Limits reaches them without
		// an import cycle or a process-wide global.
		ctx = WithLimits(ctx, a.limits)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// welcomePathFrom asks the configured Bootstrap where first launch lives,
// falling back to the framework screen for a route mounted outside the App
// handler entirely.
func welcomePathFrom(r *http.Request) string {
	if app, ok := AppFrom(r.Context()); ok && app.impl.cfg.Bootstrap != nil {
		return app.impl.cfg.Bootstrap.welcomePath()
	}
	return "/_allons/welcome"
}
