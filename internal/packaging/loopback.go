package packaging

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
	"lukechampine.com/blake3"
)

// The live loopback dial, DESIGN.md §15.2: two endpoints in one process, one
// dialing the other, a HELLO exchanged over the connection, and the negotiated
// path reported. §15.2 claims that single check catches ~90% of "it builds but
// nothing connects" reports, and the reason is that it is the only check that
// runs the whole stack — archive, cgo boundary, UDP socket, QUIC handshake,
// stream multiplexing, framing — instead of asserting that its pieces exist.
//
// It is written against `local/transport` interfaces and nothing else, which is
// what makes it usable before iroh exists (see native.go) and what makes it a
// regression test for a *new* transport rather than for one particular one.
//
// It deliberately does a real HELLO rather than echoing bytes. Framing, the
// channel binding, and the ed25519 proof are the layer where a transport that
// technically connects still fails: a Conn that multiplexes both directions onto
// one ordered stream satisfies the interface and deadlocks here, and a datagram
// path that silently truncates shows up as a short frame. An echo would pass on
// all of those.

// Stages of the exchange, in order. They exist as values because the remedies
// differ: a failure to dial is a socket or firewall problem on this machine,
// while a failure after the connection is up is the native build or the framing.
//
// No ALPN appears anywhere here. It belongs to the endpoint the [Provider]
// constructs, so a probe that chose its own would be exercising a configuration
// nothing else in the framework uses.
const (
	// StageAccept is the listening side failing to produce the connection.
	StageAccept = "accept"
	// StageDial is the outbound connection failing. On a loopback dial this is
	// almost never the peer — it is UDP on this host.
	StageDial = "dial"
	// StageStream is stream setup, the first thing that exercises the
	// transport's multiplexing.
	StageStream = "stream"
	// StageHello is writing or reading a HELLO frame.
	StageHello = "hello"
	// StageProof is the channel binding and the ed25519 proof over it — the
	// first thing that would notice a connection spliced to the wrong peer.
	StageProof = "proof"
	// StageAck is the HELLO ACK, and therefore the negotiation's outcome.
	StageAck = "ack"
	// StageTimeout is the whole exchange exceeding the caller's deadline. It is
	// its own stage because a hang and a refusal have different causes and a
	// transport hang is the one that looks like the framework being slow.
	StageTimeout = "timeout"
)

// LoopbackError names the stage that failed, so a diagnosis can say what to do
// rather than only what broke.
type LoopbackError struct {
	Stage string
	Err   error
}

func (e *LoopbackError) Error() string { return e.Stage + ": " + e.Err.Error() }
func (e *LoopbackError) Unwrap() error { return e.Err }

// at wraps err with the stage it happened in.
func at(stage string, err error) error { return &LoopbackError{Stage: stage, Err: err} }

// StageOf reports which stage an error came from, or "" when it did not come
// from [Loopback].
func StageOf(err error) string {
	var le *LoopbackError
	if errors.As(err, &le) {
		return le.Stage
	}
	return ""
}

// LoopbackResult is what the dial proved.
type LoopbackResult struct {
	// Dialer and Accepter are the two endpoint identities, reported so that a
	// transport that hands both sides the same identity — which would make every
	// channel binding trivially satisfiable — is visible rather than silent.
	Dialer   transport.EndpointID `json:"-"`
	Accepter transport.EndpointID `json:"-"`
	// Path is how the working connection is carried. On a loopback dial it
	// should be direct; relay means hole punching is not the reason a real dial
	// later works, which is worth knowing before blaming a NAT (DESIGN.md §14.1).
	Path transport.PathKind `json:"path"`
	// RTT is the transport's own measurement, zero when it does not have one.
	RTT time.Duration `json:"rtt_ms"`
	// Migrations counts path changes under this connection.
	Migrations int `json:"migrations"`
	// ProtocolVersion is the version HELLO ACK put in force (DESIGN.md §10.1).
	ProtocolVersion uint32 `json:"protocol_version"`
	// MaxFrame is min(local, remote) after HELLO.
	MaxFrame uint32 `json:"max_frame"`
	// Features is the negotiated intersection. Both sides here are this same
	// build, so the value proves the negotiation ran and parsed — it says
	// nothing about what a remote peer would offer.
	Features []string `json:"features"`
	// Elapsed is wall time for the whole exchange, which is the number that
	// tells a developer whether "connected" also means "usable".
	Elapsed time.Duration `json:"elapsed_ms"`
}

// Loopback dials accepter from dialer and exchanges a HELLO over the connection.
//
// The keys are ephemeral and the workspace id is random: a diagnostic that
// needed a workspace could not run before one exists, which is exactly when
// somebody runs `doctor`. Nothing here reads or writes the developer's identity.
func Loopback(ctx context.Context, dialer, accepter transport.Transport, addr transport.Addr) (LoopbackResult, error) {
	type outcome struct {
		res LoopbackResult
		err error
	}
	// Buffered so the exchange goroutine cannot block on a send after the
	// deadline has already answered the caller. A transport is entitled to block
	// forever in Read — no Stream in the interface takes a deadline — so the
	// timeout has to live outside the exchange, and the goroutine must be able to
	// finish and exit regardless.
	done := make(chan outcome, 1)
	go func() {
		res, err := exchange(ctx, dialer, accepter, addr)
		done <- outcome{res, err}
	}()

	select {
	case o := <-done:
		return o.res, o.err
	case <-ctx.Done():
		return LoopbackResult{}, at(StageTimeout, ctx.Err())
	}
}

