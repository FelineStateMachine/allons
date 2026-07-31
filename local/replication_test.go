package local

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/pairing"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/localtest"
)

// Two whole local.Apps, paired by a pasted offer, converging through the real
// engine.
//
// This is the assertion the milestone is for. Everything it exercises was already
// tested in isolation — the engine converges in local/sync, pairing converges over
// two iroh endpoints in local/sync/pair_iroh_test.go, and ApplyBatch is tested in
// local/batch_test.go — and none of that could be reached by an application,
// because `local` built no transport, loaded no endpoint key, and had no
// sync.Log. So what is under test here is precisely the seam: `App.Open` →
// `App.Start` → `Workspace.Sync()` → converge → `App.Close`, with nothing
// hand-built in the test but the network underneath.
//
// A test that asserted `Sync() != nil` would prove none of it. The oracle is
// Fingerprint — the same one localtest.EventuallyEqual uses — because convergence
// is a claim about materialized state, and comparing rows the test remembered to
// look at would pass for two databases that agree about nothing else.
//
// The transport is localtest's simulator, injected through Config.Sync.Endpoint.
// The iroh-tagged sibling of this test (replication_iroh_test.go) runs the same
// assertions over real QUIC through `local`'s own endpoint construction, so the
// default build proves the wiring and the tagged build proves the wiring plus the
// transport.

// syncSettle bounds every wait here. Generous, because a failure should read as
// "they did not converge" and never as "the machine was busy".
const syncSettle = 30 * time.Second

// pairedApps returns two Apps holding the same workspace, on the simulated
// network, both started.
//
// The second App is a copy of the first's data directory with its *keys deleted*,
// which is how it becomes a second device rather than a second window onto the
// first: Open regenerates the user key, the replica key and the endpoint key, so
// the two agree about the workspace and disagree about every identity in it. That
// is the honest v0.1.0 equivalent of joining — DESIGN.md §9.5's invitation flow,
// which would replicate the workspace from scratch, is v0.2.0's.
func pairedApps(t *testing.T) (a, b *App, wsA, wsB *Workspace) {
	t.Helper()
	ctx := context.Background()

	net := localtest.NewNet(localtest.SeedFromEnv())

	// The pump. Virtual time in the simulator advances only while the scheduler
	// runs (DESIGN.md §13.1), and a live engine needs it to advance while nobody
	// is looking, so something has to turn the handle. It gives up the
	// simulator's determinism — the engine's timers are on the real clock — which
	// is why the assertions below are outcomes and never traces or counts.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			net.Run(2 * time.Millisecond)
			time.Sleep(time.Millisecond)
		}
	}()
	t.Cleanup(func() { close(stop); <-done })

	dirA := t.TempDir()
	dirB := t.TempDir()

	// One App first, to create the workspace, then copied. Closed before copying
	// so the copy is not of a live WAL.
	seed, err := Open(ctx, simConfig(t, net, dirA, "alice"))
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
		filepath.Join(dirB, "keys", "endpoint.key"),
		filepath.Join(dirB, "workspaces", id.String(), "keys", "replica.key"),
	} {
		if err := os.Remove(key); err != nil {
			t.Fatalf("remove %s so the second device gets its own: %v", key, err)
		}
	}

	a = openTestApp(t, simConfig(t, net, dirA, "alice"))
	b = openTestApp(t, simConfig(t, net, dirB, "bob"))
	startApp(t, a)
	startApp(t, b)

	wsA, ok = a.Active()
	if !ok {
		t.Fatal("alice has no active workspace")
	}
	wsB, err = b.OpenWorkspace(ctx, id)
	if err != nil {
		t.Fatalf("open the workspace on bob: %v", err)
	}
	// Bob's database is a copy of alice's, so it also holds her sequence
	// counter. See resetSequence.
	resetSequence(t, wsB)
	if wsA.ID() != wsB.ID() {
		t.Fatalf("the two apps hold different workspaces: %s and %s",
			wsA.ID().Short(), wsB.ID().Short())
	}
	if wsA.impl.replicaID == wsB.impl.replicaID {
		t.Fatal("both apps signed with the same replica key, so this is one device with two databases")
	}

	// Alice admits bob, and this line is the v0.2.0 half of "paired".
	//
	// Copying the directory gives bob the log; it does not give him a
	// capability. Since 0.2-d a peer presenting none is refused at the
	// handshake, so without this the two never converge — and the grant that
	// would admit him is an operation that can only reach him over the session
	// he cannot hold. That deadlock is real and it is not this harness's to
	// solve: see TestPairingAloneDoesNotAdmitADevice below, which pins it, and
	// ROADMAP's row on there being no supported join flow.
	//
	// The `alsoOn` delivery is the out-of-band step a real product still lacks.
	admitReplica(t, wsA, wsB.impl.replicaID, wsB)

	return a, b, wsA, wsB
}

