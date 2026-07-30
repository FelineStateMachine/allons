package local

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/events"
	"github.com/FelineStateMachine/allons/local/store"
)

type workspaceImpl struct {
	pub *Workspace
	app *appImpl

	id        WorkspaceID
	name      string
	dir       string
	store     *store.DB
	clock     *Clock
	replicaID ReplicaID
	userID    UserID
	log       *slog.Logger

	// signingKey signs every operation this device authors. It is the replica
	// key: DESIGN.md §9.1 keeps a separate slot for a future split between
	// device identity and op-signing identity, and until that split exists
	// they are the same key rather than a copy of one.
	signingKey ed25519.PrivateKey

	// epochID is the compaction epoch operations are authored under. It is
	// signed into every envelope, which is what lets a peer reject an
	// operation from below its floor without consulting anybody (§12.1).
	epochID [32]byte

	// effects is the goroutine draining this workspace's outbox (§7.6). It is
	// nil until App.Start, and an application that registers no effects never
	// gets one. Atomic rather than under mu because the commit path reads it
	// on every transaction and must not queue behind a status read.
	effects atomic.Pointer[effectDispatcher]

	// repl is this workspace's replication engine and the view of the App's
	// endpoint it reads (replication.go). It is built during open and never
	// replaced, so Workspace.Sync is never nil: DESIGN.md §3.1 gives a workspace
	// "one sync engine", and an engine that appeared only after Start would make
	// every call site defend against a nil.
	repl *wsRepl

	mu      sync.RWMutex
	closed  bool
	storage diag.StorageState
	reason  string
}

// storageState is this workspace's database health. It is per workspace rather
// than per process because the filesystem layout gives each workspace its own
// SQLite file (DESIGN.md §1) — one corrupt database must not report the others
// as degraded, and one healthy one must not mask a corrupt neighbour.
func (w *workspaceImpl) storageState() (diag.StorageState, string) {
	w.mu.RLock()
	defer w.mu.RUnlock()
	return w.storage, w.reason
}

// metaKeyLastHLC is where the clock's last reading is persisted. Persisting it
// is what stops a machine whose clock jumped backwards from re-issuing
// readings it has already used (DESIGN.md §7.2).
const metaKeyLastHLC = "last_hlc"

func (a *appImpl) openWorkspaceAt(ctx context.Context, id WorkspaceID, name string, isNew bool) (*Workspace, error) {
	dir := a.workspaceDir(id)

	replica, err := loadOrCreateKey(filepath.Join(dir, "keys", "replica.key"))
	if err != nil {
		return nil, err
	}

	db, err := store.Open(ctx, store.Options{
		Path:   filepath.Join(dir, "app.db"),
		Logger: a.log.With(slog.String("workspace", id.Short())),
	})
	if err != nil {
		return nil, err
	}

	// Migrations run per workspace on first open, which is what keeps startup
	// cost proportional to what the user is looking at (DESIGN.md §3.1).
	appMigrations, err := adaptMigrations(a.cfg.Schema)
	if err != nil {
		db.Close(ctx)
		return nil, err
	}
	if _, err := db.Migrate(ctx, appMigrations); err != nil {
		db.Close(ctx)
		return nil, fmt.Errorf("local: migrate workspace %s: %w", id.Short(), err)
	}

	w := &workspaceImpl{
		app:        a,
		id:         id,
		dir:        dir,
		store:      db,
		replicaID:  replica.replicaID(),
		signingKey: replica.priv,
		userID:     a.user.userID(),
		log:        a.log.With(slog.String("workspace", id.Short())),
		storage:    diag.Healthy,
	}
	w.pub = &Workspace{impl: w}

	// The engine is built before the workspace is published, so nothing can
	// observe a workspace whose Sync() is nil. Building it touches neither the
	// network nor the log — sync.New promises that — which is what lets it happen
	// inside Open (DESIGN.md §3.1).
	repl, err := a.newRepl(w)
	if err != nil {
		db.Close(ctx)
		return nil, fmt.Errorf("local: build the sync engine for workspace %s: %w", id.Short(), err)
	}
	w.repl = repl

	if err := w.loadOrCreateRecord(ctx, name, isNew); err != nil {
		db.Close(ctx)
		return nil, err
	}

	last, err := w.loadLastHLC(ctx)
	if err != nil {
		db.Close(ctx)
		return nil, err
	}
	w.clock = NewClock(last, a.now)

	// Projections come into step before anything can query. One whose version
	// moved is holding rows computed by code that is no longer in this build, and
	// serving those is worse than the pause it costs to rebuild them
	// (DESIGN.md §7.5).
	if err := w.openProjections(ctx); err != nil {
		db.Close(ctx)
		return nil, err
	}

	// A cheap integrity probe on every open, per DESIGN.md §16.3. A failure is
	// reported through Status rather than by refusing to open: the user needs
	// a running window to be told what happened and where the file is.
	if err := db.QuickCheck(ctx); err != nil {
		w.storage = diag.Degraded
		w.reason = err.Error()
		w.log.Error("database integrity check failed",
			slog.String("path", db.Path()), slog.String("err", err.Error()))
	}

	a.mu.Lock()
	if existing, ok := a.open[id]; ok {
		// Another goroutine won the race to open this workspace. Close ours
		// and hand back theirs, so there is never a second connection pool
		// against the same file.
		a.mu.Unlock()
		db.Close(ctx)
		return existing.pub, nil
	}
	a.open[id] = w
	started, registered, policy := a.started, len(a.effects), a.effectPolicy
	autostart := a.cfg.Sync.Autostart.on()
	a.mu.Unlock()

	// A workspace opened after Start gets its dispatcher here; one opened
	// before gets it from startEffects. Either way there is exactly one per
	// workspace (DESIGN.md §7.6).
	if started && registered > 0 {
		w.startDispatcher(policy)
	}

	// The same shape for replication, and the same reason: a workspace opened
	// after Start must not be the one workspace that silently never syncs.
	if started && autostart {
		if err := a.startEngine(w); err != nil {
			// Not fatal, for the reason startReplication gives: the local
			// database is the product, and a workspace that opens without
			// replication is usable while one that refuses to open is not.
			w.log.Error("could not start replication for this workspace",
				slog.String("err", err.Error()))
		}
	}

	return w.pub, nil
}

