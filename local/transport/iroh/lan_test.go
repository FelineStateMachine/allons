//go:build iroh

// Gate B check 2 — two machines on a LAN (docs/gate-b.md §1).
//
// This is `TestTwoAppsPairAndConvergeOverIroh` (local/replication_iroh_test.go)
// with the second App on another computer. Everything that test asserts is
// asserted here; what one process cannot state is the rest of it — two hosts, two
// platforms, an offer that travelled as text, and a *named* remote address.
//
// The package is `iroh_test` rather than `iroh` because this file imports
// `local`, and `local` imports `local/transport/iroh`. An external test package
// is the only place in this directory that can hold both.
//
// # Why the check has two halves
//
// The App half is the real one: two `local.App`s, the framework's own endpoint
// built from `keys/endpoint.key`, a pairing offer pasted across, and convergence
// by fingerprint. It cannot name an address, because a `sync.PeerStatus` carries
// a [transport.PathInfo] and PathInfo carries no address — correctly, since
// nothing above the transport may route (see [iroh.PathAddr]).
//
// So a *probe* half runs beside it: one plain iroh endpoint per host, bound to
// the same LAN address as the App's, dialing across and reading
// [iroh.PathAddr] on both sides. That is a measured address on a real
// cross-host connection between the same two interfaces. The App half's
// addresses are then established by construction — the ticket's candidate set is
// inspected and asserted — rather than measured, and §3 says so.
//
// # Running it
//
// Two roles in one binary, selected by flags, with the ssh in the invocation
// rather than in the Go. See docs/gate-b.md "Reproducing".
package iroh_test

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/pairing"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/transport/iroh"
)

var (
	lanBind = flag.String("iroh.lan.bind", "",
		"this host's LAN IPv4 address to bind both endpoints to, e.g. 10.0.0.187")
	lanSubnet = flag.String("iroh.lan.subnet", "",
		"comma-separated CIDRs that count as the local link, e.g. "+
			"10.0.0.0/24,2601:280:4800:d2e0::/64. Every address the check accepts as "+
			"direct must fall inside one of them, which is what excludes a tailscale "+
			"or docker address from passing as a LAN one")
	lanPush = flag.String("iroh.lan.push-cmd", "",
		"driver: shell command that reads a tar stream on stdin and unpacks the "+
			"seeded data directory on the far host")
	lanPeer = flag.String("iroh.lan.peer-cmd", "",
		"driver: shell command that runs this same binary's peer role on the far "+
			"host, reading one JSON request on stdin and printing one result line")
	lanServe = flag.String("iroh.lan.serve", "",
		"peer: the data directory to open, which makes this process the far side")

	// The three mutations of step 4. Each exists to make the check fail, and a
	// check that cannot be made to fail has not been shown to measure anything.
	lanBreak = flag.String("iroh.lan.break", "",
		"driver: corrupt the check on purpose — one of `ticket`, `workspace`, "+
			"`fingerprint`, `state`, `relay`")
)

const (
	// lanResultPrefix marks the peer's one machine-readable line. `go test`
	// writes its own output to the same stream, so the result needs a marker
	// rather than a position.
	lanResultPrefix = "GATEB-LAN-RESULT "

	// lanProbeALPN is the probe half's protocol. Deliberately not the App's: an
	// endpoint that answered the workspace ALPN would be offering to replicate.
	lanProbeALPN = "allons.gateb/lan-probe/1"

	// lanAppID names the harness's data directory and derives the App ALPN.
	lanAppID = "dev.example.gateb"

	// lanOpsPerSide is how many operations each host authors. The totals differ
	// by three orders of magnitude so that a sum can only be right if both
	// sides' operations arrived — criterion 2i.
	lanOpsPerSide = 5
	lanStepA      = int64(1)
	lanStepB      = int64(1000)

	// lanSettle is the convergence budget. Generous: it covers a QUIC handshake
	// across a LAN, HELLO, and at least one anti-entropy round, and a check that
	// fails on a slow first packet would be a check about timing.
	lanSettle = 90 * time.Second
)

// lanExpectedTotal is the sum of `counters.pos` once both hosts' operations have
// been applied on both hosts. Both sides know it, so neither has to wait for the
// other to announce completion.
func lanExpectedTotal() int64 {
	var total int64
	for i := int64(1); i <= lanOpsPerSide; i++ {
		total += i*lanStepA + i*lanStepB
	}
	return total
}

// lanRequest is what the driver hands the peer: one line of JSON on stdin.
type lanRequest struct {
	// Offer is the pairing offer, encoded exactly as a user would paste it.
	Offer string `json:"offer"`
	// ProbeTicket addresses the driver's probe endpoint.
	ProbeTicket string `json:"probe_ticket"`
	// Expect is [lanExpectedTotal], sent rather than assumed so that the two
	// sides cannot disagree about what convergence means.
	Expect int64 `json:"expect"`
	// RelayOnly is the `relay` mutation: the far side strips the probe ticket's
	// direct addresses and dials the relay alone, exactly as
	// TestRelayRoutedDialUpgradesToDirect does. The probe path is then a relay
	// path and criterion 2h must reject it.
	RelayOnly bool `json:"relay_only"`
}

