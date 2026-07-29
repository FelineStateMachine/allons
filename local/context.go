package local

import (
	"context"
	"fmt"
)

type ctxKey int

const (
	ctxWorkspace ctxKey = iota
	ctxRequestID
	ctxApp
	ctxLimits
)

// WithLimits puts an application's bounds in the request context. The App
// handler installs them on every request.
//
// They travel in the context rather than in a package-level variable because
// local/web reads them and cannot import local's App — and because a
// process-wide setter would be wrong anyway: tests, and `allons dev
// --replicas 3`, run several applications in one process, and one of them
// changing a global would silently change the others.
func WithLimits(ctx context.Context, l Limits) context.Context {
	return context.WithValue(ctx, ctxLimits, l.withDefaults())
}

// LimitsFrom returns the bounds in force for this request, or DefaultLimits
// outside one. It never returns a zero Limits, because a zero ceiling would
// reject every request rather than allowing an unbounded one.
func LimitsFrom(ctx context.Context) Limits {
	if l, ok := ctx.Value(ctxLimits).(Limits); ok {
		return l
	}
	return DefaultLimits()
}

// withApp puts the App in the request context. It is unexported because
// applications reach the App through their own handler struct; the framework
// needs it only so that package-level middleware has something to ask.
func withApp(ctx context.Context, a *App) context.Context {
	return context.WithValue(ctx, ctxApp, a)
}

// AppFrom returns the App serving this request. It is exported for middleware
// and framework routes that run before any workspace is resolved.
func AppFrom(ctx context.Context) (*App, bool) {
	a, ok := ctx.Value(ctxApp).(*App)
	return a, ok && a != nil
}

// WithWorkspace returns a context carrying the resolved workspace. The
// workspace middleware calls this; handlers call WorkspaceFrom.
func WithWorkspace(ctx context.Context, ws *Workspace) context.Context {
	return context.WithValue(ctx, ctxWorkspace, ws)
}

// WorkspaceFrom returns the workspace the request was routed to.
//
// It panics if the route was not mounted under a workspace middleware. That is
// a routing bug that must never reach a user, so it fails loudly on the first
// request rather than returning a nil that segfaults three frames later.
// web.Handler's recover turns it into a 500 with the explanation in the log.
func WorkspaceFrom(ctx context.Context) *Workspace {
	ws, ok := TryWorkspace(ctx)
	if !ok {
		panic(fmt.Sprintf("local: no workspace in context — this route is not mounted " +
			"under a workspace middleware. Mount it under the App handler's default " +
			"mux, under /w/{workspace}/, or wrap the route group with local.RequireWorkspace."))
	}
	return ws
}

// TryWorkspace is WorkspaceFrom for routes where a workspace is optional —
// a welcome screen, a join form, a diagnostics page.
func TryWorkspace(ctx context.Context) (*Workspace, bool) {
	ws, ok := ctx.Value(ctxWorkspace).(*Workspace)
	return ws, ok && ws != nil
}

// WithRequestID returns a context carrying the request correlation ID. It is
// what ties a handler, its operation, its change event, and its log lines
// together in `allons explain` (DESIGN.md §14.5).
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxRequestID, id)
}

// RequestIDFrom returns the request correlation ID, or "" outside a request.
func RequestIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(ctxRequestID).(string)
	return id
}
