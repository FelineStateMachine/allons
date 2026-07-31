package localtest

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	stdsync "sync"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// The scaffolding for DESIGN.md §13.2's identity rows, and the reason it is a
// hand-turned mesh rather than two Apps over the simulated network.
//
// ROADMAP asks for the fault-matrix entries at 0.2.0, and every one of them is a
// *convergence* claim: two replicas that saw the same operations in different
// orders hold the same materialized state and the same membership. A claim of
// that shape cannot be tested against a live engine, because a live engine
// decides delivery order itself — the pump in local/replication_test.go says so
// in as many words, "it gives up the simulator's determinism … which is why the
// assertions below are outcomes and never traces or counts". An engine that
// happened to deliver a grant before the operation it authorizes would pass a
// test for the opposite property and never say which one it ran.
//
// So the network is removed entirely and the *scheduler* becomes the test. Each
// node is a whole local.App — the real emit path, the real authorization check,
// the real reducers, the real quarantine and the real §9.4 re-evaluation pass —
// with `Sync.Autostart` off, an injected clock, and operations moved between
// nodes by [mesh.deliver]. Nothing here reimplements a rule; it decides who sees
// what, and when.
//
// Three properties come from that and none of them is available with a network
// underneath:
//
//   - **The order is written down.** "The write arrives before the grant" is a
//     line of the test, not a hope about scheduling.
//   - **Concurrency is expressible.** ROADMAP decision 6 defines concurrent as
//     *equal HLC*, and equal HLCs only happen on purpose: [mesh.at] pins every
//     node's clock to one millisecond, so two nodes authoring their first
//     operation of that millisecond produce the same packed reading.
//   - **A failure is a failure.** No timeout, no settle window, no retry — the
//     assertion runs after the last delivery this test asked for, so a red run
//     means the property is false rather than that the machine was busy.
//
// The cost is stated rather than hidden: this exercises everything above the
// transport and nothing of the transport. A capability that expires while a
// *session* is open is therefore not expressible here, and the identity fault
// tests say so where that bites (TestFaultMatrixCapabilityExpiresMidSession).

// ── the application under test ──────────────────────────────────────────────

// docsKind is the one data kind these tests write. It is deliberately not in a
// framework namespace (local/inspector's frameworkKind lists them), so an
// operation of this kind is an ordinary application write and quarantining one
// means the authorization check did it.
const docsKind = "faults.write"

// docsReducer is a last-writer-wins register per document, merged on
// (hlc, replica) exactly as DESIGN.md §7.3 defines LWW — the tie broken by the
// replica id so that two operations at one clock reading still have one answer,
// on every replica.
//
// It is hand-written rather than generated because the generator needs a
// project on disk and these tests need a reducer, not a code generator. What it
// must be is *convergent*, since every assertion below compares fingerprints.
type docsReducer struct{}

func (docsReducer) Kind() string          { return docsKind }
func (docsReducer) SchemaVersion() uint32 { return 1 }
func (docsReducer) MinReadable() uint32   { return 1 }

func (docsReducer) Apply(tx *local.Tx, h local.OpHeader, payload []byte) (local.Touched, error) {
	id, body, ok := decodeWrite(payload)
	if !ok {
		return local.TouchedRows(), fmt.Errorf("faults.write: %d bytes is not a document write", len(payload))
	}
	// The merge is one statement so that "did my clock win" is decided by SQLite
	// against the row that is there, and never by a read the next operation
	// could invalidate.
	if _, err := tx.Exec(
		`INSERT INTO docs (workspace_id, doc_id, body, hlc, replica) VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT (workspace_id, doc_id) DO UPDATE SET body = excluded.body,
		                                    hlc = excluded.hlc, replica = excluded.replica
		  WHERE excluded.hlc > docs.hlc
		     OR (excluded.hlc = docs.hlc AND excluded.replica > docs.replica)`,
		tx.WorkspaceID(), id, body, int64(h.HLC), h.ReplicaID[:]); err != nil {
		return local.TouchedRows(), err
	}
	return local.TouchedRows(docEntity(id)), nil
}

func docEntity(id string) local.EntityRef {
	var e local.ID
	copy(e[:], id)
	return local.EntityRef{Model: "docs", ID: e, Fields: []string{"body"}}
}

