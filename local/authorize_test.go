package local

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// DESIGN.md §7.4 step 5, on both paths into the reducers.
//
// The hole these close is small to describe and total in effect: before this,
// tx.apply verified a signature and then reduced, so a peer's `auth.grant`
// naming itself owner was applied by every replica that received it. What the
// tests below pin is not only that it is closed but *how* — quarantine rather
// than rejection for anything the membership view might yet explain, refusal
// only for material that contradicts itself, and the same answer whichever
// entry point asks (ROADMAP decisions 1 and 2).

// stranger is a signing identity that holds no capability in the workspace it
// authors into, which is the whole point of it. It is deliberately not
// syntheticReplica: that one admits itself, because every test written before
// authorization existed means "an operation from a member".
type stranger struct {
	priv ed25519.PrivateKey
	pub  oplog.ReplicaID
}

func newStranger(t *testing.T) stranger {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var id oplog.ReplicaID
	copy(id[:], pub)
	return stranger{priv: priv, pub: id}
}

// inc signs a `test.inc` the way a peer would.
func (s stranger) inc(t *testing.T, ws *Workspace, seq uint64, n int64) oplog.Envelope {
	t.Helper()
	return s.op(t, ws, seq, "test.inc", encodeInc(n), PackHLC(1_700_000_000_000+uint64(seq), 0))
}

func (s stranger) op(t *testing.T, ws *Workspace, seq uint64, kind string, payload []byte, hlc HLC) oplog.Envelope {
	t.Helper()
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(ws.ID()),
		ReplicaID:   s.pub,
		Seq:         seq,
		HLC:         oplog.HLC(hlc),
		SchemaVer:   1,
		Kind:        kind,
		Payload:     payload,
	}
	if err := env.Sign(s.priv); err != nil {
		t.Fatal(err)
	}
	return env
}

func opRow(t *testing.T, ws *Workspace, id OpID) (applied int, found bool) {
	t.Helper()
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT applied FROM ops WHERE op_id = ?`, id).Scan(&applied)
	if err != nil {
		return 0, false
	}
	return applied, true
}

func counterTotal(t *testing.T, ws *Workspace) int64 {
	t.Helper()
	var n int64
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT COALESCE(SUM(pos), 0) FROM counters`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The core of ROADMAP decision 1: an operation nobody has authorized is stored,
// unapplied, and forwarded — not reduced, and not dropped.
//
// The head assertions are the reason the decision went that way rather than the
// literal `Reject(Unauthorized)` of §7.4. A rejected operation is never
// inserted, so `contiguous_seq` stalls at the gap and anti-entropy re-requests
// it forever; since `contiguous_seq` feeds `peer_acks`, the compaction floor
// would never advance either. Storing it costs a row and keeps the ledger
// honest.
func TestAnUnauthorizedRemoteOperationQuarantines(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer := newStranger(t)

	env := peer.inc(t, ws, 1, 5)
	got, err := ws.Apply(ctx, env)
	if err != nil {
		t.Fatalf("apply = %v; an unauthorized operation is not an error", err)
	}
	if got != Quarantined {
		t.Fatalf("apply = %v, want Quarantined — an operation whose grant may not have arrived "+
			"is retained and forwarded, not rejected and not applied", got)
	}

	applied, stored := opRow(t, ws, OpID(env.OpID))
	if !stored {
		t.Fatal("the operation was dropped: quarantine forwards, so it has to be stored")
	}
	if applied != 0 {
		t.Error("a quarantined operation must not be marked applied")
	}
	if n := counterTotal(t, ws); n != 0 {
		t.Errorf("counters total = %d, want 0 — the reducer ran for an unauthorized operation", n)
	}

	// The head moved, which is the whole argument for quarantining rather than
	// rejecting: no permanent gap, so nothing re-requests this forever.
	var contiguous, max int64
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT contiguous_seq, max_seq FROM peer_heads WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), peer.pub[:]).Scan(&contiguous, &max); err != nil {
		t.Fatalf("no head for the peer: %v", err)
	}
	if contiguous != 1 || max != 1 {
		t.Errorf("head = %d contiguous / %d max, want 1/1 — a quarantined operation still "+
			"advances the ledger, or anti-entropy asks for it forever", contiguous, max)
	}
}

