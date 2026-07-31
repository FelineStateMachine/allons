package sync_test

import (
	"context"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// Multi-workspace inbound routing, from the engine's side.
//
// DESIGN.md §1 gives the App one endpoint for every workspace it holds, so one
// Accept serves N logs and something has to decide which engine reads a
// connection. That decision is made *before* HELLO is decoded
// (local/endpoint.go, deliver), which means an engine holding workspace A can
// legitimately be handed a connection whose HELLO names workspace B.
//
// Two things must then be true, and only the first of them was.
//
// It must be refused. Applying B's operations into A's log is the one outcome
// worse than refusing, and negotiate's first check is the workspace for that
// reason.
//
// It must not cost the peer a strike. Until v0.2.0 it did: the refusal carried
// CloseNotAMember and refuse() derived StrikeUnknownWorkspace from that code, so
// three misrouted dials quarantined the endpoint for fifteen minutes and ten
// blocked it. With this unit's durable ledger, that block now survives every
// restart — so a device that is a perfectly good member of B would have been
// made permanently unreachable by A having seen it first.
func TestAHelloForAnotherWorkspaceIsRefusedAndNotStruck(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, nil)
	b.start(t)

	peer := dialRaw(t, b.tr.net.endpoint("elsewhere"), b, "elsewhere")

	// The same device, the same key, the same capability — dialing for a
	// workspace this engine does not hold. That is what an unknown dialer looks
	// like to whichever engine the demultiplexer happened to pick.
	held := peer.desc.workspace
	var other oplog.WorkspaceID
	copy(other[:], held[:])
	other[0] ^= 0xff
	peer.desc.workspace = other

	hello, _ := peer.hello()
	peer.write(wire.Of(hello))

	ack, ok := readHelloAck(peer)
	if !ok {
		t.Fatal("the engine never answered the hello")
	}
	if ack.Accepted {
		t.Fatal("an engine holding one workspace accepted a hello naming another")
	}
	if ack.Code != transport.CloseNotAMember {
		t.Errorf("close code = %d, want CloseNotAMember (%d)", ack.Code, transport.CloseNotAMember)
	}
	if ack.Reason == "" {
		t.Error("a refused peer must be told why, or it retries forever against a " +
			"UI that says nothing (DESIGN.md §8.3, §14.1)")
	}

	// Nothing of B's reached A's log: heads are unchanged, because the session
	// never got past the handshake.
	heads := b.heads()
	if h, ok := heads[oplog.ReplicaID(peer.replica)]; ok && h.Max > 0 {
		t.Errorf("the misrouted peer's operations reached this workspace: %+v", h)
	}

	// And the peer keeps its record clean — in the panel and on disk.
	for _, p := range b.engine.Peers() {
		if p.Endpoint == peer.localEP && p.Strikes > 0 {
			t.Errorf("a misrouted connection cost the peer %d strikes; three of those "+
				"quarantine the endpoint and ten block it durably", p.Strikes)
		}
	}
	recs, err := b.log.LoadPeerStrikes(context.Background())
	if err != nil {
		t.Fatalf("read the durable strike ledger: %v", err)
	}
	for _, r := range recs {
		if r.Endpoint == peer.localEP {
			t.Errorf("a misrouted connection was written into peer_strikes: %+v", r)
		}
	}

	// The peer dialing for the workspace this engine *does* hold still works, so
	// the refusal above is about the workspace and not about the device.
	peer.desc.workspace = held
	again := dialRaw(t, b.tr.net.endpoint("elsewhere-again"), b, "elsewhere-again")
	again.desc.workspace = held
	again.handshake()
}

// readHelloAck waits for the engine's HELLO_ACK, which is the frame that carries
// the refusal and its reason.
func readHelloAck(p *rawPeer) (*wire.HelloAck, bool) {
	done := make(chan *wire.HelloAck, 1)
	go func() {
		ack, ok := read[*wire.HelloAck](p)
		if !ok {
			close(done)
			return
		}
		done <- ack
	}()
	select {
	case ack, ok := <-done:
		return ack, ok
	case <-time.After(5 * time.Second):
		return nil, false
	}
}
