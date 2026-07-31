package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// What is proved here is the machinery around a projection, with hand-written
// projections standing in for generated registrations: the version check at
// open, the drop-and-rebuild a bump implies, the position that stops a restart
// replaying from zero, and the co-transactionality that makes a failing
// projection roll the operation back.
//
// The property that a projection's incremental path and its rebuild path agree
// is asserted here on a toy model and again in internal/codegen against the
// notes fixture. It is the one that matters: a projection whose two paths
// disagree looks correct until somebody rebuilds, and then quietly changes
// what the application says (DESIGN.md §7.5).

// ── the model under test ────────────────────────────────────────────────────

// tagReducer is the smallest write model a projection can be interesting over:
// entities that carry one tag, so a count grouped by tag is a real aggregate
// rather than a copy.
type tagReducer struct{}

func (tagReducer) Kind() string          { return "test.tag" }
func (tagReducer) SchemaVersion() uint32 { return 1 }
func (tagReducer) MinReadable() uint32   { return 1 }

func (tagReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	if len(payload) < 16 {
		return TouchedRows(), Reject(ReasonMalformedPayload, "want a 16-byte id and a tag")
	}
	var id ID
	copy(id[:], payload[:16])
	tag := string(payload[16:])

	if _, err := tx.Exec(
		`INSERT INTO items (workspace_id, id, tag, hlc) VALUES (?, ?, ?, ?)
		 ON CONFLICT (workspace_id, id) DO UPDATE SET tag = excluded.tag, hlc = excluded.hlc
		 WHERE excluded.hlc > items.hlc`,
		tx.WorkspaceID(), id, tag, int64(h.HLC)); err != nil {
		return TouchedRows(), err
	}
	// The report, and only the report. A reducer does not call tx.Notify — the
	// generated *repository* does, on the local path, for the UI's change feed —
	// and the two are separate channels on purpose: a peer's operation has no
	// repository call behind it, so the change feed is silent for it and the
	// projection input must not be (DESIGN.md §7.5).
	//
	// This reducer notified until 0.1-f, and it was harmless there and actively
	// misleading here: with a reducer feeding both channels, a projection refresh
	// that read the notices would look exactly like one that read the report, and
	// every test in this package would pass against the defect.
	return TouchedRows(EntityRef{Model: "items", ID: id, Fields: []string{"tag"}}), nil
}

func tagPayload(id ID, tag string) []byte { return append(append([]byte{}, id[:]...), tag...) }

var itemFingerprint = []FingerprintTable{{
	Table:   "items",
	Columns: []string{"id", "tag", "hlc"},
	Key:     []string{"id"},
}}

// ── the projections under test ──────────────────────────────────────────────

// tagCounts is the denormalized aggregate: one row per tag, the number of items
// carrying it. Its incremental path recomputes only the tags the changed
// entities could have moved, which is the whole reason a projection exists —
// and is also where the two paths get a chance to disagree.
type tagCounts struct {
	version int
	// fail makes Refresh return an error, so the test can assert that a
	// projection failure rolls the operation back rather than committing state
	// the projection does not describe.
	fail bool
}

func (t *tagCounts) Name() string { return "tag_counts" }
func (t *tagCounts) Version() int { return t.version }

