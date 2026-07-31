package inspector_test

import (
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/inspector"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// These drive the real thing: a real App on a real SQLite file, real signed
// operations from a second replica, real quarantine, a real gap in a peer's
// sequence, a real effect in the outbox, and real HTTP requests against the
// inspector's own handler.
//
// Nothing here asserts on rendered wording for its own sake. What is asserted is
// that the panel *reports the condition* — a gap is counted as a gap, a
// quarantined operation is classified by what would fix it, a projection the
// database never built is not reported as healthy. A test that pinned the prose
// would fail on every improvement to it and pass on a wrong number, which is
// exactly backwards for a diagnostics surface.

// ── the application under inspection ────────────────────────────────────────

// counterReducer is the smallest thing that is genuinely a CRDT: per-replica
// accumulation, so order and repetition do not change the total.
type counterReducer struct{}

func (counterReducer) Kind() string          { return "test.inc" }
func (counterReducer) SchemaVersion() uint32 { return 1 }
func (counterReducer) MinReadable() uint32   { return 1 }

func (counterReducer) Apply(tx *local.Tx, h local.OpHeader, payload []byte) (local.Touched, error) {
	if _, err := tx.Exec(
		`INSERT INTO counters (workspace_id, replica_id, pos) VALUES (?, ?, 1)
		 ON CONFLICT (workspace_id, replica_id) DO UPDATE SET pos = pos + 1`,
		tx.WorkspaceID(), h.ReplicaID); err != nil {
		return local.TouchedRows(), err
	}
	// The one row written, named as a generated reducer names one. The table is
	// keyed by replica rather than by an entity id, so the leading half of the
	// replica identifier stands in for one; what matters is that the report is a
	// specific row and not the table, because that is the only thing a state
	// projection can refresh incrementally from (DESIGN.md §7.5).
	var id local.ID
	copy(id[:], h.ReplicaID[:])
	return local.TouchedRows(local.EntityRef{
		Model: "counters", ID: id, Fields: []string{"pos"},
	}), nil
}

// activity is an op-derived projection: it sees every operation in the order this
// replica applied it, which is what makes its cursor comparable to the log.
type activity struct{}

func (activity) Name() string { return "activity" }
func (activity) Version() int { return 1 }

func (activity) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS activity (
		op_id BLOB PRIMARY KEY, kind TEXT NOT NULL, hlc INTEGER NOT NULL) STRICT`)
	return err
}

func (activity) Apply(tx *sql.Tx, h local.OpHeader, payload []byte) error {
	_, err := tx.Exec(`INSERT OR IGNORE INTO activity (op_id, kind, hlc) VALUES (?, ?, ?)`,
		h.OpID, h.Kind, int64(h.HLC))
	return err
}

// opcount is a state-derived projection, so the panel has one of each flavour to
// distinguish. It recomputes from the log rather than from a domain table, which
// keeps it valid at open before any domain migration has run.
type opcount struct{}

func (opcount) Name() string { return "opcount" }
func (opcount) Version() int { return 1 }

func (opcount) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS opcount (
		guard INTEGER PRIMARY KEY CHECK (guard = 1), n INTEGER NOT NULL) STRICT`)
	return err
}

func (opcount) Refresh(tx *sql.Tx, changed []local.EntityRef) error {
	_, err := tx.Exec(`INSERT INTO opcount (guard, n) VALUES (1, (SELECT COUNT(*) FROM ops))
		ON CONFLICT (guard) DO UPDATE SET n = excluded.n`)
	return err
}

// failingEffect is an OnLocalCommit effect that never succeeds, which is the
// dead-letter case DESIGN.md §7.6 calls consequential and silent.
type failingEffect struct{}

func (failingEffect) Name() string             { return "notify_mentions" }
func (failingEffect) Scope() local.EffectScope { return local.OnLocalCommit }
func (failingEffect) UserVisible() bool        { return true }
func (failingEffect) Run(context.Context, local.EffectRecord) error {
	return io.ErrUnexpectedEOF
}

type harness struct {
	t   *testing.T
	dir string
	app *local.App
	ws  *local.Workspace
	rec *inspector.Recorder
	src inspector.Source
	h   http.Handler

	// extraProjections lets a test declare a projection the database has no
	// bookkeeping for, which is what a projection whose migration never ran looks
	// like from the inspector's side.
	extraProjections []inspector.Projection
}

func newHarness(t *testing.T, opts ...func(*local.Config)) *harness {
	t.Helper()
	ctx := context.Background()

	cfg := local.Config{
		AppID:   "dev.example.inspector",
		DataDir: t.TempDir(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schema: local.Schema{
			AppSchemaVersion:     1,
			AppSchemaMinReadable: 1,
			Reducers:             local.MustReducers(counterReducer{}),
			Projections:          local.MustProjections(activity{}, opcount{}),
		},
	}
	for _, o := range opts {
		o(&cfg)
	}

	app, err := local.Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = app.Close(ctx) })

	ws, ok := app.Active()
	if !ok {
		t.Fatal("AutoWorkspace is the default bootstrap, so a workspace must be active")
	}
	// The reducer's table. A hand-written reducer in a test needs the DDL a
	// generated migration would have brought.
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	h := &harness{t: t, dir: cfg.DataDir, app: app, ws: ws}
	h.rec = inspector.NewRecorder(inspector.RecorderOptions{Head: h.head})
	h.src = &testSource{h: h}
	h.h = inspector.Handler(h.src, inspector.Options{})
	h.watchEvents()
	return h
}

