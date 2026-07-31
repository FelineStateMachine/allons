package codegen_test

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen"
	"github.com/FelineStateMachine/allons/internal/codegen/testdata/build/notes/gen/notes"
	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// Permutation convergence, against real replicas.
//
// DESIGN.md §13.3 calls this the single most valuable test in the framework, and
// the reason is that it is the only one that can fail for a merge rule being
// wrong rather than for a statement being mistyped. Everything here runs against
// real local.App instances: real keys, real signatures, a real operation log, and
// the same Workspace.Apply the sync engine will call. Operations authored on one
// replica carry that replica's replica_id and signature, so another replica
// applying them takes the genuine remote path — verification included — rather
// than a shortcut that exists only in a test.
//
// What is deliberately not here: SQL. A test that drove the merge statements
// directly would be testing the generator's string against itself, and would
// have passed for both defects this package found during 0.0.1.

// ── the replica harness ─────────────────────────────────────────────────────

// fixtureConfig is the configuration every replica opens with. One AppID and one
// Schema across all of them, because replicas of a workspace are by definition
// the same application at the same schema version.
func fixtureConfig(dir string) local.Config {
	return local.Config{
		AppID:   "dev.allons.codegen.fixture",
		DataDir: dir,
		Schema:  gen.Schema(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

// newReplicas builds n independent applications that share one workspace
// identifier, each with its own operation-signing key.
//
// Sharing the identifier takes a directory copy because there is no join yet:
// a workspace id is the hash of its genesis operation (DESIGN.md §7.1), so two
// applications that each created their own would have two workspaces and could
// not exchange a single operation. The copy is taken before anything is authored,
// so every replica starts empty, and the copied replica key is deleted so that
// opening the workspace mints a fresh identity — two machines sharing a
// replica_id is the one thing DESIGN.md §16.2 names as genuinely corrupting.
//
// The enrolment protocol of §9.5 will replace this. Until it exists, the
// alternative is a test that never applies a remote operation, which is the half
// of the write path that matters.
func newReplicas(t testing.TB, n int) []*local.Workspace {
	t.Helper()
	return newReplicasWith(t, n, func(_ int, dir string) local.Config { return fixtureConfig(dir) })
}

// newReplicasWith is newReplicas with the per-replica configuration in the
// caller's hands, so a test can watch one replica through something the schema
// carries — a projection, say — without every replica sharing it. The seed is
// deliberately not the caller's: it exists only to mint the workspace identifier
// and is closed before anything is authored.
func newReplicasWith(t testing.TB, n int, config func(i int, dir string) local.Config) []*local.Workspace {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()

	seedDir := filepath.Join(root, "seed")
	seed, err := local.Open(ctx, fixtureConfig(seedDir))
	if err != nil {
		t.Fatalf("open the seed replica: %v", err)
	}
	ws, ok := seed.Active()
	if !ok {
		t.Fatal("the default bootstrap created no workspace")
	}
	id := ws.ID()
	if err := seed.Close(ctx); err != nil {
		t.Fatalf("close the seed replica: %v", err)
	}

	// The seed's own keys, read before the copies overwrite them: the seed is the
	// device that founded this workspace, so it is the only one that can confer a
	// capability on the replicas below. See admitReplicas.
	seedKey := readKey(t, filepath.Join(seedDir, "workspaces", id.String(), "keys", "replica.key"))
	seedUserKey := readKey(t, filepath.Join(seedDir, "keys", "user.key"))

	out := make([]*local.Workspace, n)
	keys := make([]string, n)
	for i := range out {
		dir := filepath.Join(root, fmt.Sprintf("replica-%d", i))
		copyTree(t, seedDir, dir)
		if err := os.Remove(filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key")); err != nil {
			t.Fatalf("clear replica %d's copied key: %v", i, err)
		}
		app, err := local.Open(ctx, config(i, dir))
		if err != nil {
			t.Fatalf("open replica %d: %v", i, err)
		}
		t.Cleanup(func() { _ = app.Close(context.Background()) })
		w, ok := app.Active()
		if !ok || w.ID() != id {
			t.Fatalf("replica %d opened %v, want workspace %s", i, ok, id.Short())
		}
		// The copied database carries the seed's sequence counter, and the seed
		// authored operation 1 — its founding grant. Left alone, this replica's
		// first operation would be sequence 2 and its log would have a permanent
		// hole at 1, which is what anti-entropy re-requests forever
		// (local/emit.go, advanceHead).
		if err := w.Commit(ctx, func(tx *local.Tx) error {
			_, err := tx.Exec(`DELETE FROM replica_seq WHERE workspace_id = ?`, w.ID())
			return err
		}); err != nil {
			t.Fatalf("reset replica %d's copied sequence counter: %v", i, err)
		}
		out[i] = w
		keys[i] = filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key")
	}
	admitReplicas(t, id, seedKey, seedUserKey, out, keys)
	return out
}

// admitReplicas has the founding device grant every replica, and delivers each
// grant to all of them.
//
// Since v0.2.0 an operation from a key that holds no capability is stored
// unapplied rather than reduced (DESIGN.md §7.4 step 5, ROADMAP decision 1). The
// seed's founding grant names the seed's own key, which no replica here holds,
// so without this every replica would author into quarantine and the convergence
// assertions would compare empty databases.
//
// The envelopes are built and signed here because there is no public API for
// conferring a role yet: Tx.Emit refuses framework vocabulary by design, and the
// invitation flow of §9.5 — which this comment block has always said would
// replace the directory copy — is the rest of v0.2.0. Every replica applies
// every grant, so all of them share one membership history whatever order
// operations arrive in afterwards.
func admitReplicas(t testing.TB, id local.WorkspaceID, seedKey, seedUserKey ed25519.PrivateKey,
	ws []*local.Workspace, keys []string) {
	t.Helper()
	ctx := context.Background()

	var founder oplog.ReplicaID
	copy(founder[:], seedKey.Public().(ed25519.PublicKey))
	var user auth.UserID
	copy(user[:], seedUserKey.Public().(ed25519.PublicKey))

	cert := auth.Cert{
		Workspace:   oplog.WorkspaceID(id),
		Subject:     founder,
		SubjectUser: user,
		Role:        auth.RoleOwner,
	}
	// Signed by the user key rather than by the replica key: a self-signed
	// certificate is the root of a chain, and auth.Authorize reads one carried by
	// a grant that is not operation 1 as a second founding and forbids it.
	if err := cert.Sign(seedUserKey); err != nil {
		t.Fatalf("sign the founder's capability: %v", err)
	}

	// Above the founding grant's own reading, which is a wall-clock one.
	hlc := uint64(time.Now().UnixMilli()+1) << 16
	envs := make([]oplog.Envelope, 0, len(ws))
	for i := range ws {
		hlc++
		env := oplog.Envelope{
			WorkspaceID: oplog.WorkspaceID(id),
			ReplicaID:   founder,
			Seq:         uint64(i) + 2, // 1 is the founding grant
			HLC:         oplog.HLC(hlc),
			SchemaVer:   gen.Schema().AppSchemaVersion,
			Kind:        auth.KindGrant,
			Payload: auth.Grant{
				Subject:     replicaOf(t, keys[i]),
				SubjectUser: user,
				Role:        auth.RoleEditor,
				IssuerCert:  cert.Marshal(),
			}.Marshal(),
		}
		if err := env.Sign(seedKey); err != nil {
			t.Fatalf("sign the grant for replica %d: %v", i, err)
		}
		envs = append(envs, env)
	}

	for _, env := range envs {
		for _, w := range ws {
			got, err := w.Apply(ctx, env)
			if err != nil || (got != local.Applied && got != local.AlreadyApplied) {
				t.Fatalf("deliver a grant to %s = %v, %v; want it applied", w.ID().Short(), got, err)
			}
		}
	}
}

// replicaOf derives a replica's signing identity from the key the app minted for
// it, which is the subject of the grant that admits it.
//
// Read from the key file rather than from `local_identity`: that row is part of
// the copied database and still names the seed, which is exactly the sort of
// mistake this whole file exists to catch — granting the seed a second, lower
// role would demote the only device that can grant anything.
func replicaOf(t testing.TB, keyPath string) oplog.ReplicaID {
	t.Helper()
	var out oplog.ReplicaID
	copy(out[:], readKey(t, keyPath).Public().(ed25519.PublicKey))
	return out
}

func readKey(t testing.TB, path string) ed25519.PrivateKey {
	t.Helper()
	seed, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return ed25519.NewKeyFromSeed(seed)
}

func copyTree(t testing.TB, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, 0o600)
	})
	if err != nil {
		t.Fatalf("copy %s to %s: %v", src, dst, err)
	}
}