// lanReport is one host's account of itself. Both sides fill one in; the driver
// compares them.
type lanReport struct {
	Host     string `json:"host"`
	Platform string `json:"platform"`
	// Bind is the address this host's endpoints were bound to.
	Bind string `json:"bind"`

	// Fingerprint is `Workspace.Fingerprint` over the counters table, hex.
	Fingerprint string `json:"fingerprint"`
	// Total is `SELECT SUM(pos) FROM counters`.
	Total int64 `json:"total"`

	// Replica is this host's own replica identity, and PeerReplica is the one it
	// learned from HELLO. Criterion 2f.
	Replica     string `json:"replica"`
	PeerReplica string `json:"peer_replica"`

	// Peers is how many peers the engine reports, PathKind and PathRTT are what
	// it says about the one carrying the session, and Network is the App-level
	// report an application renders. Criteria 2g, 2j.
	Peers    int    `json:"peers"`
	PathKind string `json:"path_kind"`
	PathRTT  string `json:"path_rtt"`
	Network  string `json:"network"`
	// PathMigrations is how many times the session's path changed. Zero is what
	// makes the ticket's candidate set a statement about the address actually in
	// use rather than only about the first one: a session that never migrated is
	// still on the address it was dialed at. Criterion 2h, deduced.
	PathMigrations int `json:"path_migrations"`

	// TicketRelay and TicketDirect are what this host's own ticket advertises,
	// which is the candidate set the far side may dial. Criterion 2h, deduced.
	TicketRelay  string   `json:"ticket_relay"`
	TicketDirect []string `json:"ticket_direct"`

	// ProbeRemote is the address the probe connection actually used, as this
	// host's own QUIC state reports it, and ProbeRTT its RTT. Criterion 2h,
	// measured.
	ProbeRemote string `json:"probe_remote"`
	ProbeRTT    string `json:"probe_rtt"`
	ProbeKind   string `json:"probe_kind"`
}

// ── the reducer, the table, and the fingerprint ──────────────────────────────
//
// A copy of local/emit_test.go's counterReducer, because that one is a test
// helper in another package. Same kind, same table, same fingerprint definition,
// so a green run here and a green run of TestTwoAppsPairAndConvergeOverIroh are
// statements about the same thing.

type lanCounter struct{}

func (lanCounter) Kind() string          { return "test.inc" }
func (lanCounter) SchemaVersion() uint32 { return 1 }
func (lanCounter) MinReadable() uint32   { return 1 }

func (lanCounter) Apply(tx *local.Tx, h local.OpHeader, payload []byte) (local.Touched, error) {
	if len(payload) != 8 {
		return local.TouchedRows(), local.Reject(local.ReasonMalformedPayload, "want 8 bytes")
	}
	var n int64
	for _, b := range payload {
		n = n<<8 | int64(b)
	}
	if _, err := tx.Exec(
		`INSERT INTO counters (workspace_id, replica_id, pos) VALUES (?, ?, ?)
		 ON CONFLICT (workspace_id, replica_id) DO UPDATE SET pos = pos + excluded.pos`,
		tx.WorkspaceID(), h.ReplicaID, n); err != nil {
		return local.TouchedRows(), err
	}
	var id local.ID
	copy(id[:], h.ReplicaID[:])
	return local.TouchedRows(local.EntityRef{
		Model: "counters", ID: id, Fields: []string{"pos"},
	}), nil
}

var lanFingerprint = []local.FingerprintTable{{
	Table:   "counters",
	Columns: []string{"replica_id", "pos"},
	Key:     []string{"replica_id"},
}}

func lanEncode(n int64) []byte {
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = byte(n)
		n >>= 8
	}
	return b
}

// lanConfig is the App both hosts run. Relays off and discovery off, so the only
// route is a direct one and no third party can carry the session (criterion 2b);
// BindAddr is the host's LAN address rather than a wildcard, so the IPv4 socket
// is on the subnet under test.
func lanConfig(dir, bind string, autostart local.Autostart) local.Config {
	return local.Config{
		AppID:   lanAppID,
		DataDir: dir,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schema: local.Schema{
			AppSchemaVersion:     1,
			AppSchemaMinReadable: 1,
			Reducers:             local.MustReducers(lanCounter{}),
			Fingerprint:          lanFingerprint,
		},
		Sync: local.SyncConfig{
			Autostart:           autostart,
			AntiEntropyInterval: 200 * time.Millisecond,
			BindAddr:            net.JoinHostPort(bind, "0"),
			DisableRelay:        true,
		},
	}
}

// ── the driver ──────────────────────────────────────────────────────────────

