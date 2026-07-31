package sync_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
	"lukechampine.com/blake3"
)

// A peer written by hand, speaking the protocol from the frozen vocabulary
// alone.
//
// It exists because several of DESIGN.md §8.4's limits can only be driven by a
// peer that is *wrong on purpose*, and no engine can be made to send a second
// HELLO or a fourth operation stream. Two engines prove the protocol converges;
// this proves what happens when the other side does not cooperate.
//
// It is also a check on the vocabulary freeze that nothing else performs. Every
// value below comes from an exported constant in `local/wire` — the domain
// separators, the nonce size, the frame layout — so if the handshake ever needed
// something that is not part of the published vocabulary, this file would stop
// compiling. That is worth more than the duplication costs.
type rawPeer struct {
	t    *testing.T
	conn transport.Conn
	ctrl transport.Stream

	key     ed25519.PrivateKey
	replica [32]byte
	localEP transport.EndpointID
	peerEP  transport.EndpointID

	// cert is the capability this peer presents in HELLO. Since v0.2.0 a peer
	// with none, or one the log does not know, is refused before it can misbehave
	// at all — so a peer written to misbehave has to be a member first.
	cert []byte

	desc struct {
		workspace  oplog.WorkspaceID
		schemaHash [32]byte
	}
}

// dialRaw connects a hand-written peer to a node's engine, as a member.
func dialRaw(t *testing.T, from *memTransport, to *node, name string) *rawPeer {
	t.Helper()
	return dialRawAs(t, from, to, name, true)
}

// dialRawAs is dialRaw with the membership made explicit.
//
// Almost every test here wants a member, because §8.4's limits are about what a
// peer does *after* it is let in and a stranger no longer gets that far. The one
// that wants a stranger is the one about the door itself.
func dialRawAs(t *testing.T, from *memTransport, to *node, name string, member bool) *rawPeer {
	t.Helper()

	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := from.Dial(context.Background(),
		transport.Addr{Endpoint: to.tr.EndpointID()})
	if err != nil {
		t.Fatalf("%s: dial: %v", name, err)
	}
	// The dialer opens the control stream: the one asymmetry between the two
	// roles (DESIGN.md §8.2).
	ctrl, err := conn.OpenBi(context.Background())
	if err != nil {
		t.Fatalf("%s: open control stream: %v", name, err)
	}

	p := &rawPeer{
		t:       t,
		conn:    conn,
		ctrl:    ctrl,
		key:     priv,
		localEP: from.EndpointID(),
		peerEP:  to.tr.EndpointID(),
	}
	copy(p.replica[:], pub)
	p.desc.workspace = to.log.desc.WorkspaceID
	p.desc.schemaHash = to.log.desc.SchemaHash
	// Admitted by the same device that admitted every other replica, so what
	// these tests exercise is DESIGN.md §8.4's limits and not §9.2's door.
	if member {
		p.cert = to.founder.grantKey(t, oplog.ReplicaID(p.replica))
		return p
	}
	// A stranger, and deliberately not a stranger with *nothing*. It self-signs a
	// capability naming itself an owner of this workspace, which is what an
	// attacker who knows a workspace id can trivially produce — the workspace id
	// is not a secret (local/pairing's package comment). The certificate is
	// well-formed, verifies under the key it names as issuer, and is for the right
	// workspace, so it passes every check that can be made from the bytes alone.
	//
	// What refuses it is the log. Without this the stranger would be turned away
	// at the certificate check and the membership check would never run, so a
	// build that ignored membership entirely would pass this file.
	cert := auth.Cert{
		Workspace: oplog.WorkspaceID(p.desc.workspace),
		Subject:   auth.SubjectKey(p.replica),
		Role:      auth.RoleOwner,
	}
	if err := cert.Sign(p.key); err != nil {
		t.Fatalf("%s: sign a self-flattering capability: %v", name, err)
	}
	p.cert = cert.Marshal()
	return p
}