// loadOrCreateRecord reads the workspace's own row, writing it on first open.
// The row is the authoritative name and creation record; the index outside is
// only a cache of it.
func (w *workspaceImpl) loadOrCreateRecord(ctx context.Context, name string, isNew bool) error {
	var found string
	err := w.store.Read().QueryRowContext(ctx,
		`SELECT name FROM workspaces WHERE workspace_id = ?`, w.id).Scan(&found)
	switch {
	case err == nil:
		w.name = found
		return nil
	case !errors.Is(err, sql.ErrNoRows):
		return fmt.Errorf("local: read workspace record: %w", err)
	}

	if !isNew && name == "" {
		// The directory exists but holds no workspace row. That is a
		// half-created workspace from an interrupted CreateWorkspace, not a
		// corrupt one, and naming the directory is what makes it fixable.
		return fmt.Errorf("local: workspace %s at %s has no workspace record — "+
			"it was interrupted during creation. Remove the directory to discard it",
			w.id.Short(), w.dir)
	}
	if name == "" {
		name = w.id.Short()
	}

	created := w.app.now().UnixMilli()
	err = w.store.Write(ctx, func(tx *sql.Tx) error {
		// genesis_op is empty until the operation log lands: the workspace
		// identifier already commits to what that operation will contain
		// (see newWorkspaceID), so filling the column later changes nothing
		// that anything else depends on.
		_, err := tx.ExecContext(ctx,
			`INSERT INTO workspaces (workspace_id, name, genesis_op, created_hlc, epoch_id)
			 VALUES (?, ?, ?, ?, ?)`,
			w.id, name, []byte{}, PackHLC(uint64(created), 0), make([]byte, 32))
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO local_identity (rowid_guard, user_id, replica_id, endpoint_id, device_label, created_at)
			 VALUES (1, ?, ?, ?, ?, ?)
			 ON CONFLICT (rowid_guard) DO NOTHING`,
			w.userID, w.replicaID, make([]byte, 32), deviceLabel(), created)
		return err
	})
	if err != nil {
		return fmt.Errorf("local: create workspace record: %w", err)
	}
	w.name = name
	return nil
}

func (w *workspaceImpl) loadLastHLC(ctx context.Context) (HLC, error) {
	v, ok, err := w.store.Meta(ctx, metaKeyLastHLC)
	if err != nil {
		return 0, fmt.Errorf("local: read persisted clock: %w", err)
	}
	if !ok {
		return 0, nil
	}
	n, err := strconv.ParseUint(v, 10, 64)
	if err != nil {
		// A clock reading we cannot parse is safer treated as zero than as
		// garbage: the clock will re-derive from wall time and move forward.
		w.log.Warn("persisted clock reading is unreadable, restarting from wall time",
			slog.String("value", v))
		return 0, nil
	}
	return HLC(n), nil
}

func (w *workspaceImpl) commit(ctx context.Context, fn func(tx *Tx) error) error {
	w.mu.RLock()
	closed := w.closed
	storage := w.storage
	w.mu.RUnlock()
	if closed {
		return ErrClosed
	}
	if storage == diag.Recovering {
		return ErrReadOnly
	}

	// One clock reading per transaction, so a multi-model command is a single
	// point in logical time rather than a smear across several. The reading is
	// taken before the write lock so that queueing behind another commit does
	// not stretch the gap between the reading and its use.
	hlc := w.clock.Now()

	var tx *Tx
	err := w.store.Write(ctx, func(sqlTx *sql.Tx) error {
		tx = &Tx{ctx: ctx, sqlTx: sqlTx, ws: w, hlc: hlc}
		if err := fn(tx); err != nil {
			return err
		}
		// State-derived projections refresh once, here, with everything the
		// transaction touched. The entity set is only complete now — a
		// multi-model command emits several operations and the projection wants
		// one consistent set — and it is still the same transaction, so the
		// co-transactionality DESIGN.md §7.5 promises holds either way.
		if err := tx.refreshProjections(); err != nil {
			return err
		}
		_, err := sqlTx.ExecContext(ctx,
			`INSERT INTO schema_meta (key, value) VALUES (?, ?)
			 ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
			metaKeyLastHLC, strconv.FormatUint(uint64(hlc), 10))
		return err
	})
	if err != nil {
		return err
	}

	// Change events publish after the transaction commits, never during. That
	// ordering is what guarantees a fragment refreshing on the event reads
	// durable state rather than a write that is about to roll back.
	w.publish(ctx, tx.notices)

	// Same reason, one layer down: the dispatcher reads the outbox on its own
	// connection, so waking it before the commit landed would show it nothing.
	w.wakeEffects()

	// And the same again for the network. This is the push path of
	// DESIGN.md §8.3 — the reason a keystroke on one device appears on another in
	// milliseconds instead of within one anti-entropy interval — and it is purely
	// an optimisation: nothing depends on it arriving. Only when the transaction
	// authored something, because a commit that emitted no operation has nothing
	// for a peer to want.
	if tx.emitted > 0 {
		w.repl.committed(ctx)
	}
	return nil
}