// Two hosts, one subnet, and a workspace that converges across it.
func TestTwoHostsPairAndConvergeOverLAN(t *testing.T) {
	if *lanPeer == "" {
		t.Skip("needs -iroh.lan.peer-cmd: Gate B check 2 requires a second machine " +
			"(docs/gate-b.md §1, check 2)")
	}
	if *lanBind == "" || *lanPush == "" || *lanSubnet == "" {
		t.Fatal("-iroh.lan.peer-cmd needs -iroh.lan.bind, -iroh.lan.push-cmd and " +
			"-iroh.lan.subnet as well")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	// 1. Seed one workspace, then hand the far host a copy with its own keys.
	//
	// This is what irohApps does in one process, and it is a property of 0.1-e
	// rather than of this check: an offer is an address plus an expiry, and no
	// reducer exists that could enroll a device that does not already hold the
	// workspace (local/pairing's package comment). So the far side starts from a
	// copy of the database with the three private keys removed.
	dir := t.TempDir()
	dirA := filepath.Join(dir, "a")
	dirB := filepath.Join(dir, "b")

	seed, err := local.Open(ctx, lanConfig(dirA, *lanBind, local.AutostartOff))
	if err != nil {
		t.Fatalf("open the seed app: %v", err)
	}
	ws, ok := seed.Active()
	if !ok {
		t.Fatal("AutoWorkspace must leave a workspace active")
	}
	wsID := ws.ID()
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatalf("create the materialized table: %v", err)
	}
	if err := seed.Close(ctx); err != nil {
		t.Fatalf("close the seed app: %v", err)
	}

	lanCopyTree(t, dirA, dirB)
	for _, key := range []string{
		filepath.Join(dirB, "keys", "user.key"),
		// The endpoint key especially: two endpoints sharing a secret share an
		// identity, and neither ticket then reliably reaches either socket.
		filepath.Join(dirB, "keys", "endpoint.key"),
		filepath.Join(dirB, "workspaces", wsID.String(), "keys", "replica.key"),
	} {
		if err := os.Remove(key); err != nil {
			t.Fatalf("remove %s so the far host gets its own: %v", key, err)
		}
	}
	lanPushTree(ctx, t, dirB)

	// 2. This host's App, with the framework building its own endpoint from
	// keys/endpoint.key — criterion 2c. Nothing is injected through
	// Config.Sync.Endpoint, which is the whole difference between this and the
	// simulator.
	a, err := local.Open(ctx, lanConfig(dirA, *lanBind, local.AutostartOn))
	if err != nil {
		t.Fatalf("open this host's app: %v", err)
	}
	defer func() {
		if err := a.Close(context.Background()); err != nil {
			t.Errorf("close this host's app: %v", err)
		}
	}()
	if err := a.Start(ctx); err != nil {
		t.Fatalf("start this host's app: %v", err)
	}
	wsA, ok := a.Active()
	if !ok {
		t.Fatal("no active workspace after reopening the seed directory")
	}

	// 3. The probe endpoint, on the same LAN address, so the measured address
	// belongs to the same pair of interfaces the App session uses.
	relayOnly := *lanBreak == "relay"
	probe := lanProbeEndpoint(t, *lanBind, relayOnly)
	if relayOnly {
		lanAwaitRelay(t, probe)
	}
	probeTicket, err := probe.Ticket(ctx)
	if err != nil {
		t.Fatalf("mint the probe ticket: %v", err)
	}
	probeConn := make(chan transport.Conn, 1)
	go func() {
		if c, err := probe.Accept(ctx); err == nil {
			probeConn <- c
		}
	}()

	// 4. The offer, minted from the framework's own endpoint and encoded exactly
	// as a user would paste it — criteria 2c, 2d.
	ticket, err := wsA.Ticket(ctx)
	if err != nil {
		t.Fatalf("mint a ticket from the framework's own endpoint: %v", err)
	}
	advertised, err := iroh.ParseTicket(ticket)
	if err != nil {
		t.Fatalf("parse this host's own ticket: %v", err)
	}
	t.Logf("this host advertises relay=%q direct=%v", advertised.Relay, advertised.Direct)

	offerWorkspace := oplog.WorkspaceID(wsID)
	if *lanBreak == "workspace" {
		// A workspace id nobody holds. Redeem must refuse it rather than pair.
		offerWorkspace[0] ^= 0xff
	}
	if *lanBreak == "ticket" {
		// A well-formed ticket for an endpoint that does not exist: the far side
		// should never converge.
		ticket = lanCorruptTicket(t, ticket)
	}
	offer, err := pairing.Mint(offerWorkspace, ticket, pairing.Options{Name: wsA.Name()})
	if err != nil {
		t.Fatalf("mint an offer: %v", err)
	}

	// 5. Author this host's operations. Both hosts author, so convergence is a
	// statement about a merge and not about a copy — criterion 2i.
	for i := int64(1); i <= lanOpsPerSide; i++ {
		step := i * lanStepA
		if *lanBreak == "fingerprint" && i == lanOpsPerSide {
			// One extra local operation nobody else will ever see. The totals then
			// differ by construction and the fingerprints cannot agree.
			step += 7
		}
		lanInc(ctx, t, wsA, step)
	}

	// 6. Run the far side. It converges and reports; this host converges in
	// parallel, because neither can finish before the other has authored.
	//
	// The far side then *stays alive* until this one has finished looking at its
	// own session, and that is not tidiness. The first run of this check read its
	// own PathKind after the peer process had exited, so `sync.Engine.Peers()`
	// still had the peer — the map entry survives — but no session, and reported
	// `none` with RTT 0. Every field of that report was a zero value and none of
	// them was a measurement. Both sides have to be observed while both are up.
	peer := lanStartPeer(ctx, t, lanRequest{
		Offer:       offer.Encode(),
		ProbeTicket: string(probeTicket),
		Expect:      lanExpectedTotal(),
		RelayOnly:   relayOnly,
	})

	here := lanReport{
		Host:         lanHostname(),
		Platform:     runtime.GOOS + "/" + runtime.GOARCH,
		Bind:         *lanBind,
		TicketRelay:  advertised.Relay,
		TicketDirect: advertised.Direct,
	}

	// The probe first: it is the address evidence, and it does not depend on
	// convergence.
	select {
	case c := <-probeConn:
		defer c.CloseWith(transport.CloseNormal, "probe finished")
		lanProbeServe(ctx, t, c)
		here.ProbeRemote, here.ProbeRTT, here.ProbeKind = lanProbeObserve(t, c)
	case err := <-peer.exited:
		t.Fatalf("the far host exited before the probe connected: %v\n%s", err, peer.output())
	case <-ctx.Done():
		t.Fatal("the far host never dialed the probe endpoint")
	}
	t.Logf("probe: the far host reached this one from %s (%s, rtt %s)",
		here.ProbeRemote, here.ProbeKind, here.ProbeRTT)

	// Then convergence on this side, then the far side's report.
	convergeErr := lanAwaitTotal(ctx, wsA, lanExpectedTotal())
	there, err := peer.report(ctx)
	if err != nil {
		if *lanBreak != "" {
			t.Fatalf("MUTATION %q: the far host reported failure, which is the "+
				"intended outcome:\n%v", *lanBreak, err)
		}
		t.Fatalf("the far host failed: %v", err)
	}

	t.Logf("this host reported a direct path %s after converging",
		lanAwaitPathDirect(wsA, a))
	if *lanBreak == "state" {
		lanDivergeState(ctx, t, wsA)
	}
	here.Fingerprint = lanFingerprintOf(ctx, t, wsA)
	here.Total = lanTotal(ctx, t, wsA)
	here.Replica = lanReplica(ctx, t, wsA)
	here.Peers, here.PeerReplica, here.PathKind, here.PathRTT, here.PathMigrations = lanPeerView(wsA)
	here.Network = a.Status().Network.String()

	// Only now may the far side go away.
	if err := peer.finish(); err != nil {
		t.Errorf("the far host did not exit cleanly: %v\n%s", err, peer.output())
	}

	lanLogReport(t, "this host", here)
	lanLogReport(t, "the far host", there)

	if convergeErr != nil {
		t.Errorf("this host did not converge: %v", convergeErr)
	}
	lanAssert(t, here, there)
}