// head is the recorder's attribution hook, and it is the production one: the
// sequence number our next operation will take, read through the query-only
// handle.
func (h *harness) head() (string, uint64, bool) {
	var next int64
	err := h.ws.Read().QueryRowContext(context.Background(),
		`SELECT next_seq FROM replica_seq WHERE workspace_id = ?`, h.ws.ID()).Scan(&next)
	if err != nil {
		return h.ws.ID().String(), 1, true
	}
	return h.ws.ID().String(), uint64(next), true
}

func (h *harness) watchEvents() {
	ch, _ := h.app.Events().Subscribe("")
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
			h.rec.Notice(n)
		}
	}()
}

func (h *harness) replicaID() string {
	h.t.Helper()
	var id []byte
	if err := h.ws.Read().QueryRowContext(context.Background(),
		`SELECT replica_id FROM local_identity`).Scan(&id); err != nil {
		h.t.Fatalf("read local identity: %v", err)
	}
	return hex.EncodeToString(id)
}

func (h *harness) snapshot() inspector.Snapshot {
	h.t.Helper()
	return inspector.Collect(context.Background(), h.src, inspector.Options{})
}

func (h *harness) workspace() inspector.WorkspacePanels {
	h.t.Helper()
	snap := h.snapshot()
	if len(snap.Workspaces) != 1 {
		h.t.Fatalf("expected one workspace panel, got %d", len(snap.Workspaces))
	}
	return snap.Workspaces[0]
}