// exchange is the dial and handshake, on the caller's goroutine.
func exchange(ctx context.Context, dialer, accepter transport.Transport, addr transport.Addr) (LoopbackResult, error) {
	start := time.Now()

	// Accept is armed before Dial. The other order races: a transport that
	// completes a dial before anything is listening is entitled to refuse it,
	// and the failure would look like unreachability.
	type accepted struct {
		conn transport.Conn
		err  error
	}
	inbound := make(chan accepted, 1)
	go func() {
		c, err := accepter.Accept(ctx)
		inbound <- accepted{c, err}
	}()

	out, err := dialer.Dial(ctx, addr)
	if err != nil {
		return LoopbackResult{}, at(StageDial, err)
	}
	defer out.CloseWith(transport.CloseNormal, "doctor loopback complete")

	in := <-inbound
	if in.err != nil {
		return LoopbackResult{}, at(StageAccept, in.err)
	}
	defer in.conn.CloseWith(transport.CloseNormal, "doctor loopback complete")

	dialerID, accepterID := dialer.EndpointID(), accepter.EndpointID()
	if dialerID == accepterID {
		return LoopbackResult{}, at(StageProof, fmt.Errorf(
			"both endpoints report the same identity %x — a channel binding over "+
				"identical endpoints proves nothing", dialerID[:8]))
	}

	// The accepting side runs concurrently: DESIGN.md §8.3 has both peers send
	// HELLO without waiting, so a probe that serialised them would pass on a
	// transport whose bidirectional stream is only half-duplex.
	served := make(chan error, 1)
	go func() { served <- serve(ctx, in.conn, accepterID, dialerID) }()

	res, err := initiate(ctx, out, dialerID, accepterID)
	if err != nil {
		return LoopbackResult{}, err
	}
	if err := <-served; err != nil {
		return LoopbackResult{}, err
	}

	// The path is read after the handshake, never before: a real transport starts
	// on a relay and upgrades once traffic has flowed, so a path sampled at dial
	// time reports "none" for a connection that works (DESIGN.md §14.1).
	path := out.Path()
	res.Dialer, res.Accepter = dialerID, accepterID
	res.Path, res.RTT, res.Migrations = path.Kind, path.RTT, path.Migrations
	res.Elapsed = time.Since(start)
	return res, nil
}

// initiate is the dialing side: send HELLO, verify the peer's, read the ACK.
func initiate(ctx context.Context, conn transport.Conn, self, peer transport.EndpointID) (LoopbackResult, error) {
	s, err := conn.OpenBi(ctx)
	if err != nil {
		return LoopbackResult{}, at(StageStream, err)
	}
	defer s.Close()

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return LoopbackResult{}, at(StageProof, err)
	}
	if err := wire.WriteFrame(s, wire.Of(hello(pub, priv, self, peer)), wire.MaxFrame); err != nil {
		return LoopbackResult{}, at(StageHello, fmt.Errorf("cannot send HELLO: %w", err))
	}

	f, err := wire.ReadFrame(s, wire.MaxFrame)
	if err != nil {
		return LoopbackResult{}, at(StageHello, fmt.Errorf("cannot read the peer's HELLO: %w", err))
	}
	remote, ok := f.Msg.(*wire.Hello)
	if !ok {
		return LoopbackResult{}, at(StageHello, fmt.Errorf("the peer answered with %T, not a HELLO", f.Msg))
	}
	if err := verify(remote, peer, self); err != nil {
		return LoopbackResult{}, at(StageProof, err)
	}

	f, err = wire.ReadFrame(s, wire.MaxFrame)
	if err != nil {
		return LoopbackResult{}, at(StageAck, fmt.Errorf("cannot read HELLO ACK: %w", err))
	}
	ack, ok := f.Msg.(*wire.HelloAck)
	if !ok {
		return LoopbackResult{}, at(StageAck, fmt.Errorf("the peer answered with %T, not a HELLO ACK", f.Msg))
	}
	if !ack.Accepted {
		return LoopbackResult{}, at(StageAck, fmt.Errorf("the peer rejected the handshake: %s (code %d)",
			ack.Reason, ack.Code))
	}
	if ack.ProtocolVersion != wire.Version || ack.MaxFrame != wire.MaxFrame {
		// Both sides are this build, so the negotiated values are known in
		// advance. A disagreement means the frame did not survive the round trip
		// intact, which an echo test would never notice.
		return LoopbackResult{}, at(StageAck, fmt.Errorf(
			"HELLO ACK came back altered: protocol %d frame %d, expected %d and %d",
			ack.ProtocolVersion, ack.MaxFrame, wire.Version, wire.MaxFrame))
	}
	return LoopbackResult{
		ProtocolVersion: ack.ProtocolVersion,
		MaxFrame:        ack.MaxFrame,
		Features:        ack.Features,
	}, nil
}