// encodeWrite is length-prefixed rather than delimited so that a body
// containing the delimiter cannot re-parse as a different document id.
func encodeWrite(id, body string) []byte {
	b := make([]byte, 0, 4+len(id)+len(body))
	b = binary.BigEndian.AppendUint32(b, uint32(len(id)))
	b = append(b, id...)
	return append(b, body...)
}

func decodeWrite(p []byte) (id, body string, ok bool) {
	if len(p) < 4 {
		return "", "", false
	}
	n := binary.BigEndian.Uint32(p[:4])
	if uint64(n) > uint64(len(p)-4) {
		return "", "", false
	}
	return string(p[4 : 4+n]), string(p[4+n:]), true
}

// docsFingerprint is the convergence oracle. It covers the merge metadata as
// well as the value, because two replicas holding the same body under different
// clocks have not converged — the next write would resolve differently on each.
var docsFingerprint = []local.FingerprintTable{{
	Table:   "docs",
	Columns: []string{"doc_id", "body", "hlc", "replica"},
	Key:     []string{"doc_id"},
}}

// The workspace_id column is not decoration: Workspace.Fingerprint scopes every
// table it hashes with `WHERE workspace_id = ?` (local/fingerprint.go), so a
// table without one cannot be a convergence oracle.
const createDocs = `CREATE TABLE docs (
	workspace_id BLOB NOT NULL,
	doc_id       TEXT NOT NULL,
	body         TEXT NOT NULL,
	hlc          INTEGER NOT NULL,
	replica      BLOB NOT NULL,
	PRIMARY KEY (workspace_id, doc_id)
) STRICT`

// ── the clock ───────────────────────────────────────────────────────────────

// vclock is the injected wall clock. It never advances on its own: a test moves
// it, so an HLC in an assertion is a value the test chose.
type vclock struct {
	mu stdsync.Mutex
	at time.Time
}

func (c *vclock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *vclock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = t
}

// ── the mesh ────────────────────────────────────────────────────────────────

// node is one replica: a whole App, its workspace, and the clock the test moves.
type node struct {
	t       *testing.T
	name    string
	app     *local.App
	ws      *local.Workspace
	clock   *vclock
	replica local.ReplicaID
}

// mesh is a set of replicas of one workspace with no network between them.
type mesh struct {
	t     *testing.T
	nodes []*node
	base  time.Time
}

// meshEpoch is the wall reading every mesh starts at. Fixed rather than
// time.Now so that a failure message's HLCs are the same on every run and on
// every machine.
var meshEpoch = time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)

// newMesh creates one workspace and gives each named replica its own copy of it.
//
// The copy-and-delete-the-keys move is local/replication_test.go's, and it is
// what makes a second *device* rather than a second window onto the first: Open
// regenerates the user key, the replica key and the endpoint key, so the nodes
// agree about the workspace and disagree about every identity in it. The first
// name keeps its keys and is therefore the founding owner (ROADMAP decision 3's
// self-signed grant as operation 1).
func newMesh(t *testing.T, names ...string) *mesh {
	t.Helper()
	if len(names) == 0 {
		t.Fatal("a mesh needs at least one replica")
	}
	ctx := context.Background()

	dirs := make([]string, len(names))
	for i := range names {
		dirs[i] = t.TempDir()
	}

	seedClock := &vclock{at: meshEpoch}
	seed, err := local.Open(ctx, meshConfig(dirs[0], seedClock))
	if err != nil {
		t.Fatalf("open the founding replica: %v", err)
	}
	ws, ok := seed.Active()
	if !ok {
		t.Fatal("AutoWorkspace left no workspace active")
	}
	id := ws.ID()
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		_, err := tx.Exec(createDocs)
		return err
	}); err != nil {
		t.Fatalf("create the materialized table: %v", err)
	}
	// Closed before copying, so the copy is not of a live WAL.
	if err := seed.Close(ctx); err != nil {
		t.Fatalf("close the founding replica: %v", err)
	}

	m := &mesh{t: t, base: meshEpoch}
	for i, name := range names {
		if i > 0 {
			copyTree(t, dirs[0], dirs[i])
			for _, key := range []string{
				filepath.Join(dirs[i], "keys", "user.key"),
				filepath.Join(dirs[i], "keys", "endpoint.key"),
				filepath.Join(dirs[i], "workspaces", id.String(), "keys", "replica.key"),
			} {
				if err := os.Remove(key); err != nil {
					t.Fatalf("give %s its own identity: %v", name, err)
				}
			}
		}
		m.nodes = append(m.nodes, openNode(t, name, dirs[i], meshEpoch))
	}
	return m
}

