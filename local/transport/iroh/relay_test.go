//go:build iroh

package iroh

import (
	"context"
	"flag"
	"io"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/transport"
)

// relayCheck opts into the one test in this package that reaches the public
// internet.
//
// Off by default, and gated by a flag rather than by `testing.Short` for the same
// reason gate-a.md gates its million-op run: a check that quietly contacts n0's
// relay infrastructure from every `go test` is a check that will one day fail in
// somebody's CI for reasons that have nothing to do with this code. Opting in is
// how the result stays attributable.
var relayCheck = flag.Bool("iroh.relay", false,
	"run the relay-routed dial check, which contacts n0's public relays")

// A relay-routed dial, and then the upgrade to a direct path.
//
// This is the check that makes ROADMAP.md's third Gate B fallback — "transport
// over quic-go with relay-only connectivity and no hole punching" — a decision
// rather than a hope: it establishes that the relay path carries data on its own,
// separately from the direct path. It also exercises the distinction
// DESIGN.md §14.1 forbids collapsing, in the one situation where both values
// occur on one connection.
//
// Both endpoints are in this process, so the hole punch is trivially successful
// and this says nothing about NAT traversal between two machines — that is Gate
// B's third check and it needs two machines. What it does establish is that the
// relay leg exists, that a connection starts on it when no direct address is
// known, and that the migration to direct is *reported*.
func TestRelayRoutedDialUpgradesToDirect(t *testing.T) {
	if !*relayCheck {
		t.Skip("needs -iroh.relay: this check contacts n0's public relay infrastructure")
	}
	ctx := testCtx(t)

	// Discovery on and relays enabled: this is the shipping configuration, not
	// the hermetic one the rest of the file uses.
	listener := newRelayEndpoint(t)
	dialer := newRelayEndpoint(t)

	relay := waitForHomeRelay(t, listener)
	t.Logf("home relay: %s", relay)

	// Deliberately no direct addresses. The relay is the only route handed over,
	// so a connection that comes up at all came up over the relay.
	addr := transport.Addr{Endpoint: listener.EndpointID(), Relay: relay}

	inbound := make(chan transport.Conn, 1)
	go func() {
		c, err := listener.Accept(ctx)
		if err == nil {
			inbound <- c
		}
	}()

	out, err := dialer.Dial(ctx, addr)
	if err != nil {
		t.Fatalf("dialing with only a relay address: %v", err)
	}
	first := out.Path()
	if first.Kind != transport.PathRelay {
		t.Errorf("the first path of a relay-only dial is %v, want relay: either the "+
			"dial did not use the relay, or the relay leg is not being reported", first.Kind)
	}
	// A relay round trip is tens of milliseconds, so this is the one path where
	// RTT can be asserted at all: iroh-ffi reports RTT in whole milliseconds, so a
	// direct path on one machine or one LAN truncates to zero — which
	// [transport.PathInfo] documents as "unknown". Recorded in docs/gate-b.md.
	if first.RTT <= 0 {
		t.Errorf("the relay path reports RTT %v; a relay round trip cannot be zero", first.RTT)
	}

	var in transport.Conn
	select {
	case in = <-inbound:
	case <-ctx.Done():
		t.Fatal("the relay dial succeeded but nothing was accepted")
	}

	// Data must cross while the relay is carrying the connection.
	s, err := out.OpenBi(ctx)
	if err != nil {
		t.Fatalf("open stream over the relay: %v", err)
	}
	const msg = "this went through a relay"
	if _, err := s.Write([]byte(msg)); err != nil {
		t.Fatalf("write over the relay: %v", err)
	}
	if err := s.CloseWrite(); err != nil {
		t.Fatalf("half-close over the relay: %v", err)
	}
	r, err := in.AcceptBi(ctx)
	if err != nil {
		t.Fatalf("accept stream over the relay: %v", err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read over the relay: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("read %q over the relay, want %q", got, msg)
	}

	// And the upgrade must be reported, because "working" and "working but every
	// message pays a relay round trip" are different states and the UI must be
	// able to leave one for the other (DESIGN.md §14.1).
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		p := out.Path()
		if p.Kind == transport.PathDirect {
			if p.Migrations < 1 {
				t.Errorf("the path became direct but reports %d migrations", p.Migrations)
			}
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("the connection never reported a direct path; last observed %+v", out.Path())
}

func newRelayEndpoint(t *testing.T) transport.Transport {
	t.Helper()
	tr, err := New(context.Background(), Options{ALPN: testALPN, Discovery: true})
	if err != nil {
		t.Fatalf("binding an endpoint with relays and discovery: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), settle)
		defer cancel()
		if err := tr.Close(ctx); err != nil {
			t.Errorf("closing the endpoint: %v", err)
		}
	})
	return tr
}

// waitForHomeRelay blocks until the endpoint has picked a relay. Reaching into
// the implementation is deliberate: [transport.Transport] has no "am I online
// yet" call, because nothing above the transport should be waiting on one — a
// session that cannot reach a peer retries (DESIGN.md §8.3). A test setting up a
// relay-only dial does need it.
func waitForHomeRelay(t *testing.T, tr transport.Transport) string {
	t.Helper()
	e := tr.(*endpoint)
	deadline := time.Now().Add(settle)
	for time.Now().Before(deadline) {
		addr := e.ep.Addr()
		if url := addr.RelayUrl(); url != nil {
			addr.Destroy()
			return *url
		}
		addr.Destroy()
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no home relay within %v; this machine cannot reach n0's relays", settle)
	return ""
}