func (t *tagCounts) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS tag_counts (
		workspace_id BLOB NOT NULL, tag TEXT NOT NULL, n INTEGER NOT NULL,
		PRIMARY KEY (workspace_id, tag)) STRICT`)
	return err
}

func (t *tagCounts) Refresh(tx *sql.Tx, changed []EntityRef) error {
	if t.fail {
		return errors.New("the projection is broken")
	}
	if len(changed) == 0 {
		if _, err := tx.Exec(`DELETE FROM tag_counts`); err != nil {
			return err
		}
		_, err := tx.Exec(
			`INSERT INTO tag_counts (workspace_id, tag, n)
			 SELECT workspace_id, tag, COUNT(*) FROM items GROUP BY workspace_id, tag`)
		return err
	}
	for _, e := range changed {
		// Every tag this entity has ever been counted under, so a retag
		// decrements the tag it left as well as incrementing the one it joined.
		rows, err := tx.Query(
			`SELECT tag FROM items WHERE id = ?
			 UNION
			 SELECT tag FROM tag_counts`, e.ID)
		if err != nil {
			return err
		}
		var tags []string
		for rows.Next() {
			var tag string
			if err := rows.Scan(&tag); err != nil {
				rows.Close()
				return err
			}
			tags = append(tags, tag)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, tag := range tags {
			if _, err := tx.Exec(`DELETE FROM tag_counts WHERE tag = ?`, tag); err != nil {
				return err
			}
			if _, err := tx.Exec(
				`INSERT INTO tag_counts (workspace_id, tag, n)
				 SELECT workspace_id, tag, COUNT(*) FROM items WHERE tag = ? GROUP BY workspace_id, tag`,
				tag); err != nil {
				return err
			}
		}
	}
	return nil
}

// feed is the activity projection: one row per operation, in the order this
// replica applied them. It is deliberately order-dependent, which is why
// DESIGN.md §7.5 keeps projections out of the fingerprint.
type feed struct {
	version int
	// applies counts how many times Apply ran in this process, which is what
	// distinguishes "resumed from its recorded position" from "replayed from
	// zero" — the two are indistinguishable by looking at the rows, because a
	// replay produces the same rows again.
	applies int
}

func (f *feed) Name() string { return "activity" }
func (f *feed) Version() int { return f.version }

func (f *feed) Migrate(tx *sql.Tx) error {
	_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS activity (
		workspace_id BLOB NOT NULL, hlc INTEGER NOT NULL, replica_id BLOB NOT NULL,
		seq INTEGER NOT NULL, kind TEXT NOT NULL,
		PRIMARY KEY (workspace_id, hlc, replica_id, seq)) STRICT`)
	return err
}

func (f *feed) Apply(tx *sql.Tx, h OpHeader, payload []byte) error {
	// A feed is over one model's operations, and this one is over test.tag. The
	// filter is not decoration: a workspace's log also holds the framework's own
	// membership operations — the founding grant every workspace opens with
	// (ROADMAP decision 3) and any later grant — and a feed that counted those
	// would be counting something no reader asked for.
	if h.Kind != "test.tag" {
		return nil
	}
	f.applies++
	_, err := tx.Exec(
		`INSERT OR REPLACE INTO activity (workspace_id, hlc, replica_id, seq, kind)
		 VALUES (?, ?, ?, ?, ?)`,
		h.WorkspaceID, int64(h.HLC), h.ReplicaID, int64(h.Seq), h.Kind)
	return err
}

// ── the harness ─────────────────────────────────────────────────────────────

// projectionApp opens an application whose schema registers ps, creating the
// domain table the reducer writes into. dir is reused across reopens so that a
// restart is a restart rather than a fresh database.
func projectionApp(t *testing.T, dir string, ps ...Projection) (*App, *Workspace) {
	t.Helper()
	cfg := testConfig(t)
	cfg.DataDir = dir
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(tagReducer{}),
		Projections:          MustProjections(ps...),
		Fingerprint:          itemFingerprint,
	}
	// The domain table has to exist before the first operation reduces, and
	// before any projection refreshes over it.
	bare, err := Open(context.Background(), Config{
		AppID: cfg.AppID, DataDir: dir, Logger: cfg.Logger,
	})
	if err != nil {
		t.Fatalf("prepare the domain table: %v", err)
	}
	ws, _ := bare.Active()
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

	app := openTestApp(t, cfg)
	w, ok := app.Active()
	if !ok {
		t.Fatal("the default bootstrap created no workspace")
	}
	return app, w
}

func tag(t *testing.T, ws *Workspace, id ID, name string) {
	t.Helper()
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Emit("test.tag", tagPayload(id, name))
		return err
	}); err != nil {
		t.Fatalf("tag %s: %v", name, err)
	}
}