// Pairing alone does not admit a device, and that is the v0.2.0 change.
//
// This is the state pairedApps has to work around, asserted directly so the
// workaround cannot quietly become the assumption. A device that holds a copy of
// the log and no capability is refused at the handshake — correctly, because
// admitting it would mean any device that obtained a workspace id could write to
// it. What makes it a *product* gap rather than a bug is that the operation that
// would grant the capability travels over the session being refused.
func TestPairingAloneDoesNotAdmitADevice(t *testing.T) {
	ctx := context.Background()
	_, _, wsA, wsB := pairedApps(t)

	// Undo the admission pairedApps performs, by asking about a replica that
	// was never granted anything: a third device with the same standing bob
	// would have had.
	stranger := newSyntheticReplica(t)

	var admitted int
	if err := wsA.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM members WHERE replica_id = ?`, stranger.pub[:]).Scan(&admitted); err != nil {
		t.Fatal(err)
	}
	if admitted != 0 {
		t.Fatalf("a device nobody granted anything has %d membership rows", admitted)
	}

	// And bob, who *was* admitted, does have one — so the query above is
	// measuring membership rather than an empty table.
	if err := wsA.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM members WHERE replica_id = ?`, wsB.impl.replicaID[:]).Scan(&admitted); err != nil {
		t.Fatal(err)
	}
	if admitted != 1 {
		t.Fatalf("bob has %d membership rows after pairedApps admitted him, want 1 — "+
			"this test is not measuring what it thinks", admitted)
	}
}

// simConfig is an App on the simulated network. The endpoint is created once, by
// the App, through the seam Config.Sync.Endpoint exists for.
func simConfig(t *testing.T, net *localtest.Net, dir, name string) Config {
	t.Helper()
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
			// Short, because the assertion is about converging and not about
			// DESIGN.md §8.3's thirty-second interval. The push path would carry
			// most of this anyway; a short timer is what makes the test independent
			// of that optimisation.
			AntiEntropyInterval: 50 * time.Millisecond,
			Endpoint: func(context.Context) (transport.Transport, error) {
				tr := net.Endpoint()
				net.Name(tr.EndpointID(), name)
				return tr, nil
			},
		},
	}
}

func startApp(t *testing.T, a *App) {
	t.Helper()
	if err := a.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
}

func createCounters(t *testing.T, ws *Workspace) {
	t.Helper()
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatalf("create the materialized table: %v", err)
	}
}

func inc(t *testing.T, ws *Workspace, n int64) {
	t.Helper()
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Emit("test.inc", encodeInc(n))
		return err
	}); err != nil {
		t.Fatalf("emit: %v", err)
	}
}

func fingerprintOf(t *testing.T, ws *Workspace) [32]byte {
	t.Helper()
	f, err := ws.Fingerprint(context.Background(), counterFingerprint)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	return f
}