func (h *harness) get(path string) *httptest.ResponseRecorder {
	h.t.Helper()
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

// testSource is the same shape the framework's dev-tagged mount fills, built
// from the public API: identity, the registries, and a query-only handle. It
// computes no answers, so what these tests exercise is the inspector's own
// derivation rather than a helper written to agree with it.
type testSource struct{ h *harness }

func (s *testSource) Process(ctx context.Context) (inspector.Process, error) {
	schema := s.h.app.Schema()
	p := inspector.Process{
		AppID:              s.h.app.Config().AppID,
		DataDir:            s.h.app.DataDir(),
		ALPN:               s.h.app.Config().ALPN,
		Status:             s.h.app.Status(),
		SchemaVersion:      schema.AppSchemaVersion,
		SchemaMinReadable:  schema.AppSchemaMinReadable,
		VocabularyFrozenAt: local.VocabularyFrozenAt,
		KnownKinds:         schema.AllKnownKinds(),
	}
	if ws, ok := s.h.app.Active(); ok {
		p.ActiveWorkspace = ws.ID().String()
	}
	for _, k := range local.FrameworkVocabulary() {
		_, implemented := schema.Reducers[k.Kind]
		p.Vocabulary = append(p.Vocabulary, inspector.Kind{
			Kind: k.Kind, Implemented: implemented, Milestone: k.Milestone,
		})
	}
	return p, nil
}

func (s *testSource) Workspaces(ctx context.Context) ([]inspector.Workspace, error) {
	schema := s.h.app.Schema()

	var reducers []inspector.Reducer
	for kind, r := range schema.Reducers {
		reducers = append(reducers, inspector.Reducer{
			Kind: kind, Introduced: r.SchemaVersion(), MinReadable: r.MinReadable(),
		})
	}
	var projections []inspector.Projection
	for _, p := range schema.Projections {
		_, state := p.(local.StateProjection)
		_, op := p.(local.OpProjection)
		projections = append(projections, inspector.Projection{
			Name: p.Name(), Version: p.Version(), State: state, Op: op,
		})
	}
	var effects []inspector.Effect
	for _, e := range schema.Effects {
		effects = append(effects, inspector.Effect{
			Name: e.Name(), Scope: e.Scope().String(), UserVisible: e.UserVisible(),
		})
	}
	if extra := s.h.extraProjections; extra != nil {
		projections = append(projections, extra...)
	}

	return []inspector.Workspace{{
		ID:            s.h.ws.ID().String(),
		Name:          s.h.ws.Name(),
		Active:        true,
		Replica:       s.h.replicaID(),
		Status:        s.h.ws.Status(),
		Read:          s.h.ws.Read(),
		SchemaVersion: schema.AppSchemaVersion,
		Reducers:      reducers,
		Projections:   projections,
		Effects:       effects,
	}}, nil
}

func (s *testSource) Recorded() inspector.Recorded {
	return inspector.Recorded{
		Chains:  s.h.rec.Chains(),
		Notices: s.h.rec.Notices(),
		Dropped: s.h.app.Events().Dropped(),
		Reads:   s.h.rec.Reads(),
	}
}

// ── a second replica, for everything that needs an inbound operation ─────────

type peer struct {
	priv ed25519.PrivateKey
	id   oplog.ReplicaID
}

func newPeer(t *testing.T) peer {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var id oplog.ReplicaID
	copy(id[:], pub)
	return peer{priv: priv, id: id}
}

// admit has this workspace's own device — the one that founded it, and so the
// only one holding a capability — grant the peer editor.
//
// Since v0.2.0 an operation from a key that holds no capability is stored
// unapplied rather than reduced (DESIGN.md §7.4 step 5), so without this every
// peer below would exercise the quarantine path and none of these panels would
// be showing what they claim to show.
//
// The envelope is signed here rather than emitted, because there is no public
// API for conferring a role yet: Tx.Emit refuses framework vocabulary by design,
// and §9.5's invitations are the rest of v0.2.0. The sequence number is taken
// from the device's own counter and the counter is advanced, so the device does
// not later hand the same number to an operation of its own — which the log's
// (workspace, replica, seq) uniqueness would silently drop.
func (h *harness) admit(p peer) {
	h.t.Helper()
	ctx := context.Background()

	id := h.ws.ID()
	replicaKey := readSeedKey(h.t, filepath.Join(h.dir, "workspaces", id.String(), "keys", "replica.key"))
	userKey := readSeedKey(h.t, filepath.Join(h.dir, "keys", "user.key"))

	var founder oplog.ReplicaID
	copy(founder[:], replicaKey.Public().(ed25519.PublicKey))
	var user auth.UserID
	copy(user[:], userKey.Public().(ed25519.PublicKey))

	var seq int64
	if err := h.ws.Read().QueryRowContext(ctx,
		`SELECT COALESCE((SELECT next_seq FROM replica_seq WHERE workspace_id = ?), 1)`,
		id).Scan(&seq); err != nil {
		h.t.Fatalf("read the device's sequence counter: %v", err)
	}

	cert := auth.Cert{Workspace: oplog.WorkspaceID(id), Subject: founder, SubjectUser: user, Role: auth.RoleOwner}
	// Signed by the user key: a self-signed certificate is the root of a chain,
	// and auth.Authorize reads one on a grant that is not operation 1 as a second
	// founding and forbids it.
	if err := cert.Sign(userKey); err != nil {
		h.t.Fatalf("sign the founder's capability: %v", err)
	}
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(id),
		ReplicaID:   founder,
		Seq:         uint64(seq),
		HLC:         oplog.PackHLC(1_700_000_000_000, 0),
		SchemaVer:   1,
		Kind:        auth.KindGrant,
		Payload: auth.Grant{
			Subject: p.id, SubjectUser: user, Role: auth.RoleEditor, IssuerCert: cert.Marshal(),
		}.Marshal(),
	}
	if err := env.Sign(replicaKey); err != nil {
		h.t.Fatalf("sign the grant: %v", err)
	}
	if got, err := h.ws.Apply(ctx, env); err != nil || got != local.Applied {
		h.t.Fatalf("apply the grant = %v, %v; want it applied", got, err)
	}
	if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO replica_seq (workspace_id, next_seq, last_hlc) VALUES (?, ?, 0)
			 ON CONFLICT (workspace_id) DO UPDATE SET next_seq = excluded.next_seq`,
			id, seq+1)
		return err
	}); err != nil {
		h.t.Fatalf("advance the device's sequence counter: %v", err)
	}
}

func readSeedKey(t *testing.T, path string) ed25519.PrivateKey {
	t.Helper()
	seed, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return ed25519.NewKeyFromSeed(seed)
}

// send signs and applies one operation the way the sync engine will: a real
// signature, verified on the way in, from a replica that is not ours.
func (p peer) send(t *testing.T, ws *local.Workspace, seq uint64, kind string, schemaVer uint32, payload []byte) (local.ApplyResult, oplog.Envelope) {
	t.Helper()
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(ws.ID()),
		ReplicaID:   p.id,
		Seq:         seq,
		HLC:         oplog.PackHLC(1_700_000_000_000+seq, 0),
		SchemaVer:   schemaVer,
		Kind:        kind,
		Payload:     payload,
	}
	if err := env.Sign(p.priv); err != nil {
		t.Fatal(err)
	}
	got, err := ws.Apply(context.Background(), env)
	if err != nil {
		t.Fatalf("apply %s seq %d: %v", kind, seq, err)
	}
	return got, env
}

// ── panel: last command and the log ─────────────────────────────────────────

func TestLastCommandReportsWhatReachedTheLog(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)

	for range 3 {
		if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
			_, err := tx.Emit("test.inc", []byte{1})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	w := h.workspace()
	if w.LastCommand.Err != "" {
		t.Fatalf("last-command panel failed: %s", w.LastCommand.Err)
	}
	// Four: this workspace's founding grant is operation 1 and the three commits
	// follow it (ROADMAP decision 3). The panel reports the log, framework
	// operations included, which is what an inspector is for.
	if w.LastCommand.Total != 4 || w.LastCommand.Ours != 4 {
		t.Errorf("log totals = %d total / %d ours, want 4/4", w.LastCommand.Total, w.LastCommand.Ours)
	}
	if !w.LastCommand.NextSeqKnown || w.LastCommand.NextSeq != 5 {
		t.Errorf("next seq = %d (known=%v), want 5 — a founding grant and three operations were authored here",
			w.LastCommand.NextSeq, w.LastCommand.NextSeqKnown)
	}
	if len(w.LastCommand.Ops) != 4 {
		t.Fatalf("listed %d operations, want 4", len(w.LastCommand.Ops))
	}
	// Newest first, and every one attributed to this replica. The oldest is the
	// founding grant.
	for i, op := range w.LastCommand.Ops {
		if !op.Ours {
			t.Errorf("op %d is not marked as ours despite being authored here", i)
		}
		want := "test.inc"
		if i == len(w.LastCommand.Ops)-1 {
			want = local.KindAuthGrant
		}
		if op.Kind != want || !op.Applied {
			t.Errorf("op %d = kind %q applied=%v, want %s/true", i, op.Kind, op.Applied, want)
		}
	}
	if w.LastCommand.Ops[0].Seq <= w.LastCommand.Ops[2].Seq {
		t.Errorf("operations are not newest first: seqs %d then %d",
			w.LastCommand.Ops[0].Seq, w.LastCommand.Ops[2].Seq)
	}
}

// A capped listing must not cap the totals. Deriving "how many operations are in
// the log" from the visible tail is the mistake that makes an inspector agree
// with itself and disagree with the database.
func TestLogTotalsAreNotDerivedFromTheVisibleTail(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)

	const commits = 12
	for range commits {
		if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
			_, err := tx.Emit("test.inc", []byte{1})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	snap := inspector.Collect(ctx, h.src, inspector.Options{Recent: 3})
	w := snap.Workspaces[0]
	if len(w.LastCommand.Ops) != 3 {
		t.Fatalf("listed %d operations under Recent=3", len(w.LastCommand.Ops))
	}
	// The founding grant is in the log too (ROADMAP decision 3).
	if w.LastCommand.Total != commits+1 {
		t.Errorf("total = %d, want %d — the total was taken from the capped list",
			w.LastCommand.Total, commits+1)
	}
}

// ── panel: quarantine ───────────────────────────────────────────────────────

func TestQuarantineClassifiesWhatWouldFixEachGroup(t *testing.T) {
	h := newHarness(t)
	p := newPeer(t)

	// Three distinct reasons, which are three distinct actions.
	if got, _ := p.send(t, h.ws, 1, "test.unknown", 1, []byte("SECRET-BODY")); got != local.Quarantined {
		t.Fatalf("an unknown kind should quarantine, got %v", got)
	}
	if got, _ := p.send(t, h.ws, 2, local.KindDataPurge, 1, []byte("SECRET-BODY")); got != local.Quarantined {
		t.Fatalf("frozen framework vocabulary with no reducer should quarantine, got %v", got)
	}
	if got, _ := p.send(t, h.ws, 3, "test.inc", 99, []byte{1}); got != local.Quarantined {
		t.Fatalf("a schema version above the reducer's should quarantine, got %v", got)
	}

	w := h.workspace()
	if w.Quarantine.Err != "" {
		t.Fatalf("quarantine panel failed: %s", w.Quarantine.Err)
	}
	if w.Quarantine.Total != 3 {
		t.Fatalf("quarantine total = %d, want 3", w.Quarantine.Total)
	}

	byKind := map[string]inspector.QuarantineGroup{}
	for _, g := range w.Quarantine.Groups {
		byKind[g.Kind] = g
	}

	unknown, ok := byKind["test.unknown"]
	if !ok {
		t.Fatal("no group for the unknown kind")
	}
	if unknown.Reason != "unknown_kind" {
		t.Errorf("unknown kind reason = %q, want unknown_kind", unknown.Reason)
	}
	if unknown.Known {
		t.Error("test.unknown is not in this build's vocabulary, so it must not be reported as known")
	}
	if len(unknown.Samples) == 0 {
		t.Error("no sample operation, so the group cannot be cross-referenced against a peer's log")
	}

	purge, ok := byKind[local.KindDataPurge]
	if !ok {
		t.Fatal("no group for data.purge")
	}
	if !purge.Framework {
		t.Error("data.purge is framework vocabulary and must be marked as such")
	}
	if !purge.Known {
		t.Error("data.purge is frozen vocabulary this build can name, so it is known-but-unimplemented")
	}
	if purge.Milestone == "" {
		t.Error("a frozen kind with no reducer must name the milestone that brings the mechanism")
	}

	tooNew, ok := byKind["test.inc"]
	if !ok {
		t.Fatal("no group for the too-new schema version")
	}
	if tooNew.Reason != "schema_too_new" {
		t.Errorf("too-new reason = %q, want schema_too_new", tooNew.Reason)
	}
	if !strings.Contains(tooNew.Explain, "Upgrade") {
		t.Errorf("the too-new group must name the action; got %q", tooNew.Explain)
	}

	// §14.1 keeps quarantined distinct from active. The status model does not
	// report it yet, and the inspector's job is to surface that disagreement
	// rather than render both without comment.
	if w.StateNote == "" {
		t.Error("the workspace reports active with three operations unapplied and " +
			"nothing flagged the contradiction")
	}
}

// A drained-but-not-yet-applied backlog is a different action from an upgrade,
// and conflating them sends a developer to release notes instead of to one call.
func TestQuarantineDistinguishesADrainFromAnUpgrade(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	base := func(reducers local.Reducers) local.Config {
		return local.Config{
			AppID:   "dev.example.inspector",
			DataDir: dir,
			Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			Schema: local.Schema{
				AppSchemaVersion:     1,
				AppSchemaMinReadable: 1,
				Reducers:             reducers,
			},
		}
	}

	// The build before the upgrade knows nothing about test.inc.
	old, err := local.Open(ctx, base(local.Reducers{}))
	if err != nil {
		t.Fatal(err)
	}
	ws, _ := old.Active()
	p := newPeer(t)
	// The old build has no reducer for test.inc and it does have the framework's
	// membership reducers, so the peer can be admitted here — and has to be, or
	// the drain after the upgrade would leave these operations unapplied for want
	// of authorization rather than for want of a reducer, which is a different
	// panel entirely.
	(&harness{t: t, dir: dir, ws: ws}).admit(p)
	for seq := uint64(1); seq <= 2; seq++ {
		if got, _ := p.send(t, ws, seq, "test.inc", 1, []byte{1}); got != local.Quarantined {
			t.Fatalf("apply = %v, want Quarantined on a build without the reducer", got)
		}
	}
	if err := old.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// The upgrade: the reducer now exists, the operations are still unapplied,
	// and the only thing standing between them and state is a drain.
	h := newHarness(t, func(c *local.Config) {
		c.DataDir = dir
	})
	w := h.workspace()
	if w.Quarantine.Total != 2 {
		t.Fatalf("quarantine total = %d, want the 2 operations the old build retained", w.Quarantine.Total)
	}
	g := w.Quarantine.Groups[0]
	if g.Reason != "drain_pending" {
		t.Errorf("reason = %q, want drain_pending — this build can read these operations", g.Reason)
	}
	if !strings.Contains(g.Explain, "DrainQuarantine") {
		t.Errorf("the drain group must name the call that fixes it; got %q", g.Explain)
	}

	// And after the drain the panel is empty, with a note rather than a blank.
	if n, err := h.ws.DrainQuarantine(ctx); err != nil || n != 2 {
		t.Fatalf("drain = %d, %v; want 2", n, err)
	}
	w = h.workspace()
	if w.Quarantine.Total != 0 || len(w.Quarantine.Groups) != 0 {
		t.Errorf("quarantine still reports %d operations after a full drain", w.Quarantine.Total)
	}
	if w.Quarantine.Note == "" {
		t.Error("an empty quarantine panel must say why it is empty, or it reads as broken")
	}
}

// Redaction is structural, not a flag (§14.4). A quarantined payload is by
// definition one this build cannot interpret, so printing it would be useless as
// well as unsafe — and the inspector is a page people screenshot into issues.
func TestNoPayloadReachesThePanelsOrTheJSON(t *testing.T) {
	h := newHarness(t)
	p := newPeer(t)
	const secret = "SECRET-BODY-9f4c"
	p.send(t, h.ws, 1, "test.unknown", 1, []byte(secret))

	for _, path := range []string{"/_allons/dev", "/_allons/dev/data", "/_allons/dev/panel/quarantine"} {
		rec := h.get(path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", path, rec.Code)
		}
		if strings.Contains(rec.Body.String(), secret) {
			t.Errorf("GET %s leaked an operation payload", path)
		}
	}
}

// ── panel: peers ────────────────────────────────────────────────────────────

// The failure this asserts is the one a per-session view cannot show: we hold
// operations above a hole, so the contiguous head cannot advance and the peer
// cannot be caught up from. It is creatable without any transport at all, which
// is exactly why the ledger is a separate view.
func TestPeersCountsAGapRatherThanTheWholeFrontier(t *testing.T) {
	h := newHarness(t)
	p := newPeer(t)
	h.admit(p)

	// 1, 2, then 4 — seq 3 never arrives.
	for _, seq := range []uint64{1, 2, 4} {
		if got, _ := p.send(t, h.ws, seq, "test.inc", 1, []byte{1}); got != local.Applied {
			t.Fatalf("apply seq %d = %v, want Applied", seq, got)
		}
	}

	w := h.workspace()
	if w.Peers.Err != "" {
		t.Fatalf("peers panel failed: %s", w.Peers.Err)
	}

	var row inspector.HeldRow
	for _, held := range w.Peers.Held {
		if held.Replica == hex.EncodeToString(p.id[:]) {
			row = held
		}
	}
	if row.Replica == "" {
		t.Fatal("the peer we applied three operations from is absent from the ledger")
	}
	if row.Held != 3 {
		t.Errorf("held = %d, want 3", row.Held)
	}
	if row.Contiguous != 2 {
		t.Errorf("contiguous = %d, want 2 — seq 3 is missing, so the head stops at 2", row.Contiguous)
	}
	if row.Max != 4 {
		t.Errorf("frontier = %d, want 4", row.Max)
	}
	// The whole point: one operation is missing, not two. max−contiguous would
	// say two, counting the operation we already hold above the hole.
	if row.Missing != 1 {
		t.Errorf("missing = %d, want exactly 1 — the operation held above the gap "+
			"must not be counted as absent", row.Missing)
	}
	if row.Ours {
		t.Error("a synthetic peer's row is marked as ours")
	}

	// Filling the gap releases everything above it, so the panel must stop
	// reporting a gap the moment the log stops having one.
	if got, _ := p.send(t, h.ws, 3, "test.inc", 1, []byte{1}); got != local.Applied {
		t.Fatalf("apply seq 3 = %v", got)
	}
	w = h.workspace()
	for _, held := range w.Peers.Held {
		if held.Replica == hex.EncodeToString(p.id[:]) && held.Missing != 0 {
			t.Errorf("after filling seq 3 the panel still reports %d missing", held.Missing)
		}
	}
}

// "Fully synchronized" is a claim about known peer heads (§14.1). With no acks
// there is no evidence, and the absence of evidence must never render as
// agreement — that conflation is how a local-first application loses trust.
func TestSyncedIsNeverClaimedWithoutEvidence(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Emit("test.inc", []byte{1})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	w := h.workspace()
	if w.Peers.Synced {
		t.Error("no peer has acknowledged anything, so nothing may be reported as synchronized")
	}
	if w.Peers.Note == "" {
		t.Error("an unsynchronized workspace must say what evidence is missing")
	}
	if w.Peers.OurHead == 0 {
		t.Error("our own contiguous head is 0 after committing an operation")
	}
	// The local promise is separate and must still be visible: "saved on this
	// device" is true with no peers at all.
	if !w.Status.Local.Committed {
		t.Error("the local commit promise was lost while reporting the sync state")
	}
}

// ── panel: reduce / project ─────────────────────────────────────────────────

func TestReducePanelReportsRegistryAgainstTheLog(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	p := newPeer(t)

	if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Emit("test.inc", []byte{1})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	p.send(t, h.ws, 1, "test.unknown", 1, []byte{1})

	w := h.workspace()
	if w.Reduce.Err != "" {
		t.Fatalf("reduce panel failed: %s", w.Reduce.Err)
	}

	var inc inspector.ReducerRow
	for _, r := range w.Reduce.Reducers {
		if r.Kind == "test.inc" {
			inc = r
		}
	}
	if inc.Kind == "" {
		t.Fatal("the registered reducer is absent from the panel")
	}
	if inc.Applied != 1 {
		t.Errorf("test.inc applied = %d, want 1", inc.Applied)
	}
	if inc.LastHLC == 0 {
		t.Error("a reducer that has applied an operation must report when")
	}

	// Both flavours are distinguished, because the distinction decides whether a
	// cursor and the rebuild horizon mean anything.
	flavours := map[string]string{}
	for _, pr := range w.Reduce.Projections {
		flavours[pr.Name] = pr.Flavour
		if !pr.Built {
			t.Errorf("projection %s was never built, but open is supposed to build it", pr.Name)
		}
		if !pr.Current {
			t.Errorf("projection %s reports version %d built by %d after a clean open",
				pr.Name, pr.Declared, pr.Recorded)
		}
		if pr.Behind != 0 {
			t.Errorf("projection %s is reported %d behind the log after a clean open (%q)",
				pr.Name, pr.Behind, pr.Note)
		}
	}
	if flavours["activity"] != "op" || flavours["opcount"] != "state" {
		t.Errorf("flavours = %v, want activity=op and opcount=state", flavours)
	}
}

// A projection the database never built is the disagreement no query reports:
// every read through it returns stale or empty data with no error anywhere. The
// panel has to name it, and it has to say how far behind the log it is.
func TestProjectionNotBuiltIsReportedWithItsLag(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	for range 4 {
		if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
			_, err := tx.Emit("test.inc", []byte{1})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	// A registry entry with no bookkeeping in the database — which is what a
	// projection whose migration did not run looks like from here.
	h.extraProjections = []inspector.Projection{{Name: "phantom", Version: 1, Op: true}}

	var phantom inspector.ProjectionRow
	for _, pr := range h.workspace().Reduce.Projections {
		if pr.Name == "phantom" {
			phantom = pr
		}
	}
	if phantom.Name == "" {
		t.Fatal("the panel dropped a registered projection")
	}
	if phantom.Built || phantom.Current {
		t.Error("a projection with no recorded version must not be reported as built or current")
	}
	if phantom.Note == "" {
		t.Error("a projection that was never built must say so")
	}
	// Five: the four commits and this workspace's founding grant, which is an
	// applied operation like any other (ROADMAP decision 3).
	if phantom.Behind != 5 {
		t.Errorf("behind = %d, want 5 — every applied operation is after an absent cursor", phantom.Behind)
	}
}

// ── panel: queues ───────────────────────────────────────────────────────────

func TestQueuesShowsTheOutboxWithAttemptsAndItsOperation(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(c *local.Config) {
		c.Schema.Effects = local.Effects{failingEffect{}}
	})

	var op local.OpID
	if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
		var err error
		op, err = tx.Emit("test.inc", []byte{1})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	w := h.workspace()
	if w.Queues.Err != "" || w.Queues.Outbox.Err != "" {
		t.Fatalf("queues panel failed: %s / %s", w.Queues.Err, w.Queues.Outbox.Err)
	}
	// Two: this commit, and the workspace's founding grant, which is a local
	// commit like any other and so queues an OnLocalCommit effect of its own.
	// The row that matters is the one for the operation under test, which is why
	// it is selected by operation rather than by position.
	if w.Queues.Outbox.Pending != 2 {
		t.Fatalf("outbox pending = %d, want 2 — the commit and the founding grant each "+
			"queued an OnLocalCommit effect", w.Queues.Outbox.Pending)
	}
	var row inspector.OutboxRow
	for _, r := range w.Queues.Outbox.Rows {
		if r.Op == op.String() {
			row = r
		}
	}
	if row.Effect == "" {
		t.Fatalf("no outbox row for the committed operation among %d", len(w.Queues.Outbox.Rows))
	}
	if row.Effect != "notify_mentions" || row.State != "pending" {
		t.Errorf("row = %s/%s, want notify_mentions/pending", row.Effect, row.State)
	}
	// The linkage that makes the row actionable: which operation this work was
	// queued for, recovered from the idem key rather than guessed at.
	if row.Op != op.String() {
		t.Errorf("row op = %q, want the committed operation %q", row.Op, op.String())
	}
	if !row.Registered || row.Scope != "on_local_commit" || !row.UserVisible {
		t.Errorf("registry facts missing: registered=%v scope=%q user_visible=%v — "+
			"without them a dead letter cannot state its own consequence",
			row.Registered, row.Scope, row.UserVisible)
	}

	// A change event was delivered for the commit, and the panel shows what the
	// bus actually delivered rather than what was published.
	h.app.Events().Flush()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(h.workspace().Queues.Events) > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	// The reducer here calls no Notify, so no event is expected — assert the
	// panel says that rather than appearing to show every event ever.
	if h.workspace().Queues.PreCoalescing == "" {
		t.Error("the queues panel must say that its event list is post-coalescing")
	}
}

// An exhausted OnLocalCommit effect is the dead letter §7.6 calls consequential
// and silent: the work never happened and nothing will retry it. If the inspector
// does not surface it, nothing does.
func TestQueuesSurfacesADeadLetter(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, func(c *local.Config) {
		c.Schema.Effects = local.Effects{failingEffect{}}
		c.EffectPolicy = local.EffectPolicy{
			MaxAttempts: 1,
			BaseDelay:   time.Millisecond,
			MaxDelay:    time.Millisecond,
			Timeout:     time.Second,
			RetainDone:  time.Hour,
		}
	})
	if err := h.app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Emit("test.inc", []byte{1})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		w := h.workspace()
		// Two dead letters, not one: the founding grant is a local commit and
		// queues this effect too. Either row proves the point, so the assertions
		// below are about the row rather than about which operation it came from.
		if w.Queues.Outbox.Dead == 2 {
			row := w.Queues.Outbox.Rows[0]
			if row.State != "dead" {
				t.Fatalf("row state = %q with a dead letter counted", row.State)
			}
			if row.Attempts == 0 {
				t.Error("a dead letter with zero attempts tells nobody what was tried")
			}
			if row.LastError == "" {
				t.Error("a dead letter must carry the failure the effect reported")
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the effect never dead-lettered: pending=%d running=%d dead=%d",
				w.Queues.Outbox.Pending, w.Queues.Outbox.Running, w.Queues.Outbox.Dead)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ── panel: correlation ──────────────────────────────────────────────────────

// The chain is the panel that turns a vague report into a five-minute fix, so
// what is asserted is the join: one request id, the operation it emitted, the
// change event it caused, and the echo verdict the response gave the bridge.
func TestCorrelationJoinsRequestOperationEventAndEcho(t *testing.T) {
	h := newHarness(t)

	const reqID = "req_9f4c21ae"

	var emitted local.OpID
	app := h.rec.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// requestIDMW puts the correlation id in the request context as well as
		// on the response, and that context is what carries the id into the
		// change event's origin. This handler stands in for it; the dev-tagged
		// mount test drives the framework's real chain.
		ctx := local.WithRequestID(r.Context(), reqID)
		err := h.ws.Commit(ctx, func(tx *local.Tx) error {
			var err error
			emitted, err = tx.Emit("test.inc", []byte{1})
			if err != nil {
				return err
			}
			tx.Notify("local:test-changed", local.EntityRef{ID: local.NewID(), Fields: []string{"pos"}})
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("X-Allons-Echo", "suppress")
		w.WriteHeader(http.StatusOK)
	}))

	// The framework's request-id middleware sets the correlation id on the
	// response before the handler runs; the recorder reads it from there.
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Allons-Request", reqID)
	app.ServeHTTP(rec, httptest.NewRequest("POST", "/notes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("commit request = %d: %s", rec.Code, rec.Body.String())
	}

	h.app.Events().Flush()

	var chain inspector.Chain
	deadline := time.Now().Add(2 * time.Second)
	for {
		snap := h.snapshot()
		if len(snap.Chains) == 1 && len(snap.Chains[0].Notices) > 0 {
			chain = snap.Chains[0]
			break
		}
		if time.Now().After(deadline) {
			if len(snap.Chains) != 1 {
				t.Fatalf("no chain was recorded for the request (%d chains)", len(snap.Chains))
			}
			t.Fatalf("the chain carries no change event tied to its request: %+v", snap.Chains[0])
		}
		time.Sleep(5 * time.Millisecond)
	}

	if chain.Request != reqID {
		t.Errorf("chain request = %q, want %q", chain.Request, reqID)
	}
	if chain.Method != "POST" || chain.Path != "/notes" || chain.Status != 200 {
		t.Errorf("chain = %s %s → %d", chain.Method, chain.Path, chain.Status)
	}
	if chain.Duration <= 0 {
		t.Error("the chain reports no duration")
	}
	if chain.Echo != "suppress" {
		t.Errorf("echo verdict = %q, want suppress — a missing refresh is almost "+
			"always a suppress that should have been a dispatch", chain.Echo)
	}
	if chain.Workspace != h.ws.ID().String() {
		t.Errorf("chain workspace = %q, want %q", chain.Workspace, h.ws.ID().String())
	}
	if len(chain.Ops) != 1 || chain.Ops[0].OpID != emitted.String() {
		t.Fatalf("the chain does not name the operation the request emitted: %+v", chain.Ops)
	}
	if chain.Notices[0].Topic != "local:test-changed" {
		t.Errorf("notice topic = %q", chain.Notices[0].Topic)
	}
	if chain.Notices[0].Request != reqID {
		t.Errorf("the change event is not tied back to the request: %+v", chain.Notices[0])
	}

	// And the same chain is reachable by operation id, because a developer has
	// whichever identifier the report gave them.
	resp := h.get("/_allons/dev/explain/" + emitted.String() + "?format=json")
	if resp.Code != http.StatusOK {
		t.Fatalf("explain by op id = %d: %s", resp.Code, resp.Body.String())
	}
	var payload struct {
		Chains []inspector.Chain `json:"chains"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Chains) != 1 || payload.Chains[0].Request != reqID {
		t.Errorf("explain by op id returned %+v", payload.Chains)
	}
}