// lanAssert checks every criterion in docs/gate-b.md §1's check-2 table that is
// not established by the setup itself.
func lanAssert(t *testing.T, here, there lanReport) {
	t.Helper()

	// 2a — two machines, and here two platforms.
	if here.Host == there.Host {
		t.Errorf("both reports name host %q, so this ran on one machine", here.Host)
	}
	if here.Platform == there.Platform {
		t.Logf("note: both hosts are %s, so this check says nothing about a "+
			"second platform", here.Platform)
	}

	// 2b — no relay in either host's own ticket, with DisableRelay set.
	for _, r := range []lanReport{here, there} {
		if r.TicketRelay != "" {
			t.Errorf("%s advertises relay %q with DisableRelay set", r.Host, r.TicketRelay)
		}
	}

	// 2h, measured — the probe connection's selected path, from each side's own
	// live QUIC state. This is the only address in the whole check that is read
	// rather than reasoned about.
	for _, r := range []lanReport{here, there} {
		if r.ProbeKind != transport.PathDirect.String() {
			t.Errorf("%s's probe path is %s, want direct", r.Host, r.ProbeKind)
		}
		lanRequireOnLAN(t, r.Host+" probe remote", []string{r.ProbeRemote})
	}

	// 2h, deduced — the App session. `sync.PeerStatus` carries a PathInfo and
	// PathInfo carries no address, so the argument is: the far side resolved
	// *this* host's ticket, every candidate in it is on the local link, and the
	// session never migrated, therefore it is still on a local-link address.
	//
	// The far host's own ticket is logged and not asserted, because nothing
	// dialed it — this host accepted, it did not connect.
	lanRequireOnLAN(t, here.Host+" ticket (the one the far side dialed)", here.TicketDirect)
	t.Logf("%s advertises %v; nothing dialed these, so they are recorded and not asserted",
		there.Host, there.TicketDirect)
	for _, r := range []lanReport{here, there} {
		if r.PathMigrations != 0 {
			t.Errorf("%s reports %d path migrations, so the session is not necessarily "+
				"on the address it was dialed at and criterion 2h cannot be deduced",
				r.Host, r.PathMigrations)
		}
	}

	// 2f — HELLO completed, so the replica and not only the connection is known.
	if there.PeerReplica == "" || there.PeerReplica != here.Replica {
		t.Errorf("the far host names peer replica %q; this host's replica is %q",
			there.PeerReplica, here.Replica)
	}
	if here.PeerReplica == "" || here.PeerReplica != there.Replica {
		t.Errorf("this host names peer replica %q; the far host's replica is %q",
			here.PeerReplica, there.Replica)
	}

	// 2g, 2j — direct on both sides, and the App-level report agrees.
	for _, r := range []lanReport{here, there} {
		if r.Peers != 1 {
			t.Errorf("%s reports %d peers, want 1", r.Host, r.Peers)
		}
		if r.PathKind != transport.PathDirect.String() {
			t.Errorf("%s carries the session over %s; relays are disabled here",
				r.Host, r.PathKind)
		}
		if r.Network != "direct" {
			t.Errorf("%s reports Network = %s, want direct", r.Host, r.Network)
		}
	}

	// 2i — both directions, by total and by fingerprint.
	want := lanExpectedTotal()
	for _, r := range []lanReport{here, there} {
		if r.Total != want {
			t.Errorf("%s totals %d, want %d — an operation from one side is missing",
				r.Host, r.Total, want)
		}
	}
	if here.Fingerprint != there.Fingerprint {
		t.Errorf("the two hosts did not converge: %s has %s, %s has %s",
			here.Host, here.Fingerprint, there.Host, there.Fingerprint)
	}
}