// dump renders a table as one sorted string, so two of them can be compared for
// equality with a diff a human can read.
func dump(t *testing.T, ws *Workspace, table string, columns ...string) string {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(),
		"SELECT "+strings.Join(columns, ", ")+" FROM "+table)
	if err != nil {
		t.Fatalf("dump %s: %v", table, err)
	}
	defer rows.Close()

	var out []string
	scan := make([]any, len(columns))
	holders := make([]sql.RawBytes, len(columns))
	for i := range scan {
		scan[i] = &holders[i]
	}
	for rows.Next() {
		if err := rows.Scan(scan...); err != nil {
			t.Fatalf("dump %s: %v", table, err)
		}
		parts := make([]string, len(columns))
		for i := range holders {
			parts[i] = fmt.Sprintf("%x", []byte(holders[i]))
		}
		out = append(out, strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("dump %s: %v", table, err)
	}
	sort.Strings(out)
	return strings.Join(out, "\n")
}

// ── the property that matters ───────────────────────────────────────────────

// The incrementally-maintained result and the rebuilt result must agree.
//
// A projection whose two paths disagree is worse than one with no rebuild at
// all: it reads as correct for as long as nobody rebuilds, and then changes
// what the application says without anything having changed in the data.
func TestIncrementalAndRebuiltProjectionsAgree(t *testing.T) {
	ctx := context.Background()
	app, ws := projectionApp(t, t.TempDir(), &tagCounts{version: 1}, &feed{version: 1})
	_ = app

	ids := make([]ID, 6)
	for i := range ids {
		ids[i] = NewID()
		tag(t, ws, ids[i], []string{"inbox", "urgent", "inbox"}[i%3])
	}
	// Retagging is where a naive incremental refresh goes wrong: the tag the
	// entity left has to lose a count, and only the full recompute gets that
	// for free.
	tag(t, ws, ids[0], "archive")
	tag(t, ws, ids[3], "urgent")

	incrementalCounts := dump(t, ws, "tag_counts", "tag", "n")
	incrementalFeed := dump(t, ws, "activity", "hlc", "replica_id", "seq", "kind")
	if incrementalCounts == "" || incrementalFeed == "" {
		t.Fatal("the projections are empty, so comparing them proves nothing")
	}

	if err := ws.RebuildProjections(ctx); err != nil {
		t.Fatalf("RebuildProjections: %v", err)
	}
	if got := dump(t, ws, "tag_counts", "tag", "n"); got != incrementalCounts {
		t.Errorf("the state projection's rebuild disagrees with its incremental path\n  incremental:\n%s\n  rebuilt:\n%s",
			incrementalCounts, got)
	}
	if got := dump(t, ws, "activity", "hlc", "replica_id", "seq", "kind"); got != incrementalFeed {
		t.Errorf("the op projection's rebuild disagrees with its incremental path\n  incremental:\n%s\n  rebuilt:\n%s",
			incrementalFeed, got)
	}
}

// A rebuild starts from nothing, so dropping the tables by hand must change the
// answer not at all.
func TestARebuildSurvivesItsTablesBeingDropped(t *testing.T) {
	ctx := context.Background()
	_, ws := projectionApp(t, t.TempDir(), &tagCounts{version: 1}, &feed{version: 1})

	for i := range 4 {
		tag(t, ws, NewID(), fmt.Sprintf("t%d", i%2))
	}
	want := dump(t, ws, "tag_counts", "tag", "n")

	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`DROP TABLE tag_counts`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := ws.RebuildProjections(ctx, "tag_counts"); err != nil {
		t.Fatalf("RebuildProjections: %v", err)
	}
	if got := dump(t, ws, "tag_counts", "tag", "n"); got != want {
		t.Errorf("the rebuild from a dropped table produced\n%s\nwant\n%s", got, want)
	}
}

// ── versioning ──────────────────────────────────────────────────────────────