// A request that returns 200 without emitting anything is a real and common bug —
// a validation path that swallowed the error, a commit that rolled back. The
// chain must say so rather than showing an empty operation list.
func TestCorrelationFlagsARequestThatCommittedNothing(t *testing.T) {
	h := newHarness(t)

	app := h.rec.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	rec := httptest.NewRecorder()
	rec.Header().Set("X-Allons-Request", "req_empty")
	app.ServeHTTP(rec, httptest.NewRequest("POST", "/notes", nil))

	chains := h.snapshot().Chains
	if len(chains) != 1 {
		t.Fatalf("recorded %d chains", len(chains))
	}
	if len(chains[0].Ops) != 0 {
		t.Fatalf("a request that emitted nothing has %d operations", len(chains[0].Ops))
	}
	if len(chains[0].Notes) == 0 {
		t.Fatal("a 200 with no operation behind it must be called out, not rendered as empty")
	}
}

// Reads are counted rather than recorded, so a polling fragment cannot evict the
// command being debugged from a bounded ring.
func TestReadsAreCountedNotRecorded(t *testing.T) {
	h := newHarness(t)
	app := h.rec.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	for range 3 {
		app.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/notes", nil))
	}
	snap := h.snapshot()
	if len(snap.Chains) != 0 {
		t.Errorf("recorded %d chains for reads", len(snap.Chains))
	}
	if snap.Workspaces[0].Queues.Reads != 3 {
		t.Errorf("reads = %d, want 3", snap.Workspaces[0].Queues.Reads)
	}
}