// The other half of decision 1, and the reason quarantine is not a slower way of
// losing data: when the grant arrives, the drain applies what was retained.
func TestAQuarantinedOperationAppliesOnceItsGrantArrives(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer := newStranger(t)

	env := peer.inc(t, ws, 1, 5)
	if got, _ := ws.Apply(ctx, env); got != Quarantined {
		t.Fatalf("apply = %v, want Quarantined", got)
	}
	if n, err := ws.DrainQuarantine(ctx); err != nil || n != 0 {
		t.Fatalf("drain before the grant = %d, %v; want it to stay quarantined", n, err)
	}

	admitReplica(t, ws, ReplicaID(peer.pub))

	n, err := ws.DrainQuarantine(ctx)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if n != 1 {
		t.Fatalf("drained %d operations, want 1 — the grant makes the retained operation applicable", n)
	}
	if applied, _ := opRow(t, ws, OpID(env.OpID)); applied != 1 {
		t.Error("the drained operation is still marked unapplied")
	}
	if total := counterTotal(t, ws); total != 5 {
		t.Errorf("counters total = %d, want 5 — the drain did not reduce the retained work", total)
	}
	counts, _ := ws.QuarantineCount(ctx)
	if len(counts) != 0 {
		t.Errorf("quarantine still holds %v", counts)
	}
}

// Forbid is the only disposition that refuses, and it is reachable only from the
// operation's own bytes. A grant carrying a self-signed certificate is a claim to
// have founded the workspace; at operation 9 that contradicts itself, and no
// operation arriving later makes it true (local/auth/policy.go).
func TestAForgedGenesisGrantIsForbiddenAndNotStored(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer := newStranger(t)

	cert := auth.Cert{
		Workspace: oplog.WorkspaceID(ws.ID()),
		Subject:   auth.SubjectKey(peer.pub),
		Role:      auth.RoleOwner,
	}
	if err := cert.Sign(peer.priv); err != nil {
		t.Fatal(err)
	}
	g := auth.Grant{Subject: auth.SubjectKey(peer.pub), Role: auth.RoleOwner, IssuerCert: cert.Marshal()}
	env := peer.op(t, ws, 9, auth.KindGrant, g.Marshal(), PackHLC(1_700_000_000_000, 0))

	got, err := ws.Apply(ctx, env)
	if got != Rejected {
		t.Fatalf("apply = %v, want Rejected — a self-signed grant at operation 9 founds nothing", got)
	}
	var re *RejectError
	if !errors.As(err, &re) || re.Reason != ReasonUnauthorized {
		t.Fatalf("err = %v, want an unauthorized rejection", err)
	}
	if _, stored := opRow(t, ws, OpID(env.OpID)); stored {
		t.Error("a forbidden operation must not be stored: it is forged material, not a late arrival")
	}

	var member int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM members WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), peer.pub[:]).Scan(&member); err != nil {
		t.Fatal(err)
	}
	if member != 0 {
		t.Error("the forged grant conferred a role — this is the hole the unit exists to close")
	}
}

// A grant whose certificate belongs to somebody else is the same kind of
// contradiction, caught before the membership view is consulted at all.
func TestAGrantCarryingSomebodyElsesCertificateIsForbidden(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer, other := newStranger(t), newStranger(t)

	cert := auth.Cert{
		Workspace: oplog.WorkspaceID(ws.ID()),
		Subject:   auth.SubjectKey(other.pub), // not the author
		Role:      auth.RoleOwner,
	}
	if err := cert.Sign(other.priv); err != nil {
		t.Fatal(err)
	}
	g := auth.Grant{Subject: auth.SubjectKey(peer.pub), Role: auth.RoleAdmin, IssuerCert: cert.Marshal()}
	env := peer.op(t, ws, 1, auth.KindGrant, g.Marshal(), PackHLC(1_700_000_000_000, 0))

	got, err := ws.Apply(ctx, env)
	if got != Rejected {
		t.Fatalf("apply = %v, want Rejected", got)
	}
	if _, stored := opRow(t, ws, OpID(env.OpID)); stored {
		t.Errorf("a forbidden operation was stored (err = %v)", err)
	}
}

