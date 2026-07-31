package local

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"database/sql"
	"encoding/binary"
	"testing"
	"time"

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

// opApplied reports whether one operation is applied, and whether it is held at
// all. The two are different answers — retained-and-unapplied is what §9.4 asks
// for and dropped is what it forbids — so a bool would hide the failure.
func opApplied(t *testing.T, ws *Workspace, id OpID) (applied, held bool) {
	t.Helper()
	var flag int
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT applied FROM ops WHERE workspace_id = ? AND op_id = ?`, ws.ID(), id).Scan(&flag)
	switch {
	case err == sql.ErrNoRows:
		return false, false
	case err != nil:
		t.Fatal(err)
	}
	return flag == 1, true
}

// counterRow reads what the `counters` table holds for one replica, which is the
// write model the recompute has to rebuild.
func counterRow(t *testing.T, ws *Workspace, replica ReplicaID) (pos int64, found bool) {
	t.Helper()
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT pos FROM counters WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), replica[:]).Scan(&pos)
	switch {
	case err == sql.ErrNoRows:
		return 0, false
	case err != nil:
		t.Fatal(err)
	}
	return pos, true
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

// The back-dated revocation, from the public API rather than from a hand-built
// payload — which is the whole of phase 5's exit criterion. Every other test in
// this file emits the operation directly, so all of them would keep passing on a
// build where §9.4's pass was unreachable by an application.
func TestRevokeDeviceReachesBackWhenItIsGivenAnHLC(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	thief := newStranger(t)
	admitReplica(t, ws, ReplicaID(thief.pub))

	honest, stolen := NewID(), NewID()
	theft := wallNow(ws) + 1_000
	if got, _ := ws.Apply(ctx, thief.item(t, ws, 1, theft-10, honest, 1, "before")); got != Applied {
		t.Fatal("the operation authored before the theft did not apply")
	}
	if got, _ := ws.Apply(ctx, thief.item(t, ws, 2, theft+10, stolen, 1, "after")); got != Applied {
		t.Fatal("the operation authored after the theft did not apply")
	}

	if err := ws.RevokeDevice(ctx, ReplicaID(thief.pub), HLC(PackHLC(theft, 0)),
		"stolen at the airport"); err != nil {
		t.Fatalf("revoke as of the theft: %v", err)
	}

	if _, _, found := itemRow(t, ws, honest); !found {
		t.Error("the work authored before the effective HLC was un-applied — a back-dated " +
			"revocation reaches what it says it reaches and no further")
	}
	if _, _, found := itemRow(t, ws, stolen); found {
		t.Error("the work authored after the effective HLC survived, so the API passed the " +
			"HLC on and §9.4's pass did not run, or the HLC did not reach the payload")
	}

	// The record carries the reach that was asked for, and not this transaction's
	// reading — which is the difference the parameter exists to make.
	var effective int64
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT effective_hlc FROM revocations WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), thief.pub[:]).Scan(&effective); err != nil {
		t.Fatal(err)
	}
	if HLC(effective) != PackHLC(theft, 0) {
		t.Errorf("effective_hlc = %d, want %d — the revocation was recorded from now",
			effective, PackHLC(theft, 0))
	}
}

// The sentinel: a zero HLC is this transaction's reading, which is what the
// three-argument form DESIGN.md §3.1 prints did and what the ordinary case
// wants. A revocation that reached back by accident would un-apply the subject's
// whole history the first time an application forgot the parameter.
func TestRevokeDeviceFromZeroTakesEffectNowAndUnappliesNothing(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	device := newStranger(t)
	admitReplica(t, ws, ReplicaID(device.pub))

	id := NewID()
	if got, _ := ws.Apply(ctx, device.item(t, ws, 1, wallNow(ws)-10, id, 2, "theirs")); got != Applied {
		t.Fatal("the operation did not apply")
	}

	if err := ws.RevokeDevice(ctx, ReplicaID(device.pub), 0, "left the company"); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	if label, hits, found := itemRow(t, ws, id); !found || label != "theirs" || hits != 2 {
		t.Errorf("the entity is %q/%d found=%v — a revocation with no HLC reached backwards",
			label, hits, found)
	}
	if role, ok := memberRole(t, ws, ReplicaID(device.pub)); ok {
		t.Errorf("the revoked device still holds %s from now on", role)
	}
}

// ── §9.5's cap: the arrival that takes a seat back ──────────────────────────

// The second trigger of §9.4's pass, and the bug it fixes.
//
// A device that redeems a single-use invitation in its own partition admits its
// own enrollment: it has observed no other, so nothing precedes it. When the
// *earlier* redemption arrives it takes the one seat, and this is the replica
// where that has to un-apply something — everywhere else the loser was never
// admitted in the first place. Without the pass this replica sat at a fixed
// point holding two members against a cap of one, and no delivery would ever
// change it, because nothing re-examines an operation that applied.
func TestAnEarlierEnrollmentDisplacesOneAlreadyAdmitted(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 3)
	owner, first, second := devs[0], devs[1], devs[2]

	inv, err := owner.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 1,
	})
	if err != nil {
		t.Fatalf("mint a single-use invitation: %v", err)
	}

	// Both redeem, each having seen nothing of the other. `devices` gives the
	// second device the later clock, so the first redemption is the earlier one
	// in (HLC, op_id) order however this run schedules them.
	if err := first.Enroll(ctx, inv); err != nil {
		t.Fatalf("the first redemption: %v", err)
	}
	if err := second.Enroll(ctx, inv); err != nil {
		t.Fatalf("the second redemption, in its own partition: %v", err)
	}
	if role, ok := memberRole(t, second, second.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Fatalf("the second device admitted its own enrollment as (%s, %v), want editor — "+
			"the premise of this test is that a partitioned replica admits itself", role, ok)
	}

	// And it goes to work on the strength of a capability it is about to lose.
	work := emitInc(t, second, 5)

	if got := deliver(t, first, lastOpOfKind(t, first, KindAuthEnroll), second); got != Applied {
		t.Fatalf("the earlier redemption applied as %v at the losing replica, want Applied", got)
	}

	// The seat is the earlier redemption's, on the replica that had given it away.
	if role, ok := memberRole(t, second, first.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Errorf("the earlier redemption holds (%s, %v) here, want the editor it redeemed", role, ok)
	}
	if role, ok := memberRole(t, second, second.impl.replicaID); ok {
		t.Errorf("this replica still holds %s against max_uses = 1, and the earlier enrollment "+
			"is admitted too — the cap counted, and nobody gave the seat back", role)
	}

	// Retained, not deleted: §9.4's "quarantined, retained for audit" is what
	// makes this repairable if the earlier enrollment is itself ever undone.
	if applied, held := opApplied(t, second, lastOpOfKind(t, second, KindAuthEnroll)); !held || applied {
		t.Errorf("the displaced enrollment is held=%v applied=%v, want retained and unapplied",
			held, applied)
	}

	// The work it authored while it believed it was a member goes with it, and
	// the write model is recomputed rather than left holding the rows.
	if applied, _ := opApplied(t, second, work); applied {
		t.Error("the displaced device's own operation is still applied, so its capability was " +
			"withdrawn and its work was not")
	}
	if pos, found := counterRow(t, second, second.impl.replicaID); found {
		t.Errorf("the displaced device's counter still reads %d — the write model was not "+
			"recomputed from the log that remains", pos)
	}

	// And the drain does not hand it back. The count it fails is a function of
	// the records, so it gets the same answer every time it is asked.
	if n, err := second.DrainQuarantine(ctx); err != nil || n != 0 {
		t.Errorf("the drain applied %d operations (err %v), want 0 — an enrollment beyond the "+
			"cap that drains is a cap that depends on how often the drain runs", n, err)
	}
	if role, ok := memberRole(t, second, second.impl.replicaID); ok {
		t.Errorf("the drain re-admitted the displaced device as %s", role)
	}
}

// The tie, against the durable view rather than against auth.Snapshot.
//
// Two devices redeem one seat in the same millisecond — ROADMAP decision 6's
// definition of concurrent, and the only case the HLC cannot separate on its
// own. The op id decides it, and it decides it the same way whichever
// enrollment this replica happens to receive first, which is the whole property.
// The auth package has this test over records; this one has it over the SQL that
// counts rows, because the two are separate implementations of one ordering and
// only one of them was covered.
func TestTwoEnrollmentsAtOneHLCAreSeparatedByTheOpID(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	inv, err := ws.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 1,
	})
	if err != nil {
		t.Fatalf("mint a single-use invitation: %v", err)
	}

	at := HLC(PackHLC(wallNow(ws)+1_000, 0))
	first, second := newStranger(t), newStranger(t)
	low := enrollEnvelope(t, ws, first, inv, at)
	high := enrollEnvelope(t, ws, second, inv, at)
	if bytes.Compare(low.OpID[:], high.OpID[:]) > 0 {
		low, high = high, low
	}

	// The one that loses on op id arrives first and is admitted, because at that
	// moment nothing precedes it.
	if got, err := ws.Apply(ctx, high); err != nil || got != Applied {
		t.Fatalf("the higher-sorting enrollment applied as %v, %v; want Applied", got, err)
	}
	if got, err := ws.Apply(ctx, low); err != nil || got != Applied {
		t.Fatalf("the lower-sorting enrollment applied as %v, %v; want Applied — an HLC tie is "+
			"broken by the op id, not by which one was seen first", got, err)
	}

	if role, ok := memberRole(t, ws, ReplicaID(low.ReplicaID)); !ok || role != auth.RoleEditor {
		t.Errorf("the lower op id holds (%s, %v), want the one seat", role, ok)
	}
	if role, ok := memberRole(t, ws, ReplicaID(high.ReplicaID)); ok {
		t.Errorf("the higher op id still holds %s against max_uses = 1 — the HLC tie was "+
			"resolved by arrival order, so two replicas that received these in opposite "+
			"orders would name different members", role)
	}
	if applied, held := opApplied(t, ws, OpID(high.OpID)); !held || applied {
		t.Errorf("the displaced enrollment is held=%v applied=%v, want retained and unapplied",
			held, applied)
	}
}

// An arrival takes one seat, so it can cost at most one — and the enrollment it
// costs is the last, not every enrollment above it.
//
// The admitted enrollments below a given one number 0, 1, 2, … in order, so
// inserting one raises every later count by exactly one and only the last can
// cross the cap. Two things fail here and nowhere else: a pass that decided the
// whole candidate set against the state it started in would quarantine both of
// the enrollments above the arrival, and a count that included the enrollment it
// is being asked about would push every one of them one seat too far.
func TestAnArrivingEnrollmentCostsAtMostOneSeat(t *testing.T) {
	ctx := context.Background()
	_, ws := itemTestApp(t)

	inv, err := ws.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 2,
	})
	if err != nil {
		t.Fatalf("mint a two-use invitation: %v", err)
	}

	base := wallNow(ws) + 1_000
	early, middle, late := newStranger(t), newStranger(t), newStranger(t)
	envs := map[string]oplog.Envelope{
		"early":  enrollEnvelope(t, ws, early, inv, HLC(PackHLC(base, 0))),
		"middle": enrollEnvelope(t, ws, middle, inv, HLC(PackHLC(base+10, 0))),
		"late":   enrollEnvelope(t, ws, late, inv, HLC(PackHLC(base+20, 0))),
	}

	// The two later ones arrive first and fill the invitation, which is the
	// state a partition produces: neither has seen the earliest redemption.
	for _, name := range []string{"middle", "late"} {
		if got, err := ws.Apply(ctx, envs[name]); err != nil || got != Applied {
			t.Fatalf("the %s enrollment applied as %v, %v; want Applied", name, got, err)
		}
	}
	if got, err := ws.Apply(ctx, envs["early"]); err != nil || got != Applied {
		t.Fatalf("the earliest enrollment applied as %v, %v; want Applied", got, err)
	}

	for _, name := range []string{"early", "middle"} {
		if role, ok := memberRole(t, ws, ReplicaID(envs[name].ReplicaID)); !ok || role != auth.RoleEditor {
			t.Errorf("the %s enrollment holds (%s, %v), want one of the two seats — an arrival "+
				"displaced more than the one seat it took", name, role, ok)
		}
	}
	if role, ok := memberRole(t, ws, ReplicaID(envs["late"].ReplicaID)); ok {
		t.Errorf("the latest enrollment still holds %s against max_uses = 2", role)
	}
}

// enrollEnvelope signs one enrollment the way a joining device does: the
// envelope by the device's own key, which proves possession and confers nothing,
// and the payload by the invitation's key, which is what an admin delegated
// (DESIGN.md §9.5). [Workspace.Enroll] is the same two signatures and cannot be
// used here, because it authors at the workspace's own clock and these tests
// need two enrollments at one reading.
func enrollEnvelope(t *testing.T, ws *Workspace, s stranger, inv auth.Invite, at HLC) oplog.Envelope {
	t.Helper()
	e := auth.Enroll{InviteID: inv.ID, ReplicaID: auth.ReplicaID(s.pub)}
	copy(e.InviteSig[:], ed25519.Sign(inv.Priv, e.SigningInput(oplog.WorkspaceID(ws.ID()))))
	return s.op(t, ws, 1, KindAuthEnroll, e.Marshal(), at)
}

// The other direction, which must stay as it was: an enrollment arriving *above*
// one already admitted changes nothing about the one below it. The pass examines
// the enrollments an arrival can have displaced, and the ones below it are not
// among them — a pass that re-examined everything would un-apply the seat holder
// the moment a second device tried to take it.
func TestALaterEnrollmentDisplacesNothing(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 3)
	owner, first, second := devs[0], devs[1], devs[2]

	inv, err := owner.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 1,
	})
	if err != nil {
		t.Fatalf("mint a single-use invitation: %v", err)
	}
	if err := first.Enroll(ctx, inv); err != nil {
		t.Fatalf("the first redemption: %v", err)
	}
	if err := second.Enroll(ctx, inv); err != nil {
		t.Fatalf("the second redemption: %v", err)
	}

	if got := deliver(t, second, lastOpOfKind(t, second, KindAuthEnroll), first); got != Quarantined {
		t.Fatalf("the later redemption applied as %v at the seat holder, want Quarantined", got)
	}
	if role, ok := memberRole(t, first, first.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Errorf("the seat holder is now (%s, %v) — a later enrollment displaced the earlier one",
			role, ok)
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
