package local

import (
	"context"
	"testing"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// ROADMAP decision 1's missing half.
//
// The decision reads: an unauthorized operation is quarantined, `applied = 0`,
// "drained when the grant arrives". Authorization landed with the apply path and
// the drain landed with it — but nothing called DrainQuarantine, from anywhere,
// so the second clause was not true of any code. An operation that quarantined
// for want of a capability stayed quarantined after the capability arrived.
//
// The tests below pin both halves of the fix: that it happens, and that it does
// not happen for every batch. The second is not fussiness. docs/gate-a.md §7.4
// is a whole section about a per-batch cost that looked flat and was quadratic,
// and a drain rescans the entire quarantine backlog.

// grantFrom builds an `auth.grant` authored by a replica whose private half the
// test holds, so that it can arrive through ApplyBatch — which is where a peer's
// operations arrive and where the trigger lives.
//
// The certificate is self-signed by the author and names the author, which is a
// claim rather than a capability: auth.authorizeGrant resolves the author's real
// role from the membership view, and a self-signed certificate conferring more
// than the log agrees to gets its holder nothing. What it has to do here is only
// carry a role at least as high as the one being conferred (§9.2's "a capability
// cannot confer more than it holds").
func grantFrom(t *testing.T, ws *Workspace, author stranger, seq uint64, hlc HLC,
	subject oplog.ReplicaID, holds, confers auth.Role) oplog.Envelope {
	t.Helper()
	cert := auth.Cert{
		Workspace: oplog.WorkspaceID(ws.ID()),
		Subject:   auth.SubjectKey(author.pub),
		Role:      holds,
	}
	if err := cert.Sign(author.priv); err != nil {
		t.Fatalf("sign the issuer certificate: %v", err)
	}
	return author.op(t, ws, seq, KindAuthGrant, auth.Grant{
		Subject:    auth.SubjectKey(subject),
		Role:       confers,
		IssuerCert: cert.Marshal(),
	}.Marshal(), hlc)
}

// The headline: an operation that quarantined for want of a capability applies
// once the grant arrives, and nobody calls DrainQuarantine.
func TestAGrantArrivingInABatchDrainsTheQuarantine(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	// An admin, admitted by the workspace's own owner. It is the author of the
	// grant below, which is what makes that grant arrive from *outside* — the
	// case the trigger exists for, since a locally emitted operation never goes
	// through ApplyBatch.
	admin := newStranger(t)
	emitAuth(t, ws, auth.KindGrant,
		grantPayload(t, ws, auth.SubjectKey(admin.pub), auth.UserID{}, auth.RoleAdmin, 0))

	// A peer nobody has admitted, whose work is therefore stored and not reduced.
	peer := newStranger(t)
	work := peer.inc(t, ws, 1, 5)
	res, err := ws.ApplyBatch(ctx, []oplog.Envelope{work})
	if err != nil {
		t.Fatalf("apply the peer's operation: %v", err)
	}
	if res.Quarantined != 1 {
		t.Fatalf("quarantined = %d, want 1 (applied=%d rejected=%d)",
			res.Quarantined, res.Applied, res.Rejected)
	}
	if n := counterTotal(t, ws); n != 0 {
		t.Fatalf("counters = %d before the grant, want 0", n)
	}

	// The grant, arriving the way a peer's operations arrive.
	grant := grantFrom(t, ws, admin, 1, PackHLC(1_700_000_010_000, 0),
		peer.pub, auth.RoleAdmin, auth.RoleEditor)
	res, err = ws.ApplyBatch(ctx, []oplog.Envelope{grant})
	if err != nil {
		t.Fatalf("apply the grant: %v", err)
	}
	if res.Applied != 1 {
		t.Fatalf("the grant did not apply: applied=%d quarantined=%d rejected=%d %v",
			res.Applied, res.Quarantined, res.Rejected, res.Errors)
	}

	// No DrainQuarantine call anywhere above this line.
	applied, stored := opRow(t, ws, OpID(work.OpID))
	if !stored {
		t.Fatal("the quarantined operation vanished")
	}
	if applied != 1 {
		t.Fatal("the grant arrived and the quarantined operation is still unapplied: " +
			"ROADMAP decision 1 says it is drained when the grant arrives, and nothing " +
			"calls DrainQuarantine")
	}
	if n := counterTotal(t, ws); n != 5 {
		t.Errorf("counters = %d after the drain, want 5 — the reducer did not run", n)
	}
}

// The condition, from the other side: a batch of ordinary domain operations does
// not drain, even when a drain would have work to do.
//
// The setup is contrived on purpose — the capability is conferred through the
// local emit path, which is not a trigger — because that is the only way to
// arrange a backlog that *would* drain and then watch an ordinary batch leave it
// alone. Without the arrangement, "still quarantined" would prove nothing: it
// would be the same answer an unauthorized operation gets anyway.
func TestAnOrdinaryBatchDoesNotDrainTheQuarantine(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	peer := newStranger(t)
	work := peer.inc(t, ws, 1, 7)
	if res, err := ws.ApplyBatch(ctx, []oplog.Envelope{work}); err != nil || res.Quarantined != 1 {
		t.Fatalf("apply the peer's operation = %+v, %v; want it quarantined", res, err)
	}

	// The capability, conferred locally. This is a real gap and not only a test
	// device: Workspace.Commit and Tx.Emit do not trigger a drain, so an owner
	// who admits a device from this machine leaves that device's already-received
	// backlog quarantined until the next batch carrying membership arrives. See
	// the report accompanying this unit.
	admitReplica(t, ws, ReplicaID(peer.pub))
	if applied, _ := opRow(t, ws, OpID(work.OpID)); applied != 0 {
		t.Fatal("a locally emitted grant drained the quarantine, so this test is " +
			"no longer arranging what it claims to arrange")
	}

	// An ordinary operation from a member, through the same entry point the grant
	// took. If the trigger were unconditional this would drain.
	member := newStranger(t)
	admitReplica(t, ws, ReplicaID(member.pub))
	ordinary := member.inc(t, ws, 1, 100)
	if res, err := ws.ApplyBatch(ctx, []oplog.Envelope{ordinary}); err != nil || res.Applied != 1 {
		t.Fatalf("apply an ordinary operation = %+v, %v", res, err)
	}

	if applied, _ := opRow(t, ws, OpID(work.OpID)); applied != 0 {
		t.Fatal("an ordinary batch drained the quarantine: the drain scans the whole " +
			"backlog, so doing it per batch is the quadratic cost docs/gate-a.md §7.4 warns about")
	}
	if n := counterTotal(t, ws); n != 100 {
		t.Errorf("counters = %d, want 100 — only the member's operation should have applied", n)
	}

	// And the moment a membership operation does arrive in a batch, the backlog
	// goes. Same workspace, same quarantined operation, one condition different.
	admin := newStranger(t)
	emitAuth(t, ws, auth.KindGrant,
		grantPayload(t, ws, auth.SubjectKey(admin.pub), auth.UserID{}, auth.RoleAdmin, 0))
	third := newStranger(t)
	grant := grantFrom(t, ws, admin, 1, PackHLC(1_700_000_020_000, 0),
		third.pub, auth.RoleAdmin, auth.RoleEditor)
	if res, err := ws.ApplyBatch(ctx, []oplog.Envelope{grant}); err != nil || res.Applied != 1 {
		t.Fatalf("apply the grant = %+v, %v %v", res, err, res.Errors)
	}
	if applied, _ := opRow(t, ws, OpID(work.OpID)); applied != 1 {
		t.Fatal("a batch carrying a membership operation did not drain the quarantine")
	}
}

// The trigger is on operations that *applied*, not on operations that were
// present. A grant delivered twice changed the membership view the first time,
// and the drain that followed has already looked at the backlog — so the
// duplicate must not pay for a second scan. Duplicate delivery is the normal
// case for overlapping catch-up (DESIGN.md §7.1), so this is not a rare path.
func TestADuplicateGrantDoesNotDrainAgain(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	admin := newStranger(t)
	emitAuth(t, ws, auth.KindGrant,
		grantPayload(t, ws, auth.SubjectKey(admin.pub), auth.UserID{}, auth.RoleAdmin, 0))
	subject := newStranger(t)
	grant := grantFrom(t, ws, admin, 1, PackHLC(1_700_000_030_000, 0),
		subject.pub, auth.RoleAdmin, auth.RoleEditor)

	if res, err := ws.ApplyBatch(ctx, []oplog.Envelope{grant}); err != nil || res.Applied != 1 {
		t.Fatalf("first delivery = %+v, %v", res, err)
	}

	// A quarantined operation appears only now, so a drain triggered by the
	// *second* delivery would apply it. It must not: the second delivery applies
	// nothing.
	stray := newStranger(t)
	strayWork := stray.inc(t, ws, 1, 3)
	if res, err := ws.ApplyBatch(ctx, []oplog.Envelope{strayWork}); err != nil || res.Quarantined != 1 {
		t.Fatalf("apply the stray operation = %+v, %v", res, err)
	}
	admitReplica(t, ws, ReplicaID(stray.pub))

	res, err := ws.ApplyBatch(ctx, []oplog.Envelope{grant})
	if err != nil {
		t.Fatalf("second delivery: %v", err)
	}
	if res.AlreadyApplied != 1 {
		t.Fatalf("second delivery = %+v, want it counted as already applied", res)
	}
	if applied, _ := opRow(t, ws, OpID(strayWork.OpID)); applied != 0 {
		t.Fatal("a duplicate grant triggered a second drain: the condition is " +
			"membership that *applied*, not membership that arrived")
	}
}
