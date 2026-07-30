//go:build iroh

package main

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/pairing"
	"github.com/FelineStateMachine/allons/local/transport/iroh"
)

// `allons pair --dial` over the real transport.
//
// The rest of pair_test.go runs in the default build, where there is no
// networking and the interesting assertion is that the command says so. This file
// is the other half: a real iroh endpoint, a real ticket, and the CLI dialing it
// — because "the device answers" is the one thing in the report that cannot be
// derived from the string, and a stubbed dial would assert nothing about it.
//
// One process, loopback, relays disabled. Gate B's check 1 territory, and check 1
// is the only one of the three that has been run (docs/gate-b.md §5): nothing here
// is evidence about two machines, a LAN, or a NAT.

const pairTestAppID = "dev.example.pairdial"

func TestPairDialReachesALiveEndpoint(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// The ALPN the CLI will derive from --app, so the peer accepts the connection
	// rather than refusing it for a protocol mismatch — which would report
	// "unreachable" about a device that is answering perfectly.
	tr, err := iroh.New(ctx, iroh.Options{
		ALPN:         pairTestAppID + "/sync/1",
		BindAddr:     "127.0.0.1:0",
		DisableRelay: true,
	})
	if err != nil {
		t.Fatalf("binding an endpoint: %v", err)
	}
	t.Cleanup(func() { _ = tr.Close(context.Background()) })

	ticket, err := tr.Ticket(ctx)
	if err != nil {
		t.Fatalf("minting a ticket: %v", err)
	}
	offer, err := pairing.Mint(oplog.WorkspaceID{0x77, 0x88}, ticket, pairing.Options{Name: "Personal"})
	if err != nil {
		t.Fatalf("minting an offer: %v", err)
	}

	res := cli(t, t.TempDir(), "pair", "--dial",
		"--app", pairTestAppID, "--data-dir", t.TempDir(), offer.Encode())
	if res.Code != exitOK {
		t.Fatalf("dialing a live endpoint exited %d:\n%s%s", res.Code, res.Out, res.Err)
	}

	line := flatten(res.Out)
	if !strings.Contains(line, "reachable yes") {
		t.Errorf("a live endpoint was not reported reachable:\n%s", res.Out)
	}
	// Relays are disabled, so a relayed path would mean the test measured
	// something other than what it claims (DESIGN.md §14.1, docs/gate-b.md §1c).
	if !strings.Contains(line, "direct") {
		t.Errorf("the path is not reported as direct:\n%s", res.Out)
	}
	// And the limit of the claim, which the report must not overstate: bytes
	// crossed, no HELLO was attempted.
	if !strings.Contains(line, "no handshake was attempted") {
		t.Errorf("the reachability row overstates what it proved:\n%s", res.Out)
	}
	// The ticket is readable in this build, so the endpoint row carries the real
	// identity rather than the "no networking" sentence.
	if strings.Contains(line, "no networking") {
		t.Errorf("an iroh build reported no networking:\n%s", res.Out)
	}
}

// An offer naming an endpoint nobody is listening on must fail as unreachable —
// with a network reason, not a build reason.
//
// It costs the whole of pairDialTimeout, because the only way to establish that
// nobody answers is to wait for nobody to answer. `-short` skips it for that
// reason and nothing else.
func TestPairDialReportsAnUnreachableEndpoint(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("probing an address nobody is listening on costs the dial timeout")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// A ticket for an endpoint that is closed immediately after minting it: the
	// address is well-formed and nothing is behind it.
	tr, err := iroh.New(ctx, iroh.Options{
		ALPN: pairTestAppID + "/sync/1", BindAddr: "127.0.0.1:0", DisableRelay: true,
	})
	if err != nil {
		t.Fatalf("binding an endpoint: %v", err)
	}
	ticket, err := tr.Ticket(ctx)
	if err != nil {
		t.Fatalf("minting a ticket: %v", err)
	}
	if err := tr.Close(ctx); err != nil {
		t.Fatalf("closing the endpoint: %v", err)
	}

	offer, err := pairing.Mint(oplog.WorkspaceID{0x77, 0x88}, ticket, pairing.Options{})
	if err != nil {
		t.Fatalf("minting an offer: %v", err)
	}

	res := cli(t, t.TempDir(), "pair", "--dial",
		"--app", pairTestAppID, "--data-dir", t.TempDir(), offer.Encode())
	if res.Code != exitFailed {
		t.Fatalf("dialing a dead endpoint exited %d, want %d:\n%s", res.Code, exitFailed, res.Out)
	}
	line := flatten(res.Out)
	if !strings.Contains(line, "reachable no") {
		t.Errorf("a dead endpoint was not reported unreachable:\n%s", res.Out)
	}
	// The offer itself is still described, because "the link is fine and the
	// device is asleep" is a different problem from "the link is wrong".
	if !strings.Contains(line, "fingerprint") {
		t.Errorf("an unreachable offer was not described:\n%s", res.Out)
	}
}