func (w *workspaceImpl) publish(ctx context.Context, notices []notice) {
	if len(notices) == 0 {
		return
	}
	origin := &events.Origin{Replica: w.replicaID.String()}
	if id := RequestIDFrom(ctx); id != "" {
		origin.Request = id
	}

	byTopic := make(map[string]*events.Detail, len(notices))
	for _, n := range notices {
		d, ok := byTopic[n.topic]
		if !ok {
			d = &events.Detail{Workspace: w.id.String(), Origin: origin}
			byTopic[n.topic] = d
		}
		for _, e := range n.entities {
			d.Entities = append(d.Entities, e.ID.String())
			d.Fields = append(d.Fields, e.Fields...)
		}
	}
	for topic, d := range byTopic {
		w.app.bus.Publish(topic, *d)
	}
}

func (w *workspaceImpl) status() diag.WorkspaceStatus {
	w.mu.RLock()
	st := diag.WorkspaceStatus{
		ID:            w.id.String(),
		Name:          w.name,
		State:         diag.Active,
		Storage:       w.storage,
		StorageReason: w.reason,
		Replication:   diag.Isolated,
		Local:         diag.LocalState{Committed: true},
	}
	w.mu.RUnlock()

	// Outside the lock: this reads the engine's live peer list and one row of the
	// durable ledger, and neither should be able to queue behind a commit
	// recording storage health (replication.go).
	w.replicationStatus(&st)
	return st
}

func (w *workspaceImpl) close(ctx context.Context) error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	w.mu.Unlock()

	w.app.mu.Lock()
	delete(w.app.open, w.id)
	w.app.mu.Unlock()

	// Replication first, for the same reason and a stronger one: an inbound batch
	// applying into a closed database would report a storage failure for what was
	// an orderly quit, and the peer that sent it would be told its operations were
	// refused when they were merely late. Idempotent, so the App's own shutdown —
	// which stops every engine before any store closes (§16.4) — leaves nothing to
	// do here.
	if w.repl != nil {
		if err := w.repl.stop(ctx); err != nil {
			w.log.Warn("the sync engine did not stop within the deadline",
				slog.String("err", err.Error()))
		}
	}

	// Before the store, always: a dispatcher recording an outcome against a
	// closed database would log a failure for work that actually succeeded,
	// and the row would then run again on the next start.
	if d := w.effects.Load(); d != nil {
		d.stop(ctx)
	}
	return w.store.Close(ctx)
}

// adaptMigrations converts the schema's migration source into the store's own
// migration type. The two are separate types on purpose: store must not import
// local, or the dependency graph in DESIGN.md §2 would cycle.
func adaptMigrations(s Schema) ([]store.Migration, error) {
	if s.Migrations == nil {
		return nil, nil
	}
	ms, err := s.Migrations.Migrations()
	if err != nil {
		return nil, fmt.Errorf("local: read application migrations: %w", err)
	}
	out := make([]store.Migration, len(ms))
	for i, m := range ms {
		name := m.Name
		if m.Draft {
			name = "draft"
		}
		out[i] = store.Migration{Number: m.Number, Name: name, SQL: m.SQL}
	}
	return out, nil
}