// operations reads back the envelopes a replica holds, exactly as they were
// signed. Re-deriving them from the log rather than capturing them at Emit is
// what makes the test exercise the log's round trip too: a column stored with
// the wrong width would produce a signature that no longer verifies, and every
// delivery below would fail.
// operations returns the application's operations in this log.
//
// The framework's own are excluded — the founding grant and the grants that
// admitted these replicas (see admitReplicas) — because every assertion built on
// this counts what the *model* authored. Delivering them again would be harmless
// and counting them is not: a threshold expressed as a fraction of the workload
// would quietly move with the number of devices.
func operations(t testing.TB, ws *local.Workspace) []oplog.Envelope {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(),
		`SELECT op_id, workspace_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops WHERE workspace_id = ? AND kind NOT LIKE 'auth.%' ORDER BY replica_id, seq`, ws.ID())
	if err != nil {
		t.Fatalf("read the operation log: %v", err)
	}
	defer rows.Close()

	var out []oplog.Envelope
	for rows.Next() {
		var (
			env                                  oplog.Envelope
			opID, wsID, rep, epoch, payload, sig []byte
			seq, hlc, schemaVer                  int64
			kind                                 string
		)
		if err := rows.Scan(&opID, &wsID, &rep, &seq, &hlc, &schemaVer, &epoch, &kind, &payload, &sig); err != nil {
			t.Fatalf("scan an operation: %v", err)
		}
		copy(env.OpID[:], opID)
		copy(env.WorkspaceID[:], wsID)
		copy(env.ReplicaID[:], rep)
		copy(env.EpochID[:], epoch)
		copy(env.Signature[:], sig)
		env.Seq, env.HLC, env.SchemaVer = uint64(seq), oplog.HLC(hlc), uint32(schemaVer)
		env.Kind, env.Payload = kind, payload
		out = append(out, env)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read the operation log: %v", err)
	}
	return out
}

