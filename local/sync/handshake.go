package sync

import (
	"crypto/ed25519"
	"fmt"

	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
	"lukechampine.com/blake3"
)

// The handshake, DESIGN.md §8.3's Handshaking state.
//
// Both sides send HELLO simultaneously, so agreeing costs no round trip, and
// each verifies four independent things about the other: that the proof covers
// this connection, that the membership certificate authorizes the peer, that
// the protocol versions overlap (§10.1), and that the schema versions overlap
// (§10.2). They are checked and reported separately because each has a
// different remedy, and a peer told "incompatible" when the real problem was a
// revoked device is a support call nobody can close.

// channelBinding is BLAKE3(DomainBinding ‖ from ‖ to), the value each side
// signs to prove that this HELLO belongs to *this* connection
// (DESIGN.md §8.1).
//
// Binding to the endpoints rather than to the endpoint *key* is what keeps
// replica identity and endpoint identity separate (DESIGN.md §9.1): an endpoint
// key may rotate without touching membership, and a stolen endpoint key must
// not carry workspace write access with it.
//
// LEFT FOR v0.1-d: DESIGN.md §8.1 also mixes a nonce into the binding, which
// needs an exchange this simultaneous-HELLO shape does not yet have. Without
// it, a proof is replayable between the same pair of endpoints — bounded,
// because the transport has already authenticated the connection to those
// endpoints, but it is the reason this is not yet the finished thing.
func channelBinding(from, to transport.EndpointID) [32]byte {
	h := blake3.New(32, nil)
	h.Write([]byte(wire.DomainBinding))
	h.Write(from[:])
	h.Write(to[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// helloProof signs the binding with the replica key: the "proof" of
// DESIGN.md §8.1, domain-separated so a handshake signature can never be
// replayed as a signature over an operation.
func helloProof(key ed25519.PrivateKey, binding [32]byte) []byte {
	msg := make([]byte, 0, len(wire.DomainHello)+len(binding))
	msg = append(msg, wire.DomainHello...)
	msg = append(msg, binding[:]...)
	return ed25519.Sign(key, msg)
}

// verifyHelloProof checks a peer's proof over the binding *it* computed, which
// is the mirror image of ours: their local endpoint is our remote one.
func verifyHelloProof(replica [32]byte, binding [32]byte, proof []byte) bool {
	if len(proof) != ed25519.SignatureSize {
		return false
	}
	msg := make([]byte, 0, len(wire.DomainHello)+len(binding))
	msg = append(msg, wire.DomainHello...)
	msg = append(msg, binding[:]...)
	return ed25519.Verify(ed25519.PublicKey(replica[:]), msg, proof)
}

// negotiation is what a successful handshake settles.
type negotiation struct {
	// Protocol is min(local, remote) (DESIGN.md §10.1).
	Protocol uint32
	// MaxFrame is min(local, remote).
	MaxFrame int
	// Features is the intersection.
	Features []string
	// RefuseTheirOps is set when the peer's schema version is below what our
	// reducers can read. We still serve ours — they will quarantine them —
	// but we cannot interpret theirs (DESIGN.md §10.2).
	RefuseTheirOps bool
	// Degraded is set when the peer's schema version is above ours. Their
	// operations are accepted, verified, stored unapplied, and forwarded: an
	// old peer is still a useful relay (DESIGN.md §10.2).
	Degraded bool
}

// localHello is our side of the negotiation inputs, gathered once so negotiate
// stays a pure function of two values and can be tested without a connection.
type localHello struct {
	desc     Descriptor
	maxFrame int
	features []string
	// binding is what we expect the peer to have signed: BLAKE3 over their
	// endpoint then ours, because they computed it from their point of view.
	binding [32]byte
}

// negotiate evaluates a peer's HELLO. It returns the settled parameters, or a
// rejecting HelloAck naming the reason.
//
// The order of the checks is the specification, not an implementation detail:
// identity before version, because telling a peer to upgrade when we have not
// established it is a member leaks which workspaces this device holds.
func negotiate(local localHello, remote *wire.Hello) (negotiation, *wire.HelloAck) {
	reject := func(code uint32, format string, args ...any) (negotiation, *wire.HelloAck) {
		return negotiation{}, &wire.HelloAck{
			Accepted: false,
			Code:     code,
			Reason:   fmt.Sprintf(format, args...),
		}
	}

	if remote.WorkspaceID != [32]byte(local.desc.WorkspaceID) {
		return reject(transport.CloseNotAMember, "hello is for another workspace")
	}
	if !verifyHelloProof(remote.ReplicaID, local.binding, remote.Proof) {
		return reject(transport.CloseBadProof,
			"the hello proof does not cover this connection")
	}

	// LEFT FOR v0.2.0: membership_cert is carried, and its absence is not yet
	// grounds for refusal. There is no `auth` package until v0.2.0, so nothing
	// can chain a certificate to an admin or owner, check revocation as of
	// now, or apply §9.3's conflict rules. Verifying the proof above is the
	// half that can be done without it — it establishes *which key* is
	// talking, which is what the membership check will then be applied to.

	if remote.ProtocolVersion < wire.VersionMin {
		return reject(transport.CloseUpgradeRequiredRemote,
			"the other device speaks protocol %d; this one needs at least %d",
			remote.ProtocolVersion, wire.VersionMin)
	}
	if wire.Version < remote.ProtocolMin {
		return reject(transport.CloseUpgradeRequiredLocal,
			"the other device needs protocol %d; this one speaks %d — update this app",
			remote.ProtocolMin, wire.Version)
	}
	if c := remote.ReplicaClass; c != "" && c != wire.ReplicaClassFull {
		return reject(transport.CloseUpgradeRequiredLocal,
			"the other device is a %q replica, which this version does not support", c)
	}

	// Schema. A differing hash at equal version is the one hard reject: it
	// means generated code was edited by hand or tampered with, and two builds
	// that disagree about what a payload means do not converge — they diverge
	// while reporting success (DESIGN.md §10.2).
	n := negotiation{
		Protocol: min(wire.Version, remote.ProtocolVersion),
		MaxFrame: local.maxFrame,
	}
	if remote.SchemaVersion == local.desc.SchemaVersion &&
		len(remote.SchemaHash) == 32 && [32]byte(remote.SchemaHash) != local.desc.SchemaHash {
		return reject(transport.CloseSchemaHashMismatch,
			"the two devices run the same schema version with different generated code")
	}
	n.Degraded = remote.SchemaVersion > local.desc.SchemaVersion
	n.RefuseTheirOps = remote.SchemaVersion < local.desc.SchemaMinReadable

	if remote.MaxFrame > 0 && int(remote.MaxFrame) < n.MaxFrame {
		n.MaxFrame = int(remote.MaxFrame)
	}
	n.Features = intersect(local.features, remote.Features)

	return n, &wire.HelloAck{
		Accepted:        true,
		ProtocolVersion: n.Protocol,
		MaxFrame:        uint32(n.MaxFrame),
		Features:        n.Features,
	}
}

// intersect keeps the order of the local list, so the negotiated feature set is
// this build's preference order rather than the peer's.
func intersect(local, remote []string) []string {
	if len(local) == 0 || len(remote) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(remote))
	for _, f := range remote {
		set[f] = struct{}{}
	}
	var out []string
	for _, f := range local {
		if _, ok := set[f]; ok {
			out = append(out, f)
		}
	}
	return out
}
