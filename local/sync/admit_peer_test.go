package sync_test

import (
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// DESIGN.md §9.2's door, end to end through a real engine and a real workspace.
//
// negotiate checks what a certificate can prove on its own; this is the other
// half — the log's answer about the key that proved possession in HELLO. A
// device that has never been granted anything is refused, in words, with a code
// the peers panel can render.
func TestAStrangerIsRefusedWithACodeAndAReason(t *testing.T) {
	t.Parallel()
	_, b := newPair(t, nil)
	b.start(t)

	// No grant, and a self-signed capability naming itself owner — see dialRawAs.
	// Everything checkCapability can decide from the bytes alone says yes, so the
	// only thing that can refuse this peer is the replicated membership.
	peer := dialRawAs(t, b.tr.net.endpoint("stranger"), b, "stranger", false)

	hello, _ := peer.hello()
	peer.write(wire.Of(hello))

	ack, ok := readHelloAck(peer)
	if !ok {
		t.Fatal("the engine never answered the stranger's hello")
	}
	if ack.Accepted {
		t.Fatal("a device this workspace has never granted anything was admitted")
	}
	if ack.Code != transport.CloseNotAMember {
		t.Errorf("close code = %d, want CloseNotAMember (%d)", ack.Code, transport.CloseNotAMember)
	}
	if ack.Reason == "" {
		t.Fatal("a refusal with no reason is a bare backoff: the peers panel shows " +
			"nothing and the peer retries forever (DESIGN.md §8.3, §14.1)")
	}
	if !strings.Contains(ack.Reason, "member") {
		t.Errorf("reason = %q; it has to say what is wrong, not merely that something is", ack.Reason)
	}

	// Refused, not struck. A device between an invitation and the grant that
	// answers it is in exactly this state, and a durable block for being early
	// would make the invitation unredeemable.
	for _, p := range b.engine.Peers() {
		if p.Endpoint == peer.localEP && p.Strikes > 0 {
			t.Errorf("being a stranger cost %d strikes", p.Strikes)
		}
	}
}