// deliver hands one peer's operation to another replica, which is the entry
// point the sync engine will use.
func deliver(t testing.TB, ws *local.Workspace, env oplog.Envelope) {
	t.Helper()
	res, err := ws.Apply(context.Background(), env)
	if err != nil {
		t.Fatalf("apply %s (%s): %v", env.Kind, env.OpID.Short(), err)
	}
	if res == local.Rejected || res == local.Quarantined {
		t.Fatalf("apply %s (%s) came back %s — the reducer registry is not wired",
			env.Kind, env.OpID.Short(), res)
	}
}

func fingerprint(t testing.TB, ws *local.Workspace) [32]byte {
	t.Helper()
	f, err := ws.Fingerprint(context.Background(), gen.Schema().Fingerprint)
	if err != nil {
		t.Fatalf("fingerprint: %v", err)
	}
	return f
}

// ── the operation set ───────────────────────────────────────────────────────

// authorOperations builds a workload two replicas produce concurrently, and
// returns every envelope either of them signed.
//
// The shape matters more than the count. Both authors edit the *same* entities
// without having exchanged the intervening operations, so every replicated type
// gets a genuine conflict to resolve: two titles racing, a tag added on one
// device while removed on the other, a delete racing an edit, and counters
// accumulating from two replicas at once.
func authorOperations(t testing.TB, a, b *local.Workspace) []oplog.Envelope {
	t.Helper()
	ctx := context.Background()

	const entities = 8
	for i := 0; i < entities; i++ {
		if _, err := notes.Of(a).Create(ctx,
			notes.SetTitle(fmt.Sprintf("a-%d", i)),
			notes.AddTags("shared", fmt.Sprintf("only-a-%d", i)),
			notes.IncViews(int64(i)),
		); err != nil {
			t.Fatalf("author a create: %v", err)
		}
	}

	// B has to know the entities before it can edit them, so the creates — and
	// only the creates — are exchanged first. Everything after this point is
	// authored in ignorance of the other side, which is what makes it concurrent.
	for _, env := range operations(t, a) {
		deliver(t, b, env)
	}

	ids, err := notes.Of(b).Query().OrderBy(notes.CreatedAt.Asc()).All(ctx)
	if err != nil {
		t.Fatalf("read the delivered creates: %v", err)
	}
	if len(ids) != entities {
		t.Fatalf("replica b holds %d entities, want %d", len(ids), entities)
	}

	for i, n := range ids {
		id := n.ID()

		if _, err := notes.Of(a).Update(ctx, id,
			notes.SetTitle(fmt.Sprintf("a-edit-%d", i)),
			notes.SetBody("from a"),
			notes.SetRank(float64(i)/4),
			notes.SetCover(local.Blob{Hash: [32]byte{byte(i), 0xa1}}),
			notes.AddTags("from-a"),
			notes.IncViews(2),
		); err != nil {
			t.Fatalf("author a update: %v", err)
		}
		if _, err := notes.Of(b).Update(ctx, id,
			notes.SetTitle(fmt.Sprintf("b-edit-%d", i)),
			notes.SetCover(local.Blob{Hash: [32]byte{byte(i), 0xb2}}),
			notes.SetPinned(i%2 == 0),
			notes.RemoveTags("shared"),
			notes.AddTags("from-b"),
			notes.IncViews(-1),
		); err != nil {
			t.Fatalf("author b update: %v", err)
		}

		switch i % 3 {
		case 0:
			// A delete racing B's edit above: the tombstone must not clear what
			// B wrote (DESIGN.md §7.3).
			if _, err := notes.Of(a).Update(ctx, id, notes.Delete()); err != nil {
				t.Fatalf("author a delete: %v", err)
			}
		case 1:
			// Delete on one side, restore on the other, so the flag itself has
			// two writers to order.
			if _, err := notes.Of(b).Update(ctx, id, notes.Delete()); err != nil {
				t.Fatalf("author b delete: %v", err)
			}
			if _, err := notes.Of(a).Update(ctx, id, notes.Restore(), notes.SetBody("restored by a")); err != nil {
				t.Fatalf("author a restore: %v", err)
			}
		}
	}

	// One entity created on B, so that neither replica is the sole origin of
	// every identifier.
	if _, err := notes.Of(b).Create(ctx, notes.SetTitle("b-only"), notes.AddTags("b")); err != nil {
		t.Fatalf("author b create: %v", err)
	}

	union := append(operations(t, a), operations(t, b)...)
	return dedupe(union)
}