func openNode(t *testing.T, name, dir string, at time.Time) *node {
	t.Helper()
	ctx := context.Background()
	clock := &vclock{at: at}
	app, err := local.Open(ctx, meshConfig(dir, clock))
	if err != nil {
		t.Fatalf("open replica %s: %v", name, err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })

	ws, ok := app.Active()
	if !ok {
		t.Fatalf("replica %s has no active workspace", name)
	}
	n := &node{t: t, name: name, app: app, ws: ws, clock: clock}

	// Asked of a transaction rather than read from `local_identity`, and the
	// difference matters here. That row is written once, at creation, with
	// ON CONFLICT DO NOTHING (local/workspace_impl.go) — so in a workspace this
	// harness produced by *copying* one, it still names the replica that founded
	// it. Reading it would have every node in the mesh believe it was alice, and
	// the first grant would be refused as a second genesis. tx.ReplicaID is the
	// key this node actually signs with.
	if err := ws.Commit(ctx, func(tx *local.Tx) error {
		n.replica = tx.ReplicaID()
		return nil
	}); err != nil {
		t.Fatalf("read %s's replica identity: %v", name, err)
	}
	return n
}

// meshConfig is the Config every node opens with: no transport, no relay, no
// autostart, and an injected clock. Nothing in these tests binds a socket.
func meshConfig(dir string, clock *vclock) local.Config {
	return local.Config{
		AppID:   "dev.example.faultmatrix",
		DataDir: dir,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Clock:   clock.now,
		Schema: local.Schema{
			AppSchemaVersion:     1,
			AppSchemaMinReadable: 1,
			Reducers:             local.MustReducers(docsReducer{}),
			Fingerprint:          docsFingerprint,
		},
		Sync: local.SyncConfig{Autostart: local.AutostartOff},
	}
}

func (m *mesh) node(name string) *node {
	m.t.Helper()
	for _, n := range m.nodes {
		if n.name == name {
			return n
		}
	}
	m.t.Fatalf("no replica named %q in this mesh", name)
	return nil
}

// at pins every node's clock to one instant, in whole milliseconds.
//
// It is what makes ROADMAP decision 6's "equal HLC means concurrent" reachable:
// two nodes whose clocks read the same millisecond, each authoring its first
// operation of that millisecond, produce the same packed HLC. Advancing is
// always explicit, so nothing in these tests is concurrent by accident.
func (m *mesh) at(offset time.Duration) {
	m.t.Helper()
	if offset%time.Millisecond != 0 {
		m.t.Fatalf("mesh offsets are whole milliseconds; %s is not", offset)
	}
	for _, n := range m.nodes {
		n.clock.set(m.base.Add(offset))
	}
}

// ── moving operations by hand ───────────────────────────────────────────────

