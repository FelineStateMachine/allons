package local

import (
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// What a state-derived projection is told to refresh, and why the answer used to
// be "everything".
//
// A StateProjection.Refresh receives the rows a transaction wrote, and its
// contract reads a nil set as "recompute from scratch". On the local path a
// generated repository names the rows through tx.Notify; on the remote path
// there is no repository call at all, so until reducers reported what they wrote
// the set was empty on every inbound apply and every state projection recomputed
// itself once per transaction over a growing table. That is the quadratic
// docs/gate-a.md §4.4 measured at 469.5 µs/op on a 40,000-operation backlog.
//
// Reducer.Apply now returns a Touched. The tests here are the ones that fail if
// that report stops arriving, stops being precise, or stops being unwound when
// the operation carrying it is rejected. Every one of them observes the set the
// projection was actually handed rather than the state it produced, because a
// full recompute produces correct state — which is exactly why the defect was
// invisible for two milestones.

// ── observing the refresh ───────────────────────────────────────────────────

// refreshLog is a StateProjection that maintains nothing and remembers
// everything it was asked to refresh for.
//
// It records the calls rather than counting them because the three answers a
// caller can give are different facts: a nil set means recompute everything, a
// populated set means these rows, and no call at all means nothing to do. A
// counter would collapse the first two and hide the third.
type refreshLog struct {
	mu    sync.Mutex
	calls []refreshCall
}

type refreshCall struct {
	// wasNil distinguishes Refresh(tx, nil) from Refresh(tx, []EntityRef{}).
	// They are opposite instructions and only one of them is ever correct.
	wasNil  bool
	changed []EntityRef
}

func (l *refreshLog) Name() string             { return "refresh_log" }
func (l *refreshLog) Version() int             { return 1 }
func (l *refreshLog) Migrate(tx *sql.Tx) error { return nil }

func (l *refreshLog) Refresh(tx *sql.Tx, changed []EntityRef) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, refreshCall{
		wasNil:  changed == nil,
		changed: append([]EntityRef(nil), changed...),
	})
	return nil
}

// reset forgets what came before, so a test's assertions are about the
// transaction it is testing rather than about the rebuild that ran at open.
func (l *refreshLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = nil
}

func (l *refreshLog) snapshot() []refreshCall {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]refreshCall(nil), l.calls...)
}

// only returns the single refresh call the caller expected, failing with what it
// got instead. Most assertions here are about one transaction, and "once" is
// half of what they assert.
func (l *refreshLog) only(t *testing.T) refreshCall {
	t.Helper()
	calls := l.snapshot()
	if len(calls) != 1 {
		t.Fatalf("the projection refreshed %d times, want exactly 1: %s", len(calls), renderCalls(calls))
	}
	return calls[0]
}

// renderEntities is a changed set as a line a failure message can carry: model,
// identifier and fields, in the order the projection saw them.
func renderEntities(in []EntityRef) string {
	if in == nil {
		return "nil (recompute everything)"
	}
	if len(in) == 0 {
		return "[] (empty, which asks for a full recompute too)"
	}
	parts := make([]string, len(in))
	for i, e := range in {
		parts[i] = fmt.Sprintf("%s/%s[%s]", e.Model, e.ID.String(), strings.Join(e.Fields, ","))
	}
	return "[" + strings.Join(parts, " ") + "]"
}

func renderCalls(calls []refreshCall) string {
	out := make([]string, len(calls))
	for i, c := range calls {
		out[i] = renderEntities(c.changed)
	}
	return strings.Join(out, " then ")
}

// ── two more reducers ───────────────────────────────────────────────────────

// sweepReducer is the shape `data.purge` will have at 0.5.0: it rewrites rows
// across the table by predicate, so there is no list of identifiers for it to
// report. TouchedEverything is the honest answer, and it costs a full recompute.
type sweepReducer struct{}

func (sweepReducer) Kind() string          { return "test.sweep" }
func (sweepReducer) SchemaVersion() uint32 { return 1 }
func (sweepReducer) MinReadable() uint32   { return 1 }