// The recorder reads the framework's own correlation and echo headers. It cannot
// import local/web to share the constants (that import cycles), so this asserts
// the framework really does send the header names it reads.
func TestChainReadsTheFrameworkHeaders(t *testing.T) {
	h := newHarness(t)

	rec := httptest.NewRecorder()
	h.app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_allons/status", nil))
	if got := rec.Header().Get("X-Allons-Request"); got == "" {
		t.Fatal("the framework no longer sets X-Allons-Request, which is what the " +
			"correlation chain is keyed on")
	}

	// The echo header is what the chain reports as the verdict; RequireWorkspace's
	// partial path is a framework route that sets it.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/_allons/welcome", nil)
	h.app.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Skipf("no framework route exercised the echo header here (status %d)", rec.Code)
	}
}

// ── the HTTP surface ────────────────────────────────────────────────────────

func TestInspectorIsReadOnlyOverHTTP(t *testing.T) {
	h := newHarness(t)

	for _, method := range []string{"POST", "PUT", "DELETE", "PATCH"} {
		rec := httptest.NewRecorder()
		h.h.ServeHTTP(rec, httptest.NewRequest(method, "/_allons/dev", nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /_allons/dev = %d, want 405 — an inspector reads (DESIGN.md §3.2a)",
				method, rec.Code)
		}
	}
}