func dedupe(envs []oplog.Envelope) []oplog.Envelope {
	seen := make(map[oplog.OpID]bool, len(envs))
	out := make([]oplog.Envelope, 0, len(envs))
	for _, e := range envs {
		if seen[e.OpID] {
			continue
		}
		seen[e.OpID] = true
		out = append(out, e)
	}
	return out
}

// ── the property ────────────────────────────────────────────────────────────

// TestPermutationConvergence is DESIGN.md §13.3's first property test: N
// operations delivered to K replicas in K different random permutations, with
// duplicates, must leave every replica with the same write-model fingerprint.
//
// Duplicates are in the permutation rather than in a separate test because
// redelivery is the normal case in a gossiping mesh, not an edge case: any peer
// may relay any operation, so a replica sees the same op_id from several
// directions. DESIGN.md §7.1 calls that free, and this is what makes the claim
// mean something.
func TestPermutationConvergence(t *testing.T) {
	t.Parallel()

	const replicaCount = 5 // two authors plus three pure receivers
	ws := newReplicas(t, replicaCount)
	ops := authorOperations(t, ws[0], ws[1])

	if authors := distinctAuthors(ops); authors < 2 {
		t.Fatalf("the workload was signed by %d replica(s) — the remote path is not being exercised", authors)
	}
	t.Logf("%d operations from %d authors across %d replicas", len(ops), distinctAuthors(ops), replicaCount)

	seed := time.Now().UnixNano()
	defer func() {
		if t.Failed() {
			t.Logf("seed %d — rerun with it to reproduce this delivery order", seed)
		}
	}()

	for i, w := range ws {
		rng := rand.New(rand.NewSource(seed + int64(i)))
		for _, env := range permute(rng, ops) {
			deliver(t, w, env)
		}
	}

	want := fingerprint(t, ws[0])
	for i, w := range ws[1:] {
		if got := fingerprint(t, w); got != want {
			t.Errorf("replica %d diverged\n  replica 0: %s\n  replica %d: %s",
				i+1, local.FingerprintHex(want), i+1, local.FingerprintHex(got))
		}
	}

	// A fingerprint over nothing would compare equal too, so the assertion is
	// only worth as much as the state behind it.
	n, err := notes.Of(ws[0]).Query().Count(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(ops)) / 4; n < want {
		t.Errorf("converged on %d entities from %d operations — too few to be exercising anything", n, len(ops))
	}
}

