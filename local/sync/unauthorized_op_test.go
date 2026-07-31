package sync_test

import (
	"context"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
	sync "github.com/FelineStateMachine/allons/local/sync"
)

// DESIGN.md §8.4 lists "unauthorized ops" among the five things that cost a
// strike, `diag.ReasonUnauthorized` has been the code for it since v0.1.0, and
// `StrikeUnauthorizedOp` has been the mapping — and nothing could produce one,
// because until v0.2.0 no operation was ever refused for want of a capability.
//
// This is the whole path, in one test: a member sends an operation whose own
// bytes refuse it, the workspace reports `unauthorized`, the engine converts
// that into a strike, and the strike reaches the durable ledger.
//
// It is a *member* that sends it, deliberately. A stranger is now refused at the
// handshake, so the only peer that can reach the apply path is one that got
// through §9.2's door — which is exactly the peer this limit is about.
func TestAnUnauthorizedOperationCostsAStrikeAndIsRecorded(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, nil)
	b.start(t)

	peer := dialRaw(t, b.tr.net.endpoint("overreacher"), b, "overreacher")
	peer.handshake()

	// A grant that contradicts itself: the certificate the author presents
	// confers reader, and the grant it carries confers owner. auth.Authorize
	// forbids this from the operation's own bytes alone — no arrival changes it,
	// which is what separates Forbid from Quarantine (ROADMAP decision 1) and
	// what makes the strike fair.
	cert := auth.Cert{
		Workspace: oplog.WorkspaceID(b.ws.ID()),
		Subject:   auth.SubjectKey(peer.replica),
		Role:      auth.RoleReader,
	}
	if err := cert.Sign(peer.key); err != nil {
		t.Fatalf("sign the certificate: %v", err)
	}
	var puppet auth.SubjectKey
	puppet[0] = 0x77
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(b.ws.ID()),
		ReplicaID:   oplog.ReplicaID(peer.replica),
		Seq:         1,
		HLC:         oplog.HLC(1) << 16,
		SchemaVer:   1,
		Kind:        auth.KindGrant,
		Payload: auth.Grant{
			Subject: puppet,
			Role:    auth.RoleOwner,
			// A capability cannot confer more than it holds.
			IssuerCert: cert.Marshal(),
		}.Marshal(),
	}
	if err := env.Sign(peer.key); err != nil {
		t.Fatalf("sign the envelope: %v", err)
	}

	stream := peer.opStream(env.Marshal())
	defer stream.Close()

	// The reason code, at WARN, naming the peer: DESIGN.md §14.2's requirement
	// and the only thing that makes "this device was ejected" actionable.
	eventually(t, 5*time.Second, "the unauthorized operation to be struck", func() bool {
		found, named := b.logs.warned(string(sync.StrikeUnauthorizedOp))
		return found && named
	})

	eventually(t, 5*time.Second, "the strike to reach the peers panel", func() bool {
		for _, p := range b.engine.Peers() {
			if p.Endpoint == peer.localEP && p.Strikes >= 1 {
				return true
			}
		}
		return false
	})

	// And on disk. Before v0.2.0 the across-sessions count lived only in this
	// process, so the ten-strike block of §8.4 was cleared by quitting.
	eventually(t, 5*time.Second, "the strike to reach peer_strikes", func() bool {
		recs, err := b.log.LoadPeerStrikes(context.Background())
		if err != nil {
			t.Fatalf("read the durable strike ledger: %v", err)
		}
		for _, r := range recs {
			if r.Endpoint == peer.localEP && r.Strikes >= 1 &&
				r.LastReason == string(sync.StrikeUnauthorizedOp) {
				return true
			}
		}
		return false
	})
}