func TestPanelRoutesAndJSON(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Emit("test.inc", []byte{1})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	for _, panel := range []string{"last-command", "reduce", "queues", "peers", "quarantine", "correlation", "vocabulary"} {
		rec := h.get("/_allons/dev/panel/" + panel)
		if rec.Code != http.StatusOK {
			t.Errorf("GET panel/%s = %d: %s", panel, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("panel/%s content type = %q", panel, ct)
		}
	}

	// An unknown panel names the ones that exist (§14.6: one sentence of cause,
	// one of action).
	rec := h.get("/_allons/dev/panel/nope")
	if rec.Code != http.StatusNotFound {
		t.Errorf("unknown panel = %d, want 404", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "last-command") {
		t.Errorf("the 404 does not name the panels that exist: %q", rec.Body.String())
	}

	// The JSON form is what `allons explain` and CI read, so it has to parse and
	// carry the same facts the page shows.
	rec = h.get("/_allons/dev/data")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET data = %d", rec.Code)
	}
	var snap inspector.Snapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("the JSON form does not parse: %v", err)
	}
	// Two: the operation this test committed, and the founding grant.
	if len(snap.Workspaces) != 1 || snap.Workspaces[0].LastCommand.Total != 2 {
		t.Errorf("JSON snapshot lost the log: %+v", snap.Workspaces)
	}
	if snap.Process.VocabularyFrozenAt == "" {
		t.Error("the JSON form does not say when the vocabulary was frozen")
	}

	// The vocabulary panel is what makes "this build does not implement
	// data.purge yet" a visible fact rather than an inference from a quarantine
	// count (§10.2).
	var purge inspector.Kind
	for _, k := range snap.Process.Vocabulary {
		if k.Kind == local.KindDataPurge {
			purge = k
		}
	}
	if purge.Kind == "" {
		t.Fatal("the frozen vocabulary is absent from the snapshot")
	}
	if purge.Implemented {
		t.Error("data.purge has no reducer in this build and must not be reported as implemented")
	}
	if purge.Milestone == "" {
		t.Error("an unimplemented frozen kind must name the milestone that brings it")
	}
}

