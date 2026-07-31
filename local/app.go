package local

import (
	"context"
	"net/http"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/events"
)

// App is a container. It owns the data directory, the event bus, the HTTP
// handler, and (from v0.1.0) the iroh endpoint and the blob store. It owns no
// domain state — that lives in workspaces, one SQLite database each.
//
// Open never touches the network; Start is separable so that tests, the CLI,
// and headless operation all share one code path.
type App struct { /* see app_impl.go */
	impl *appImpl
}

// WorkspaceRef is the cheap description of a workspace: enough to render a
// switcher without opening the database.
type WorkspaceRef struct {
	ID     WorkspaceID
	Name   string
	Active bool
}

// Open loads keys, prepares the data directory, applies framework migrations,
// runs the configured Bootstrap, and builds the application's handler. It does
// not start the network.
func Open(ctx context.Context, cfg Config) (*App, error) { return open(ctx, cfg) }

// Start starts the endpoint and the accept loop. At v0.0.x there is no
// networking, so it starts the per-workspace effect dispatchers and returns.
func (a *App) Start(ctx context.Context) error { return a.impl.start(ctx) }

// Handler returns the HTTP handler to give to the Wails asset server. It
// mounts the framework's own routes, the application's routes under both the
// active-workspace and the explicit /w/{workspace}/ forms, and the middleware
// chain (DESIGN.md §11.1).
func (a *App) Handler() http.Handler { return a.impl.handler }

// Close drains, checkpoints, and closes everything, bounded by
// Limits.ShutdownTimeout. A desktop application that hangs on quit is worse
// than one that skips a checkpoint.
func (a *App) Close(ctx context.Context) error { return a.impl.close(ctx) }

// Workspaces lists every workspace this device belongs to.
func (a *App) Workspaces() []WorkspaceRef { return a.impl.workspaces() }

// CreateWorkspace creates a new workspace and opens it. It does not make it
// active — call SetActive for that, so that creating a workspace in the
// background never yanks the window the user is looking at.
func (a *App) CreateWorkspace(ctx context.Context, name string) (*Workspace, error) {
	return a.impl.createWorkspace(ctx, name)
}

// OpenWorkspace opens an existing workspace, running its migrations on first
// open. Workspaces open lazily so that startup cost is proportional to what
// the user is looking at rather than to how many workspaces they belong to.
func (a *App) OpenWorkspace(ctx context.Context, id WorkspaceID) (*Workspace, error) {
	return a.impl.openWorkspace(ctx, id)
}

// JoinWorkspace redeems an invitation (DESIGN.md §3.1, §9.5).
//
// It validates the invitation from its own bytes — the admin's signature, the
// derivation of the id, the delegation rule, the secret half, and expiry — and
// then redeems it into the workspace it names. Redeeming is [Workspace.Enroll]:
// an `auth.enroll` signed by this device's replica key and by the invitation's
// private key, which is §9.5's mechanism and needs no admin online. When it
// returns without error this device holds the workspace and is a member of it,
// at the role the invitation confers.
//
// Joining twice emits nothing the second time. A device that already holds a
// capability in the workspace gets the workspace back unchanged: a re-join is
// not a role change — that is [Workspace.Grant] — and a second redemption would
// spend another of §9.5's advisory uses for nothing.
//
// # What it cannot do
//
// It cannot obtain a workspace this device does not already hold. For that case
// it returns [ErrNoSnapshotJoin], having created nothing on disk. The cycle that
// makes it impossible is set out in local/join.go; the short form is that the
// enrollment cannot even be *authored* into an empty log, because the issuing
// admin holds no capability there, and the log cannot be fetched, because the
// session that would carry it is refused to a device that is not yet a member.
// DESIGN.md §18 phase 4's snapshot-first join is the mechanism that breaks it
// and it is not in this build.
//
// It also does not dial the address the invitation carries, and that is a
// decision rather than an omission — see local/join.go's joinWorkspace for the
// defect it is avoiding.
func (a *App) JoinWorkspace(ctx context.Context, invite auth.Invite) (*Workspace, error) {
	return a.impl.joinWorkspace(ctx, invite)
}

// LeaveWorkspace closes the workspace and unlinks its database file.
func (a *App) LeaveWorkspace(ctx context.Context, id WorkspaceID) error {
	return a.impl.leaveWorkspace(ctx, id)
}

// Active returns the workspace the window is displaying. The bool is false on
// first launch under a Bootstrap that does not create one.
func (a *App) Active() (*Workspace, bool) { return a.impl.active() }

// SetActive opens the workspace, makes it active, and re-points the event
// bridge's workspace filter. It returns an error for an unknown workspace, a
// corrupt database, or a failed migration, so a switcher can report why
// instead of silently showing an empty list.
func (a *App) SetActive(ctx context.Context, id WorkspaceID) error {
	return a.impl.setActive(ctx, id)
}

// Events is the change bus. Publishing is coalesced (DESIGN.md §11.3).
func (a *App) Events() *events.Bus { return a.impl.bus }

// Status is the five-part diagnostic model. The UI must never collapse these
// into a single green dot (DESIGN.md §14.1).
func (a *App) Status() diag.Status { return a.impl.status() }

// Schema returns the descriptor this application was opened with.
func (a *App) Schema() Schema { return a.impl.cfg.Schema }

// DataDir returns the resolved storage location, which is what `allons
// inspect` and every error message about the database should name.
func (a *App) DataDir() string { return a.impl.dataDir }

// Config returns the resolved configuration, defaults filled in.
func (a *App) Config() Config { return a.impl.cfg }