// ROADMAP decision 3, end to end: creating a workspace founds it, and the
// founding is a real operation rather than a row somebody wrote.
//
// This is also the regression that made the whole suite fail while the apply
// path had authorization and workspace creation had no founding grant: the
// creator held no capability, so its own first commit was quarantined and the
// row it had just written did not exist.
func TestANewWorkspaceFoundsItselfAndItsCreatorCanWrite(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	// Operation 1 is a self-signed grant, authored here, applied.
	var kind string
	var applied int
	var replica []byte
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT kind, applied, replica_id FROM ops WHERE workspace_id = ? AND seq = 1`, ws.ID()).
		Scan(&kind, &applied, &replica); err != nil {
		t.Fatalf("the workspace has no operation 1: %v", err)
	}
	if kind != KindAuthGrant || applied != 1 {
		t.Fatalf("operation 1 is %s applied=%d, want an applied %s", kind, applied, KindAuthGrant)
	}
	if string(replica) != string(ws.impl.replicaID[:]) {
		t.Error("the founding grant was authored by somebody other than the creating replica")
	}

	// It is signed, which is the difference between this and the row 0002
	// synthesizes for an upgraded workspace: this one replicates.
	var sig []byte
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT signature FROM ops WHERE workspace_id = ? AND seq = 1`, ws.ID()).Scan(&sig); err != nil {
		t.Fatal(err)
	}
	if len(sig) != 64 {
		t.Errorf("the founding grant carries %d signature bytes, want 64", len(sig))
	}

	// And the capability it confers is what admits the creator's own work.
	founder, ok := viewOf(t, ws).Genesis()
	if !ok || founder != auth.SubjectKey(ws.impl.replicaID) {
		t.Fatalf("Genesis() = %x, %v; want the creating replica", founder, ok)
	}
	role, ok := viewOf(t, ws).RoleAt(auth.SubjectKey(ws.impl.replicaID), auth.HLC(ws.impl.clock.Now()))
	if !ok || role != auth.RoleOwner {
		t.Fatalf("the creator holds %s (known=%v), want owner", role, ok)
	}

	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("test.inc", encodeInc(3))
		return err
	}); err != nil {
		t.Fatalf("the creator's own commit failed: %v", err)
	}
	if total := counterTotal(t, ws); total != 3 {
		t.Errorf("counters total = %d, want 3 — the creator's operation did not reduce", total)
	}
}