// binding is DESIGN.md §8.1's channel binding, computed from this peer's point of
// view: BLAKE3(DomainBinding ‖ local ‖ remote ‖ nonce).
func rawBinding(from, to transport.EndpointID, nonce []byte) [32]byte {
	h := blake3.New(32, nil)
	h.Write([]byte(wire.DomainBinding))
	h.Write(from[:])
	h.Write(to[:])
	h.Write(nonce)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// rawSessionBinding is the joint transcript HELLO_ACK signs: both endpoints and
// both commitments, ordered by endpoint so that neither side needs to know which
// of them dialed.
func rawSessionBinding(localEP, remoteEP transport.EndpointID, localBind, remoteBind [32]byte) [32]byte {
	aEP, aBind, bEP, bBind := localEP, localBind, remoteEP, remoteBind
	if bytes.Compare(aEP[:], bEP[:]) > 0 {
		aEP, aBind, bEP, bBind = bEP, bBind, aEP, aBind
	}
	h := blake3.New(32, nil)
	h.Write([]byte(wire.DomainSession))
	h.Write(aEP[:])
	h.Write(aBind[:])
	h.Write(bEP[:])
	h.Write(bBind[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func rawSign(key ed25519.PrivateKey, domain string, v [32]byte) []byte {
	msg := make([]byte, 0, len(domain)+len(v))
	msg = append(msg, domain...)
	msg = append(msg, v[:]...)
	return ed25519.Sign(key, msg)
}

// hello builds this peer's HELLO, with a fresh nonce it keeps to itself.
func (p *rawPeer) hello() (*wire.Hello, [32]byte) {
	nonce := make([]byte, wire.NonceSize)
	if _, err := rand.Read(nonce); err != nil {
		p.t.Fatal(err)
	}
	binding := rawBinding(p.localEP, p.peerEP, nonce)
	h := &wire.Hello{
		WorkspaceID:     [32]byte(p.desc.workspace),
		ReplicaID:       p.replica,
		ChannelBinding:  binding[:],
		Proof:           rawSign(p.key, wire.DomainHello, binding),
		MembershipCert:  p.cert,
		ProtocolVersion: wire.Version,
		ProtocolMin:     wire.VersionMin,
		SchemaVersion:   1,
		SchemaMinRead:   1,
		SchemaHash:      p.desc.schemaHash[:],
		MaxFrame:        wire.MaxFrame,
		ReplicaClass:    wire.ReplicaClassFull,
	}
	return h, binding
}

// handshake completes the four-frame exchange of DESIGN.md §8.3: both HELLOs
// cross, then both HELLO_ACKs, the second pair carrying the proof over the two
// nonces neither side could have signed a frame earlier.
func (p *rawPeer) handshake() {
	p.t.Helper()

	hello, binding := p.hello()
	p.write(wire.Of(hello))

	peerHello, ok := read[*wire.Hello](p)
	if !ok {
		p.t.Fatal("the engine did not send a hello")
	}
	if len(peerHello.ChannelBinding) != 32 {
		p.t.Fatalf("the engine published a %d-byte channel binding", len(peerHello.ChannelBinding))
	}
	transcript := rawSessionBinding(p.localEP, p.peerEP, binding, [32]byte(peerHello.ChannelBinding))

	p.write(wire.Of(&wire.HelloAck{
		Accepted:        true,
		ProtocolVersion: wire.Version,
		MaxFrame:        wire.MaxFrame,
		SessionProof:    rawSign(p.key, wire.DomainSession, transcript),
	}))

	ack, ok := read[*wire.HelloAck](p)
	if !ok {
		p.t.Fatal("the engine did not send a hello ack")
	}
	if !ack.Accepted {
		p.t.Fatalf("the engine refused a compliant handshake: %s", ack.Reason)
	}
	if len(ack.SessionProof) == 0 {
		p.t.Fatal("the engine's hello ack carried no session proof, so nothing binds the nonces")
	}
	if !ed25519.Verify(ed25519.PublicKey(peerHello.ReplicaID[:]),
		append([]byte(wire.DomainSession), transcript[:]...), ack.SessionProof) {
		p.t.Fatal("the engine's session proof does not cover the transcript both sides derived")
	}
}

func (p *rawPeer) write(f wire.Frame) {
	p.t.Helper()
	if err := wire.WriteFrame(p.ctrl, f, wire.MaxFrame); err != nil {
		p.t.Fatalf("write %T: %v", f.Msg, err)
	}
}

// read returns the next control frame of the wanted type, skipping the rest.
func read[T wire.Message](p *rawPeer) (T, bool) {
	p.t.Helper()
	var zero T
	for {
		f, err := wire.ReadFrame(p.ctrl, wire.MaxFrame)
		if errors.Is(err, wire.ErrUnknownMessage) {
			continue
		}
		if err != nil {
			return zero, false
		}
		if v, ok := f.Msg.(T); ok {
			return v, true
		}
	}
}

// closedWith reports the code the engine closed this connection with.
func (p *rawPeer) closedWith(within time.Duration) (uint32, bool) {
	return p.conn.(*memConn).closedWith(within)
}

// opStream opens an operation stream and writes one batch on it, leaving it open:
// More is true, so the engine keeps reading and the stream counts against the
// per-peer ceiling of DESIGN.md §8.4.
func (p *rawPeer) opStream(env []byte) io.WriteCloser {
	p.t.Helper()
	uni, err := p.conn.OpenUni(context.Background())
	if err != nil {
		p.t.Fatalf("open operation stream: %v", err)
	}
	if err := wire.WriteFrame(uni, wire.Of(&wire.Ops{
		Envelopes: [][]byte{env},
		More:      true,
	}), wire.MaxFrame); err != nil {
		p.t.Fatalf("write operations: %v", err)
	}
	return uni
}