// lanRequireOnLAN fails unless every address is inside one of the prefixes
// -iroh.lan.subnet declares to be the local link.
//
// This is the criterion that makes the check a LAN check rather than a
// connectivity check. The far host runs tailscale and six docker bridges, and a
// direct path over any of them satisfies [transport.PathDirect] exactly as well
// as the local subnet does (docs/gate-b.md §1, criterion 2h).
func lanRequireOnLAN(t *testing.T, what string, addrs []string) {
	t.Helper()
	nets := lanNets(t)
	if len(addrs) == 0 {
		t.Errorf("%s: no address at all", what)
		return
	}
	for _, a := range addrs {
		host := a
		if h, _, err := net.SplitHostPort(a); err == nil {
			host = h
		}
		ip := net.ParseIP(host)
		if ip == nil {
			t.Errorf("%s: %q is not an IP address, so it cannot be shown to be on the "+
				"local link — a relay URL lands here", what, a)
			continue
		}
		found := false
		for _, n := range nets {
			if n.Contains(ip) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("%s: %s is outside %s — a direct path over another interface is "+
				"not a LAN path (docs/gate-b.md §1, criterion 2h)", what, a, *lanSubnet)
		}
	}
}

func lanNets(t *testing.T) []*net.IPNet {
	t.Helper()
	var out []*net.IPNet
	for _, cidr := range strings.Split(*lanSubnet, ",") {
		cidr = strings.TrimSpace(cidr)
		if cidr == "" {
			continue
		}
		_, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatalf("-iroh.lan.subnet %q: %v", cidr, err)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		t.Fatal("-iroh.lan.subnet names no prefix, so nothing can be shown to be on the local link")
	}
	return out
}

// ── the peer ────────────────────────────────────────────────────────────────

// The far side of the check. It is a test rather than a `main` so that a failure
// reads the same on both hosts.
func TestLANPeerSide(t *testing.T) {
	if *lanServe == "" {
		t.Skip("needs -iroh.lan.serve: this is the far side of Gate B check 2")
	}
	if *lanBind == "" || *lanSubnet == "" {
		t.Fatal("-iroh.lan.serve needs -iroh.lan.bind and -iroh.lan.subnet as well")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	var req lanRequest
	if err := json.NewDecoder(os.Stdin).Decode(&req); err != nil {
		t.Fatalf("read the request on stdin: %v", err)
	}

	// The offer arrives as text and is parsed here — criterion 2d. Parse is what
	// a user pasting into a dialog reaches, and it is deliberately the only thing
	// that touches the string.
	offer, err := pairing.Parse(req.Offer)
	if err != nil {
		t.Fatalf("parse the offer: %v", err)
	}

	b, err := local.Open(ctx, lanConfig(*lanServe, *lanBind, local.AutostartOn))
	if err != nil {
		t.Fatalf("open the app: %v", err)
	}
	defer func() {
		if err := b.Close(context.Background()); err != nil {
			t.Errorf("close the app: %v", err)
		}
	}()
	if err := b.Start(ctx); err != nil {
		t.Fatalf("start the app: %v", err)
	}
	wsB, err := b.OpenWorkspace(ctx, local.WorkspaceID(offer.Workspace))
	if err != nil {
		// A mutated workspace id lands here, and that is the intended failure.
		t.Fatalf("open the offer's workspace %s: %v", offer.Workspace.Short(), err)
	}

	// The probe first: dial the driver's probe endpoint and read the address
	// this host's own QUIC state says it is using.
	rep := lanReport{
		Host:     lanHostname(),
		Platform: runtime.GOOS + "/" + runtime.GOARCH,
		Bind:     *lanBind,
	}
	probe := lanProbeEndpoint(t, *lanBind, req.RelayOnly)
	probeAddr, err := iroh.ParseTicket(transport.Ticket(req.ProbeTicket))
	if err != nil {
		t.Fatalf("parse the probe ticket: %v", err)
	}
	if req.RelayOnly {
		// No direct addresses at all, so a connection that comes up came up over
		// the relay — the same construction TestRelayRoutedDialUpgradesToDirect
		// uses. It is the negative control for criterion 2h.
		if probeAddr.Relay == "" {
			t.Fatal("the relay mutation needs a relay in the probe ticket and there is none")
		}
		probeAddr.Direct = nil
		lanAwaitRelay(t, probe)
	}
	pc, err := probe.Dial(ctx, probeAddr)
	if err != nil {
		t.Fatalf("dial the probe endpoint at %v: %v", probeAddr.Direct, err)
	}
	defer pc.CloseWith(transport.CloseNormal, "probe finished")
	lanProbeDial(ctx, t, pc)
	rep.ProbeRemote, rep.ProbeRTT, rep.ProbeKind = lanProbeObserve(t, pc)

	// Then pairing. Redeem resolves the ticket through *this* host's endpoint,
	// which is the step no simulator can exercise: only iroh parses an iroh
	// ticket — criterion 2e.
	if err := pairing.Redeem(ctx, wsB.Sync(), offer,
		oplog.WorkspaceID(wsB.ID()), time.Now()); err != nil {
		t.Fatalf("redeem the offer: %v", err)
	}

	for i := int64(1); i <= lanOpsPerSide; i++ {
		lanInc(ctx, t, wsB, i*lanStepB)
	}

	convergeErr := lanAwaitTotal(ctx, wsB, req.Expect)

	ticket, err := wsB.Ticket(ctx)
	if err != nil {
		t.Fatalf("mint this host's own ticket: %v", err)
	}
	mine, err := iroh.ParseTicket(ticket)
	if err != nil {
		t.Fatalf("parse this host's own ticket: %v", err)
	}
	rep.TicketRelay, rep.TicketDirect = mine.Relay, mine.Direct
	t.Logf("this host reported a direct path %s after converging",
		lanAwaitPathDirect(wsB, b))
	rep.Fingerprint = lanFingerprintOf(ctx, t, wsB)
	rep.Total = lanTotal(ctx, t, wsB)
	rep.Replica = lanReplica(ctx, t, wsB)
	rep.Peers, rep.PeerReplica, rep.PathKind, rep.PathRTT, rep.PathMigrations = lanPeerView(wsB)
	rep.Network = b.Status().Network.String()

	line, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("encode the report: %v", err)
	}
	// The driver reads this off stdout. Printed before any failure is reported,
	// so a non-convergent run is still diagnosable from the numbers.
	fmt.Println(lanResultPrefix + string(line))
	lanLogReport(t, "this host", rep)

	// Then stay up until the driver closes stdin. A session exists only while both
	// ends do, and the driver has yet to look at its own.
	lanAwaitRelease(t)

	if convergeErr != nil {
		t.Fatalf("this host did not converge: %v", convergeErr)
	}
}

