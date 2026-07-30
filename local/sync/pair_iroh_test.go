//go:build iroh

package sync_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/pairing"
	sync "github.com/FelineStateMachine/allons/local/sync"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/transport/iroh"
)

// Pairing by ticket, over the real transport (ROADMAP 0.1-e).
//
// Everything else in this package runs against the stub transport in
// memnet_test.go or against localtest's simulator. This file runs against
// iroh — two endpoints, real QUIC, real TLS, the same code path a second
// machine would use — because pairing is the one feature whose entire content is
// "a string turns into a connection", and a stubbed transport would let that
// string turn into a struct field instead.
//
// # What this proves, and precisely what it does not
//
// One process, two endpoints, loopback. That is Gate B's check 1 territory
// (docs/gate-b.md §1), and check 1 is the only one of the three that has been
// run: checks 2 and 3 — two machines on a LAN, two machines across NATs — need
// hardware this repository does not have, and docs/gate-b.md §5 says so. So what
// is asserted here is that an offer minted by one replica is redeemed by another
// and the two converge over iroh. What is **not** asserted, and must not be read
// out of a green run:
//
//   - that pairing works between two machines. Both endpoints are in this
//     process, and the ticket's direct addresses resolve locally.
//   - that hole punching works. Relays are disabled and discovery is off,
//     deliberately, so the path is direct because there is nowhere else to go.
//   - that a token survives a real transport — a chat client, a QR code, a
//     retyped line. It crosses as a Go string below. What the encoding survives
//     is asserted in local/pairing instead, where it can be fuzzed.
//
// The offer nonetheless crosses as a *string* rather than as a struct, and the
// joining side calls [pairing.Parse] on it. That is not decoration: it means the
// encoder, the decoder, the expiry check and the transport's own ticket parser
// are all on the path, and a break in any of them fails here rather than at a
// design partner's second device.

const (
	// pairALPN is this file's protocol identifier. Applications never share an
	// ALPN (DESIGN.md §8.1), and neither do test files.
	pairALPN = "dev.allons.pairtest/sync/1"

	// pairBind confines the IPv4 socket to loopback. iroh still binds IPv6 on
	// all interfaces; what makes this hermetic is DisableRelay plus discovery
	// off, exactly as in the transport's own loopback tests.
	pairBind = "127.0.0.1:0"

	// pairSettle bounds every wait. Generous, because a failure here should read
	// as "pairing did not work" and never as "the machine was busy": a real
	// handshake on loopback is sub-millisecond.
	pairSettle = 30 * time.Second
)

// irohNode is one replica with a real endpoint. It reuses the harness the rest
// of this package uses — a real *local.App, a real SQLite workspace, and
// Fingerprint as the convergence oracle — and swaps only the transport, which is
// the whole point of transport being an interface (DESIGN.md §2).
type irohNode struct {
	*node
	tr transport.Transport
}

func newIrohNode(t *testing.T, template string, id local.WorkspaceID, name string) *irohNode {
	t.Helper()

	tr, err := iroh.New(context.Background(), iroh.Options{
		ALPN:         pairALPN,
		BindAddr:     pairBind,
		DisableRelay: true,
		Logger:       slog.New(slog.NewTextHandler(irohLog{t}, nil)),
	})
	if err != nil {
		t.Fatalf("binding %s's endpoint: %v", name, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), pairSettle)
		defer cancel()
		if err := tr.Close(ctx); err != nil {
			t.Errorf("closing %s's endpoint: %v", name, err)
		}
	})

	r := newReplica(t, template, id)
	logs := &recorder{}
	e, err := sync.New(sync.Options{
		Log:        r.log,
		Transport:  tr,
		SigningKey: r.key,
		Logger:     slog.New(logs),
		// Short, for the same reason every other test in this package shortens
		// it: the assertions are about pairing, not about DESIGN.md §8.3's
		// thirty-second interval.
		AntiEntropyInterval: 50 * time.Millisecond,
		AckInterval:         50 * time.Millisecond,
		DialBackoff:         20 * time.Millisecond,
		MaxDialBackoff:      200 * time.Millisecond,
		HandshakeTimeout:    pairSettle,
	})
	if err != nil {
		t.Fatalf("new engine for %s: %v", name, err)
	}
	return &irohNode{node: &node{replica: r, engine: e, logs: logs, sim: tr}, tr: tr}
}

// offer mints this node's pairing offer, the way a device showing an invitation
// would: ask the transport where it can be reached, then wrap that with the
// workspace and an expiry.
func (n *irohNode) offer(t *testing.T, o pairing.Options) pairing.Offer {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), pairSettle)
	defer cancel()

	ticket, err := n.tr.Ticket(ctx)
	if err != nil {
		t.Fatalf("minting a transport ticket: %v", err)
	}
	off, err := pairing.Mint(oplog.WorkspaceID(n.ws.ID()), ticket, o)
	if err != nil {
		t.Fatalf("minting a pairing offer: %v", err)
	}
	return off
}

type irohLog struct{ t *testing.T }

func (w irohLog) Write(p []byte) (int, error) {
	w.t.Logf("transport: %s", bytes.TrimRight(p, "\n"))
	return len(p), nil
}

