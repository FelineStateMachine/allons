package local

import (
	"context"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/sync"
	"github.com/FelineStateMachine/allons/local/transport"
)

// The production adapter for DESIGN.md §8.4's durable ledger, against the real
// `peer_strikes` table.
//
// local/sync's own tests prove the ledger's behaviour across a restart with a
// fake store, because that is where the logic is. What only this can prove is
// that the columns 0002_identity.sql declares round-trip: a STRICT table refuses
// a Go bool, and a NULL that came back as a zero time would read as a quarantine
// that expired in 1970 rather than as no quarantine at all.
func TestPeerStrikesRoundTripThroughTheStore(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	lg := &syncLog{ws: ws.impl}

	ep := transport.EndpointID{0x01, 0x02, 0x03}
	// Truncated to milliseconds, because that is the column's resolution and a
	// comparison against the original would be asserting that SQLite stores
	// nanoseconds.
	until := time.Now().Add(15 * time.Minute).Truncate(time.Millisecond)
	at := time.Now().Truncate(time.Millisecond)

	want := sync.PeerStrike{
		Endpoint:         ep,
		Strikes:          11,
		Blocked:          true,
		QuarantinedUntil: until,
		LastReason:       "unauthorized",
		LastStrikeAt:     at,
	}
	if err := lg.SavePeerStrike(ctx, want); err != nil {
		t.Fatalf("save: %v", err)
	}

	got, err := lg.LoadPeerStrikes(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("loaded %d records, want 1", len(got))
	}
	r := got[0]
	switch {
	case r.Endpoint != ep:
		t.Errorf("endpoint = %x, want %x", r.Endpoint, ep)
	case r.Strikes != 11:
		t.Errorf("strikes = %d, want 11", r.Strikes)
	case !r.Blocked:
		t.Error("blocked did not survive the round trip")
	case !r.QuarantinedUntil.Equal(until):
		t.Errorf("quarantined until = %s, want %s", r.QuarantinedUntil, until)
	case !r.LastStrikeAt.Equal(at):
		t.Errorf("last strike at = %s, want %s", r.LastStrikeAt, at)
	case r.LastReason != "unauthorized":
		t.Errorf("last reason = %q", r.LastReason)
	}

	// An endpoint with no quarantine is NULL rather than the epoch. The two are
	// the same integer's absence and presence, and only one of them is a claim.
	if err := lg.SavePeerStrike(ctx, sync.PeerStrike{Endpoint: ep, Strikes: 2}); err != nil {
		t.Fatalf("save without a quarantine: %v", err)
	}
	got, err = lg.LoadPeerStrikes(ctx)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 1 || !got[0].QuarantinedUntil.IsZero() {
		t.Errorf("quarantined until = %v, want the zero time", got[0].QuarantinedUntil)
	}

	// And an empty record forgets the endpoint: the user action §8.4's block
	// requires, which has to reach the disk or a restart brings the block back
	// after the user has been told it is gone.
	if err := lg.SavePeerStrike(ctx, sync.PeerStrike{Endpoint: ep}); err != nil {
		t.Fatalf("forget: %v", err)
	}
	got, err = lg.LoadPeerStrikes(ctx)
	if err != nil {
		t.Fatalf("load after forgetting: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("loaded %d records after forgetting the only endpoint", len(got))
	}
}

// The capability this replica presents in HELLO (DESIGN.md §8.1's
// `membership_cert`), and the two states it has.
//
// A workspace's founder holds one from operation 1 (ROADMAP decision 3). A
// replica that has been granted nothing holds none, and sends none — which every
// peer refuses the session for, correctly, and which is the state v0.1.0's ticket
// pairing leaves a joining device in.
func TestTheDescriptorCarriesThisReplicasCapability(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	lg := &syncLog{ws: ws.impl}

	desc, err := lg.Descriptor(ctx)
	if err != nil {
		t.Fatalf("descriptor: %v", err)
	}
	if len(desc.MembershipCert) == 0 {
		t.Fatal("the founding replica presents no capability, so no peer can admit it")
	}

	// It is a certificate, for this workspace, and it verifies under the key it
	// names — which is exactly what the far side checks (local/sync/handshake.go,
	// checkCapability).
	cert, err := auth.UnmarshalCert(desc.MembershipCert)
	if err != nil {
		t.Fatalf("the descriptor's capability does not decode: %v", err)
	}
	if cert.Workspace != oplog.WorkspaceID(ws.ID()) {
		t.Errorf("the capability names workspace %s, want %s",
			cert.Workspace.Short(), ws.ID().Short())
	}
	if err := cert.Verify(); err != nil {
		t.Errorf("the capability does not verify: %v", err)
	}
}

// AdmitPeer is answered from `members`, so it needs no clock: the table is
// recomputed from the record set (local/membership.go, refreshMember) and is a
// pure function of the replicated log. See the method comment for why a
// handshake has no HLC to evaluate a window at.
func TestAdmitPeerAnswersFromTheMembershipTable(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	lg := &syncLog{ws: ws.impl}

	peer := newStranger(t)
	adm, err := lg.AdmitPeer(ctx, sync.PeerIdentity{Replica: peer.pub})
	if err != nil {
		t.Fatalf("admit an unknown replica: %v", err)
	}
	if adm.Admitted {
		t.Fatal("a replica the log has never heard of was admitted")
	}
	if adm.Reason == "" {
		t.Error("a refusal must carry a reason a user can read (DESIGN.md §14.1)")
	}

	admitReplica(t, ws, ReplicaID(peer.pub))
	adm, err = lg.AdmitPeer(ctx, sync.PeerIdentity{Replica: peer.pub})
	if err != nil {
		t.Fatalf("admit a member: %v", err)
	}
	if !adm.Admitted {
		t.Fatalf("a granted replica was refused: %s", adm.Reason)
	}
	if adm.Role == "" {
		t.Error("an admission reports the role, for the peers panel")
	}
}