// A version bump is how a projection bug ships (DESIGN.md §7.5). The tables the
// old version left must be gone, not merged into.
func TestAVersionBumpDropsAndRebuilds(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	app, ws := projectionApp(t, dir, &tagCounts{version: 1})
	for range 3 {
		tag(t, ws, NewID(), "inbox")
	}
	// A row the old version wrote and the new one would never produce. If the
	// bump merged rather than rebuilt, it survives.
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`INSERT INTO tag_counts (workspace_id, tag, n) VALUES (?, 'stale', 99)`, ws.ID())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if v, ok, err := ws.ProjectionVersion(ctx, "tag_counts"); err != nil || !ok || v != 1 {
		t.Fatalf("recorded version = %d/%v (%v), want 1", v, ok, err)
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	_, ws = projectionApp(t, dir, &tagCounts{version: 2})
	if v, _, _ := ws.ProjectionVersion(ctx, "tag_counts"); v != 2 {
		t.Errorf("recorded version = %d after the bump, want 2", v)
	}
	var stale int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM tag_counts WHERE tag = 'stale'`).Scan(&stale); err != nil {
		t.Fatal(err)
	}
	if stale != 0 {
		t.Error("a row from the previous version survived the bump — the tables were not dropped")
	}
	if got := dump(t, ws, "tag_counts", "tag", "n"); got == "" {
		t.Error("the bump dropped the tables and did not rebuild them")
	}
}

// A projection registered against a workspace that already holds data is built
// from that data, not from the operations that arrive afterwards. That is the
// normal way one is introduced.
func TestANewProjectionIsBuiltFromExistingData(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	app, ws := projectionApp(t, dir)
	for range 5 {
		tag(t, ws, NewID(), "inbox")
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	_, ws = projectionApp(t, dir, &tagCounts{version: 1}, &feed{version: 1})
	var counted, entries int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COALESCE(SUM(n), 0) FROM tag_counts`).Scan(&counted); err != nil {
		t.Fatal(err)
	}
	if counted != 5 {
		t.Errorf("the new state projection counted %d items, want 5", counted)
	}
	if err := ws.Read().QueryRowContext(ctx, `SELECT COUNT(*) FROM activity`).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if entries != 5 {
		t.Errorf("the new op projection holds %d entries, want 5 — it did not replay the log", entries)
	}
}

// ── position bookkeeping ────────────────────────────────────────────────────

// A restart must not re-feed the log. Rows alone cannot tell — a replay writes
// the same rows again — so the projection counts its own Apply calls.
func TestAnOpProjectionDoesNotReplayFromZeroOnRestart(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	app, ws := projectionApp(t, dir, &feed{version: 1})
	for range 4 {
		tag(t, ws, NewID(), "inbox")
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	restarted := &feed{version: 1}
	_, ws = projectionApp(t, dir, restarted)
	if restarted.applies != 0 {
		t.Errorf("the restart fed the projection %d operations, want 0 — it replayed from zero", restarted.applies)
	}

	// And the cursor is honoured rather than merely present: rewound to just
	// after the first tag operation, the reopen feeds it exactly the remaining
	// three. The first *operation* is the founding grant, which this feed does
	// not count, so the position has to name the first one it does.
	first := firstTagPosition(t, ws)
	if err := ws.Commit(ctx, func(tx *Tx) error {
		return setMeta(tx.ctx, tx.sqlTx, projectionPositionKey+"activity", first.encode())
	}); err != nil {
		t.Fatal(err)
	}
	if err := ws.impl.app.pub.Close(ctx); err != nil {
		t.Fatal(err)
	}

	resumed := &feed{version: 1}
	_, ws = projectionApp(t, dir, resumed)
	if resumed.applies != 3 {
		t.Errorf("resuming from the recorded position fed %d operations, want 3", resumed.applies)
	}
	var entries int
	if err := ws.Read().QueryRowContext(ctx, `SELECT COUNT(*) FROM activity`).Scan(&entries); err != nil {
		t.Fatal(err)
	}
	if entries != 4 {
		t.Errorf("the feed holds %d entries after a resume, want 4", entries)
	}
}

// firstTagPosition is firstPosition for the first operation the feed under test
// actually counts, skipping the framework's own.
func firstTagPosition(t *testing.T, ws *Workspace) position {
	t.Helper()
	var hlc, seq int64
	var rep ReplicaID
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT hlc, replica_id, seq FROM ops WHERE workspace_id = ? AND kind = 'test.tag'
		  ORDER BY hlc, replica_id, seq LIMIT 1`, ws.ID()).Scan(&hlc, &rep, &seq); err != nil {
		t.Fatalf("read the first tag operation: %v", err)
	}
	return position{HLC: HLC(hlc), Replica: rep, Seq: uint64(seq)}
}

func firstPosition(t *testing.T, ws *Workspace) position {
	t.Helper()
	var hlc, seq int64
	var rep ReplicaID
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT hlc, replica_id, seq FROM ops WHERE workspace_id = ?
		  ORDER BY hlc, replica_id, seq LIMIT 1`, ws.ID()).Scan(&hlc, &rep, &seq); err != nil {
		t.Fatalf("read the first operation: %v", err)
	}
	return position{HLC: HLC(hlc), Replica: rep, Seq: uint64(seq)}
}