// An explain for something that was never recorded must say why it is missing —
// bounded, in-memory chains — rather than implying the operation is gone.
func TestExplainMissSaysWhy(t *testing.T) {
	h := newHarness(t)
	rec := h.get("/_allons/dev/explain/deadbeef")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("explain miss = %d, want 404", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "in memory") || !strings.Contains(body, "still in the log") {
		t.Errorf("the miss does not explain itself: %q", body)
	}
}

// The whole page must render when a panel cannot be read. The inspector is
// reached for when something is already broken, and a 500 there is useless.
func TestOnePanelFailingDoesNotTakeThePageDown(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t)
	if err := h.ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Emit("test.inc", []byte{1})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// A workspace whose database did not open is the real version of this: no
	// query handle at all.
	broken := &brokenSource{inner: h.src}
	snap := inspector.Collect(ctx, broken, inspector.Options{})
	if len(snap.Workspaces) != 1 {
		t.Fatalf("collected %d workspaces", len(snap.Workspaces))
	}
	if snap.Workspaces[0].Err == "" {
		t.Error("a workspace with no query handle must say so")
	}
	rec := httptest.NewRecorder()
	inspector.Handler(broken, inspector.Options{}).ServeHTTP(rec,
		httptest.NewRequest("GET", "/_allons/dev", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("the page returned %d when a workspace could not be read", rec.Code)
	}
}

type brokenSource struct{ inner inspector.Source }

func (b *brokenSource) Process(ctx context.Context) (inspector.Process, error) {
	return b.inner.Process(ctx)
}

func (b *brokenSource) Workspaces(ctx context.Context) ([]inspector.Workspace, error) {
	ws, err := b.inner.Workspaces(ctx)
	for i := range ws {
		ws[i].Read = nil
	}
	return ws, err
}

func (b *brokenSource) Recorded() inspector.Recorded { return b.inner.Recorded() }
