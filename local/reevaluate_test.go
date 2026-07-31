package local

import (
	"context"
	"database/sql"
	"encoding/binary"
	"testing"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// DESIGN.md §9.4's re-evaluation pass: the stolen laptop.
//
// The reducer under test is deliberately not the counter one every other test
// here uses. It writes rows keyed by an entity id, one column merged
// last-writer-wins and one accumulated, because those are the two shapes a
// recompute has to get right and they fail differently: a last-writer-wins
// column that was not recomputed keeps the revoked device's value, and an
// accumulator that was replayed without being cleared first double-counts.

type itemReducer struct{}

func (itemReducer) Kind() string          { return "test.item" }
func (itemReducer) SchemaVersion() uint32 { return 1 }
func (itemReducer) MinReadable() uint32   { return 1 }

// itemPayload is id ‖ hits ‖ label.
func itemPayload(id ID, hits int64, label string) []byte {
	out := make([]byte, 0, 16+8+len(label))
	out = append(out, id[:]...)
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(hits))
	out = append(out, n[:]...)
	return append(out, label...)
}

func (itemReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	if len(payload) < 24 {
		return TouchedRows(), Reject(ReasonMalformedPayload, "want at least 24 bytes")
	}
	var id ID
	copy(id[:], payload[:16])
	hits := int64(binary.BigEndian.Uint64(payload[16:24]))
	label := string(payload[24:])

	if _, err := tx.Exec(
		`INSERT INTO items (workspace_id, id, label, label_hlc, hits) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (workspace_id, id) DO UPDATE SET
		   label = CASE WHEN excluded.label_hlc > items.label_hlc THEN excluded.label ELSE items.label END,
		   label_hlc = MAX(items.label_hlc, excluded.label_hlc),
		   hits = items.hits + excluded.hits`,
		tx.WorkspaceID(), id[:], label, int64(h.HLC), hits); err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(EntityRef{Model: "items", ID: id, Fields: []string{"label", "hits"}}), nil
}

var itemsFingerprint = []FingerprintTable{{
	Table:   "items",
	Columns: []string{"id", "label", "label_hlc", "hits"},
	Key:     []string{"id"},
}}

func itemTestApp(t *testing.T) (*App, *Workspace) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(itemReducer{}),
		Fingerprint:          itemsFingerprint,
	}
	app := openTestApp(t, cfg)
	ws, _ := app.Active()
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE items (
			workspace_id BLOB NOT NULL, id BLOB NOT NULL,
			label TEXT NOT NULL, label_hlc INTEGER NOT NULL, hits INTEGER NOT NULL,
			PRIMARY KEY (workspace_id, id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return app, ws
}

func (s stranger) item(t *testing.T, ws *Workspace, seq uint64, hlc uint64, id ID, hits int64, label string) oplog.Envelope {
	t.Helper()
	return s.op(t, ws, seq, "test.item", itemPayload(id, hits, label), PackHLC(hlc, 0))
}

// wallNow is the workspace's own clock in milliseconds, which every synthetic
// HLC here is derived from. A literal would sort *below* the operations this
// replica authors — its clock is a wall-clock reading — and a merge the test
// meant to win would silently lose.
func wallNow(ws *Workspace) uint64 { return uint64(ws.impl.clock.Now()) >> 16 }

// commitItem authors one through the local path, so the workspace's own device
// is a real author in these tests rather than only a granter.
func commitItem(t *testing.T, ws *Workspace, id ID, hits int64, label string) {
	t.Helper()
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Emit("test.item", itemPayload(id, hits, label))
		return err
	}); err != nil {
		t.Fatalf("commit an item: %v", err)
	}
}