// ── co-transactionality ─────────────────────────────────────────────────────

// A projection runs inside the reduction's transaction, so a projection that
// fails takes the operation with it. Anything else would leave state the
// projection does not describe, which is the condition a query must never be
// able to observe (DESIGN.md §7.5).
func TestAFailingProjectionRollsBackTheOperation(t *testing.T) {
	ctx := context.Background()
	broken := &tagCounts{version: 1}
	_, ws := projectionApp(t, t.TempDir(), broken)

	id := NewID()
	broken.fail = true
	err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("test.tag", tagPayload(id, "inbox"))
		return err
	})
	if err == nil {
		t.Fatal("Commit succeeded though the projection failed")
	}

	var items, ops int
	if err := ws.Read().QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&items); err != nil {
		t.Fatal(err)
	}
	if items != 0 {
		t.Error("the row is there — the reduction committed without its projection")
	}
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ops WHERE kind = 'test.tag'`).Scan(&ops); err != nil {
		t.Fatal(err)
	}
	if ops != 0 {
		t.Error("the operation is in the log — the projection failure did not roll it back")
	}
}

// The op-derived half of the same promise, which fails on a different path: its
// Apply runs inside tx.apply rather than at the end of the transaction.
func TestAFailingOpProjectionRollsBackTheOperation(t *testing.T) {
	ctx := context.Background()
	_, ws := projectionApp(t, t.TempDir(), &brokenFeed{})

	err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("test.tag", tagPayload(NewID(), "inbox"))
		return err
	})
	if err == nil {
		t.Fatal("Commit succeeded though the op projection failed")
	}
	var items int
	if err := ws.Read().QueryRowContext(ctx, `SELECT COUNT(*) FROM items`).Scan(&items); err != nil {
		t.Fatal(err)
	}
	if items != 0 {
		t.Error("the row is there — the reduction committed without its projection")
	}
}

type brokenFeed struct{}

func (brokenFeed) Name() string          { return "broken" }
func (brokenFeed) Version() int          { return 1 }
func (brokenFeed) Migrate(*sql.Tx) error { return nil }

// It fails for the operation under test and not for the framework's membership
// operations, which every workspace's log now begins with: a projection that
// refused those would fail during Open, before the test has emitted anything.
func (brokenFeed) Apply(_ *sql.Tx, h OpHeader, _ []byte) error {
	if h.Kind != "test.tag" {
		return nil
	}
	return errors.New("no")
}

// ── the fingerprint boundary ────────────────────────────────────────────────

// Adding, bumping, and rebuilding a projection must all leave the write-model
// fingerprint exactly where it was.
//
// This is DESIGN.md §7.5's boundary, and it has to be enforced rather than
// documented: a projection is explicitly permitted to be order-dependent, so
// one that fed the convergence hash would make a perfectly correct activity
// feed fail the convergence assertion of §13.3 for doing its job.
func TestProjectionsNeverEnterTheFingerprint(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	app, ws := projectionApp(t, dir)
	for range 4 {
		tag(t, ws, NewID(), "inbox")
	}
	before, err := ws.Fingerprint(ctx, itemFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Adding two projections to a workspace that already holds data.
	app, ws = projectionApp(t, dir, &tagCounts{version: 1}, &feed{version: 1})
	added, err := ws.Fingerprint(ctx, itemFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if added != before {
		t.Errorf("adding a projection moved the fingerprint\n  before: %s\n  after:  %s",
			FingerprintHex(before), FingerprintHex(added))
	}

	// Rebuilding them.
	if err := ws.RebuildProjections(ctx); err != nil {
		t.Fatal(err)
	}
	if rebuilt, _ := ws.Fingerprint(ctx, itemFingerprint); rebuilt != before {
		t.Errorf("rebuilding a projection moved the fingerprint\n  before: %s\n  after:  %s",
			FingerprintHex(before), FingerprintHex(rebuilt))
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// And bumping one, which drops and recomputes its tables.
	_, ws = projectionApp(t, dir, &tagCounts{version: 7}, &feed{version: 3})
	if bumped, _ := ws.Fingerprint(ctx, itemFingerprint); bumped != before {
		t.Errorf("bumping a projection moved the fingerprint\n  before: %s\n  after:  %s",
			FingerprintHex(before), FingerprintHex(bumped))
	}
}

// ── the horizon ─────────────────────────────────────────────────────────────

// A feed has to be able to say where its own history stops. With no compaction
// the floor is zero and the horizon is the oldest operation retained, which is
// the answer a UI renders as the beginning of what it can show.
func TestProjectionHorizonNamesTheOldestReachableOperation(t *testing.T) {
	ctx := context.Background()
	_, ws := projectionApp(t, t.TempDir(), &feed{version: 1})

	// A workspace is never empty: its first operation is the founding grant
	// (ROADMAP decision 3), so the horizon of a workspace nobody has written to
	// is that grant's clock rather than zero.
	opened, err := ws.ProjectionHorizon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if opened != firstPosition(t, ws).HLC {
		t.Errorf("the horizon of a freshly created workspace is %s, want its founding grant's clock %s",
			opened, firstPosition(t, ws).HLC)
	}

	for range 3 {
		tag(t, ws, NewID(), "inbox")
	}
	got, err := ws.ProjectionHorizon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got != firstPosition(t, ws).HLC {
		t.Errorf("the horizon is %s, want the oldest operation's clock %s", got, firstPosition(t, ws).HLC)
	}

	// A cut epoch moves the floor, and the horizon has to move with it or a
	// feed will present a truncated history as the whole story.
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(
			`INSERT INTO epochs (workspace_id, epoch_id, floor_hlc, created_hlc, created_by,
			                     snapshot_hash, cert)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			ws.ID(), make([]byte, 32), int64(got)+1000, int64(got), make([]byte, 32),
			[]byte{}, []byte{})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	above, err := ws.ProjectionHorizon(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if above != got+1000 {
		t.Errorf("the horizon is %s below an epoch floor that archived everything under it", above)
	}
}

// ── registry hygiene ────────────────────────────────────────────────────────

func TestRebuildNamesTheProjectionsItKnows(t *testing.T) {
	_, ws := projectionApp(t, t.TempDir(), &tagCounts{version: 1}, &feed{version: 1})

	err := ws.RebuildProjections(context.Background(), "nope")
	if err == nil {
		t.Fatal("rebuilding an unknown projection succeeded")
	}
	if !strings.Contains(err.Error(), "activity") || !strings.Contains(err.Error(), "tag_counts") {
		t.Errorf("the error does not name the registered projections: %v", err)
	}
}

func TestNewProjectionsRefusesADuplicateNameAndANonProjection(t *testing.T) {
	if _, err := NewProjections(&feed{version: 1}, &feed{version: 2}); err == nil {
		t.Error("two projections with one name were accepted")
	}
	if _, err := NewProjections(nameOnly{}); err == nil {
		t.Error("a type implementing neither flavour was accepted")
	}
}

type nameOnly struct{}

func (nameOnly) Name() string          { return "inert" }
func (nameOnly) Version() int          { return 1 }
func (nameOnly) Migrate(*sql.Tx) error { return nil }
