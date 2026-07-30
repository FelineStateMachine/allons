//go:build dev || allons_dev

package local

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"runtime/debug"

	"github.com/FelineStateMachine/allons/local/devserve"
	"github.com/FelineStateMachine/allons/local/inspector"
)

// The developer inspector's mount (DESIGN.md §14.5).
//
// This file exists only under `-tags dev` or `-tags allons_dev`. Its counterpart,
// inspector_release.go, is the build with neither, and it names local/inspector
// nowhere — so a release binary holds no reference to the package and the linker
// drops it entirely, which is what §14.5 means by "compiles the inspector out".
//
// Two tags, because `dev` is not ours: Wails v2 claims it for its own dev server
// (internal/app/app_dev.go), and cmd/allons/dev.go already passes it. Honouring
// `dev` keeps `allons dev` working as it is documented to; honouring `allons_dev`
// gives a build a way to mount the inspector without also pulling in Wails'
// dev-mode frontend, which on darwin does not currently link. See the entry in
// docs/deferred.md.
//
// The direction of the import is the load-bearing part. local imports
// local/inspector and never the reverse: local owns /_allons/ (§11.1), so it has
// to be the side that mounts, and local/inspector therefore declares the narrow
// interface it needs instead of importing this package. That is the same shape
// DESIGN.md §2 uses for sync → transport, and it is what keeps the tagged build
// from cycling — the cycle that already bit local/web once.
//
// devSource is deliberately dumb: it hands over identity, the registries, and a
// query-only handle, and computes no answers. Every number on every panel is
// derived in local/inspector from the log, so the adapter cannot get an answer
// subtly wrong, and the panels stay testable against a real workspace rather
// than against this file.

// devKit is what buildHandler needs from the inspector: the routes and one
// middleware. It is a type rather than fields on appImpl so that the release
// build is a struct with no members and no behaviour, and neither build needs a
// conditional anywhere else.
type devKit struct {
	rec     *inspector.Recorder
	handler http.Handler

	// srv is the localhost listener, bound by App.Start and closed by App.Close
	// (devserver_dev.go). It is here rather than on appImpl because appImpl is
	// compiled into both builds and this field exists in only one of them.
	srv *devserve.Server
}

func (a *appImpl) newDevKit() devKit {
	src := &devSource{app: a}
	rec := inspector.NewRecorder(inspector.RecorderOptions{
		Now:  a.now,
		Head: a.devHead,
	})
	src.rec = rec
	a.devWatchEvents(rec)

	a.log.Info("developer inspector mounted", slog.String("at", "/_allons/dev"))
	return devKit{rec: rec, handler: inspector.Handler(src, inspector.Options{Now: a.now})}
}

// mount registers the panels. The patterns are more specific than the
// "/_allons/" prefix the framework's own routes use, so ServeMux prefers them
// without either registration knowing about the other.
func (k devKit) mount(mux *http.ServeMux) {
	mux.Handle("/_allons/dev", k.handler)
	mux.Handle("/_allons/dev/", k.handler)
}

// trace records every mutating request so the correlation chain has a request to
// correlate. It sits immediately inside requestIDMW because it reads the
// correlation id that middleware sets on the response.
func (k devKit) trace(next http.Handler) http.Handler { return k.rec.Middleware(next) }