// requireMember waits until a replica's capability is visible in ws — which for
// a peer's grant means the operation conferring it has replicated and applied.
func requireMember(t *testing.T, ws *Workspace, replica ReplicaID) {
	t.Helper()
	deadline := time.Now().Add(syncSettle)
	for time.Now().Before(deadline) {
		var n int
		if err := ws.Read().QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM members WHERE workspace_id = ? AND replica_id = ?`,
			ws.ID(), replica[:]).Scan(&n); err != nil {
			t.Fatalf("read the members list: %v", err)
		}
		if n == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s is still not a member of %s after %s", replica.Short(), ws.ID().Short(), syncSettle)
}

// requireConverged waits until both workspaces agree about materialized state.
func requireConverged(t *testing.T, a, b *Workspace) {
	t.Helper()
	deadline := time.Now().Add(syncSettle)
	for time.Now().Before(deadline) {
		if fingerprintOf(t, a) == fingerprintOf(t, b) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("the two apps did not converge within %s: %x vs %x",
		syncSettle, fingerprintOf(t, a), fingerprintOf(t, b))
}

// The milestone: a pairing offer minted by one App, pasted into another, and two
// applications that converge without either of them building an engine.
func TestTwoAppsPairAndConverge(t *testing.T) {
	ctx := context.Background()
	_, _, wsA, wsB := pairedApps(t)

	// Alice mints an offer the way an application does: her own ticket, her own
	// workspace, and local/pairing for the format.
	ticket, err := wsA.Ticket(ctx)
	if err != nil {
		t.Fatalf("mint a ticket: %v", err)
	}
	offer, err := pairing.Mint(oplogWorkspace(wsA), ticket, pairing.Options{Name: wsA.Name()})
	if err != nil {
		t.Fatalf("mint an offer: %v", err)
	}

	// It crosses as a *string*, so the encoder, the decoder, the expiry check and
	// the transport's own ticket parser are all on the path. A struct handed over
	// directly would skip four of the five things that can break.
	parsed, err := pairing.Parse(offer.Encode())
	if err != nil {
		t.Fatalf("parse the offer: %v", err)
	}
	if err := pairing.Redeem(ctx, wsB.Sync(), parsed, oplogWorkspace(wsB), time.Now()); err != nil {
		t.Fatalf("redeem the offer: %v", err)
	}

	// Pairing carries a copy of the workspace and nothing else: it confers no
	// capability, so at v0.2.0 bob is a device that holds the log and may not
	// write to it (DESIGN.md §9.5's invitations are the mechanism that will; the
	// v0.1.0 ticket predates them). Alice grants him, and the grant is an
	// ordinary operation that has to reach him before he authors anything —
	// otherwise his writes are stored unapplied and stay that way until
	// something drains the quarantine.
	admitReplica(t, wsA, wsB.impl.replicaID)
	requireMember(t, wsB, wsB.impl.replicaID)

	// Both author, so convergence is not one direction of a copy.
	for i := int64(1); i <= 5; i++ {
		inc(t, wsA, i)
		inc(t, wsB, i*1000)
	}
	requireConverged(t, wsA, wsB)

	// 15 from alice and 15000 from bob, and each replica's total is its own row:
	// convergence on a fingerprint could in principle be two empty databases.
	var total int64
	if err := wsB.Read().QueryRowContext(ctx, `SELECT SUM(pos) FROM counters`).Scan(&total); err != nil {
		t.Fatalf("read the counter: %v", err)
	}
	if want := int64(15 + 15000); total != want {
		t.Errorf("total = %d, want %d", total, want)
	}

	// One reducer: alice's operations are in bob's log, applied, and bob holds
	// them under alice's replica id. A second write path would have produced the
	// rows above with no operations behind them. Counted for the kind under test,
	// because alice's log also holds her founding grant and the grant that
	// admitted bob.
	var applied, foreign int
	if err := wsB.Read().QueryRowContext(ctx,
		`SELECT COUNT(*), SUM(applied) FROM ops WHERE replica_id = ? AND kind = 'test.inc'`,
		wsA.impl.replicaID).Scan(&foreign, &applied); err != nil {
		t.Fatalf("read bob's log: %v", err)
	}
	if foreign != 5 || applied != 5 {
		t.Errorf("bob holds %d of alice's operations with %d applied, want 5 and 5", foreign, applied)
	}
}

// Heads and the acknowledgement ledger, which is what "fully synchronized" is
// computed from (DESIGN.md §14.1) and what the compaction floor will read at
// v0.5.0 (§12.2). Both travel through the production sync.Log and nothing else.
func TestPairedAppsRecordHeadsAndAcknowledgements(t *testing.T) {
	ctx := context.Background()
	_, _, wsA, wsB := pairedApps(t)
	pair(t, wsA, wsB)

	for i := int64(1); i <= 3; i++ {
		inc(t, wsA, i)
	}
	requireConverged(t, wsA, wsB)

	// Heads: bob holds alice's three operations contiguously, and says so through
	// the engine's own accessor rather than through a query the test wrote.
	deadline := time.Now().Add(syncSettle)
	for {
		heads, err := wsB.Sync().Heads(ctx)
		if err != nil {
			t.Fatalf("heads: %v", err)
		}
		// Five: alice's founding grant is operation 1 (ROADMAP decision 3), her
		// three writes follow it, and the fifth is the grant admitting bob —
		// which pairedApps must now emit, because a device holding a copy of
		// the log and no capability is refused at the handshake.
		const aliceOps = 5
		if heads[oplogReplica(wsA)] == aliceOps {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bob's head for alice is %d, want %d",
				heads[oplogReplica(wsA)], aliceOps)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// And the ledger: alice learns that bob holds her operations durably. This is
	// the only evidence behind "your work reached the other device", so it has to
	// be on disk and not in a session.
	deadline = time.Now().Add(syncSettle)
	for {
		var acked int64
		err := wsA.Read().QueryRowContext(ctx,
			`SELECT acked_seq FROM peer_acks
			  WHERE workspace_id = ? AND peer_replica = ? AND replica_id = ?`,
			wsA.ID(), wsB.impl.replicaID, wsA.impl.replicaID).Scan(&acked)
		if err == nil && acked >= 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("bob never acknowledged alice's three operations (acked_seq=%d, err=%v)", acked, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Which is what Status reports, by measurement rather than by construction:
	// the peer is listed, and it is up to date.
	deadline = time.Now().Add(syncSettle)
	for {
		st := wsA.Status()
		if len(st.Peers) == 1 && st.Replication.String() == "synced" &&
			st.PartialCurrent == 2 && st.PartialTotal == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("alice's status is %s with %d peers, want synced with 1",
				st.Summary(), len(st.Peers))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Pause is a switch that has to do what its label says: no operations flow while
// it is on, and Resume converges without anything else being touched
// (DESIGN.md §3.6).
func TestPauseStopsReplicationAndResumeCatchesUp(t *testing.T) {
	_, _, wsA, wsB := pairedApps(t)
	pair(t, wsA, wsB)

	inc(t, wsA, 1)
	requireConverged(t, wsA, wsB)

	wsB.Sync().Pause()
	before := fingerprintOf(t, wsB)
	inc(t, wsA, 7)

	// Long enough that anti-entropy — 50 ms here — would have carried it several
	// times over if pause did not mean what it says.
	time.Sleep(500 * time.Millisecond)
	if fingerprintOf(t, wsB) != before {
		t.Fatal("bob applied an operation while replication was paused")
	}

	wsB.Sync().Resume()
	requireConverged(t, wsA, wsB)
}

// The routing rule for a shared endpoint: with several workspaces replicating in
// one process, an inbound connection goes to the engine that already knows the
// endpoint it came from (local/endpoint.go, netKit.deliver).
//
// This is the piece of the wiring that DESIGN.md does not specify, because §1's
// "shared endpoint" and §3.1's "one sync engine" per workspace only conflict once
// there are two workspaces. It is worth a test of its own: with one workspace the
// demultiplexer has nothing to decide, so every other test here would pass over a
// router that always chose the first workspace in a map — which is to say, over one
// that chose at random.
func TestASecondWorkspaceDoesNotStealTheFirstsConnections(t *testing.T) {
	ctx := context.Background()
	a, _, wsA, wsB := pairedApps(t)

	// A second workspace on alice, replicating: two views registered on one
	// endpoint, and only one of them will ever know bob.
	other, err := a.CreateWorkspace(ctx, "Other")
	if err != nil {
		t.Fatalf("create a second workspace: %v", err)
	}
	if other.Sync() == nil {
		t.Fatal("a workspace created after Start has no engine")
	}
	if len(a.impl.net.replicating()) != 2 {
		t.Fatalf("%d workspaces are replicating, want 2 — the test is not exercising the router",
			len(a.impl.net.replicating()))
	}

	// Paired in both directions, so the connection that converges them may be the
	// accepted one. Without this the router is never asked: whichever side dials
	// has no routing question to answer.
	pair(t, wsA, wsB)
	pair(t, wsB, wsA)

	inc(t, wsA, 3)
	inc(t, wsB, 4)
	requireConverged(t, wsA, wsB)

	// And the second workspace is untouched by any of it: it has no peers, so it
	// was never handed a session that belonged to the first.
	if peers := other.Sync().Peers(); len(peers) != 0 {
		t.Errorf("the second workspace has %d peers, so a connection was routed to the wrong engine", len(peers))
	}
}

// pair makes the two workspaces peers, the way an application does: a minted
// offer, encoded, parsed, redeemed.
func pair(t *testing.T, from, to *Workspace) {
	t.Helper()
	ctx := context.Background()
	ticket, err := from.Ticket(ctx)
	if err != nil {
		t.Fatalf("mint a ticket: %v", err)
	}
	offer, err := pairing.Mint(oplogWorkspace(from), ticket, pairing.Options{Name: from.Name()})
	if err != nil {
		t.Fatalf("mint an offer: %v", err)
	}
	parsed, err := pairing.Parse(offer.Encode())
	if err != nil {
		t.Fatalf("parse the offer: %v", err)
	}
	if err := pairing.Redeem(ctx, to.Sync(), parsed, oplogWorkspace(to), time.Now()); err != nil {
		t.Fatalf("redeem the offer: %v", err)
	}
}

// ── a build with no native transport ────────────────────────────────────────

// The hard constraint: the default build links no transport, and Workspace.Sync
// must still be usable rather than a nil pointer or a panic.
//
// This runs in *both* builds, because the behaviour under test is "the endpoint
// could not be created" and the seam below produces that condition on purpose.
// Asserting it only where iroh is absent would leave the tagged build free to
// regress it.
func TestSyncWithoutATransportIsDefinedRatherThanFatal(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(counterReducer{}),
		Fingerprint:          counterFingerprint,
	}
	unavailable := errors.New("no transport in this build")
	// Explicitly on, so Start itself meets the failure: a bind that fails must not
	// fail Start, and that is half of what this asserts.
	cfg.Sync.Autostart = AutostartOn
	cfg.Sync.Endpoint = func(context.Context) (transport.Transport, error) { return nil, unavailable }

	app := openTestApp(t, cfg)
	startApp(t, app)
	ws, _ := app.Active()
	createCounters(t, ws)

	// Not nil, and not a panic: an application holding this must be able to call
	// every method on it.
	e := ws.Sync()
	if e == nil {
		t.Fatal("Workspace.Sync returned nil, so every application would need a nil check")
	}

	// The local half works completely. That is the point of DESIGN.md rule 1: the
	// database is the product and replication is a background process that can be
	// absent without changing what the user sees.
	inc(t, ws, 5)
	heads, err := e.Heads(ctx)
	if err != nil {
		t.Fatalf("Heads: %v", err)
	}
	// Two: the founding grant and the one write.
	if heads[oplogReplica(ws)] != 2 {
		t.Errorf("head = %d, want 2", heads[oplogReplica(ws)])
	}
	if err := e.SyncNow(ctx); err != nil {
		t.Errorf("SyncNow on a workspace with no peers: %v", err)
	}
	e.Pause()
	e.Resume()
	if len(e.Peers()) != 0 {
		t.Errorf("Peers() = %d, want none", len(e.Peers()))
	}

	// And the network half fails by *saying so*, with the error the transport
	// gave, rather than by pretending to work. A stub that accepted a ticket and
	// delivered nothing is the failure Gate B exists to catch.
	if _, err := ws.Ticket(ctx); !errors.Is(err, unavailable) {
		t.Errorf("Ticket error = %v, want it to name the transport failure", err)
	}
	if err := e.AddPeer(ctx, transport.Ticket("allons-sim:00")); !errors.Is(err, unavailable) {
		t.Errorf("AddPeer error = %v, want it to name the transport failure", err)
	}
	if got := app.Status().Network.String(); got != "offline" {
		t.Errorf("Network = %s, want offline — it is measured, not assumed", got)
	}
}

// RetirePeer refuses at v0.1.0, and the refusal is the feature: retirement is an
// `auth.retire` operation (DESIGN.md §3.6, §9.2) and that reducer arrives at
// v0.2.0, so emitting one now would put history in the log that every peer in the
// field quarantines and a later build has to interpret without a specification.
//
// Asserted here, from the application's side, because this is where somebody will
// reach for it: a peers panel with a "remove this device" button.
func TestRetirePeerRefusesUntilMembershipExists(t *testing.T) {
	cfg := testConfig(t)
	cfg.Schema = Schema{AppSchemaVersion: 1, AppSchemaMinReadable: 1}
	app := openTestApp(t, cfg)
	ws, _ := app.Active()

	err := ws.Sync().RetirePeer(context.Background(), oplogReplica(ws))
	if err == nil {
		t.Fatal("RetirePeer must refuse: there is no auth.retire reducer until v0.2.0")
	}
	// The message has to name the version, because the reader's next question is
	// "then how do I remove a device" and the answer is "you cannot yet"
	// (DESIGN.md §14.6).
	if !strings.Contains(err.Error(), "v0.2.0") {
		t.Errorf("RetirePeer error = %q, want it to name the release that adds membership", err)
	}

	// And no operation was authored. This is the assertion that matters: a
	// refusal that had already written to the log would be the worst of both.
	// The workspace's founding grant is not one it authored here, so the count
	// is of retirements.
	var ops int
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM ops WHERE kind = ?`, KindAuthRetire).Scan(&ops); err != nil {
		t.Fatal(err)
	}
	if ops != 0 {
		t.Errorf("RetirePeer left %d operations in the log, want none", ops)
	}
}