// serve is the accepting side: read HELLO, answer with our own plus an ACK.
func serve(ctx context.Context, conn transport.Conn, self, peer transport.EndpointID) error {
	s, err := conn.AcceptBi(ctx)
	if err != nil {
		return at(StageStream, fmt.Errorf("the accepting side got no stream: %w", err))
	}
	defer s.Close()

	f, err := wire.ReadFrame(s, wire.MaxFrame)
	if err != nil {
		return at(StageHello, fmt.Errorf("the accepting side cannot read HELLO: %w", err))
	}
	remote, ok := f.Msg.(*wire.Hello)
	if !ok {
		return at(StageHello, fmt.Errorf("the accepting side got %T, not a HELLO", f.Msg))
	}
	if err := verify(remote, peer, self); err != nil {
		return at(StageProof, err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return at(StageProof, err)
	}
	if err := wire.WriteFrame(s, wire.Of(hello(pub, priv, self, peer)), wire.MaxFrame); err != nil {
		return at(StageHello, fmt.Errorf("the accepting side cannot send HELLO: %w", err))
	}
	ack := &wire.HelloAck{
		Accepted:        true,
		ProtocolVersion: min(wire.Version, remote.ProtocolVersion),
		MaxFrame:        min(uint32(wire.MaxFrame), remote.MaxFrame),
		Features:        remote.Features,
	}
	if err := wire.WriteFrame(s, wire.Of(ack), wire.MaxFrame); err != nil {
		return at(StageAck, fmt.Errorf("the accepting side cannot send HELLO ACK: %w", err))
	}
	return nil
}

// hello builds the probe's HELLO. Every identity in it is ephemeral, and the
// schema fields are this build's own, so nothing here can be mistaken for a
// membership claim if it ever reached a real peer.
func hello(pub ed25519.PublicKey, priv ed25519.PrivateKey, from, to transport.EndpointID) *wire.Hello {
	binding := channelBinding(from, to)
	h := &wire.Hello{
		ChannelBinding:  binding[:],
		Proof:           proof(priv, binding),
		ProtocolVersion: wire.Version,
		ProtocolMin:     wire.VersionMin,
		MaxFrame:        wire.MaxFrame,
		ReplicaClass:    wire.ReplicaClassFull,
		Features:        wire.Features,
	}
	copy(h.ReplicaID[:], pub)
	// A random workspace id, not a zero one: zero is a legal value that two
	// unrelated probes would share, and a probe must never look like it belongs
	// to a workspace. crypto/rand.Read fills the buffer entirely and never
	// returns an error, so there is nothing here to handle.
	_, _ = rand.Read(h.WorkspaceID[:])
	return h
}

// verify checks that the HELLO belongs to this connection and was signed by the
// key it names.
//
// It is the construction DESIGN.md §8.1 specifies, restated here rather than
// shared with the session engine's copy: that one is unexported, and a probe that
// called into `local/sync` would stop being a test of the transport and start
// being a test of the protocol. Both sides of this exchange are this same
// function, so the probe stays a transport probe even as the session's own
// handshake is hardened around it (ROADMAP 0.1-d).
//
// The nonce §8.1 mixes into the binding is deliberately absent: it needs an
// exchange, and adding a round trip to a liveness probe would make it slower at
// detecting the failure it exists for while proving nothing extra — the two
// endpoints here are in one process.
func verify(h *wire.Hello, from, to transport.EndpointID) error {
	want := channelBinding(from, to)
	if len(h.ChannelBinding) != len(want) || string(h.ChannelBinding) != string(want[:]) {
		return fmt.Errorf("the peer's channel binding does not cover this connection")
	}
	if !ed25519.Verify(ed25519.PublicKey(h.ReplicaID[:]), signingInput(want), h.Proof) {
		return fmt.Errorf("the peer's HELLO proof does not verify against the key it names")
	}
	return nil
}

// channelBinding is BLAKE3(DomainBinding ‖ from ‖ to), per DESIGN.md §8.1.
func channelBinding(from, to transport.EndpointID) [32]byte {
	h := blake3.New(32, nil)
	h.Write([]byte(wire.DomainBinding))
	h.Write(from[:])
	h.Write(to[:])
	var out [32]byte
	h.Sum(out[:0])
	return out
}

// signingInput is the domain-separated message the proof covers, so a handshake
// signature can never be replayed as a signature over an operation
// (DESIGN.md §8.1).
func signingInput(binding [32]byte) []byte {
	msg := make([]byte, 0, len(wire.DomainHello)+len(binding))
	msg = append(msg, wire.DomainHello...)
	return append(msg, binding[:]...)
}

// proof signs the binding with an ephemeral replica key.
func proof(key ed25519.PrivateKey, binding [32]byte) []byte {
	return ed25519.Sign(key, signingInput(binding))
}
