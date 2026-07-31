package local

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/events"
	"github.com/FelineStateMachine/allons/local/oplog"
	"lukechampine.com/blake3"
)

type appImpl struct {
	pub     *App
	cfg     Config
	dataDir string
	log     *slog.Logger
	bus     *events.Bus
	handler http.Handler
	limits  Limits
	now     func() time.Time
	user    identity

	index *workspaceIndex

	// dev is the developer inspector's mount and, in a dev build, the localhost
	// port it is served on (DESIGN.md §14.5). Its type is declared per build:
	// inspector_dev.go and devserver_dev.go give it a recorder and a listener,
	// inspector_release.go and devserver_release.go give it no members and no
	// behaviour, so nothing outside those four files needs a conditional.
	dev devKit

	// net is the App's single sync endpoint and the demultiplexer that routes
	// inbound connections to each workspace's engine (endpoint.go). One per App,
	// not one per workspace: DESIGN.md §1 puts keys/endpoint.key beside the
	// workspaces rather than inside one, and §3.1 gives the App the endpoint and
	// the workspace the engine.
	net *netKit

	// reducers is the generated registry, built once from the schema. Nothing
	// mutates it after Open, so it needs no lock.
	reducers Reducers

	// projections is the generated read-model registry, in the name order
	// NewProjections fixed. Like reducers it is built once and never mutated,
	// and like reducers it is read on every applied operation.
	projections Projections

	// effects is the registry UseEffects installed, effectIndex the same by
	// name. Both are frozen by Start — the apply path reads them on every
	// operation without a lock, and a registry that changed under a running
	// dispatcher would decide two operations' scopes differently.
	effects      Effects
	effectIndex  map[string]Effect
	effectPolicy EffectPolicy

	mu       sync.RWMutex
	open     map[WorkspaceID]*workspaceImpl
	activeID WorkspaceID
	started  bool
	closed   bool
}

func open(ctx context.Context, cfg Config) (*App, error) {
	if cfg.AppID == "" {
		return nil, errors.New("local: Config.AppID is required — it names the data " +
			"directory and derives the sync ALPN, so two applications never collide")
	}
	if err := validateAppID(cfg.AppID); err != nil {
		return nil, err
	}

	cfg.Limits = cfg.Limits.withDefaults()
	cfg.Sync = cfg.Sync.withDefaults()
	if cfg.ALPN == "" {
		cfg.ALPN = cfg.AppID + "/sync/1"
	}
	if cfg.Bootstrap == nil {
		cfg.Bootstrap = AutoWorkspace("Personal")
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}

	dataDir := cfg.DataDir
	if dataDir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return nil, fmt.Errorf("local: no config directory and Config.DataDir is unset: %w", err)
		}
		dataDir = filepath.Join(base, cfg.AppID)
	}
	abs, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("local: resolve data directory %s: %w", dataDir, err)
	}
	dataDir = abs
	cfg.DataDir = dataDir

	for _, sub := range []string{"keys", "blobs/tmp", "logs", "workspaces"} {
		if err := os.MkdirAll(filepath.Join(dataDir, sub), 0o700); err != nil {
			return nil, fmt.Errorf("local: create %s: %w", filepath.Join(dataDir, sub), err)
		}
	}

	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	log = log.With(slog.String("app", cfg.AppID))
	cfg.Logger = log

	user, err := loadOrCreateKey(filepath.Join(dataDir, "keys", "user.key"))
	if err != nil {
		return nil, err
	}

	// The endpoint key is read here and used at Start: DESIGN.md §3.1 requires
	// Open to touch no network, and §9.1 puts the key in keys/endpoint.key. It
	// exists after the first Open even in a build that can never bind a socket,
	// which is what keeps the endpoint identity — and therefore every ticket
	// already shared — stable across a rebuild that adds networking.
	endpointSecret, err := loadEndpointKey(dataDir)
	if err != nil {
		return nil, err
	}

	indexPath := filepath.Join(dataDir, "workspaces", "index.json")
	index, err := loadIndex(indexPath)
	if err != nil {
		// A corrupt index is a cache problem, not a data problem: everything in
		// it is recoverable by scanning the directory. Rebuild and say so,
		// rather than refusing to start over a file that holds no truth.
		log.Warn("workspace index unreadable, rebuilding from disk",
			slog.String("path", indexPath), slog.String("err", err.Error()))
		index, err = rebuildIndex(indexPath, filepath.Join(dataDir, "workspaces"))
		if err != nil {
			return nil, err
		}
	}

	// The framework's own reducers join the application's here, once, and a
	// collision refuses to start rather than letting either side win quietly.
	// See Schema.reducerRegistry for why the union lives on appImpl and not on
	// the Schema value the application handed over.
	reducers, err := cfg.Schema.reducerRegistry()
	if err != nil {
		return nil, err
	}

	a := &appImpl{
		cfg:         cfg,
		dataDir:     dataDir,
		log:         log,
		limits:      cfg.Limits,
		now:         cfg.Clock,
		user:        user,
		index:       index,
		open:        make(map[WorkspaceID]*workspaceImpl),
		reducers:    reducers,
		projections: cfg.Schema.Projections,
		bus: events.NewBus(events.Options{
			Now: cfg.Clock,
		}),
	}
	app := &App{impl: a}
	a.pub = app
	// Before any workspace opens, because opening one builds its engine and the
	// engine's transport is a view onto this.
	a.net = newNetKit(a, endpointSecret)

	// Restore the previously active workspace before Bootstrap runs, so that
	// AutoWorkspace does not create a second "Personal" on every launch.
	if id, ok := index.activeID(); ok && index.has(id) {
		if _, err := a.openWorkspace(ctx, id); err != nil {
			// A workspace that will not open must not prevent the application
			// from starting — the user needs a running window to see the
			// error and switch away from it.
			log.Error("could not reopen the active workspace",
				slog.String("workspace", id.Short()), slog.String("err", err.Error()))
		} else {
			a.mu.Lock()
			a.activeID = id
			a.mu.Unlock()
		}
	}

	// Effects come from the schema, alongside reducers and projections, because
	// all three are generated from the author's directories (DESIGN.md §5.1).
	// UseEffects remains for a hand-written effect an application installs
	// itself, and for tests.
	if len(cfg.Schema.Effects) > 0 {
		if err := a.useEffects(cfg.Schema.Effects, cfg.EffectPolicy); err != nil {
			return nil, err
		}
	}

	if _, err := cfg.Bootstrap.bootstrap(app); err != nil {
		return nil, err
	}

	a.handler = a.buildHandler()
	return app, nil
}

