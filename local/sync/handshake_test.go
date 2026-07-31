package sync

import (
	"bytes"
	"crypto/ed25519"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// peerSide is one end of a handshake, built as the session builds it: a fresh
// nonce, a binding that commits to it, and a HELLO that publishes only the
// commitment.
type peerSide struct {
	key     ed25519.PrivateKey
	replica [32]byte
	ep      transport.EndpointID
	nonce   [wire.NonceSize]byte
	binding [32]byte
}

func newPeerSide(t *testing.T, ep byte) peerSide {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	nonce, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	p := peerSide{key: priv, ep: transport.EndpointID{ep}, nonce: nonce}
	copy(p.replica[:], pub)
	return p
}

// bindTo completes a side once it knows who it is talking to. The binding is
// computed from *its* point of view — local endpoint first — which is why the
// two sides' bindings differ even before the nonces do.
func (p *peerSide) bindTo(other transport.EndpointID) {
	p.binding = channelBinding(p.ep, other, p.nonce)
}

func testDescriptor() Descriptor {
	return Descriptor{
		WorkspaceID:       oplog.WorkspaceID{9},
		SchemaVersion:     4,
		SchemaMinReadable: 2,
		SchemaHash:        [32]byte{7},
	}
}

// testHello builds a matching pair of sides and the HELLO the remote one would
// send, with mutate applied last so a test can corrupt exactly one thing.
func testHello(t *testing.T, mutate func(*wire.Hello)) (localHello, *wire.Hello, peerSide, peerSide) {
	t.Helper()

	us, them := newPeerSide(t, 'a'), newPeerSide(t, 'b')
	us.bindTo(them.ep)
	them.bindTo(us.ep)

	desc := testDescriptor()
	local := localHello{
		desc:     desc,
		maxFrame: wire.MaxFrame,
		features: []string{wire.FeatureBlobs, wire.FeatureSnapshots},
		localEP:  us.ep,
		remoteEP: them.ep,
		binding:  us.binding,
	}

	h := &wire.Hello{
		WorkspaceID:    [32]byte(desc.WorkspaceID),
		ReplicaID:      them.replica,
		ChannelBinding: them.binding[:],
		Proof:          helloProof(them.key, them.binding),
		// A real capability, because since v0.2.0 a HELLO without one is refused
		// (checkCapability). Every test below that is about something else needs
		// this field to be right, which is the point: a peer that cannot show a
		// capability never reaches the version checks at all.
		MembershipCert:  testCapability(t, desc.WorkspaceID, them.replica),
		ProtocolVersion: wire.Version,
		ProtocolMin:     wire.VersionMin,
		SchemaVersion:   4,
		SchemaMinRead:   2,
		SchemaHash:      desc.SchemaHash[:],
		Features:        []string{wire.FeatureSnapshots, wire.FeatureBlobMirror},
		MaxFrame:        64 << 10,
		ReplicaClass:    wire.ReplicaClassFull,
	}
	if mutate != nil {
		mutate(h)
	}
	return local, h, us, them
}

func TestNegotiateAcceptsAMatchingPeer(t *testing.T) {
	local, remote, _, _ := testHello(t, nil)
	n, ack, _ := negotiate(local, remote)
	if !ack.Accepted {
		t.Fatalf("handshake refused: %s", ack.Reason)
	}
	if n.MaxFrame != 64<<10 {
		t.Errorf("max_frame = %d, want the smaller of the two", n.MaxFrame)
	}
	if len(n.Features) != 1 || n.Features[0] != wire.FeatureSnapshots {
		t.Errorf("features = %v, want the intersection", n.Features)
	}
	if n.Degraded || n.RefuseTheirOps {
		t.Error("equal schema versions are neither degraded nor unreadable")
	}
}

// The HELLO proof covers the binding the peer published. A HELLO whose binding
// was altered in flight, or produced by a different key, is not a HELLO for us.
func TestNegotiateRefusesAProofThatDoesNotCoverItsBinding(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) {
		b := append([]byte(nil), h.ChannelBinding...)
		b[0] ^= 0xff
		h.ChannelBinding = b
	})

	_, ack, _ := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a proof over a different binding was accepted")
	}
	if ack.Code != transport.CloseBadProof {
		t.Errorf("code = %d, want CloseBadProof", ack.Code)
	}
}