func itemRow(t *testing.T, ws *Workspace, id ID) (label string, hits int64, found bool) {
	t.Helper()
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT label, hits FROM items WHERE workspace_id = ? AND id = ?`, ws.ID(), id[:]).
		Scan(&label, &hits)
	switch {
	case err == sql.ErrNoRows:
		return "", 0, false
	case err != nil:
		t.Fatal(err)
	}
	return label, hits, true
}

// revoke has the workspace's owner revoke a key from an effective HLC, through
// the ordinary apply path — which is where §9.4's pass hangs.
func revoke(t *testing.T, ws *Workspace, subject ReplicaID, effective HLC, reason string) {
	t.Helper()
	v := auth.Revoke{Subject: auth.SubjectKey(subject), Effective: auth.HLC(effective), Reason: reason}
	emitAuth(t, ws, auth.KindRevoke, v.Marshal())
}

// The scenario phase 5 exists for: a device is revoked as of a moment in the
// past, and the work it authored after that moment is un-applied and the
// affected entities recomputed from the log.
func TestARetroactiveRevocationUnappliesAndRecomputes(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	thief := newStranger(t)
	admitReplica(t, ws, ReplicaID(thief.pub))

	shared, stolen := NewID(), NewID()

	// Legitimate history first: the owner's own work on the shared entity.
	commitItem(t, ws, shared, 2, "mine")

	// Then the stolen device: an edit to the shared entity that wins the merge,
	// and an entity of its own that exists for no other reason.
	theft := wallNow(ws) + 1_000
	if got, err := ws.Apply(ctx, thief.item(t, ws, 1, theft+1, shared, 3, "theirs")); err != nil || got != Applied {
		t.Fatalf("the thief's edit = %v, %v; want Applied", got, err)
	}
	if got, err := ws.Apply(ctx, thief.item(t, ws, 2, theft+2, stolen, 1, "only theirs")); err != nil || got != Applied {
		t.Fatalf("the thief's create = %v, %v; want Applied", got, err)
	}

	if label, hits, _ := itemRow(t, ws, shared); label != "theirs" || hits != 5 {
		t.Fatalf("before the revocation the shared entity is %q/%d, want theirs/5", label, hits)
	}
	if _, _, found := itemRow(t, ws, stolen); !found {
		t.Fatal("the thief's own entity is missing before the revocation")
	}

	// The revocation reaches back to the moment the laptop was taken.
	revoke(t, ws, ReplicaID(thief.pub), HLC(PackHLC(theft, 0)), "stolen laptop")

	// The operations are quarantined and retained.
	var kept, applied int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*), COALESCE(SUM(applied), 0) FROM ops WHERE replica_id = ?`,
		thief.pub[:]).Scan(&kept, &applied); err != nil {
		t.Fatal(err)
	}
	if kept != 2 {
		t.Errorf("the log holds %d of the revoked device's operations, want 2 retained for audit", kept)
	}
	if applied != 0 {
		t.Errorf("%d of the revoked device's operations are still applied", applied)
	}

	// The shared entity is recomputed from what remains: the owner's value, and
	// the owner's accumulation only. A replay that had not cleared the row first
	// would report 5 hits here, and a pass that only marked rows would report
	// "theirs".
	label, hits, found := itemRow(t, ws, shared)
	if !found {
		t.Fatal("the shared entity was removed; only the revoked device's contribution should be")
	}
	if label != "mine" {
		t.Errorf("label = %q, want mine — the revoked device's write survived the re-evaluation", label)
	}
	if hits != 2 {
		t.Errorf("hits = %d, want 2 — the recompute replayed without clearing, or did not run", hits)
	}

	// And an entity whose whole history was the revoked device's is gone.
	if _, _, found := itemRow(t, ws, stolen); found {
		t.Error("an entity created only by the revoked device is still materialized")
	}

	// Nothing was reported as unrecoverable: the epoch floor is zero, so the log
	// reaches the whole history of both entities.
	reports, err := ws.UnrecoverableRevocations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 0 {
		t.Errorf("reported %d unrecoverable revocations with a complete log: %+v", len(reports), reports)
	}
}

// The pass publishes `local:workspace-changed`, because every entity in the
// workspace may have moved and no per-model event describes that (§9.4).
func TestARetroactiveRevocationAnnouncesItself(t *testing.T) {
	ctx := context.Background()
	app, ws := itemTestApp(t)

	thief := newStranger(t)
	admitReplica(t, ws, ReplicaID(thief.pub))
	id := NewID()
	theft := wallNow(ws) + 1_000
	if got, _ := ws.Apply(ctx, thief.item(t, ws, 1, theft+1, id, 1, "theirs")); got != Applied {
		t.Fatal("the thief's operation did not apply")
	}

	ch, unsubscribe := app.Events().Subscribe(TopicWorkspaceChanged)
	defer unsubscribe()

	revoke(t, ws, ReplicaID(thief.pub), HLC(PackHLC(theft, 0)), "stolen laptop")
	app.Events().Flush()

	select {
	case ev := <-ch:
		if ev.Topic != TopicWorkspaceChanged {
			t.Errorf("event topic = %q, want %q", ev.Topic, TopicWorkspaceChanged)
		}
	default:
		t.Fatal("the re-evaluation pass published no local:workspace-changed event")
	}
}