// devHead reports the active workspace and the sequence number our next
// operation there will take, which is how the recorder attributes operations to
// a request: sequences are gapless and monotonic per (workspace, replica), so
// the range a request allocated names exactly the operations it authored.
func (a *appImpl) devHead() (string, uint64, bool) {
	ws, ok := a.active()
	if !ok {
		return "", 0, false
	}
	id := ws.ID().String()
	var next int64
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT next_seq FROM replica_seq WHERE workspace_id = ?`, ws.ID()).Scan(&next)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// No row means this replica has authored nothing yet, and Emit starts at
		// 1 (see nextSeq). Reporting 0 would attribute the first operation of the
		// process to no request at all.
		return id, 1, true
	case err != nil:
		return id, 0, false
	}
	return id, uint64(next), true
}

// devWatchEvents feeds delivered change events to the recorder.
//
// It subscribes to the bus rather than instrumenting the commit path, and the
// distinction matters for what the queues panel means: what the bus *delivers*
// after coalescing is what the UI actually reacts to, so a fragment that did not
// refresh is explained by this list and not by a list of publishes (§11.3).
//
// The goroutine ends when Bus.Close closes the subscription, which App.Close
// does — so it needs no separate shutdown path.
func (a *appImpl) devWatchEvents(rec *inspector.Recorder) {
	ch, _ := a.bus.Subscribe("")
	go func() {
		for ev := range ch {
			n := inspector.Notice{
				Topic:     ev.Topic,
				Workspace: ev.Detail.Workspace,
				Entities:  ev.Detail.Entities,
				Fields:    ev.Detail.Fields,
			}
			if o := ev.Detail.Origin; o != nil {
				n.Request, n.Replica = o.Request, o.Replica
			}
			rec.Notice(n)
		}
	}()
}

// ── the source ──────────────────────────────────────────────────────────────

type devSource struct {
	app *appImpl
	rec *inspector.Recorder
}

func (s *devSource) Process(ctx context.Context) (inspector.Process, error) {
	a := s.app
	schema := a.cfg.Schema

	p := inspector.Process{
		AppID:              a.cfg.AppID,
		DataDir:            a.dataDir,
		ALPN:               a.cfg.ALPN,
		Build:              devBuild(),
		Status:             a.status(),
		SchemaVersion:      schema.AppSchemaVersion,
		SchemaMinReadable:  schema.AppSchemaMinReadable,
		SchemaHash:         hexOf32(schema.Hash),
		VocabularyFrozenAt: VocabularyFrozenAt,
		KnownKinds:         schema.AllKnownKinds(),
	}
	if ws, ok := a.active(); ok {
		p.ActiveWorkspace = ws.ID().String()
	}

	// Implemented comes from the reducer registry rather than from
	// FrameworkVocabulary's own field, because "does this build reduce it" is a
	// property of what was linked, and the panel's whole job is to say which
	// frozen kinds this binary honours (§10.2, ROADMAP 0.1-a).
	for _, k := range FrameworkVocabulary() {
		_, implemented := a.reducers[k.Kind]
		p.Vocabulary = append(p.Vocabulary, inspector.Kind{
			Kind:        k.Kind,
			Implemented: implemented,
			Milestone:   k.Milestone,
		})
	}
	return p, nil
}

func (s *devSource) Workspaces(ctx context.Context) ([]inspector.Workspace, error) {
	a := s.app

	a.mu.RLock()
	open := make([]*workspaceImpl, 0, len(a.open))
	for _, w := range a.open {
		open = append(open, w)
	}
	activeID := a.activeID
	a.mu.RUnlock()

	reducers := make([]inspector.Reducer, 0, len(a.reducers))
	for kind, r := range a.reducers {
		reducers = append(reducers, inspector.Reducer{
			Kind:        kind,
			Introduced:  r.SchemaVersion(),
			MinReadable: r.MinReadable(),
		})
	}
	projections := make([]inspector.Projection, 0, len(a.projections))
	for _, p := range a.projections {
		projections = append(projections, inspector.Projection{
			Name:    p.Name(),
			Version: p.Version(),
			State:   isState(p),
			Op:      isOp(p),
		})
	}
	effects := make([]inspector.Effect, 0, len(a.effects))
	for _, e := range a.effects {
		effects = append(effects, inspector.Effect{
			Name:        e.Name(),
			Scope:       e.Scope().String(),
			UserVisible: e.UserVisible(),
		})
	}

	out := make([]inspector.Workspace, 0, len(open))
	for _, w := range open {
		out = append(out, inspector.Workspace{
			ID:            w.id.String(),
			Name:          w.name,
			Active:        w.id == activeID,
			Replica:       w.replicaID.String(),
			Status:        w.status(),
			Read:          w.store.Read(),
			SchemaVersion: a.cfg.Schema.AppSchemaVersion,
			Reducers:      reducers,
			Projections:   projections,
			Effects:       effects,
		})
	}
	return out, nil
}

func (s *devSource) Recorded() inspector.Recorded {
	return inspector.Recorded{
		Chains:  s.rec.Chains(),
		Notices: s.rec.Notices(),
		Dropped: s.app.bus.Dropped(),
		Reads:   s.rec.Reads(),
	}
}

// ── small helpers ───────────────────────────────────────────────────────────

// devBuild names the module version and toolchain, which is the first thing to
// establish when two replicas disagree — a mixed-version mesh is the normal case
// (§10) and "which build is this" is otherwise guesswork.
func devBuild() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	v := info.Main.Version
	if v == "" || v == "(devel)" {
		v = "devel"
	}
	return v + " " + info.GoVersion
}

// hexOf32 renders the schema hash the way §14.6's verbose form prints it. It
// goes through key32 rather than encoding/hex directly so there is one spelling
// of a 32-byte identifier in this package.
func hexOf32(h [32]byte) string { return key32(h).hex() }