// A short binding is refused before the signature is even checked: the joint
// transcript is built from two 32-byte digests, and a peer that could choose a
// shorter one would choose how much of the transcript its own commitment
// occupies.
func TestNegotiateRefusesABindingOfTheWrongLength(t *testing.T) {
	for _, n := range []int{0, 16, 64} {
		local, remote, _, them := testHello(t, nil)
		remote.ChannelBinding = make([]byte, n)
		// Signed honestly over what it published, so the only thing wrong with
		// this HELLO is the length.
		var truncated [32]byte
		copy(truncated[:], remote.ChannelBinding)
		remote.Proof = helloProof(them.key, truncated)

		if _, ack, _ := negotiate(local, remote); ack.Accepted {
			t.Errorf("a %d-byte channel binding was accepted", n)
		}
	}
}

func TestNegotiateRefusesAnotherWorkspace(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) { h.WorkspaceID[1] = 0xff })
	_, ack, _ := negotiate(local, remote)
	if ack.Accepted || ack.Code != transport.CloseNotAMember {
		t.Fatalf("accepted=%v code=%d, want a NotAMember refusal", ack.Accepted, ack.Code)
	}
}

// Equal schema version with a different hash means somebody shipped edited
// generator output. Two of those diverge while reporting success, so it is the
// one hard reject in DESIGN.md §10.2.
func TestNegotiateHardRejectsASchemaHashMismatch(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) {
		hash := make([]byte, 32)
		hash[0] = 0xaa
		h.SchemaHash = hash
	})
	_, ack, _ := negotiate(local, remote)
	if ack.Accepted || ack.Code != transport.CloseSchemaHashMismatch {
		t.Fatalf("accepted=%v code=%d, want a SchemaHashMismatch refusal", ack.Accepted, ack.Code)
	}
}

// A newer peer is quarantined and forwarded, not refused: an old peer is still
// a useful relay (DESIGN.md §10.2).
func TestNegotiateAcceptsANewerSchemaAsDegraded(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) {
		h.SchemaVersion = 9
		h.SchemaHash = nil
	})
	n, ack, _ := negotiate(local, remote)
	if !ack.Accepted {
		t.Fatalf("a newer peer must still sync: %s", ack.Reason)
	}
	if !n.Degraded {
		t.Error("a newer peer's operations are stored unapplied, which is degraded")
	}
}

// A peer too old to interpret: we refuse its operations but still serve ours.
func TestNegotiateRefusesOpsFromAnUnreadableSchema(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) {
		h.SchemaVersion = 1
		h.SchemaHash = nil
	})
	n, ack, _ := negotiate(local, remote)
	if !ack.Accepted {
		t.Fatalf("we still serve our operations to an old peer: %s", ack.Reason)
	}
	if !n.RefuseTheirOps {
		t.Error("operations below min-readable cannot be reduced and must not be requested")
	}
}

func TestNegotiateReportsWhichSideMustUpgrade(t *testing.T) {
	t.Run("remote is too old", func(t *testing.T) {
		local, remote, _, _ := testHello(t, func(h *wire.Hello) { h.ProtocolVersion = wire.VersionMin - 1 })
		_, ack, _ := negotiate(local, remote)
		if ack.Accepted || ack.Code != transport.CloseUpgradeRequiredRemote {
			t.Fatalf("accepted=%v code=%d", ack.Accepted, ack.Code)
		}
	})
	t.Run("we are too old", func(t *testing.T) {
		local, remote, _, _ := testHello(t, func(h *wire.Hello) { h.ProtocolMin = wire.Version + 1 })
		_, ack, _ := negotiate(local, remote)
		if ack.Accepted || ack.Code != transport.CloseUpgradeRequiredLocal {
			t.Fatalf("accepted=%v code=%d", ack.Accepted, ack.Code)
		}
	})
}

// "full" is the only legal replica_class in v1. The field exists so leaf
// replicas can arrive as a negotiation rather than as a protocol break, which
// only works if this build refuses one instead of guessing.
func TestNegotiateRefusesAnUnknownReplicaClass(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) { h.ReplicaClass = "leaf" })
	_, ack, _ := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a replica class this version cannot serve was accepted")
	}
}

// ── the nonce (DESIGN.md §8.1) ──────────────────────────────────────────────

// The nonce must never appear on the wire, or it is not a nonce — a peer that
// can read it can replay it. Only the commitment travels, and nothing in HELLO
// may let the value be recovered.
func TestTheNonceIsNeverTransmitted(t *testing.T) {
	_, remote, _, them := testHello(t, nil)

	encoded := wire.Of(remote).Marshal()
	if bytes.Contains(encoded, them.nonce[:]) {
		t.Fatal("the nonce appears in the encoded HELLO, so it is public and buys nothing")
	}
	// And the commitment does travel, or there would be nothing to bind.
	if !bytes.Contains(encoded, them.binding[:]) {
		t.Fatal("the channel binding is not in the encoded HELLO")
	}
}