// validateAppID enforces the reverse-DNS shape, because AppID becomes a
// directory name and an ALPN string. A stray separator would put the data
// directory somewhere the user did not expect, and an empty label would make
// two different applications negotiate the same protocol.
func validateAppID(id string) error {
	const advice = "\n  Use reverse-DNS, e.g. \"dev.example.notes\"."
	if strings.ContainsAny(id, `/\ `+"\t\n") || strings.Contains(id, "..") {
		return fmt.Errorf("local: AppID %q contains a path separator or whitespace."+advice, id)
	}
	labels := strings.Split(id, ".")
	if len(labels) < 2 {
		return fmt.Errorf("local: AppID %q has no dot."+advice, id)
	}
	for _, l := range labels {
		if l == "" {
			return fmt.Errorf("local: AppID %q has an empty label."+advice, id)
		}
	}
	return nil
}

func (a *appImpl) start(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return ErrClosed
	}
	if a.started {
		a.mu.Unlock()
		return nil
	}
	a.started = true
	a.mu.Unlock()

	// Effects first: one dispatcher per open workspace (§7.6), which is also
	// where an outbox left mid-flight by a crash is recovered. Before the
	// network, because the first operation a peer hands us can queue an effect,
	// and a dispatcher that started afterwards would leave that row waiting for
	// the next launch.
	a.startEffects()

	// Then the endpoint and one engine per open workspace (§3.1's "Start starts
	// endpoint + accept loop"). Off if the application asked for that; a
	// failure to bind is logged and never fatal — see startReplication for why
	// this and the dev listener below answer that question differently.
	if a.cfg.Sync.Autostart.on() {
		a.startReplication(ctx)
	}

	// Last, and only in a dev build: the localhost port the inspector is reached
	// on (DESIGN.md §14.5, §17). Binding after the dispatchers are up means the
	// first request the port answers sees a fully started application rather than
	// half of one.
	//
	// A bind failure fails Start. The alternative is worse in both directions: a
	// port that `allons dev` reserved and something else holds would make the
	// ready line advertise an address this process does not own, and `allons
	// inspect` would then report on whatever does own it. It is a no-op with no
	// error path in a release build (devserver_release.go).
	if err := a.dev.listen(a); err != nil {
		return err
	}

	a.log.Info("started", slog.String("data_dir", a.dataDir))
	return nil
}

