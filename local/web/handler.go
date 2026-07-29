package web

import (
	"context"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/FelineStateMachine/allons/local"
)

// ── validation as a value ───────────────────────────────────────────────────

// invalidError carries a component past every intermediate `return err`.
// Handler unwraps it and renders the component as the 422 body.
type invalidError struct{ c Component }

func (e *invalidError) Error() string { return "web: invalid form" }

// Invalid returns an error carrying a component. Handler renders it as 422
// with the fragment as the body.
//
// Being a value rather than a write is what makes it compose: a service three
// layers down can return one, and every caller's bare `return err` still
// renders the right thing (DESIGN.md §3.4).
func Invalid(c Component) error { return &invalidError{c: c} }

// ── the adapter ─────────────────────────────────────────────────────────────

// Handler adapts an error-returning function to http.Handler and performs the
// framework's one and only error-to-status mapping (DESIGN.md §3.4):
//
//	local.ErrNotFound                      → 404
//	local.ErrForbidden                     → 403 fragment
//	Invalid / *local.ValidationError       → 422 fragment
//	*local.MalformedError, ErrMalformedID  → 400
//	local.ErrReadOnly                      → 503 explanation fragment
//	anything else                          → 500, logged with the request ID,
//	                                         no detail to the client
//
// The mapping uses errors.Is and errors.As, so an error wrapped three layers
// down still lands on the right status.
//
// Handler also recovers. local.WorkspaceFrom panics deliberately when a route
// was not mounted under a workspace middleware — a routing bug that must fail
// loudly — and that has to become a 500 with the explanation in the log rather
// than a dead process (DESIGN.md §11.1).
func Handler(fn func(http.ResponseWriter, *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			// The server raises this to abandon a connection on purpose;
			// swallowing it would leave a half-written response open.
			if v == http.ErrAbortHandler {
				panic(v)
			}
			logger().Error("web: handler panicked",
				"request", local.RequestIDFrom(r.Context()),
				"method", r.Method,
				"path", r.URL.Path,
				"panic", fmt.Sprint(v),
				"stack", string(debug.Stack()),
			)
			respond(w, r, http.StatusInternalServerError, staticFragment(serverErrorHTML))
		}()

		if err := fn(w, r); err != nil {
			handleError(w, r, err)
		}
	})
}

func handleError(w http.ResponseWriter, r *http.Request, err error) {
	// Invalid and ValidationError come first: both are well-formed requests
	// carrying bad values, and either may wrap a sentinel that would otherwise
	// steer them onto a coarser status.
	var inv *invalidError
	if errors.As(err, &inv) {
		respond(w, r, http.StatusUnprocessableEntity, inv.c)
		return
	}
	var ve *local.ValidationError
	if errors.As(err, &ve) {
		respond(w, r, http.StatusUnprocessableEntity, validationFragment(ve))
		return
	}

	var me *local.MalformedError
	switch {
	case errors.Is(err, local.ErrNotFound):
		respond(w, r, http.StatusNotFound, staticFragment(notFoundHTML))
	case errors.Is(err, local.ErrForbidden):
		respond(w, r, http.StatusForbidden, staticFragment(forbiddenHTML))
	case errors.Is(err, local.ErrReadOnly):
		respond(w, r, http.StatusServiceUnavailable, staticFragment(readOnlyHTML))
	case errors.As(err, &me), errors.Is(err, local.ErrMalformedID):
		respond(w, r, http.StatusBadRequest, staticFragment(malformedHTML))
	default:
		// Nothing about the failure reaches the client: an unmapped error is by
		// definition one nobody decided how to explain, and guessing leaks
		// internals into the WebView.
		logger().Error("web: unhandled error",
			"request", local.RequestIDFrom(r.Context()),
			"method", r.Method,
			"path", r.URL.Path,
			"err", err,
		)
		respond(w, r, http.StatusInternalServerError, staticFragment(serverErrorHTML))
	}
}

// respond writes an error body. The verdict is always dispatch: nothing here
// rendered committed state, and refreshing is safer than showing data that
// silently did not update (DESIGN.md §11.3).
func respond(w http.ResponseWriter, r *http.Request, status int, c Component) {
	if err := writeComponent(w, r, status, echoDispatch, c); err != nil {
		// The error fragment itself failed. The status line is already on the
		// wire by then, so all that is left is a log line.
		logger().Error("web: writing error response failed",
			"request", local.RequestIDFrom(r.Context()),
			"status", status,
			"err", err,
		)
	}
}

// ── error fragments ─────────────────────────────────────────────────────────
//
// Progressive disclosure, per DESIGN.md §14.6: one sentence of cause, one of
// action. Identifiers and internals belong in the log and the diagnostics
// bundle, never in the WebView.

const (
	notFoundHTML = `<div class="allons-error" data-status="404">` +
		`<p>That item no longer exists.</p>` +
		`<p>Refresh the list to see what is there now.</p></div>`

	forbiddenHTML = `<div class="allons-error" data-status="403">` +
		`<p>Your role in this workspace does not permit that.</p>` +
		`<p>Ask an owner to grant you access.</p></div>`

	readOnlyHTML = `<div class="allons-error" data-status="503">` +
		`<p>The workspace is recovering and cannot accept changes yet.</p>` +
		`<p>Your data is intact; try again in a moment.</p></div>`

	malformedHTML = `<div class="allons-error" data-status="400">` +
		`<p>That request could not be read.</p>` +
		`<p>Reload the page and try again.</p></div>`

	serverErrorHTML = `<div class="allons-error" data-status="500">` +
		`<p>Something went wrong on this device.</p>` +
		`<p>Reload the page; the details are in the log.</p></div>`
)

func staticFragment(s string) Component {
	return componentFunc(func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	})
}

// validationFragment is the fallback body for a ValidationError that reached
// Handler without a component — Bind with a nil onInvalid, or a service that
// returned one directly. It carries the stable field codes as data attributes
// and no prose, because the wording of a field error belongs to the
// application's views package, not to the framework.
func validationFragment(ve *local.ValidationError) Component {
	return componentFunc(func(_ context.Context, w io.Writer) error {
		buf := getBuf()
		defer putBuf(buf)

		buf.WriteString(`<ul class="allons-errors" data-status="422">`)
		for _, f := range ve.Fields {
			buf.WriteString(`<li data-field="`)
			buf.WriteString(html.EscapeString(f.Field))
			buf.WriteString(`" data-code="`)
			buf.WriteString(html.EscapeString(f.Code))
			buf.WriteString(`"></li>`)
		}
		buf.WriteString(`</ul>`)
		_, err := w.Write(buf.Bytes())
		return err
	})
}

// ── path parameters ─────────────────────────────────────────────────────────

// ParamID reads a path parameter and parses it as an entity identifier.
//
// It returns an error rather than degrading a malformed identifier into a
// mysterious 404: one extra line in the handler, a much better failure. The
// value comes from http.Request.PathValue, which both net/http's pattern mux
// and chi populate.
func ParamID(r *http.Request, name string) (local.ID, error) {
	raw := r.PathValue(name)
	if raw == "" {
		return local.ID{}, local.Malformed("missing path parameter "+name, nil)
	}
	id, err := local.ParseID(raw)
	if err != nil {
		return local.ID{}, err
	}
	return id, nil
}

// ── logging ─────────────────────────────────────────────────────────────────

// logger resolves at call time rather than at init, so an application that
// installs its own default logger during Open is honoured by handlers built
// before that point.
func logger() *slog.Logger { return slog.Default() }