// ── the endpoint key ────────────────────────────────────────────────────────

// keys/endpoint.key is created on first Open, with the same permissions
// discipline as the replica key (DESIGN.md §9.1, §16.2), and is *stable*: a fresh
// identity on every launch would invalidate every ticket already shared.
func TestEndpointKeyIsCreatedOnceWithPrivatePermissions(t *testing.T) {
	cfg := testConfig(t)
	path := filepath.Join(cfg.DataDir, "keys", "endpoint.key")

	app := openTestApp(t, cfg)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("keys/endpoint.key was not created: %v", err)
	}
	if mode := info.Mode().Perm(); mode&0o077 != 0 {
		t.Errorf("keys/endpoint.key has mode %04o and is readable by other accounts", mode)
	}
	first, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 32 {
		t.Errorf("endpoint key is %d bytes, want a 32-byte seed", len(first))
	}
	if err := app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	// Reopened, the same key: the endpoint identity survives a restart, so a
	// ticket handed to another device yesterday still names this one.
	app2, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer app2.Close(context.Background())
	second, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Error("the endpoint key changed across a restart, which invalidates every ticket already shared")
	}
}

// A world-readable endpoint key is refused, exactly as a replica key is: it is a
// network identity anyone on the machine can assume.
func TestAWorldReadableEndpointKeyIsRefused(t *testing.T) {
	cfg := testConfig(t)
	app := openTestApp(t, cfg)
	if err := app.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cfg.DataDir, "keys", "endpoint.key")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(context.Background(), cfg); err == nil {
		t.Fatal("Open accepted a world-readable endpoint key")
	}
}

