//go:build iroh

package local

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/pairing"
	"github.com/FelineStateMachine/allons/local/transport"
)

// The same milestone as replication_test.go, over the real transport, through
// `local`'s *own* endpoint construction.
//
// The difference from its default-build sibling is the whole point of running
// both. There, the transport is injected through Config.Sync.Endpoint, which
// proves the wiring and deliberately skips the endpoint: no keys/endpoint.key is
// read, no ALPN is negotiated, no QUIC handshake happens. Here nothing is
// injected — Config.Sync carries a bind address and a relay switch, and `local`
// builds the iroh endpoint from the key it loaded during Open. So this is the
// test that would catch an endpoint key that never reaches the transport, an ALPN
// derived wrongly from AppID, or a ticket the framework mints and cannot resolve.
//
// What a green run does *not* prove is unchanged from local/sync/pair_iroh_test.go
// and worth repeating: both endpoints are in one process on loopback, which is
// Gate B's check 1 (docs/gate-b.md §1). It says nothing about two machines, and
// nothing about hole punching — relays are off, so the path is direct because
// there is nowhere else for it to be.

const irohSettle = 60 * time.Second

// irohApps returns two Apps holding one workspace, each with a real iroh
// endpoint, both started.
func irohApps(t *testing.T) (wsA, wsB *Workspace) {
	t.Helper()
	ctx := context.Background()

	dirA, dirB := t.TempDir(), t.TempDir()

	seed, err := Open(ctx, irohConfig(dirA))
	if err != nil {
		t.Fatalf("open the first app: %v", err)
	}
	ws, ok := seed.Active()
	if !ok {
		t.Fatal("AutoWorkspace must leave a workspace active")
	}
	id := ws.ID()
	createCounters(t, ws)
	if err := seed.Close(ctx); err != nil {
		t.Fatalf("close the first app: %v", err)
	}

	copyDataDir(t, dirA, dirB)
	for _, key := range []string{
		filepath.Join(dirB, "keys", "user.key"),
		// The endpoint key especially: two endpoints sharing a secret would share
		// an identity, and neither ticket would reliably reach either socket.
		filepath.Join(dirB, "keys", "endpoint.key"),
		filepath.Join(dirB, "workspaces", id.String(), "keys", "replica.key"),
	} {
		if err := os.Remove(key); err != nil {
			t.Fatalf("remove %s so the second device gets its own: %v", key, err)
		}
	}

	a := openTestApp(t, irohConfig(dirA))
	b := openTestApp(t, irohConfig(dirB))
	startApp(t, a)
	startApp(t, b)

	wsA, _ = a.Active()
	wsB, err = b.OpenWorkspace(ctx, id)
	if err != nil {
		t.Fatalf("open the workspace on the second app: %v", err)
	}
	return wsA, wsB
}

func irohConfig(dir string) Config {
	return Config{
		AppID:   "dev.example.replication",
		DataDir: dir,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schema: Schema{
			AppSchemaVersion:     1,
			AppSchemaMinReadable: 1,
			Reducers:             MustReducers(counterReducer{}),
			Fingerprint:          counterFingerprint,
		},
		Sync: SyncConfig{
			AntiEntropyInterval: 100 * time.Millisecond,
			// Loopback and no relays, for the reasons the transport's own tests
			// give: DisableRelay is what makes this hermetic, and BindAddr keeps
			// the IPv4 socket off the machine's real interfaces (gate-b §4.7).
			BindAddr:     "127.0.0.1:0",
			DisableRelay: true,
		},
	}
}

// Two Apps, a pasted offer, and convergence over real QUIC with no engine built
// by hand anywhere.
func TestTwoAppsPairAndConvergeOverIroh(t *testing.T) {
	ctx := context.Background()
	wsA, wsB := irohApps(t)

	ticket, err := wsA.Ticket(ctx)
	if err != nil {
		t.Fatalf("mint a ticket from the framework's own endpoint: %v", err)
	}
	offer, err := pairing.Mint(oplogWorkspace(wsA), ticket, pairing.Options{Name: wsA.Name()})
	if err != nil {
		t.Fatalf("mint an offer: %v", err)
	}
	parsed, err := pairing.Parse(offer.Encode())
	if err != nil {
		t.Fatalf("parse the offer: %v", err)
	}
	// Redeem resolves the ticket through the endpoint that minted it, which is the
	// step the simulated sibling cannot exercise: only iroh parses an iroh ticket.
	if err := pairing.Redeem(ctx, wsB.Sync(), parsed, oplogWorkspace(wsB), time.Now()); err != nil {
		t.Fatalf("redeem the offer: %v", err)
	}

	for i := int64(1); i <= 5; i++ {
		inc(t, wsA, i)
		inc(t, wsB, i*1000)
	}
	requireConvergedWithin(t, irohSettle, wsA, wsB)

	var total int64
	if err := wsB.Read().QueryRowContext(ctx, `SELECT SUM(pos) FROM counters`).Scan(&total); err != nil {
		t.Fatalf("read the counter: %v", err)
	}
	if want := int64(15 + 15000); total != want {
		t.Errorf("total = %d, want %d", total, want)
	}

	// Relays are off, so a relayed path would mean this test measured something
	// other than what it claims (DESIGN.md §14.1, docs/gate-b.md §1c).
	peers := wsB.Sync().Peers()
	if len(peers) == 0 {
		t.Fatal("the two apps converged and neither reports a peer")
	}
	for _, p := range peers {
		if p.Path.Kind != transport.PathDirect {
			t.Errorf("peer %s is carried over %s; relays are disabled here",
				p.Replica.Short(), p.Path.Kind)
		}
		if p.Replica.IsZero() {
			t.Error("a converged peer has no replica identity, so HELLO did not complete")
		}
	}

	// And the framework's own report agrees, which is the half an application
	// renders: measured, not assumed (DESIGN.md §14.1).
	st := wsB.Status()
	if len(st.Peers) != 1 {
		t.Errorf("Status reports %d peers, want 1", len(st.Peers))
	}
	if net := app(wsB).Status().Network.String(); net != "direct" {
		t.Errorf("Network = %s, want direct", net)
	}
}

func app(ws *Workspace) *App { return ws.impl.app.pub }

func requireConvergedWithin(t *testing.T, d time.Duration, a, b *Workspace) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if fingerprintOf(t, a) == fingerprintOf(t, b) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("the two apps did not converge within %s: %x vs %x",
		d, fingerprintOf(t, a), fingerprintOf(t, b))
}
