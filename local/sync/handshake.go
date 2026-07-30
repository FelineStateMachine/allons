package sync

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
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
//
// # Where the nonce lives
//
// DESIGN.md §8.1 binds a HELLO to `BLAKE3(local_endpoint ‖ remote_endpoint ‖
// nonce)`. The obvious reading — put the nonce in HELLO and sign it there —
// does not work, and its failure is worth stating because it is the trap:
// HELLO carries both the nonce and the signature over it, so replaying a
// recorded HELLO replays a self-consistent pair and the nonce buys nothing. Nor
// can a side sign the *other's* nonce in HELLO: the two HELLOs cross in flight
// (§8.3), and neither has seen the other's when it writes its own.
//
// So the exchange is split where §8.3 already splits it. Each side draws a
// nonce, keeps it, and sends only the digest — which is exactly what §8.1 says
// `channel_binding` is, a hash over the endpoints and a nonce. That digest is a
// commitment. HELLO_ACK, which the handshake already exchanges, then carries a
// second signature over *both* commitments and both endpoints, and that is the
// one that makes the session unique: a replayed handshake must make the live
// side reuse a nonce, and the live side draws a new one every connection.
//
// The cost is one extra ed25519 signature and verification per session, and no
// extra round trip. What it buys is that "the binding is nonced" is now true of
// the code and not only of the design document.

// nonce draws a fresh channel-binding nonce (DESIGN.md §8.1).
//
// crypto/rand, and an error is fatal to the handshake rather than swallowed: a
// binding over a predictable nonce is a binding an attacker can precompute, and
// continuing with a zero nonce would be worse than not connecting, because it
// would look like it worked.
func newNonce() ([wire.NonceSize]byte, error) {
	var n [wire.NonceSize]byte
	if _, err := rand.Read(n[:]); err != nil {
		return n, fmt.Errorf("sync: draw a channel-binding nonce: %w", err)
	}
	return n, nil
}

// channelBinding is BLAKE3(DomainBinding ‖ from ‖ to ‖ nonce), the commitment
// one side publishes in its HELLO (DESIGN.md §8.1).
//
// Binding to the endpoints rather than to the endpoint *key* is what keeps
// replica identity and endpoint identity separate (DESIGN.md §9.1): an endpoint
// key may rotate without touching membership, and a stolen endpoint key must
// not carry workspace write access with it. The nonce is what stops the whole
// value from being a constant per endpoint pair, and therefore replayable.
func channelBinding(from, to transport.EndpointID, nonce [wire.NonceSize]byte) [32]byte {
	h := blake3.New(32, nil)
	h.Write([]byte(wire.DomainBinding))
	h.Write(from[:])
	h.Write(to[:])
	h.Write(nonce[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// sessionBinding is BLAKE3 over both endpoints and both channel bindings: the
// value HELLO_ACK's SessionProof signs.
//
// The two pairs are ordered by endpoint identity rather than by who dialed, so
// both sides derive identical bytes without either needing to know which role
// the other believes it has. A role-ordered transcript would be one more thing
// two sides can disagree about at exactly the moment they are trying to agree.
func sessionBinding(localEP, remoteEP transport.EndpointID, localBind, remoteBind [32]byte) [32]byte {
	type side struct {
		ep   transport.EndpointID
		bind [32]byte
	}
	a, b := side{localEP, localBind}, side{remoteEP, remoteBind}
	if bytes.Compare(a.ep[:], b.ep[:]) > 0 {
		a, b = b, a
	}
	h := blake3.New(32, nil)
	h.Write([]byte(wire.DomainSession))
	h.Write(a.ep[:])
	h.Write(a.bind[:])
	h.Write(b.ep[:])
	h.Write(b.bind[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// signedOver is the signing input for one of the two handshake signatures.
// Domain first, so a signature produced for one purpose cannot be verified as
// the other whatever the payload happens to be.
func signedOver(domain string, v [32]byte) []byte {
	msg := make([]byte, 0, len(domain)+len(v))
	msg = append(msg, domain...)
	msg = append(msg, v[:]...)
	return msg
}

// helloProof signs a side's own binding with the replica key: the "proof" of
// DESIGN.md §8.1.
func helloProof(key ed25519.PrivateKey, binding [32]byte) []byte {
	return ed25519.Sign(key, signedOver(wire.DomainHello, binding))
}

// sessionProof signs the joint transcript, which is what makes the handshake
// unrepeatable.
func sessionProof(key ed25519.PrivateKey, binding [32]byte) []byte {
	return ed25519.Sign(key, signedOver(wire.DomainSession, binding))
}

// verifyProof checks one of the two signatures against the replica key that
// claims to have produced it.
func verifyProof(replica [32]byte, domain string, binding [32]byte, proof []byte) bool {
	if len(proof) != ed25519.SignatureSize {
		return false
	}
	return ed25519.Verify(ed25519.PublicKey(replica[:]), signedOver(domain, binding), proof)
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
	// SessionBinding is the transcript both sides sign in HELLO_ACK. It is an
	// output of negotiation because it depends on the peer's commitment, which
	// only their HELLO carries.
	SessionBinding [32]byte
}

// localHello is our side of the negotiation inputs, gathered once so negotiate
// stays a pure function of two values and can be tested without a connection.
type localHello struct {
	desc     Descriptor
	maxFrame int
	features []string
	// endpoints are ours and theirs, needed to derive the joint transcript.
	localEP, remoteEP transport.EndpointID
	// binding is the commitment we published in our own HELLO.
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
	// A binding of the wrong length is refused before the signature is checked,
	// because a 32-byte digest is what the transcript is built from and a short
	// one would let a peer choose how much of the transcript its commitment
	// occupies.
	if len(remote.ChannelBinding) != 32 {
		return reject(transport.CloseBadProof,
			"the hello's channel binding is %d bytes, want 32", len(remote.ChannelBinding))
	}
	remoteBind := [32]byte(remote.ChannelBinding)
	if !verifyProof(remote.ReplicaID, wire.DomainHello, remoteBind, remote.Proof) {
		return reject(transport.CloseBadProof,
			"the hello proof does not cover the binding it published")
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
	n.SessionBinding = sessionBinding(local.localEP, local.remoteEP, local.binding, remoteBind)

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