// The case Unit 2 flagged: an upgraded v0.1.0 workspace keeps working.
//
// The migration synthesizes the owner record for the local replica, and this is
// the end-to-end half of that — not "the row is there" (membership_test.go
// asserts that against the real migration) but "the apply path admits this
// replica's operations because of it". The row is written exactly as
// 0002_identity.sql writes it, because the migration cannot be made to fire on a
// workspace v0.2.0 created: it keys off `workspaces` and `local_identity`
// existing at migration time, and for a new workspace they do not.
func TestAnUpgradedWorkspaceAppliesItsOwnOperations(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	// Take the workspace back to what an upgraded v0.1.0 one looks like: no
	// founding operation, and the synthesized record in its place.
	if err := ws.Commit(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`DELETE FROM ops WHERE workspace_id = ?`, ws.ID()); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM membership_history WHERE workspace_id = ?`, ws.ID()); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM members WHERE workspace_id = ?`, ws.ID()); err != nil {
			return err
		}
		_, err := tx.Exec(
			`INSERT INTO membership_history
			   (workspace_id, seq, op_id, kind, subject, role, effective_hlc, actor, cert,
			    hlc, author_seq, subject_user, not_before, not_after, from_key, invite_id, branch)
			 VALUES (?, 1, zeroblob(32), 'auth.grant', ?, 3, 0, ?, x'', 0, 1, ?, 0, NULL, NULL, NULL, NULL)`,
			ws.ID(), ws.impl.replicaID[:], ws.impl.replicaID[:], ws.impl.userID[:])
		return err
	}); err != nil {
		t.Fatalf("build the upgraded workspace: %v", err)
	}

	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("test.inc", encodeInc(7))
		return err
	}); err != nil {
		t.Fatalf("commit on an upgraded workspace: %v", err)
	}
	if total := counterTotal(t, ws); total != 7 {
		t.Errorf("counters total = %d, want 7 — an upgraded workspace stopped being able to write", total)
	}
	var quarantined int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ops WHERE applied = 0`).Scan(&quarantined); err != nil {
		t.Fatal(err)
	}
	if quarantined != 0 {
		t.Errorf("%d operations quarantined on an upgraded workspace", quarantined)
	}
}

// The drain's ordering decision, stated as a test.
//
// HLC order alone is not enough, and this is the shape that proves it: a grant
// whose *window* covers an operation older than the grant itself. auth.RoleAt
// resolves a role from a grant's [not_before, not_after) window rather than from
// its authoring instant, so a quarantined grant at HLC 900 authorizes a
// quarantined operation at HLC 100 — and an ascending single pass examines the
// operation first, finds nothing, and leaves it behind forever.
//
// The drain therefore repeats until a pass applies nothing. Termination: it only
// ever moves `applied` from 0 to 1 and never inserts, so each pass either
// shrinks a finite set or ends the loop.
func TestTheDrainReachesAFixpointWhenOrderCannot(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	admin, peer := newStranger(t), newStranger(t)

	// The peer's work, authored early, arrives with nothing to authorize it.
	work := peer.inc(t, ws, 1, 4)
	if got, _ := ws.Apply(ctx, work); got != Quarantined {
		t.Fatalf("the peer's operation = %v, want Quarantined", got)
	}

	// The admin's grant to the peer, authored *later* than the work it
	// authorizes, and itself unauthorized on arrival: the admin's own grant has
	// not been applied yet.
	adminCert := auth.Cert{
		Workspace:   oplog.WorkspaceID(ws.ID()),
		Subject:     auth.SubjectKey(admin.pub),
		SubjectUser: auth.UserID(ws.impl.userID),
		Role:        auth.RoleAdmin,
	}
	if err := adminCert.Sign(ws.impl.app.user.priv); err != nil {
		t.Fatal(err)
	}
	toPeer := auth.Grant{
		Subject:    auth.SubjectKey(peer.pub),
		Role:       auth.RoleEditor,
		IssuerCert: adminCert.Marshal(),
	}
	grant := admin.op(t, ws, 1, auth.KindGrant, toPeer.Marshal(),
		PackHLC(1_700_000_000_900, 0)) // later than the work at seq 1
	if got, _ := ws.Apply(ctx, grant); got != Quarantined {
		t.Fatalf("the admin's grant = %v, want Quarantined — the admin holds nothing yet", got)
	}

	// Now the owner admits the admin, which is what makes the backlog resolvable
	// — in an order no single pass over (hlc, replica, seq) can follow.
	emitAuth(t, ws, auth.KindGrant,
		grantPayload(t, ws, auth.SubjectKey(admin.pub), auth.UserID{}, auth.RoleAdmin, 0))

	n, err := ws.DrainQuarantine(ctx)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if n != 2 {
		t.Fatalf("drained %d operations, want 2 — a single ascending pass leaves the older "+
			"operation quarantined because the grant that authorizes it sorts after it", n)
	}
	if total := counterTotal(t, ws); total != 4 {
		t.Errorf("counters total = %d, want 4", total)
	}
}

// An operation the drain finds forbidden is not applied and not deleted.
// Removing it would be a data-loss rule DESIGN does not authorize, and the row
// is what an audit of "what did that peer send us" reads.
func TestTheDrainLeavesForbiddenOperationsQuarantined(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer := newStranger(t)

	// Stored the way a v0.1.0 replica would have stored it: quarantined for want
	// of a reducer, by a build that never asked whether it was authorized.
	cert := auth.Cert{
		Workspace: oplog.WorkspaceID(ws.ID()),
		Subject:   auth.SubjectKey(peer.pub),
		Role:      auth.RoleOwner,
	}
	if err := cert.Sign(peer.priv); err != nil {
		t.Fatal(err)
	}
	g := auth.Grant{Subject: auth.SubjectKey(peer.pub), Role: auth.RoleOwner, IssuerCert: cert.Marshal()}
	env := peer.op(t, ws, 7, auth.KindGrant, g.Marshal(), PackHLC(1_700_000_000_000, 0))

	if err := ws.impl.commit(ctx, func(tx *Tx) error { return tx.insertOp(env, false) }); err != nil {
		t.Fatalf("store the operation the way an old build would have: %v", err)
	}

	n, err := ws.DrainQuarantine(ctx)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}
	if n != 0 {
		t.Fatalf("drained %d operations, want 0 — a self-signed grant at operation 7 founds nothing", n)
	}
	applied, stored := opRow(t, ws, OpID(env.OpID))
	if !stored {
		t.Fatal("the drain deleted a forbidden operation; it is retained for audit")
	}
	if applied != 0 {
		t.Fatal("the drain applied a forbidden grant — this is decision 2's hole, still open")
	}
	var member int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM members WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), peer.pub[:]).Scan(&member); err != nil {
		t.Fatal(err)
	}
	if member != 0 {
		t.Error("the drain conferred a role from an unauthenticated backlog")
	}
}

// The two entry points give the same answer, which is the whole of decision 2.
// Asserted directly against tx.authorize so that a future path that reaches for
// a different question fails here rather than in the field.
func TestBothPathsAskTheSameQuestion(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer := newStranger(t)
	env := peer.inc(t, ws, 1, 1)

	var before, after auth.Disposition
	if err := ws.impl.commit(ctx, func(tx *Tx) error {
		d, err := tx.authorize(headerFrom(env), env.Payload)
		before = d.Disposition
		return err
	}); err != nil {
		t.Fatal(err)
	}
	admitReplica(t, ws, ReplicaID(peer.pub))
	if err := ws.impl.commit(ctx, func(tx *Tx) error {
		d, err := tx.authorize(headerFrom(env), env.Payload)
		after = d.Disposition
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if before != auth.Quarantine {
		t.Errorf("before the grant the answer was %s, want quarantine", before)
	}
	if after != auth.Admit {
		t.Errorf("after the grant the answer was %s, want admit", after)
	}
}