// A revocation reaches only what it says it reaches. Work authored before the
// effective HLC stays applied, which is what makes "revoke as of the moment the
// laptop was stolen" a different act from "revoke everything they ever did".
func TestARevocationLeavesEarlierWorkApplied(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	device := newStranger(t)
	admitReplica(t, ws, ReplicaID(device.pub))

	early, late := NewID(), NewID()
	cut := wallNow(ws) + 1_000
	if got, _ := ws.Apply(ctx, device.item(t, ws, 1, cut-10, early, 4, "before")); got != Applied {
		t.Fatal("the earlier operation did not apply")
	}
	if got, _ := ws.Apply(ctx, device.item(t, ws, 2, cut+10, late, 7, "after")); got != Applied {
		t.Fatal("the later operation did not apply")
	}

	revoke(t, ws, ReplicaID(device.pub), HLC(PackHLC(cut, 0)), "left the company")

	if label, hits, found := itemRow(t, ws, early); !found || label != "before" || hits != 4 {
		t.Errorf("the earlier entity is %q/%d found=%v, want before/4 — a revocation reached "+
			"work authored before its effective HLC", label, hits, found)
	}
	if _, _, found := itemRow(t, ws, late); found {
		t.Error("the later entity survived a revocation that covers it")
	}
}

// §9.4's honest limitation, and the one thing the pass must never do quietly.
//
// With an epoch floor above zero the log no longer reaches the whole history of
// the affected entities, and this build has no snapshot to start a replay from
// (v0.5.0). So the operations are still quarantined — §9.4 requires that — and
// the state that cannot be recomputed is reported rather than half-rebuilt or
// silently left looking correct.
func TestAnUnrecomputableRevocationIsReportedRatherThanFaked(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	device := newStranger(t)
	admitReplica(t, ws, ReplicaID(device.pub))

	id := NewID()
	cut := wallNow(ws) + 1_000
	if got, _ := ws.Apply(ctx, device.item(t, ws, 1, cut+1, id, 3, "theirs")); got != Applied {
		t.Fatal("the operation did not apply")
	}

	// A compacted workspace: an epoch whose floor is above the operations the
	// revocation reaches. Written directly because `epoch.cut` has no reducer
	// until v0.5.0, which is the same reason the pass refuses.
	epoch := make([]byte, 32)
	epoch[0] = 9
	if err := ws.Commit(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(
			`INSERT INTO epochs (workspace_id, epoch_id, parent_epoch, floor_hlc, created_hlc,
			                     created_by, snapshot_hash, cert)
			 VALUES (?, ?, NULL, ?, ?, ?, x'', x'')`,
			ws.ID(), epoch, int64(PackHLC(cut-500, 0)), int64(PackHLC(cut-500, 0)),
			ws.impl.replicaID[:]); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE workspaces SET epoch_id = ? WHERE workspace_id = ?`, epoch, ws.ID())
		return err
	}); err != nil {
		t.Fatalf("declare an epoch: %v", err)
	}

	revoke(t, ws, ReplicaID(device.pub), HLC(PackHLC(cut, 0)), "stolen laptop")

	// Quarantined, as §9.4 requires, whether or not the state could be repaired.
	var applied int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COALESCE(SUM(applied), 0) FROM ops WHERE replica_id = ?`, device.pub[:]).
		Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 0 {
		t.Errorf("%d of the revoked device's operations are still applied", applied)
	}

	// The state was not touched, because it could not be rebuilt.
	if label, hits, found := itemRow(t, ws, id); !found || label != "theirs" || hits != 3 {
		t.Errorf("the entity is %q/%d found=%v — the pass rebuilt from a log that does not "+
			"reach the whole history, which is the one thing it must not do", label, hits, found)
	}

	// And it said so, durably, where a diagnostics bundle will find it.
	reports, err := ws.UnrecoverableRevocations(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 {
		t.Fatalf("reported %d unrecoverable revocations, want 1 — silence here is the failure "+
			"mode §9.4 names", len(reports))
	}
	got := reports[0]
	if got.Subject != auth.SubjectKey(device.pub).String() {
		t.Errorf("report names %s, want the revoked device %s", got.Subject, device.pub.Short())
	}
	if len(got.Ops) != 1 {
		t.Errorf("the report lists %d operations, want the 1 it could not unwind", len(got.Ops))
	}
	if got.EpochFloor == 0 {
		t.Error("the report does not carry the floor that made the recompute impossible")
	}
	if got.Reason == "" {
		t.Error("the report carries no prose, so a bundle would show a bare id")
	}
}

// A revoked device that was re-admitted keeps its work. The pass asks the same
// authorization question the apply path asks rather than re-implementing "the
// subject's operations above the effective HLC", and a grant authored after the
// revocation's effective HLC re-admits the subject (auth.RevokedAt).
func TestARegrantedDeviceKeepsItsOperations(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	device := newStranger(t)
	admitReplica(t, ws, ReplicaID(device.pub))

	id := NewID()
	cut := wallNow(ws) + 1_000
	if got, _ := ws.Apply(ctx, device.item(t, ws, 1, cut+50, id, 2, "theirs")); got != Applied {
		t.Fatal("the operation did not apply")
	}

	// The revocation reaches back before the operation; the grant that follows it
	// is authored after the effective HLC, so it re-admits the device.
	revoke(t, ws, ReplicaID(device.pub), HLC(PackHLC(cut, 0)), "mistake")
	if label, _, found := itemRow(t, ws, id); found {
		t.Fatalf("the entity survived the revocation as %q", label)
	}

	emitAuth(t, ws, auth.KindGrant,
		grantPayload(t, ws, auth.SubjectKey(device.pub), auth.UserID{}, auth.RoleEditor, 0))
	if n, err := ws.DrainQuarantine(ctx); err != nil || n != 1 {
		t.Fatalf("drain after the re-grant = %d, %v; want the operation to become applicable", n, err)
	}
	if label, hits, found := itemRow(t, ws, id); !found || label != "theirs" || hits != 2 {
		t.Errorf("the re-admitted device's entity is %q/%d found=%v, want theirs/2", label, hits, found)
	}

	// And a second revocation with the same effective HLC now finds nothing to
	// undo, because the later grant answers for it.
	revoke(t, ws, ReplicaID(device.pub), HLC(PackHLC(cut, 0)), "again")
	if _, _, found := itemRow(t, ws, id); !found {
		t.Error("a revocation un-applied work that a later grant re-authorized")
	}
}

// A revocation that arrives while this build cannot interpret it — the v0.1.0
// backlog — runs the same pass when the drain finally applies it. Otherwise a
// workspace's state would depend on when a revocation became readable.
func TestTheDrainRunsTheReEvaluationPassToo(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	device := newStranger(t)
	admitReplica(t, ws, ReplicaID(device.pub))
	admin := newStranger(t)

	id := NewID()
	cut := wallNow(ws) + 1_000
	if got, _ := ws.Apply(ctx, device.item(t, ws, 1, cut+5, id, 1, "theirs")); got != Applied {
		t.Fatal("the operation did not apply")
	}

	// An admin's revocation, arriving before the admin's own grant does.
	v := auth.Revoke{Subject: auth.SubjectKey(device.pub), Effective: auth.HLC(PackHLC(cut, 0)), Reason: "stolen"}
	rev := admin.op(t, ws, 1, auth.KindRevoke, v.Marshal(), PackHLC(cut+100, 0))
	if got, _ := ws.Apply(ctx, rev); got != Quarantined {
		t.Fatal("a revocation from an unauthorized admin should quarantine")
	}
	if _, _, found := itemRow(t, ws, id); !found {
		t.Fatal("a quarantined revocation had an effect")
	}

	admitReplica(t, ws, ReplicaID(admin.pub)) // editor is not enough for auth.revoke
	emitAuth(t, ws, auth.KindGrant,
		grantPayload(t, ws, auth.SubjectKey(admin.pub), auth.UserID{}, auth.RoleAdmin, 0))

	if n, err := ws.DrainQuarantine(ctx); err != nil || n != 1 {
		t.Fatalf("drain = %d, %v; want the revocation to become applicable", n, err)
	}
	if label, _, found := itemRow(t, ws, id); found {
		t.Errorf("the entity is still %q — a revocation applied by the drain ran no "+
			"re-evaluation pass, so the same log gives two different states", label)
	}
	var applied int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COALESCE(SUM(applied), 0) FROM ops WHERE replica_id = ?`, device.pub[:]).
		Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 0 {
		t.Error("the drained revocation left the revoked device's operations applied")
	}
}