func (sweepReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	if _, err := tx.Exec(
		`UPDATE items SET tag = ?, hlc = ? WHERE workspace_id = ? AND hlc < ?`,
		string(payload), int64(h.HLC), tx.WorkspaceID(), int64(h.HLC)); err != nil {
		return TouchedEverything(), err
	}
	return TouchedEverything(), nil
}

// lostRaceReducer is a merge whose clock comparison lost: it ran, it was
// applied, and it wrote no row. TouchedRows() with no arguments is that
// statement, and it is not the same as TouchedEverything.
type lostRaceReducer struct{}

func (lostRaceReducer) Kind() string          { return "test.lostrace" }
func (lostRaceReducer) SchemaVersion() uint32 { return 1 }
func (lostRaceReducer) MinReadable() uint32   { return 1 }

func (lostRaceReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	// A real losing merge issues its UPDATE and matches nothing. The WHERE is
	// unsatisfiable rather than absent so that the statement runs.
	if _, err := tx.Exec(
		`UPDATE items SET tag = 'never' WHERE workspace_id = ? AND 0 = 1`,
		tx.WorkspaceID()); err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(), nil
}

// pickyFeed is an op-derived projection that refuses one operation, which is the
// only rejection in the pipeline that happens *after* the reducer has reported
// what it wrote. A bad signature is caught at step 2 and a failing reducer never
// reaches tx.record, so this is what puts a row into tx.touched and then takes
// the operation away.
type pickyFeed struct{ poison string }

func (pickyFeed) Name() string             { return "picky_feed" }
func (pickyFeed) Version() int             { return 1 }
func (pickyFeed) Migrate(tx *sql.Tx) error { return nil }

func (p *pickyFeed) Apply(tx *sql.Tx, h OpHeader, payload []byte) error {
	if p.poison != "" && strings.HasSuffix(string(payload), p.poison) {
		return Reject(ReasonMalformedPayload, "this feed will not have it")
	}
	return nil
}

// ── the harness ─────────────────────────────────────────────────────────────

// touchedApp opens an application over dir with the given reducers and
// projections, creating the `items` table the reducers write into first.
//
// The domain table is created by a bare open, before any projection exists, for
// the same reason projectionApp does it: a state projection's rebuild at open
// runs a query over the table, and a table that does not exist yet is not a
// condition this file is about.
func touchedApp(t *testing.T, dir string, reducers Reducers, ps ...Projection) (*App, *Workspace) {
	t.Helper()
	cfg := testConfig(t)
	cfg.DataDir = dir
	makeItemsTable(t, cfg, dir)

	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             reducers,
		Projections:          MustProjections(ps...),
		Fingerprint:          itemFingerprint,
	}
	app := openTestApp(t, cfg)
	ws, ok := app.Active()
	if !ok {
		t.Fatal("the default bootstrap created no workspace")
	}
	return app, ws
}