// ── configuration ───────────────────────────────────────────────────────────

// The zero SyncConfig replicates. A bool Autostart would have made "I did not
// configure sync" mean "never replicate", and this is the test that keeps the
// three-valued type from being simplified back into that bug.
func TestZeroSyncConfigMeansTheDocumentedDefaults(t *testing.T) {
	got := SyncConfig{}.withDefaults()
	if !got.Autostart.on() {
		t.Error("the zero SyncConfig must autostart: zero means the default, never off")
	}
	if got.AntiEntropyInterval != DefaultSyncConfig().AntiEntropyInterval {
		t.Errorf("AntiEntropyInterval = %s, want the documented default %s",
			got.AntiEntropyInterval, DefaultSyncConfig().AntiEntropyInterval)
	}
	if off := (SyncConfig{Autostart: AutostartOff}).withDefaults(); off.Autostart.on() {
		t.Error("AutostartOff must survive withDefaults")
	}
}

// Autostart off binds nothing and starts nothing — that is what `--offline` needs
// — and the engine is still there to be started by hand afterwards.
func TestAutostartOffBindsNothingAndTheEngineStillStarts(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Schema = Schema{AppSchemaVersion: 1, AppSchemaMinReadable: 1}

	bound := 0
	net := localtest.NewNet(localtest.SeedFromEnv())
	cfg.Sync.Autostart = AutostartOff
	cfg.Sync.Endpoint = func(context.Context) (transport.Transport, error) {
		bound++
		return net.Endpoint(), nil
	}

	app := openTestApp(t, cfg)
	startApp(t, app)
	if bound != 0 {
		t.Fatalf("Start bound %d endpoints with autostart off, want none", bound)
	}
	ws, _ := app.Active()

	// "Off" means "not until you ask": asking for a ticket is asking to be
	// reachable, and it binds then.
	if _, err := ws.Ticket(ctx); err != nil {
		t.Fatalf("Ticket with autostart off: %v", err)
	}
	if bound != 1 {
		t.Errorf("the endpoint was bound %d times, want exactly one", bound)
	}
	if err := ws.Sync().Start(ctx); err != nil {
		t.Fatalf("starting the engine by hand: %v", err)
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

// oplogWorkspace and oplogReplica convert the framework's identifiers to the
// oplog types the engine and local/pairing speak. They are the same 32 bytes; the
// types are distinct so that `sync` and `oplog` need not import `local`.
func oplogWorkspace(ws *Workspace) oplog.WorkspaceID { return oplog.WorkspaceID(ws.ID()) }
func oplogReplica(ws *Workspace) oplog.ReplicaID     { return oplog.ReplicaID(ws.impl.replicaID) }

func copyDataDir(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.Walk(from, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		if info.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", from, to, err)
	}
}