func (a *appImpl) close(ctx context.Context) error {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil
	}
	a.closed = true
	open := make([]*workspaceImpl, 0, len(a.open))
	for _, w := range a.open {
		open = append(open, w)
	}
	a.open = map[WorkspaceID]*workspaceImpl{}
	a.mu.Unlock()

	// Bounded overall: a desktop application that hangs on quit is worse than
	// one that skips a checkpoint (DESIGN.md §16.4).
	ctx, cancel := context.WithTimeout(ctx, a.limits.ShutdownTimeout)
	defer cancel()

	// "Stop accepting HTTP" is the first step of §16.4's order, and in a dev build
	// there is a real socket to stop accepting on. It also unlinks the recorded
	// inspector address, so an orderly quit leaves nothing behind for `allons
	// inspect` to mistake for a crashed replica (devserver_dev.go). A no-op in a
	// release build.
	var errs []error
	if err := a.dev.stop(ctx); err != nil {
		errs = append(errs, err)
	}

	// Then replication, which is §16.4's next two steps in its order: stop the
	// accept loop and let each session say Bye and collect outstanding ACKs
	// (bounded, syncDrainBudget), then close the endpoint so peers see a
	// deliberate close rather than a timeout. Before the effect dispatchers and
	// long before the stores close, because an engine still applying a batch into
	// a closed database would log a storage failure for an orderly quit.
	if err := a.stopReplication(ctx, open); err != nil {
		errs = append(errs, err)
	}

	// Effects next, and all of them in parallel: each dispatcher gets a short
	// grace period to finish what is in flight, and serializing those grace
	// periods across workspaces would spend the whole deadline on the first
	// two. Anything still running is cancelled and recovered on the next start
	// — that is what the outbox is for.
	a.stopEffects(ctx, open)

	for _, w := range open {
		if err := w.close(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	a.bus.Close()
	return errors.Join(errs...)
}

func (a *appImpl) workspaces() []WorkspaceRef {
	activeID, _ := a.index.activeID()
	entries := a.index.list()
	refs := make([]WorkspaceRef, 0, len(entries))
	for _, e := range entries {
		name := e.Name
		// An open workspace knows its own name authoritatively; the index may
		// be stale after a rebuild.
		a.mu.RLock()
		if w, ok := a.open[e.ID]; ok {
			name = w.name
		}
		a.mu.RUnlock()
		refs = append(refs, WorkspaceRef{ID: e.ID, Name: name, Active: e.ID == activeID})
	}
	return refs
}

func (a *appImpl) workspaceDir(id WorkspaceID) string {
	return filepath.Join(a.dataDir, "workspaces", id.String())
}

// newWorkspaceID derives the identifier a genesis operation will hash to, so
// that the value does not change when the operation log lands in the next
// milestone. Deriving it from the creating replica and the creation instant
// rather than from randomness means two devices cannot mint the same
// workspace, and the identifier stays verifiable against its genesis.
func newWorkspaceID(creator ReplicaID, created HLC, name string) WorkspaceID {
	h := blake3.New(32, nil)
	h.Write([]byte("allons.workspace.genesis.v1"))
	h.Write(creator[:])
	var buf [8]byte
	for i := range buf {
		buf[i] = byte(uint64(created) >> (56 - 8*i))
	}
	h.Write(buf[:])
	h.Write([]byte(name))

	var id WorkspaceID
	copy(id[:], h.Sum(nil))
	return id
}

func (a *appImpl) createWorkspace(ctx context.Context, name string) (*Workspace, error) {
	if name == "" {
		return nil, errors.New("local: workspace name is required")
	}
	a.mu.RLock()
	closed := a.closed
	a.mu.RUnlock()
	if closed {
		return nil, ErrClosed
	}

	// The replica key is per workspace (DESIGN.md §9.1), so it has to exist
	// before the identifier that depends on it.
	tmpID := NewID()
	stagingDir := filepath.Join(a.dataDir, "workspaces", ".new-"+tmpID.String())
	replica, err := loadOrCreateKey(filepath.Join(stagingDir, "keys", "replica.key"))
	if err != nil {
		return nil, err
	}

	created := PackHLC(uint64(a.now().UnixMilli()), 0)
	id := newWorkspaceID(replica.replicaID(), created, name)
	dir := a.workspaceDir(id)

	if _, err := os.Stat(dir); err == nil {
		os.RemoveAll(stagingDir)
		return nil, fmt.Errorf("local: workspace %s already exists at %s", id.Short(), dir)
	}
	if err := os.Rename(stagingDir, dir); err != nil {
		os.RemoveAll(stagingDir)
		return nil, fmt.Errorf("local: create workspace directory %s: %w", dir, err)
	}

	w, err := a.openWorkspaceAt(ctx, id, name, true)
	if err != nil {
		return nil, err
	}

	// The workspace's first operation founds it. Before the index entry, and
	// before this function returns, because nothing that can author an
	// application operation may run first: the founding grant is only a founding
	// grant at `seq == 1`, and a workspace whose creator holds no capability
	// cannot write at all (DESIGN.md §7.4 step 5).
	if err := foundWorkspace(ctx, w.impl); err != nil {
		// Undo the creation rather than hand back a workspace that will
		// quarantine everything its owner writes. Leaving the directory would
		// leave something that cannot be repaired by reopening it: operation 1
		// is claimed once per replica per workspace, so a second attempt at
		// founding is not a founding at all.
		_ = w.impl.close(ctx)
		_ = os.RemoveAll(dir)
		return nil, err
	}

	if err := a.index.add(indexEntry{ID: id, Name: name, CreatedAt: a.now().UnixMilli()}); err != nil {
		return nil, err
	}
	a.log.Info("workspace created",
		slog.String("workspace", id.Short()), slog.String("name", name))
	return w, nil
}

// foundWorkspace emits the self-signed `auth.grant` that makes the creating
// replica this workspace's first owner: ROADMAP decision 3, and the root of the
// trust chain DESIGN.md §9.1's capability row has to start somewhere.
//
// It is a real operation — signed, logged, reduced, replicable — and it is
// authorized by exactly the rule every other operation is authorized by. There
// is no "there are no members yet" branch here or in local/auth: the grant is
// admitted because auth.Authorize's genesis rule recognises a self-signed
// certificate on operation 1 whose author is its own subject, which is a
// property of these bytes and not of the workspace's emptiness (see
// authorizeGenesis). That is why this can go through tx.emitAny — the same
// signing, logging and reducing path a note update takes — rather than writing
// a membership row behind the pipeline's back.
//
// Three zeroes, each deliberate and each learned on the upgrade path
// (0002_identity.sql says the same three things about the row it synthesizes):
//
//   - The certificate's not_before is zero, so the capability covers every
//     operation this replica will ever author, including any whose HLC sorts
//     below the grant's own. A window opening at "now" would leave the
//     workspace's own past unauthorized the moment a clock reading moved
//     backwards, and would make §9.4's re-evaluation quarantine it.
//   - not_after is zero, which is no expiry. §9.4's 90-day default is a
//     capability "renewed automatically while healthy" and nothing renews
//     anything (DESIGN specifies no renewal mechanism). An expiring owner with
//     nobody above them to re-grant is a workspace that locks its own owner out
//     on a timer.
//   - The grant carries no expiry for the same reason.
//
// The difference from the migration's row is the whole point of doing it here:
// that one is synthesized locally and never replicates, because there is no
// envelope to replicate. This one is an operation, so a peer that receives it
// arrives at the same membership view this replica has.
func foundWorkspace(ctx context.Context, w *workspaceImpl) error {
	cert := auth.Cert{
		Workspace:   oplog.WorkspaceID(w.id),
		Subject:     auth.SubjectKey(w.replicaID),
		SubjectUser: auth.UserID(w.userID),
		Role:        auth.RoleOwner,
	}
	if err := cert.Sign(w.signingKey); err != nil {
		return fmt.Errorf("local: sign the founding capability for workspace %s: %w", w.id.Short(), err)
	}
	g := auth.Grant{
		Subject:     auth.SubjectKey(w.replicaID),
		SubjectUser: auth.UserID(w.userID),
		Role:        auth.RoleOwner,
		IssuerCert:  cert.Marshal(),
	}
	if err := w.commit(ctx, func(tx *Tx) error {
		_, err := tx.emitAny(KindAuthGrant, g.Marshal())
		return err
	}); err != nil {
		return fmt.Errorf("local: found workspace %s: %w", w.id.Short(), err)
	}
	return nil
}

func (a *appImpl) openWorkspace(ctx context.Context, id WorkspaceID) (*Workspace, error) {
	if id.IsZero() {
		return nil, fmt.Errorf("local: %w: zero workspace id", ErrNotFound)
	}
	a.mu.RLock()
	w, ok := a.open[id]
	closed := a.closed
	a.mu.RUnlock()
	if closed {
		return nil, ErrClosed
	}
	if ok {
		return w.pub, nil
	}
	if _, err := os.Stat(a.workspaceDir(id)); err != nil {
		return nil, fmt.Errorf("local: %w: workspace %s", ErrNotFound, id.Short())
	}
	return a.openWorkspaceAt(ctx, id, "", false)
}

func (a *appImpl) leaveWorkspace(ctx context.Context, id WorkspaceID) error {
	a.mu.Lock()
	w, ok := a.open[id]
	delete(a.open, id)
	wasActive := a.activeID == id
	if wasActive {
		a.activeID = WorkspaceID{}
	}
	a.mu.Unlock()

	if ok {
		if err := w.close(ctx); err != nil {
			return err
		}
	}
	if err := a.index.remove(id); err != nil {
		return err
	}
	if err := os.RemoveAll(a.workspaceDir(id)); err != nil {
		return fmt.Errorf("local: remove workspace directory: %w", err)
	}
	a.bus.Publish(TopicWorkspaceChanged, events.Detail{})
	a.log.Info("workspace left", slog.String("workspace", id.Short()))
	return nil
}

func (a *appImpl) active() (*Workspace, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	if a.activeID.IsZero() {
		return nil, false
	}
	w, ok := a.open[a.activeID]
	if !ok {
		return nil, false
	}
	return w.pub, true
}

func (a *appImpl) setActive(ctx context.Context, id WorkspaceID) error {
	ws, err := a.openWorkspace(ctx, id)
	if err != nil {
		return err
	}
	a.mu.Lock()
	a.activeID = id
	a.mu.Unlock()

	if err := a.index.setActive(id); err != nil {
		return err
	}
	// The bridge filters every change event on the active workspace, so this
	// is what re-points it (DESIGN.md §11.3). Publishing it after the switch
	// rather than before means a fragment refreshing on the event reads the
	// new workspace, not the old one.
	a.bus.Publish(TopicWorkspaceChanged, events.Detail{Workspace: ws.ID().String()})
	return nil
}

func (a *appImpl) status() diag.Status {
	// The lock covers the maps and nothing else. Both halves below read a
	// database and a live engine, and holding a.mu across those would make a
	// status page able to delay opening a workspace.
	a.mu.RLock()
	active := a.open[a.activeID]
	open := make([]*workspaceImpl, 0, len(a.open))
	for _, w := range a.open {
		open = append(open, w)
	}
	a.mu.RUnlock()

	// Local is the state that carries the claim that matters, and it is true with
	// no peers at all: "saved on this device" is what DESIGN.md rule 1 promises
	// and it never depends on the network.
	st := diag.Status{
		Network:        a.networkState(open),
		Replication:    diag.Isolated,
		Storage:        diag.Healthy,
		Workspace:      diag.Active,
		Local:          diag.LocalState{Committed: true},
		PartialTotal:   1,
		PartialCurrent: 1,
	}
	if active != nil {
		// Replication is reported for the workspace the window is displaying,
		// because "2 of 3 devices up to date" is a claim about one workspace's
		// members and summing several would be a number about nothing.
		ws := active.status()
		st.Storage = ws.Storage
		st.StorageReason = ws.StorageReason
		st.Workspace = ws.State
		st.Replication = ws.Replication
		st.Peers = ws.Peers
		st.PartialCurrent, st.PartialTotal = ws.PartialCurrent, ws.PartialTotal
	}
	return st
}