// held returns every operation this node holds, in the log's own total order:
// HLC, then replica, then sequence. That is the order a catch-up would produce
// and the order two replicas agree on, so a test that delivers "everything"
// delivers it the same way twice.
func (n *node) held() []oplog.Envelope {
	n.t.Helper()
	rows, err := n.ws.Read().QueryContext(context.Background(),
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops WHERE workspace_id = ?
		  ORDER BY hlc, replica_id, seq`, n.ws.ID())
	if err != nil {
		n.t.Fatalf("read %s's log: %v", n.name, err)
	}
	defer rows.Close()

	var out []oplog.Envelope
	for rows.Next() {
		var (
			env                   oplog.Envelope
			opID, rep, epoch, sig []byte
			seq, hlc, schemaVer   int64
		)
		if err := rows.Scan(&opID, &rep, &seq, &hlc, &schemaVer,
			&epoch, &env.Kind, &env.Payload, &sig); err != nil {
			n.t.Fatalf("read %s's log: %v", n.name, err)
		}
		copy(env.OpID[:], opID)
		copy(env.ReplicaID[:], rep)
		copy(env.EpochID[:], epoch)
		copy(env.Signature[:], sig)
		env.WorkspaceID = oplog.WorkspaceID(n.ws.ID())
		env.Seq = uint64(seq)
		env.HLC = oplog.HLC(hlc)
		env.SchemaVer = uint32(schemaVer)
		out = append(out, env)
	}
	if err := rows.Err(); err != nil {
		n.t.Fatalf("read %s's log: %v", n.name, err)
	}
	return out
}

// heldIDs is the set of op ids this node holds, applied or not — a quarantined
// operation is held (DESIGN.md §10.2 keeps it and forwards it), so re-sending
// one would only ever be a duplicate.
func (n *node) heldIDs() map[string]bool {
	n.t.Helper()
	out := map[string]bool{}
	for _, e := range n.held() {
		out[hex.EncodeToString(e.OpID[:])] = true
	}
	return out
}

// deliver hands `to` every operation `from` holds that `to` does not, in log
// order, as one batch.
//
// It is the whole network in this file. Nothing about it is anti-entropy: a
// test that wants a partition simply does not call this, and a test that wants
// an operation to arrive early calls [mesh.deliverOnly].
func (m *mesh) deliver(from, to *node) local.BatchResult {
	m.t.Helper()
	have := to.heldIDs()
	var envs []oplog.Envelope
	for _, e := range from.held() {
		if !have[hex.EncodeToString(e.OpID[:])] {
			envs = append(envs, e)
		}
	}
	return m.apply(to, envs)
}

// deliverOnly hands over just the operations of one kind, which is how "the
// write arrives before the grant that authorizes it" is written down.
func (m *mesh) deliverOnly(from, to *node, kinds ...string) local.BatchResult {
	m.t.Helper()
	want := map[string]bool{}
	for _, k := range kinds {
		want[k] = true
	}
	have := to.heldIDs()
	var envs []oplog.Envelope
	for _, e := range from.held() {
		if want[e.Kind] && !have[hex.EncodeToString(e.OpID[:])] {
			envs = append(envs, e)
		}
	}
	return m.apply(to, envs)
}

func (m *mesh) apply(to *node, envs []oplog.Envelope) local.BatchResult {
	m.t.Helper()
	if len(envs) == 0 {
		return local.BatchResult{}
	}
	res, err := to.ws.ApplyBatch(context.Background(), envs)
	if err != nil {
		m.t.Fatalf("deliver %d operations to %s: %v", len(envs), to.name, err)
	}
	// A rejection is not a fault these tests tolerate silently. Every scenario
	// below is about quarantine — the disposition ROADMAP decision 1 chose — so
	// an operation that was refused outright is a different system than the one
	// under test, and it must say so rather than reduce a count.
	for _, e := range res.Errors {
		m.t.Fatalf("delivering to %s rejected an operation outright, "+
			"which decision 1 says should quarantine: %v", to.name, e)
	}
	return res
}

// converge delivers everything every node holds to every other node, repeatedly,
// until no delivery moves anything.
//
// The repetition is not a settle loop with a timeout in it: each round is a
// complete exchange, and the loop ends when a whole round applied nothing new.
// That is the fixed point anti-entropy would reach, computed rather than waited
// for. The cap only stops a bug from hanging the suite, and reaching it fails.
func (m *mesh) converge() {
	m.t.Helper()
	const maxRounds = 8
	for round := 0; round < maxRounds; round++ {
		moved := false
		for _, from := range m.nodes {
			for _, to := range m.nodes {
				if from == to {
					continue
				}
				r := m.deliver(from, to)
				if r.Total() > r.AlreadyApplied {
					moved = true
				}
			}
		}
		if !moved {
			return
		}
	}
	m.t.Fatalf("the mesh did not reach a fixed point in %d full exchanges", maxRounds)
}

// ── assertions ──────────────────────────────────────────────────────────────

// requireConverged is the oracle every scenario ends on: identical materialized
// state, and identical membership. Both, because they fail independently — two
// replicas can agree about every document and disagree about who may write one,
// and the second is exactly what an identity fault produces.
func (m *mesh) requireConverged() {
	m.t.Helper()
	first := m.nodes[0]
	wantState := first.fingerprint()
	wantMembers := first.memberSummary()
	for _, n := range m.nodes[1:] {
		if got := n.fingerprint(); got != wantState {
			m.t.Errorf("%s and %s disagree about materialized state:\n  %s: %x\n  %s: %x\n%s",
				first.name, n.name, first.name, wantState, n.name, got, m.diagnose())
		}
		if got := n.memberSummary(); got != wantMembers {
			m.t.Errorf("%s and %s disagree about membership:\n  %s: %s\n  %s: %s",
				first.name, n.name, first.name, wantMembers, n.name, got)
		}
	}
}

func (n *node) fingerprint() [32]byte {
	n.t.Helper()
	f, err := n.ws.Fingerprint(context.Background(), docsFingerprint)
	if err != nil {
		n.t.Fatalf("fingerprint %s: %v", n.name, err)
	}
	return f
}

// memberSummary renders `members` as one comparable string. It is the second
// half of convergence and it is not covered by Fingerprint, which hashes the
// application's tables only.
func (n *node) memberSummary() string {
	n.t.Helper()
	ms, err := n.ws.Members(context.Background())
	if err != nil {
		n.t.Fatalf("list %s's members: %v", n.name, err)
	}
	parts := make([]string, 0, len(ms))
	for _, m := range ms {
		// The window is part of the claim, not decoration: two replicas that
		// agree a device is an editor and disagree about when that stops are
		// two replicas that will disagree about its next operation.
		parts = append(parts, fmt.Sprintf("%s=%s[%d,%d)",
			m.ReplicaID.Short(), m.Role, m.NotBefore, m.NotAfter))
	}
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

// roleOf is what this node believes a replica holds now, for an assertion that
// wants to name the role rather than compare two opaque summaries.
func (n *node) roleOf(r local.ReplicaID) (auth.Role, bool) {
	n.t.Helper()
	ms, err := n.ws.Members(context.Background())
	if err != nil {
		n.t.Fatalf("list %s's members: %v", n.name, err)
	}
	for _, m := range ms {
		if local.ReplicaID(m.ReplicaID) == r {
			return m.Role, true
		}
	}
	return 0, false
}

// applied reports whether one node applied a given operation, as opposed to
// holding it unapplied. It is the fault matrix's real subject: every scenario
// here is about which operations count, and `applied` is where that is written.
func (n *node) applied(op oplog.OpID) (yes, held bool) {
	n.t.Helper()
	var flag int
	err := n.ws.Read().QueryRowContext(context.Background(),
		`SELECT applied FROM ops WHERE workspace_id = ? AND op_id = ?`,
		n.ws.ID(), op[:]).Scan(&flag)
	if err != nil {
		return false, false
	}
	return flag == 1, true
}

// opsOf returns the operations of one kind authored by one replica, oldest
// first, as the authoring node recorded them.
func (n *node) opsOf(author local.ReplicaID, kind string) []oplog.Envelope {
	n.t.Helper()
	var out []oplog.Envelope
	for _, e := range n.held() {
		if e.Kind == kind && bytes.Equal(e.ReplicaID[:], author[:]) {
			out = append(out, e)
		}
	}
	return out
}

// write emits one document write from this node. It returns the operation id so
// a test can ask, later and on another node, whether that exact operation counted.
func (n *node) write(id, body string) (oplog.OpID, error) {
	n.t.Helper()
	var op local.OpID
	err := n.ws.Commit(context.Background(), func(tx *local.Tx) error {
		var e error
		op, e = tx.Emit(docsKind, encodeWrite(id, body))
		return e
	})
	return oplog.OpID(op), err
}

// mustWrite is write for the steps a scenario takes for granted.
func (n *node) mustWrite(id, body string) oplog.OpID {
	n.t.Helper()
	op, err := n.write(id, body)
	if err != nil {
		n.t.Fatalf("%s writing %s: %v", n.name, id, err)
	}
	return op
}

// diagnose renders each node's log for a failure message. A convergence failure
// with no log attached is a failure nobody can act on.
func (m *mesh) diagnose() string {
	var b strings.Builder
	for _, n := range m.nodes {
		fmt.Fprintf(&b, "  %s (%s):\n", n.name, n.replica.Short())
		for _, e := range n.held() {
			applied, _ := n.applied(e.OpID)
			state := "applied"
			if !applied {
				state = "QUARANTINED"
			}
			fmt.Fprintf(&b, "    hlc=%d seq=%d %-14s %s by %s %s\n",
				uint64(e.HLC), e.Seq, e.Kind, e.OpID.Short(),
				oplog.ReplicaID(e.ReplicaID).Short(), state)
		}
	}
	return b.String()
}

// copyTree copies a data directory. It is the same move
// local/replication_test.go's copyDataDir makes and is spelled here because
// that one is in another package.
func copyTree(t *testing.T, from, to string) {
	t.Helper()
	err := filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dest := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dest, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		return os.WriteFile(dest, b, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy the data directory: %v", err)
	}
}