func makeItemsTable(t *testing.T, cfg Config, dir string) {
	t.Helper()
	bare, err := Open(context.Background(), Config{
		AppID: cfg.AppID, DataDir: dir, Logger: cfg.Logger, Sync: cfg.Sync,
	})
	if err != nil {
		t.Fatalf("prepare the domain table: %v", err)
	}
	ws, ok := bare.Active()
	if !ok {
		t.Fatal("the default bootstrap created no workspace")
	}
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS items (
			workspace_id BLOB NOT NULL, id BLOB NOT NULL, tag TEXT NOT NULL,
			hlc INTEGER NOT NULL, PRIMARY KEY (workspace_id, id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := bare.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// tagEnvelope signs one `test.tag` operation from a replica that is not this
// one, so applying it takes the genuine inbound path.
func tagEnvelope(t *testing.T, ws *Workspace, author syntheticReplica, seq uint64, id ID, name string) oplog.Envelope {
	t.Helper()
	return kindEnvelope(t, ws, author, seq, "test.tag", tagPayload(id, name))
}

func kindEnvelope(t *testing.T, ws *Workspace, author syntheticReplica, seq uint64, kind string, payload []byte) oplog.Envelope {
	t.Helper()
	// See syntheticReplica.admit: these are operations from a member.
	author.admit(t, ws)
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(ws.ID()),
		ReplicaID:   author.pub,
		Seq:         seq,
		HLC:         oplog.HLC(PackHLC(1_700_000_000_000+seq, 0)),
		SchemaVer:   1,
		Kind:        kind,
		Payload:     payload,
	}
	if err := env.Sign(author.priv); err != nil {
		t.Fatal(err)
	}
	return env
}

// ── (a) a remote apply refreshes incrementally ──────────────────────────────

// A batch of somebody else's operations must refresh for the rows those
// operations wrote, and for nothing else.
//
// This is the defect itself. Before reducers reported, the changed set on this
// path was empty on every batch and Refresh's contract turned that into a full
// recompute — so a projection over a table of twenty entities was rebuilt in
// full to record a change to three of them, once per transaction, forever.
func TestARemoteBatchRefreshesOnlyTheRowsItWrote(t *testing.T) {
	ctx := context.Background()
	rec := &refreshLog{}
	_, ws := touchedApp(t, t.TempDir(), MustReducers(tagReducer{}), rec)
	author := newSyntheticReplica(t)

	// A table with many more rows than the batch will touch, so "exactly these"
	// and "all of them" are different answers.
	const table = 20
	ids := make([]ID, table)
	var seq uint64
	for i := range ids {
		ids[i] = NewID()
		seq++
		if _, err := ws.Apply(ctx, tagEnvelope(t, ws, author, seq, ids[i], "inbox")); err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	// Six operations over three entities: the deduplication is part of what
	// makes the incremental path worth having, so the set must name three.
	touchedIDs := []ID{ids[2], ids[7], ids[13]}
	envs := make([]oplog.Envelope, 0, 6)
	for round := range 2 {
		for _, id := range touchedIDs {
			seq++
			envs = append(envs, tagEnvelope(t, ws, author, seq, id, fmt.Sprintf("r%d", round)))
		}
	}

	rec.reset()
	res, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	if res.Applied != len(envs) {
		t.Fatalf("res = %+v, want %d applied", res, len(envs))
	}

	// Once for the batch. Once per operation would be six recomputes where the
	// transaction boundary promises one refresh (DESIGN.md §7.5).
	call := rec.only(t)
	if call.wasNil {
		t.Fatalf("Refresh was handed nil, so it recomputed the whole projection — " +
			"the remote path is not reporting what its reducers wrote")
	}
	if len(call.changed) != len(touchedIDs) {
		t.Fatalf("Refresh was handed %d entities for a batch that wrote %d rows: %s",
			len(call.changed), len(touchedIDs), renderEntities(call.changed))
	}
	got := map[string]EntityRef{}
	for _, e := range call.changed {
		got[e.ID.String()] = e
	}
	for _, id := range touchedIDs {
		e, ok := got[id.String()]
		if !ok {
			t.Fatalf("the entity %s was written and not reported: %s", id, renderEntities(call.changed))
		}
		if e.Model != "items" {
			t.Errorf("%s was reported under the model %q, want \"items\"", id, e.Model)
		}
		if len(e.Fields) != 1 || e.Fields[0] != "tag" {
			t.Errorf("%s was reported for the fields %v, want [tag]", id, e.Fields)
		}
	}
	// And not the whole table, which is the failure this test exists to name:
	// twenty entities in the set would mean the projection is refreshing for rows
	// this batch never wrote.
	for _, e := range call.changed {
		if _, wanted := got[e.ID.String()]; !wanted {
			t.Errorf("the set names %s, which this batch did not write", e.ID)
		}
	}
}

// ── (b) the two paths report the same set ───────────────────────────────────

// The invariant that keeps the local and the remote path from drifting: one
// operation, reduced on the replica that authored it and on a replica that
// received it, must hand its projections the identical changed set — model,
// identifier and fields.
//
// It is the invariant rather than a convenience because the two paths reach the
// reducer differently. A local write also has a generated repository behind it
// calling tx.Notify, and the temptation is to let the projection refresh from
// those notices on the path where they exist. That is how the remote path came
// to refresh from an empty set: the local answer looked complete, so nobody
// noticed there was no remote answer at all. As long as this test holds, a
// projection cannot behave differently for a change somebody else made.
//
// The asymmetry is built in on purpose. The authoring side calls tx.Notify — a
// generated repository would — and the receiving side cannot, because there is no
// repository call behind a peer's operation. So a refresh that read the notices
// would see one entity on the left and none on the right, and this test is what
// says so.
//
// The model is hand-written rather than generated. A generated repository lives
// in a package that imports local, so a test inside package local cannot import
// one; the envelope is therefore constructed by Emit and read back out of the
// log, which is byte-for-byte what a peer would have been sent.
func TestTheLocalAndRemotePathsReportTheSameSet(t *testing.T) {
	ctx := context.Background()
	authorRec, receiverRec := &refreshLog{}, &refreshLog{}
	recs := []*refreshLog{authorRec, receiverRec}

	i := 0
	authoring, receiving := touchedTwins(t, func(dir string) Config {
		cfg := testConfig(t)
		cfg.DataDir = dir
		cfg.Schema = Schema{
			AppSchemaVersion:     1,
			AppSchemaMinReadable: 1,
			Reducers:             MustReducers(tagReducer{}),
			Projections:          MustProjections(recs[i]),
			Fingerprint:          itemFingerprint,
		}
		i++
		return cfg
	})

	id := NewID()
	for _, r := range recs {
		r.reset()
	}

	// The local path: a command emits, the reducer reduces what it emitted, and
	// the repository standing in here notifies the UI. The notice is the thing the
	// remote path has no equivalent of.
	var opID OpID
	if err := authoring.Commit(ctx, func(tx *Tx) error {
		var err error
		if opID, err = tx.Emit("test.tag", tagPayload(id, "inbox")); err != nil {
			return err
		}
		tx.Notify("local:items-changed", EntityRef{Model: "items", ID: id, Fields: []string{"tag"}})
		return nil
	}); err != nil {
		t.Fatalf("Commit on the authoring replica: %v", err)
	}

	// The remote path: the identical envelope, read back out of the log the
	// commit wrote it to, applied on a replica that has never seen it. The
	// authoring replica founded this workspace, so the receiving copy holds the
	// grant that authorizes it (DESIGN.md §7.4 step 5, §9.2's "the receiver needs
	// only the op and the replicated membership history").
	env := logEnvelope(t, authoring, opID)
	if got, err := receiving.Apply(ctx, env); err != nil || got != Applied {
		t.Fatalf("Apply on the receiving replica = %v, %v; want Applied", got, err)
	}

	authored, received := authorRec.snapshot(), receiverRec.snapshot()
	if len(authored) != 1 || len(received) != 1 {
		t.Fatalf("one operation refreshed %d times locally and %d times remotely, want 1 and 1\n"+
			"  local:  %s\n  remote: %s\n"+
			"  the two paths have drifted: only one of them told its projections anything",
			len(authored), len(received), renderCalls(authored), renderCalls(received))
	}
	local, remote := authored[0], received[0]
	if local.wasNil || remote.wasNil {
		t.Fatalf("a full recompute is not a changed set: local %v, remote %v", local.wasNil, remote.wasNil)
	}
	if got, want := renderEntities(remote.changed), renderEntities(local.changed); got != want {
		t.Fatalf("the two paths reported different sets for one operation\n  local:  %s\n  remote: %s", want, got)
	}
	if len(local.changed) != 1 {
		t.Fatalf("one operation over one entity reported %s", renderEntities(local.changed))
	}
}

// touchedTwins returns two replicas of one workspace, each opened from a Config
// the caller builds so that each can register its own projections.
//
// There is no join protocol yet (DESIGN.md §9.5) and a workspace identifier is
// the hash of its genesis operation, so the only way to hold one workspace twice
// is to copy the directory before anything is authored. Each copy's replica key
// is removed so the two open with distinct signing identities — bench_test.go's
// twinReplicas is the same harness for the generated model, and both go away
// when enrolment lands.
func touchedTwins(t *testing.T, build func(dir string) Config) (*Workspace, *Workspace) {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()

	seedDir := filepath.Join(root, "seed")
	makeItemsTable(t, testConfig(t), seedDir)

	probe, err := Open(ctx, Config{AppID: "dev.example.test", DataDir: seedDir,
		Logger: testConfig(t).Logger, Sync: SyncConfig{Autostart: AutostartOff}})
	if err != nil {
		t.Fatalf("read the seed workspace: %v", err)
	}
	seedWS, ok := probe.Active()
	if !ok {
		t.Fatal("the seed created no workspace")
	}
	id := seedWS.ID()
	if err := probe.Close(ctx); err != nil {
		t.Fatal(err)
	}

	out := make([]*Workspace, 2)
	for i := range out {
		dir := filepath.Join(root, fmt.Sprintf("replica-%d", i))
		copyDir(t, seedDir, dir)
		// Replica 0 keeps the copied key, so it *is* the device that founded this
		// workspace and holds the capability the founding grant conferred
		// (ROADMAP decision 3). Replica 1 gets a new key, which is what makes the
		// two genuinely two devices. Clearing both would leave a workspace whose
		// owner's key exists nowhere, and every operation either of them authored
		// would be stored unapplied — a harness that could not exercise the
		// reducer at all.
		newKey := i > 0
		if newKey {
			if err := os.Remove(filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key")); err != nil {
				t.Fatalf("clear replica %d's copied key: %v", i, err)
			}
		}
		app := openTestApp(t, build(dir))
		w, ok := app.Active()
		if !ok || w.ID() != id {
			t.Fatalf("replica %d opened %v, want workspace %s", i, ok, id.Short())
		}
		if newKey {
			// A new key on a copied database inherits the other device's
			// sequence counter. See resetSequence.
			resetSequence(t, w)
		}
		out[i] = w
	}
	if out[0].impl.replicaID == out[1].impl.replicaID {
		t.Fatal("both replicas signed with the same key, so this is one device with two databases")
	}
	return out[0], out[1]
}

func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// logEnvelope reads one operation back out of the log as the envelope it
// arrived as, which is what a peer would have been sent.
func logEnvelope(t testing.TB, ws *Workspace, id OpID) oplog.Envelope {
	t.Helper()
	var (
		env                 oplog.Envelope
		replica, epoch, sig []byte
		seq, hlc, schemaVer int64
	)
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops WHERE op_id = ?`, id).
		Scan(&replica, &seq, &hlc, &schemaVer, &epoch, &env.Kind, &env.Payload, &sig); err != nil {
		t.Fatalf("read the operation %s back out of the log: %v", id.Short(), err)
	}
	env.OpID = oplog.OpID(id)
	env.WorkspaceID = oplog.WorkspaceID(ws.ID())
	copy(env.ReplicaID[:], replica)
	copy(env.EpochID[:], epoch)
	copy(env.Signature[:], sig)
	env.Seq = uint64(seq)
	env.HLC = oplog.HLC(hlc)
	env.SchemaVer = uint32(schemaVer)
	if err := env.Verify(); err != nil {
		t.Fatalf("the envelope read back out of the log does not verify: %v", err)
	}
	return env
}

// ── (c) a reducer that cannot enumerate still gets correctness ───────────────

// A reducer that reports TouchedEverything must cause a full recompute, and the
// projection must be right afterwards.
//
// The assertion is on nil specifically. An empty slice and nil are opposite
// instructions to Refresh — recompute nothing versus recompute everything — and
// a seam that handed over the empty set it happened to have collected is exactly
// how the incremental path would come to skip the one transaction that needed a
// full pass.
func TestAReducerThatCannotEnumerateCausesAFullRecompute(t *testing.T) {
	ctx := context.Background()
	rec := &refreshLog{}
	counts := &tagCounts{version: 1}
	_, ws := touchedApp(t, t.TempDir(),
		MustReducers(tagReducer{}, sweepReducer{}), rec, counts)
	author := newSyntheticReplica(t)

	ids := make([]ID, 6)
	var seq uint64
	for i := range ids {
		ids[i] = NewID()
		seq++
		if _, err := ws.Apply(ctx, tagEnvelope(t, ws, author, seq, ids[i],
			[]string{"inbox", "urgent", "later"}[i%3])); err != nil {
			t.Fatal(err)
		}
	}

	rec.reset()
	seq++
	// One sweep, rewriting every row by predicate. It cannot name the rows it
	// wrote, and it does not pretend to.
	if got, err := ws.Apply(ctx, kindEnvelope(t, ws, author, seq, "test.sweep", []byte("archive"))); err != nil || got != Applied {
		t.Fatalf("Apply the sweep = %v, %v; want Applied", got, err)
	}

	call := rec.only(t)
	if !call.wasNil {
		t.Fatalf("Refresh was handed %s, want nil — a reducer that could not enumerate "+
			"what it wrote must produce a full recompute, not a partial one",
			renderEntities(call.changed))
	}

	// And the projection is correct: every one of the six rows now carries the
	// swept tag, so the aggregate is one row of six.
	if got := dump(t, ws, "tag_counts", "tag", "n"); got != fmt.Sprintf("%x|%x", "archive", "6") {
		t.Fatalf("tag_counts = %q after the sweep, want archive|6 — the full recompute "+
			"was asked for and did not land", got)
	}
}

// ── (d) nothing reported means no refresh at all ────────────────────────────

// A transaction whose reducers all ran, all reported, and between them wrote no
// row must not refresh at all.
//
// Passing their empty set through would ask for a full recompute in the one
// situation that needs none, which is the mistake the two-state Touched exists
// to make impossible: "I wrote nothing" and "I do not know what I wrote" cannot
// both be the length of a slice.
func TestAnOperationThatWroteNoRowRefreshesNothing(t *testing.T) {
	ctx := context.Background()
	rec := &refreshLog{}
	_, ws := touchedApp(t, t.TempDir(),
		MustReducers(tagReducer{}, lostRaceReducer{}), rec)
	author := newSyntheticReplica(t)

	// One real row first, so the projection has something it *could* have been
	// asked to recompute.
	if _, err := ws.Apply(ctx, tagEnvelope(t, ws, author, 1, NewID(), "inbox")); err != nil {
		t.Fatal(err)
	}

	rec.reset()
	envs := []oplog.Envelope{
		kindEnvelope(t, ws, author, 2, "test.lostrace", []byte("a")),
		kindEnvelope(t, ws, author, 3, "test.lostrace", []byte("b")),
	}
	res, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	if res.Applied != 2 {
		t.Fatalf("res = %+v, want 2 applied — the operations must reach the reducer "+
			"for this to be testing anything", res)
	}
	if calls := rec.snapshot(); len(calls) != 0 {
		t.Fatalf("the projection refreshed %d times for a transaction that wrote no row: %s",
			len(calls), renderCalls(calls))
	}

	// The same holds for a single-operation transaction, which takes commit's
	// path rather than the batch's.
	if got, err := ws.Apply(ctx, kindEnvelope(t, ws, author, 4, "test.lostrace", []byte("c"))); err != nil || got != Applied {
		t.Fatalf("Apply = %v, %v; want Applied", got, err)
	}
	if calls := rec.snapshot(); len(calls) != 0 {
		t.Fatalf("a single losing merge refreshed the projection: %s", renderCalls(calls))
	}
}

// ── (e) a rejected operation does not leak its rows ─────────────────────────

// One rejected operation in a batch must not put its entity into the set the
// projection is refreshed for.
//
// The rejection has to land *after* the reducer reported, or nothing is proved:
// a bad signature is refused at DESIGN.md §7.4 step 2 and a reducer that returns
// an error never reaches tx.record, so in both cases the row was never in
// tx.touched to begin with. An op-derived projection that refuses the operation
// is the case that gets there — the reducer ran, reported, and had its work
// rolled back to the savepoint underneath it.
func TestARejectedOperationDoesNotLeakItsRows(t *testing.T) {
	ctx := context.Background()
	rec := &refreshLog{}
	_, ws := touchedApp(t, t.TempDir(), MustReducers(tagReducer{}), rec, &pickyFeed{poison: "poison"})
	author := newSyntheticReplica(t)

	kept, rejected, alsoKept := NewID(), NewID(), NewID()
	envs := []oplog.Envelope{
		tagEnvelope(t, ws, author, 1, kept, "inbox"),
		tagEnvelope(t, ws, author, 2, rejected, "poison"),
		tagEnvelope(t, ws, author, 3, alsoKept, "urgent"),
	}

	rec.reset()
	res, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatalf("ApplyBatch returned a fatal error for one refused operation: %v", err)
	}
	if res.Applied != 2 || res.Rejected != 1 {
		t.Fatalf("res = %+v, want 2 applied and 1 rejected", res)
	}

	call := rec.only(t)
	if call.wasNil {
		t.Fatal("Refresh was handed nil, so this proves nothing about which rows it was told about")
	}
	for _, e := range call.changed {
		if e.ID == rejected {
			t.Fatalf("the rejected operation's entity is in the changed set: %s\n"+
				"  applyGuarded must unwind tx.touched, or a batch refreshes for rows it rolled back",
				renderEntities(call.changed))
		}
	}
	if len(call.changed) != 2 {
		t.Fatalf("Refresh was handed %s, want exactly the two accepted entities",
			renderEntities(call.changed))
	}

	// And the rolled-back operation left no row behind either, which is what
	// makes the changed set's silence about it correct rather than lucky.
	var n int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM items WHERE id = ?`, rejected).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("the refused operation's row survived the savepoint rollback")
	}
}

// ── (f) the quarantine drain refreshes projections ──────────────────────────

// A drained operation must move the read model, not just materialized state.
//
// The drain reduces outside tx.apply — the operation is already in the log and
// steps 1 to 3 are settled — so the two things tx.apply does for the read model
// have to be done there by hand. Before they were, an upgrade that recovered a
// month of quarantined operations moved every row and left every state-derived
// projection describing the state from before the upgrade: invisible for the
// same reason the remote path's defect was invisible, because the rows are all
// correct and only the projection over them is stale.
func TestTheQuarantineDrainRefreshesStateProjections(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	author := newSyntheticReplica(t)

	// The build before the upgrade has no reducer for test.tag, so the operation
	// is verified, stored and not reduced (DESIGN.md §10.2).
	oldRec := &refreshLog{}
	oldApp, ws := touchedApp(t, dir, Reducers{}, oldRec, &tagCounts{version: 1})
	id := NewID()
	if got, err := ws.Apply(ctx, tagEnvelope(t, ws, author, 1, id, "inbox")); err != nil || got != Quarantined {
		t.Fatalf("Apply on a build with no reducer = %v, %v; want Quarantined", got, err)
	}
	if got := dump(t, ws, "tag_counts", "tag", "n"); got != "" {
		t.Fatalf("tag_counts = %q before the drain, want empty", got)
	}
	if err := oldApp.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// The upgrade: same directory, same projection version — so nothing rebuilds
	// at open and the drain is the only thing that can populate the projection.
	rec := &refreshLog{}
	counts := &tagCounts{version: 1}
	_, ws = touchedApp(t, dir, MustReducers(tagReducer{}), rec, counts)
	if got := dump(t, ws, "tag_counts", "tag", "n"); got != "" {
		t.Fatalf("tag_counts = %q at reopen; the open rebuilt it, so the drain is not "+
			"what this test would be measuring", got)
	}

	rec.reset()
	n, err := ws.DrainQuarantine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("drained %d operations, want 1", n)
	}

	// The row moved.
	var tag string
	if err := ws.Read().QueryRowContext(ctx, `SELECT tag FROM items WHERE id = ?`, id).Scan(&tag); err != nil {
		t.Fatalf("the drain did not reduce the quarantined operation: %v", err)
	}

	// And the projection over it moved with it, which is the half that used to be
	// missing.
	if got, want := dump(t, ws, "tag_counts", "tag", "n"), fmt.Sprintf("%x|%x", "inbox", "1"); got != want {
		t.Fatalf("tag_counts = %q after the drain, want %q — the drained operation moved "+
			"materialized state and left every state projection stale", got, want)
	}

	call := rec.only(t)
	if call.wasNil {
		t.Fatalf("the drain refreshed with nil; it knows exactly which row it wrote")
	}
	if len(call.changed) != 1 || call.changed[0].ID != id || call.changed[0].Model != "items" {
		t.Fatalf("the drain refreshed for %s, want the one row it reduced", renderEntities(call.changed))
	}
}