// permute returns the operations in a random order with random duplicates
// interleaved, which is what a peer forwarding what it already holds produces.
func permute(rng *rand.Rand, ops []oplog.Envelope) []oplog.Envelope {
	out := append([]oplog.Envelope(nil), ops...)
	for i := 0; i < len(ops)/3; i++ {
		out = append(out, ops[rng.Intn(len(ops))])
	}
	rng.Shuffle(len(out), func(i, j int) { out[i], out[j] = out[j], out[i] })
	return out
}

func distinctAuthors(ops []oplog.Envelope) int {
	seen := map[oplog.ReplicaID]bool{}
	for _, e := range ops {
		seen[e.ReplicaID] = true
	}
	return len(seen)
}

// TestIdempotence is DESIGN.md §13.3's second property: applying every operation
// a second time changes nothing.
//
// It is separate from the permutation test because it isolates the claim. There,
// a duplicate that had an effect could in principle be cancelled out by another
// replica's duplicate having the same effect; here the same replica is compared
// against itself, so any statement that is not idempotent shows up immediately.
func TestIdempotence(t *testing.T) {
	t.Parallel()

	ws := newReplicas(t, 3)
	ops := authorOperations(t, ws[0], ws[1])

	target := ws[2]
	for _, env := range ops {
		deliver(t, target, env)
	}
	before := fingerprint(t, target)

	for _, env := range ops {
		res, err := target.Apply(context.Background(), env)
		if err != nil {
			t.Fatalf("redeliver %s: %v", env.Kind, err)
		}
		if res != local.AlreadyApplied {
			t.Errorf("redelivering %s came back %s, want already_applied — op_id is a content hash",
				env.Kind, res)
		}
	}
	if after := fingerprint(t, target); after != before {
		t.Errorf("a second pass changed the state\n  before: %s\n  after:  %s",
			local.FingerprintHex(before), local.FingerprintHex(after))
	}

	// And the authors, which applied their own operations at emit time, agree
	// with the replica that only ever received them.
	for i, w := range ws[:2] {
		for _, env := range ops {
			deliver(t, w, env)
		}
		if got := fingerprint(t, w); got != before {
			t.Errorf("author %d disagrees with a pure receiver\n  author:   %s\n  receiver: %s",
				i, local.FingerprintHex(got), local.FingerprintHex(before))
		}
	}
}

// ── the tombstone's exact promise ───────────────────────────────────────────

// A tombstone sets a flag. It does not clear the record, and an undelete
// carrying a later clock therefore restores a *merged* record rather than the
// one that existed when the delete was issued (DESIGN.md §7.3).
//
// This is the behaviour a user describes as "I deleted it, Bob edited the title,
// I restored it, and Bob's title is there". Getting it wrong is invisible until
// somebody restores something.
func TestATombstoneDoesNotClearTheRecord(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	ws := newReplicas(t, 2)
	a, b := ws[0], ws[1]

	created, err := notes.Of(a).Create(ctx, notes.SetTitle("original"), notes.SetBody("body"))
	if err != nil {
		t.Fatal(err)
	}
	id := created.ID()
	for _, env := range operations(t, a) {
		deliver(t, b, env)
	}

	// A deletes. B, which has not seen the delete, edits the title.
	if _, err := notes.Of(a).Update(ctx, id, notes.Delete()); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(b).Update(ctx, id, notes.SetTitle("bob's title")); err != nil {
		t.Fatal(err)
	}

	exchange(t, a, b)

	for name, w := range map[string]*local.Workspace{"a": a, "b": b} {
		n, err := notes.Of(w).Get(ctx, id)
		if err != nil {
			t.Fatalf("%s: a tombstoned entity must still be readable: %v", name, err)
		}
		if !n.Deleted() {
			t.Errorf("%s: Deleted() is false after a delete", name)
		}
		if n.Title() != "bob's title" {
			t.Errorf("%s: Title = %q — the tombstone cleared a column it must not touch", name, n.Title())
		}
		if n.Body() != "body" {
			t.Errorf("%s: Body = %q — the tombstone cleared a column it must not touch", name, n.Body())
		}
	}

	// The undelete carries a later clock, so it wins the flag — and what it
	// restores is the merged record, Bob's title included.
	if _, err := notes.Of(a).Update(ctx, id, notes.Restore()); err != nil {
		t.Fatal(err)
	}
	exchange(t, a, b)

	for name, w := range map[string]*local.Workspace{"a": a, "b": b} {
		n, err := notes.Of(w).Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if n.Deleted() {
			t.Errorf("%s: the restore did not win, though its clock is later", name)
		}
		if n.Title() != "bob's title" {
			t.Errorf("%s: Title = %q after the restore, want bob's title", name, n.Title())
		}
	}
	if fa, fb := fingerprint(t, a), fingerprint(t, b); fa != fb {
		t.Errorf("the two replicas diverged: %s vs %s",
			local.FingerprintHex(fa), local.FingerprintHex(fb))
	}
}