// Both sides must derive the same transcript from the same connection, without
// either knowing which of them dialed. A role-ordered transcript would be one
// more thing two peers can disagree about at the moment they are agreeing.
func TestBothSidesDeriveTheSameSessionBinding(t *testing.T) {
	us, them := newPeerSide(t, 'a'), newPeerSide(t, 'b')
	us.bindTo(them.ep)
	them.bindTo(us.ep)

	ours := sessionBinding(us.ep, them.ep, us.binding, them.binding)
	theirs := sessionBinding(them.ep, us.ep, them.binding, us.binding)
	if ours != theirs {
		t.Fatal("the two sides derived different session bindings from one connection")
	}
}

// The point of the whole exercise: a second connection between the same two
// endpoints binds to a different value, because each side draws a new nonce.
// Without this, a recorded proof is a valid proof forever.
func TestTheSessionBindingIsFreshForEveryConnection(t *testing.T) {
	us, them := newPeerSide(t, 'a'), newPeerSide(t, 'b')
	us.bindTo(them.ep)
	them.bindTo(us.ep)
	first := sessionBinding(us.ep, them.ep, us.binding, them.binding)

	// Same devices, same endpoints, one new connection.
	againUs, againThem := newPeerSide(t, 'a'), newPeerSide(t, 'b')
	againUs.replica, againThem.replica = us.replica, them.replica
	againUs.bindTo(againThem.ep)
	againThem.bindTo(againUs.ep)
	second := sessionBinding(againUs.ep, againThem.ep, againUs.binding, againThem.binding)

	if first == second {
		t.Fatal("two connections between the same endpoints produced the same binding")
	}
}

// A handshake recorded off the wire and replayed at the same endpoint pair must
// fail. This is the gap DESIGN.md §8.1's nonce exists to close, so it is
// asserted rather than argued: the attacker replays a captured HELLO *and* the
// HELLO_ACK that went with it, against a live side that has moved on to a new
// nonce.
func TestAReplayedHandshakeIsRefused(t *testing.T) {
	// Session one, recorded in full.
	live, attacker := newPeerSide(t, 'a'), newPeerSide(t, 'b')
	live.bindTo(attacker.ep)
	attacker.bindTo(live.ep)
	recorded := sessionBinding(live.ep, attacker.ep, live.binding, attacker.binding)
	recordedHello := &wire.Hello{
		ReplicaID:      attacker.replica,
		ChannelBinding: attacker.binding[:],
		Proof:          helloProof(attacker.key, attacker.binding),
	}
	recordedProof := sessionProof(attacker.key, recorded)

	// The replay must be accepted as a HELLO — it is a perfectly valid one, and
	// that is exactly why HELLO alone cannot detect this.
	if !verifyProof(recordedHello.ReplicaID, wire.DomainHello,
		[32]byte(recordedHello.ChannelBinding), recordedHello.Proof) {
		t.Fatal("the recorded HELLO does not even verify; the test is not testing a replay")
	}

	// Session two: same endpoints, same keys, a new nonce on the live side. The
	// attacker replays what it captured, which is all it has.
	fresh, err := newNonce()
	if err != nil {
		t.Fatal(err)
	}
	liveBinding := channelBinding(live.ep, attacker.ep, fresh)
	now := sessionBinding(live.ep, attacker.ep, liveBinding, [32]byte(recordedHello.ChannelBinding))

	if verifyProof(attacker.replica, wire.DomainSession, now, recordedProof) {
		t.Fatal("a replayed session proof was accepted; the binding is not actually nonced")
	}
}

// The two signatures cover different things and must not be interchangeable. A
// verifier that accepted a HELLO proof where it wanted a session proof would
// accept a one-sided commitment as a mutual one, and the replay above would
// succeed again.
func TestTheTwoHandshakeProofsAreNotInterchangeable(t *testing.T) {
	side := newPeerSide(t, 'a')
	side.bindTo(transport.EndpointID{'b'})

	hello := helloProof(side.key, side.binding)
	session := sessionProof(side.key, side.binding)
	if string(hello) == string(session) {
		t.Fatal("the two proofs are the same bytes, so the domains are not separating anything")
	}
	if verifyProof(side.replica, wire.DomainSession, side.binding, hello) {
		t.Error("a hello proof verified as a session proof")
	}
	if verifyProof(side.replica, wire.DomainHello, side.binding, session) {
		t.Error("a session proof verified as a hello proof")
	}
}