// The milestone's own test: one replica publishes an offer, the other redeems the
// encoded string, and the two converge over iroh with operations authored on both
// sides.
//
// Operations on both sides matter. A one-directional check would pass over a
// transport that only ever streamed from dialer to accepter, and "the device I
// invited can write too" is the entire content of the implicit editor role
// (ROADMAP 0.1-e).
func TestPairingByTicketConvergesOverIroh(t *testing.T) {
	t.Parallel()
	template, id := newWorkspaceTemplate(t)
	alice := newIrohNode(t, template, id, "alice")
	bob := newIrohNode(t, template, id, "bob")

	alice.start(t)
	bob.start(t)

	// Alice publishes. The token is a string from here on, and Bob is given
	// nothing else.
	token := alice.offer(t, pairing.Options{Name: "Personal"}).Encode()
	t.Logf("offer: %d characters", len(token))

	off, err := pairing.Parse(token)
	if err != nil {
		t.Fatalf("parsing the offer alice published: %v", err)
	}
	if off.Workspace != oplog.WorkspaceID(bob.ws.ID()) {
		t.Fatalf("the offer names workspace %s and bob holds %s",
			off.Workspace.Short(), oplog.WorkspaceID(bob.ws.ID()).Short())
	}

	// Redemption. This is the one call pairing consists of, and it reaches
	// AddPeer, which asks the iroh endpoint to resolve the ticket it minted.
	if err := pairing.Redeem(context.Background(), bob.engine, off,
		oplog.WorkspaceID(bob.ws.ID()), time.Now()); err != nil {
		t.Fatalf("redeeming the offer: %v", err)
	}

	// Both sides author, so convergence is a claim about two writers.
	for i := int64(1); i <= 5; i++ {
		alice.emit(i)
		bob.emit(i * 100)
	}
	requireConverged(t, pairSettle, alice.replica, bob.replica)

	// The path is asserted because docs/gate-b.md §1c does: "working" and
	// "working but every message pays a relay round trip" are different facts and
	// the UI must not collapse them (DESIGN.md §14.1). Relays are disabled here,
	// so anything other than direct means the assertion is measuring something
	// else than it claims.
	peers := bob.engine.Peers()
	if len(peers) == 0 {
		t.Fatal("bob converged with alice and reports no peer")
	}
	for _, p := range peers {
		if p.Path.Kind != transport.PathDirect {
			t.Errorf("peer %s is carried over %s; relays are disabled in this test",
				p.Replica.Short(), p.Path.Kind)
		}
		if p.Replica.IsZero() {
			t.Error("a converged peer has no replica identity, so HELLO did not complete")
		}
	}

	// And the honest converse of the whole file: nothing recorded who joined.
	// v0.1.0 has no auth.enroll reducer, so pairing leaves no operation behind,
	// and asserting that here is what stops a later build from quietly gaining a
	// membership record that no reducer interprets (DESIGN.md §10.2).
	requireNoAuthOps(t, bob.replica)
	requireNoAuthOps(t, alice.replica)
}

// An expired offer is refused before anything is dialed, over the real transport
// as well as over the stub: the check is in pairing.Redeem, and this asserts that
// the engine underneath it never learns of the peer.
func TestAnExpiredOfferIsNotDialedOverIroh(t *testing.T) {
	t.Parallel()
	template, id := newWorkspaceTemplate(t)
	alice := newIrohNode(t, template, id, "alice")
	bob := newIrohNode(t, template, id, "bob")

	alice.start(t)
	bob.start(t)

	// Minted with a clock an hour in the past and a one-minute lifetime, which is
	// what a link found in yesterday's chat log looks like.
	stale := alice.offer(t, pairing.Options{
		Lifetime: time.Minute,
		Now:      func() time.Time { return time.Now().Add(-time.Hour) },
	})

	err := pairing.Redeem(context.Background(), bob.engine, stale,
		oplog.WorkspaceID(bob.ws.ID()), time.Now())
	if !errors.Is(err, pairing.ErrExpired) {
		t.Fatalf("redeeming a stale offer: got %v, want ErrExpired", err)
	}
	if peers := bob.engine.Peers(); len(peers) != 0 {
		t.Fatalf("a refused offer left %d peers in the engine", len(peers))
	}

	// The offer is expired, not the address: the same endpoint accepts a fresh
	// offer immediately. Which is the point ROADMAP 0.1-e makes about expiry — it
	// stops a stale link being followed by mistake, and it is not a boundary
	// around the device.
	fresh := alice.offer(t, pairing.Options{})
	if err := pairing.Redeem(context.Background(), bob.engine, fresh,
		oplog.WorkspaceID(bob.ws.ID()), time.Now()); err != nil {
		t.Fatalf("redeeming a fresh offer for the same endpoint: %v", err)
	}
	alice.emit(7)
	requireConverged(t, pairSettle, alice.replica, bob.replica)
}

// requireNoAuthOps asserts that pairing wrote no framework membership operation.
//
// It is the assertion form of "single implicit editor role": there is no
// auth.grant and no auth.enroll in this release, so a workspace that had just
// admitted a device must contain neither. If one ever appears here it will have
// been emitted without the reducer that gives it meaning, and every peer in the
// field would quarantine it while the emitting build believed it had recorded
// something (DESIGN.md §10.2, local/vocabulary.go).
func requireNoAuthOps(t *testing.T, r *replica) {
	t.Helper()
	rows, err := r.ws.Read().QueryContext(context.Background(),
		`SELECT kind, COUNT(*) FROM ops WHERE kind LIKE 'auth.%' GROUP BY kind`)
	if err != nil {
		t.Fatalf("scan for membership operations: %v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var n int
		if err := rows.Scan(&kind, &n); err != nil {
			t.Fatal(err)
		}
		t.Errorf("pairing wrote %d %s operations; v0.1.0 has no reducer for them", n, kind)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}