// exchange delivers everything each replica holds to the other, in both
// directions, until both hold the union.
func exchange(t testing.TB, a, b *local.Workspace) {
	t.Helper()
	fromA, fromB := operations(t, a), operations(t, b)
	for _, env := range fromA {
		deliver(t, b, env)
	}
	for _, env := range fromB {
		deliver(t, a, env)
	}
}

// The write path has exactly one writer. A repository that also wrote rows
// directly would leave the ops table describing something other than the state
// beside it, and nothing short of a fingerprint mismatch would notice
// (DESIGN.md rule 2, §7.4).
//
// Counting is the check that catches it: every mutation below is one operation,
// and a create that INSERTed and then emitted would still produce one row here
// while producing two writers.
func TestEveryMutationIsAnOperationAndNothingElseWrites(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	pair := newReplicas(t, 2)
	ws, fresh := pair[0], pair[1]

	cover := local.Blob{Hash: [32]byte{0x0f, 0xf0}}
	note, err := notes.Of(ws).Create(ctx,
		notes.SetTitle("one"), notes.AddTags("x"),
		notes.SetRank(1.25), notes.SetCover(cover), notes.IncViews(4))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Update(ctx, note.ID(), notes.SetTitle("two")); err != nil {
		t.Fatal(err)
	}
	if _, err := notes.Of(ws).Update(ctx, note.ID(), notes.Delete()); err != nil {
		t.Fatal(err)
	}
	// An update that changes nothing is not an operation.
	if _, err := notes.Of(ws).Update(ctx, note.ID()); err != nil {
		t.Fatal(err)
	}

	kinds := opKinds(t, ws)
	want := []string{notes.KindCreate, notes.KindUpdate, notes.KindDelete}
	if len(kinds) != len(want) {
		t.Fatalf("the log holds %v, want exactly %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Errorf("operation %d is %s, want %s", i, kinds[i], want[i])
		}
	}

	// Rebuilding the other replica from those three operations alone must
	// reproduce the state exactly. If anything had been written outside the
	// log, this is where it goes missing.
	for _, env := range operations(t, ws) {
		res, err := fresh.Apply(ctx, env)
		if err != nil || res != local.Applied {
			t.Fatalf("replay %s: %v (%s)", env.Kind, err, res)
		}
	}
	rebuilt, err := notes.Of(fresh).Get(ctx, note.ID())
	if err != nil {
		t.Fatalf("the replay produced no entity: %v", err)
	}
	if rebuilt.Title() != "two" || !rebuilt.Deleted() || len(rebuilt.Tags()) != 1 {
		t.Errorf("the log does not describe the state: %q deleted=%v tags=%v",
			rebuilt.Title(), rebuilt.Deleted(), rebuilt.Tags())
	}
	// The two kinds with no analogue in the example application: a REAL
	// register and an attachment reference, whose value column is named
	// differently from its metadata stem (DESIGN.md §6.2).
	if rebuilt.Rank() != 1.25 {
		t.Errorf("Rank = %v after the replay, want 1.25", rebuilt.Rank())
	}
	if rebuilt.Cover().Hash != cover.Hash {
		t.Errorf("Cover = %s after the replay, want %s", rebuilt.Cover(), cover)
	}
	if rebuilt.Views() != 4 {
		t.Errorf("Views = %d after the replay, want 4", rebuilt.Views())
	}
}

// opKinds is the kinds this workspace's log holds, framework vocabulary aside.
// See operations.
func opKinds(t testing.TB, ws *local.Workspace) []string {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(),
		`SELECT kind FROM ops WHERE workspace_id = ? AND kind NOT LIKE 'auth.%' ORDER BY seq`, ws.ID())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}