// lanAwaitRelease blocks until the driver closes this process's stdin.
func lanAwaitRelease(t *testing.T) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Minute):
		t.Error("the driver never closed stdin; exiting anyway")
	}
}

// ── the probe half ──────────────────────────────────────────────────────────

// lanProbeEndpoint binds the probe endpoint. relays is true only for the `relay`
// mutation, which needs a relay to exist before it can force a path onto one.
func lanProbeEndpoint(t *testing.T, bind string, relays bool) transport.Transport {
	t.Helper()
	opts := iroh.Options{
		ALPN:         lanProbeALPN,
		BindAddr:     net.JoinHostPort(bind, "0"),
		DisableRelay: !relays,
		Discovery:    relays,
		Logger:       slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	tr, err := iroh.New(context.Background(), opts)
	if err != nil {
		t.Fatalf("bind the probe endpoint on %s: %v", bind, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := tr.Close(ctx); err != nil {
			t.Errorf("close the probe endpoint: %v", err)
		}
	})
	return tr
}

// lanAwaitRelay blocks until the endpoint's own ticket advertises a home relay.
// Only the `relay` mutation needs it, and it reaches n0's public infrastructure.
func lanAwaitRelay(t *testing.T, tr transport.Transport) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		ticket, err := tr.Ticket(context.Background())
		if err == nil {
			if addr, err := iroh.ParseTicket(ticket); err == nil && addr.Relay != "" {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatal("no home relay within 30s; the relay mutation cannot be set up from this machine")
}

// lanProbeDial writes and reads one message, so that a path is selected before
// anybody asks which one it is.
func lanProbeDial(ctx context.Context, t *testing.T, c transport.Conn) {
	t.Helper()
	s, err := c.OpenBi(ctx)
	if err != nil {
		t.Fatalf("open a probe stream: %v", err)
	}
	if _, err := s.Write([]byte("gate-b probe")); err != nil {
		t.Fatalf("write on the probe stream: %v", err)
	}
	if err := s.CloseWrite(); err != nil {
		t.Fatalf("half-close the probe stream: %v", err)
	}
	if _, err := io.ReadAll(s); err != nil {
		t.Fatalf("read the probe reply: %v", err)
	}
}

func lanProbeServe(ctx context.Context, t *testing.T, c transport.Conn) {
	t.Helper()
	s, err := c.AcceptBi(ctx)
	if err != nil {
		t.Fatalf("accept the probe stream: %v", err)
	}
	if _, err := io.ReadAll(s); err != nil {
		t.Fatalf("read on the probe stream: %v", err)
	}
	if _, err := s.Write([]byte("gate-b probe ack")); err != nil {
		t.Fatalf("reply on the probe stream: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close the probe stream: %v", err)
	}
}

// lanProbeObserve names the address the probe connection is using. This is the
// measured half of criterion 2h.
func lanProbeObserve(t *testing.T, c transport.Conn) (addr, rtt, kind string) {
	t.Helper()
	// The path is selected as soon as the handshake completes, but the snapshot
	// is read from live QUIC state, so a first read can land before iroh has
	// marked one selected.
	deadline := time.Now().Add(10 * time.Second)
	for {
		if a, ok := iroh.PathAddr(c); ok {
			p := c.Path()
			return a, p.RTT.String(), p.Kind.String()
		}
		if time.Now().After(deadline) {
			t.Error("the probe connection never selected a path, so no address can be named")
			return "", c.Path().RTT.String(), c.Path().Kind.String()
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// ── shared helpers ──────────────────────────────────────────────────────────

func lanInc(ctx context.Context, t *testing.T, ws *local.Workspace, n int64) {
	t.Helper()
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Emit("test.inc", lanEncode(n))
		return err
	}); err != nil {
		t.Fatalf("emit %d: %v", n, err)
	}
}

func lanTotal(ctx context.Context, t *testing.T, ws *local.Workspace) int64 {
	t.Helper()
	var total int64
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COALESCE(SUM(pos), 0) FROM counters`).Scan(&total); err != nil {
		t.Fatalf("read the counter: %v", err)
	}
	return total
}

func lanFingerprintOf(ctx context.Context, t *testing.T, ws *local.Workspace) string {
	t.Helper()
	f, err := ws.Fingerprint(ctx, lanFingerprint)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	return hex.EncodeToString(f[:])
}

// lanReplica is this host's own replica identity. [local.Tx.ReplicaID] is the
// only exported way to reach it, so this opens a transaction that writes nothing.
func lanReplica(ctx context.Context, t *testing.T, ws *local.Workspace) string {
	t.Helper()
	var id local.ReplicaID
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		id = tx.ReplicaID()
		return nil
	}); err != nil {
		t.Fatalf("read this replica's identity: %v", err)
	}
	return id.String()
}

// lanPeerView is what the engine says about the one peer it should have.
func lanPeerView(ws *local.Workspace) (peers int, replica, kind, rtt string, migrations int) {
	all := ws.Sync().Peers()
	peers = len(all)
	kind = transport.PathNone.String()
	for _, p := range all {
		kind = p.Path.Kind.String()
		rtt = p.Path.RTT.String()
		migrations = p.Path.Migrations
		if !p.Replica.IsZero() {
			replica = hex.EncodeToString(p.Replica[:])
		}
	}
	return peers, replica, kind, rtt, migrations
}

// lanAwaitPathDirect waits until the engine reports a direct path for its peer,
// and returns how long that took after convergence.
//
// Measured at 123 µs on both hosts, so in practice it does not wait. It polls
// anyway because the alternative — one sample — cannot distinguish "no path" from
// "not yet", and the first draft of this check spent thirty seconds reporting
// `none` for a reason that had nothing to do with the path (see the note in
// TestTwoHostsPairAndConvergeOverLAN about the peer process exiting first).
func lanAwaitPathDirect(ws *local.Workspace, app *local.App) time.Duration {
	start := time.Now()
	deadline := start.Add(30 * time.Second)
	for time.Now().Before(deadline) {
		_, _, kind, _, _ := lanPeerView(ws)
		if kind == transport.PathDirect.String() && app.Status().Network.String() == "direct" {
			return time.Since(start)
		}
		time.Sleep(50 * time.Millisecond)
	}
	return time.Since(start)
}

// lanAwaitTotal waits until this host holds both sides' operations. The total is
// a constant both hosts know, so neither has to be told when the other finished.
func lanAwaitTotal(ctx context.Context, ws *local.Workspace, want int64) error {
	deadline := time.Now().Add(lanSettle)
	var last int64
	for time.Now().Before(deadline) {
		var got int64
		if err := ws.Read().QueryRowContext(ctx,
			`SELECT COALESCE(SUM(pos), 0) FROM counters`).Scan(&got); err != nil {
			return fmt.Errorf("read the counter: %w", err)
		}
		if got == want {
			return nil
		}
		last = got
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
	return fmt.Errorf("total is %d after %s, want %d", last, lanSettle, want)
}

func lanLogReport(t *testing.T, who string, r lanReport) {
	t.Helper()
	b, _ := json.MarshalIndent(r, "", "  ")
	t.Logf("%s:\n%s", who, b)
}

func lanHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "unknown"
	}
	return h
}

// lanPeerProc is the far side's process, kept alive on purpose.
//
// The report line arrives while the process is still running, and stdin stays
// open until [lanPeerProc.finish] closes it, which is the far side's signal that
// it may shut down. Both are necessary: a session only exists while both ends do,
// so a driver that read its own PathKind after the peer had exited would be
// reading the zero value of a struct rather than a path.
type lanPeerProc struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	mu     sync.Mutex
	log    strings.Builder
	result chan lanReport
	// exited carries the process's exit status. Buffered, so nothing blocks if
	// the driver is not selecting on it.
	exited chan error
	// bad carries a malformed result line.
	bad chan error
}

func lanStartPeer(ctx context.Context, t *testing.T, req lanRequest) *lanPeerProc {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("encode the request: %v", err)
	}

	p := &lanPeerProc{
		cmd:    exec.CommandContext(ctx, "sh", "-c", *lanPeer),
		result: make(chan lanReport, 1),
		exited: make(chan error, 1),
		bad:    make(chan error, 1),
	}
	stdout, err := p.cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("pipe the far host's stdout: %v", err)
	}
	p.cmd.Stderr = (*lanPeerLog)(p)
	p.stdin, err = p.cmd.StdinPipe()
	if err != nil {
		t.Fatalf("pipe the far host's stdin: %v", err)
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatalf("start the far host: %v", err)
	}
	if _, err := p.stdin.Write(append(body, '\n')); err != nil {
		t.Fatalf("send the request to the far host: %v", err)
	}

	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
		for sc.Scan() {
			line := sc.Text()
			p.mu.Lock()
			p.log.WriteString(line + "\n")
			p.mu.Unlock()
			if !strings.HasPrefix(line, lanResultPrefix) {
				continue
			}
			var rep lanReport
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, lanResultPrefix)), &rep); err != nil {
				p.bad <- fmt.Errorf("the far host's result line is not JSON: %w", err)
				return
			}
			p.result <- rep
		}
	}()
	go func() { p.exited <- p.cmd.Wait() }()
	return p
}

// lanPeerLog is the process's stderr, folded into the same buffer as its stdout
// so the log reads in the order things happened.
type lanPeerLog lanPeerProc

func (l *lanPeerLog) Write(b []byte) (int, error) {
	p := (*lanPeerProc)(l)
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.log.Write(b)
}

func (p *lanPeerProc) output() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.log.String()
}

// report waits for the far side's one result line, or for it to give up.
func (p *lanPeerProc) report(ctx context.Context) (lanReport, error) {
	select {
	case rep := <-p.result:
		return rep, nil
	case err := <-p.bad:
		return lanReport{}, fmt.Errorf("%w\n%s", err, p.output())
	case err := <-p.exited:
		if err == nil {
			err = fmt.Errorf("the far host printed no %s line", lanResultPrefix)
		}
		return lanReport{}, fmt.Errorf("the far host's run failed: %w\n%s", err, p.output())
	case <-ctx.Done():
		return lanReport{}, fmt.Errorf("the far host did not report: %w\n%s", ctx.Err(), p.output())
	}
}

// finish releases the far side and waits for it.
func (p *lanPeerProc) finish() error {
	_ = p.stdin.Close()
	select {
	case err := <-p.exited:
		return err
	case <-time.After(2 * time.Minute):
		_ = p.cmd.Process.Kill()
		return fmt.Errorf("the far host did not exit after stdin closed")
	}
}

// lanPushTree tars dir and hands it to -iroh.lan.push-cmd on stdin.
func lanPushTree(ctx context.Context, t *testing.T, dir string) {
	t.Helper()
	tarCmd := exec.CommandContext(ctx, "tar", "cf", "-", "-C", dir, ".")
	pipe, err := tarCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("tar the seeded data directory: %v", err)
	}
	push := exec.CommandContext(ctx, "sh", "-c", *lanPush)
	push.Stdin = pipe
	var out strings.Builder
	push.Stdout, push.Stderr = &out, &out
	if err := tarCmd.Start(); err != nil {
		t.Fatalf("start tar: %v", err)
	}
	if err := push.Start(); err != nil {
		t.Fatalf("start the push command: %v", err)
	}
	if err := tarCmd.Wait(); err != nil {
		t.Fatalf("tar the seeded data directory: %v\n%s", err, out.String())
	}
	if err := push.Wait(); err != nil {
		t.Fatalf("push the seeded data directory: %v\n%s", err, out.String())
	}
}

func lanCopyTree(t *testing.T, from, to string) {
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
			return os.MkdirAll(dst, 0o755)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, b, info.Mode())
	})
	if err != nil {
		t.Fatalf("copy the seeded data directory: %v", err)
	}
}

// lanDivergeState makes this host's materialized state genuinely differ from the
// far host's *without changing the total*: seven units move from one replica's
// counter row to the other's. It writes no operation, so nothing replicates.
//
// It is the `state` mutation, and it exists because the `fingerprint` mutation
// does not isolate what it claims to. That one authors one extra operation — which
// replicates, so both hosts end at 15022 with *equal* fingerprints, and the
// failure is caught by the total rather than by the fingerprint. This one is
// caught by the fingerprint and by nothing else, which is the only way to show
// that criterion 2i's fingerprint half is load-bearing.
func lanDivergeState(ctx context.Context, t *testing.T, ws *local.Workspace) {
	t.Helper()
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		res, err := tx.Exec(`UPDATE counters SET pos = pos + 7
			WHERE replica_id = (SELECT MIN(replica_id) FROM counters)`)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		res, err = tx.Exec(`UPDATE counters SET pos = pos - 7
			WHERE replica_id = (SELECT MAX(replica_id) FROM counters)`)
		if err != nil {
			return err
		}
		m, _ := res.RowsAffected()
		if n != 1 || m != 1 {
			return fmt.Errorf("expected two distinct counter rows, moved %d and %d", n, m)
		}
		return nil
	}); err != nil {
		t.Fatalf("MUTATION state: %v", err)
	}
	t.Log("MUTATION state: moved 7 between two replica rows locally, so the total is " +
		"unchanged and only the fingerprint can catch it")
}

// lanCorruptTicket returns a ticket that is not this endpoint's. It is the
// `ticket` mutation: the far side receives a well-formed offer, dials whatever
// the ticket names, and must never converge.
//
// A ticket is opaque here by contract (DESIGN.md §9.5) and only the transport
// that minted one can mint another, so the mutation is on the encoded string:
// iroh's ticket is base32 over a body that carries the endpoint id, and one
// changed character is either refused at parse or resolves to an endpoint id
// nothing answers for. Both are the failure this exists to provoke; the run log
// records which one happened.
func lanCorruptTicket(t *testing.T, ticket transport.Ticket) transport.Ticket {
	t.Helper()
	s := []byte(ticket)
	for i := len(s) - 1; i >= 0; i-- {
		if s[i] >= 'a' && s[i] <= 'y' {
			s[i]++
			out := transport.Ticket(s)
			if addr, err := iroh.ParseTicket(out); err != nil {
				t.Logf("MUTATION ticket: the perturbed ticket no longer parses (%v)", err)
			} else {
				t.Logf("MUTATION ticket: now names endpoint %x at %v",
					addr.Endpoint[:4], addr.Direct)
			}
			return out
		}
	}
	t.Fatal("could not perturb the ticket string")
	return ticket
}
