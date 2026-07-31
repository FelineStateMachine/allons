package local

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// What is under test here is that batching changed the transaction boundary
// and nothing else. Every assertion below is a way of asking that same
// question: same state, same log, same quarantine, same rejections — one
// commit instead of N.
//
// The generated-model version of the equivalence property lives in
// bench_test.go, against the real notes reducer. This one uses the hand-written
// counter reducer from emit_test.go so that a failure points at the batch
// machinery rather than at a generator template.

// batchTestApp is emitTestApp plus a projection that records how often it was
// refreshed, which is the only way to observe from outside that the batch is
// one transaction rather than N.
func batchTestApp(t *testing.T) (*Workspace, *refreshCounter) {
	t.Helper()
	counter := &refreshCounter{}

	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(counterReducer{}),
		Fingerprint:          counterFingerprint,
		Projections:          MustProjections(counter),
	}
	app := openTestApp(t, cfg)
	ws, _ := app.Active()

	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	counter.refreshes = 0 // the open-time rebuild is not what the tests count
	return ws, counter
}

// refreshCounter is a StateProjection that maintains nothing. It exists to
// count Refresh calls: DESIGN.md §7.5 refreshes state projections once per
// transaction, so the count is a direct reading of how many transactions a
// batch used.
type refreshCounter struct{ refreshes int }

func (*refreshCounter) Name() string             { return "refresh_counter" }
func (*refreshCounter) Version() int             { return 1 }
func (*refreshCounter) Migrate(tx *sql.Tx) error { return nil }

func (c *refreshCounter) Refresh(tx *sql.Tx, _ []EntityRef) error {
	c.refreshes++
	return nil
}

// batchOps signs n operations from one synthetic peer, each incrementing by 1
// so the converged total is n and each carrying its own clock reading, the way
// a month of somebody else's edits would.
func batchOps(t *testing.T, ws *Workspace, author syntheticReplica, n int) []oplog.Envelope {
	t.Helper()
	// A peer's operations are authorized against the membership view now
	// (DESIGN.md §7.4 step 5), and these are a member's. See syntheticReplica.admit.
	author.admit(t, ws)
	out := make([]oplog.Envelope, n)
	for i := range out {
		env := oplog.Envelope{
			WorkspaceID: oplog.WorkspaceID(ws.ID()),
			ReplicaID:   author.pub,
			Seq:         uint64(i + 1),
			HLC:         oplog.HLC(PackHLC(1_700_000_000_000+uint64(i), 0)),
			SchemaVer:   1,
			Kind:        "test.inc",
			Payload:     encodeInc(1),
		}
		if err := env.Sign(author.priv); err != nil {
			t.Fatal(err)
		}
		out[i] = env
	}
	return out
}

// The property the whole file exists for: N operations applied one at a time
// and the same N applied in batches leave replicas that are byte-identical in
// the write model (DESIGN.md §13.3's fingerprint).
//
// The count is deliberately above Limits.MaxOpsPerBatch so the batched replica
// exercises the internal split as well as the batch.
func TestApplyBatchMatchesOneAtATime(t *testing.T) {
	ctx := context.Background()
	const ops = 300 // > MaxOpsPerBatch, so the split is exercised too

	author := newSyntheticReplica(t)

	single, _ := batchTestApp(t)
	singleOps := batchOps(t, single, author, ops)
	for _, env := range singleOps {
		if _, err := single.Apply(ctx, env); err != nil {
			t.Fatalf("single apply: %v", err)
		}
	}

	batched, _ := batchTestApp(t)
	// An envelope names the workspace it belongs to, so the operations have to
	// be re-signed against this replica's identifier. Everything else — the
	// author, the clock readings, the payloads — is held constant, which is
	// what makes the two states comparable at all.
	batchedOps := batchOps(t, batched, author, ops)
	res, err := batched.ApplyBatch(ctx, batchedOps)
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	if res.Applied != ops || res.Total() != ops {
		t.Fatalf("ApplyBatch = %+v, want %d applied", res, ops)
	}

	want, err := single.Fingerprint(ctx, counterFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	got, err := batched.Fingerprint(ctx, counterFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("batched state differs from one-at-a-time\n  single  %s\n  batched %s",
			FingerprintHex(want), FingerprintHex(got))
	}

	// A fingerprint over nothing compares equal too.
	var pos int64
	if err := batched.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != ops {
		t.Fatalf("pos = %d, want %d — the batch did not actually reduce", pos, ops)
	}

	// And the log holds the same operations, marked applied. Counted for the
	// authoring peer only: every workspace's log now also holds its own founding
	// grant and the grant that admitted this peer (DESIGN.md §9.3, ROADMAP
	// decision 3).
	for _, ws := range []*Workspace{single, batched} {
		var n int
		if err := ws.Read().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM ops WHERE applied = 1 AND replica_id = ?`,
			author.pub[:]).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != ops {
			t.Fatalf("log holds %d applied operations from the peer, want %d", n, ops)
		}
	}
}

// One transaction per batch is the entire point, so it is asserted directly:
// a state projection refreshes once per transaction (DESIGN.md §7.5), which
// makes the refresh count a reading of the transaction count.
func TestApplyBatchUsesOneTransactionPerBatch(t *testing.T) {
	ctx := context.Background()
	author := newSyntheticReplica(t)

	ws, counter := batchTestApp(t)
	envs := batchOps(t, ws, author, 300) // 256 + 44 across the default cap

	if _, err := ws.ApplyBatch(ctx, envs); err != nil {
		t.Fatal(err)
	}
	if counter.refreshes != 2 {
		t.Fatalf("the projection refreshed %d times for 300 operations, want 2 — "+
			"one per batch, not one per operation", counter.refreshes)
	}
}

// A batch over the cap is split rather than held in one transaction. The cap is
// not about memory: the writer connection is single (DESIGN.md §6), so a long
// transaction is a lock a local commit waits behind (DESIGN.md §19.1).
func TestApplyBatchSplitsAtTheConfiguredLimit(t *testing.T) {
	ctx := context.Background()
	author := newSyntheticReplica(t)

	cfg := testConfig(t)
	counter := &refreshCounter{}
	cfg.Limits = Limits{MaxOpsPerBatch: 4}
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(counterReducer{}),
		Fingerprint:          counterFingerprint,
		Projections:          MustProjections(counter),
	}
	app := openTestApp(t, cfg)
	ws, _ := app.Active()
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	counter.refreshes = 0

	res, err := ws.ApplyBatch(ctx, batchOps(t, ws, author, 10))
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != 10 {
		t.Fatalf("applied %d, want 10", res.Applied)
	}
	if counter.refreshes != 3 {
		t.Fatalf("%d transactions for 10 operations at a cap of 4, want 3",
			counter.refreshes)
	}
}

// One bad signature must cost one operation. This is the difference from
// Commit, where the author's own error aborts deliberately: there the error
// means "this command should not happen", here it means "one peer sent one bad
// envelope", and letting it discard the rest would be a free denial of service
// (DESIGN.md §8.4).
func TestApplyBatchRejectionDoesNotAbortTheBatch(t *testing.T) {
	ctx := context.Background()
	author := newSyntheticReplica(t)

	ws, _ := batchTestApp(t)
	envs := batchOps(t, ws, author, 10)

	// Tamper with the payload and keep the signature: the classic relay
	// attack, and the one DESIGN.md §7.4 step 3 exists to catch.
	envs[4].Payload = encodeInc(1_000_000)

	res, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatalf("ApplyBatch returned a fatal error for one bad operation: %v", err)
	}
	if res.Applied != 9 || res.Rejected != 1 {
		t.Fatalf("res = %+v, want 9 applied and 1 rejected", res)
	}
	if len(res.Errors) != res.Rejected {
		t.Fatalf("%d errors for %d rejections — the list must not be truncated",
			len(res.Errors), res.Rejected)
	}
	var re *RejectError
	if !errors.As(res.Errors[0], &re) || re.Reason != ReasonBadSignature {
		t.Fatalf("Errors[0] = %v, want a bad_signature rejection", res.Errors[0])
	}

	var pos int64
	if err := ws.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 9 {
		t.Fatalf("pos = %d, want 9 — the rejected operation's writes were not rolled back", pos)
	}

	var stored int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ops WHERE replica_id = ?`, author.pub[:]).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != 9 {
		t.Fatalf("the log holds %d of the peer's operations, want 9 — a rejected operation must not be stored", stored)
	}
}

// A reducer that fails after writing is the case the savepoint exists for.
// Statement-level rollback covers the failing statement; only the savepoint
// covers the half-written operation.
func TestApplyBatchRollsBackAPartialReducer(t *testing.T) {
	ctx := context.Background()

	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(halfWayReducer{}),
		Fingerprint:          counterFingerprint,
	}
	app := openTestApp(t, cfg)
	ws, _ := app.Active()
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	author := newSyntheticReplica(t).admit(t, ws)
	envs := make([]oplog.Envelope, 3)
	for i := range envs {
		env := oplog.Envelope{
			WorkspaceID: oplog.WorkspaceID(ws.ID()),
			ReplicaID:   author.pub,
			Seq:         uint64(i + 1),
			HLC:         oplog.HLC(PackHLC(1_700_000_000_000+uint64(i), 0)),
			SchemaVer:   1,
			Kind:        "test.half",
			// The middle operation writes its row and then refuses.
			Payload: []byte{byte(i)},
		}
		if err := env.Sign(author.priv); err != nil {
			t.Fatal(err)
		}
		envs[i] = env
	}

	res, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatalf("ApplyBatch: %v", err)
	}
	if res.Applied != 2 || res.Rejected != 1 {
		t.Fatalf("res = %+v, want 2 applied and 1 rejected", res)
	}

	var pos int64
	if err := ws.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 2 {
		t.Fatalf("pos = %d, want 2 — the failing operation's first statement survived the batch", pos)
	}
}

// halfWayReducer writes a row and then refuses, which is what a real reducer
// does when a payload turns out to be malformed only after the skeleton row
// has been materialized.
type halfWayReducer struct{}

func (halfWayReducer) Kind() string          { return "test.half" }
func (halfWayReducer) SchemaVersion() uint32 { return 1 }
func (halfWayReducer) MinReadable() uint32   { return 1 }

func (halfWayReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	if _, err := tx.Exec(
		`INSERT INTO counters (workspace_id, replica_id, pos) VALUES (?, ?, 1)
		 ON CONFLICT (workspace_id, replica_id) DO UPDATE SET pos = pos + 1`,
		tx.WorkspaceID(), h.ReplicaID); err != nil {
		return TouchedRows(), err
	}
	if len(payload) == 1 && payload[0] == 1 {
		// No rows: the savepoint takes the write above back, so after this
		// operation the transaction holds nothing it wrote. tx.apply drops a
		// failing reducer's report before recording it anyway, which is what makes
		// the two answers indistinguishable from outside — the one that is not is
		// a rejection *after* the reducer reported, and
		// TestARejectedOperationDoesNotLeakItsRows covers that.
		return TouchedRows(), Reject(ReasonMalformedPayload, "this one refuses after writing")
	}
	return TouchedRows(counterEntity(h.ReplicaID)), nil
}

// Redelivery is the normal case in a gossiping mesh, and op_id being a content
// hash is what makes it free (DESIGN.md §7.1). A batch that silently no-opped
// because every operation was already applied would look like a very fast
// batch, which is exactly the reading the counts exist to prevent.
func TestApplyBatchIsIdempotent(t *testing.T) {
	ctx := context.Background()
	author := newSyntheticReplica(t)

	ws, _ := batchTestApp(t)
	envs := batchOps(t, ws, author, 20)

	first, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatal(err)
	}
	if first.Applied != 20 {
		t.Fatalf("first = %+v, want 20 applied", first)
	}

	second, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatal(err)
	}
	if second.AlreadyApplied != 20 || second.Applied != 0 {
		t.Fatalf("second = %+v, want 20 already_applied", second)
	}

	var pos int64
	if err := ws.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 20 {
		t.Fatalf("pos = %d, want 20 — redelivery was applied twice", pos)
	}
}

// An operation this build cannot interpret is stored unapplied and counted
// separately, not rejected. Quarantine is what turns an out-of-date peer into
// a relay (DESIGN.md §10.2), and a batch has to preserve that.
func TestApplyBatchCountsQuarantineSeparately(t *testing.T) {
	ctx := context.Background()
	author := newSyntheticReplica(t)

	ws, _ := batchTestApp(t)
	envs := batchOps(t, ws, author, 5)
	envs[2].Kind = "future.thing"
	if err := envs[2].Sign(author.priv); err != nil {
		t.Fatal(err)
	}

	res, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != 4 || res.Quarantined != 1 || res.Rejected != 0 {
		t.Fatalf("res = %+v, want 4 applied and 1 quarantined", res)
	}

	var applied int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT applied FROM ops WHERE kind = 'future.thing'`).Scan(&applied); err != nil {
		t.Fatalf("a quarantined operation must still be stored and forwardable: %v", err)
	}
	if applied != 0 {
		t.Error("a quarantined operation must not be marked applied")
	}
}

// An envelope for another workspace is a rejection like any other, and must not
// take the batch down with it.
func TestApplyBatchRejectsForeignWorkspace(t *testing.T) {
	ctx := context.Background()
	author := newSyntheticReplica(t)

	ws, _ := batchTestApp(t)
	envs := batchOps(t, ws, author, 4)
	envs[1].WorkspaceID = oplog.WorkspaceID{0xff}
	if err := envs[1].Sign(author.priv); err != nil {
		t.Fatal(err)
	}

	res, err := ws.ApplyBatch(ctx, envs)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied != 3 || res.Rejected != 1 {
		t.Fatalf("res = %+v, want 3 applied and 1 rejected", res)
	}
	var re *RejectError
	if !errors.As(res.Errors[0], &re) || re.Reason != ReasonWorkspaceMismatch {
		t.Fatalf("Errors[0] = %v, want a workspace_mismatch rejection", res.Errors[0])
	}
}

func TestApplyBatchEmptyIsANoOp(t *testing.T) {
	ws, counter := batchTestApp(t)
	res, err := ws.ApplyBatch(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.Total() != 0 {
		t.Fatalf("res = %+v, want zero", res)
	}
	if counter.refreshes != 0 {
		t.Fatalf("an empty batch opened %d transactions, want 0", counter.refreshes)
	}
}

func TestApplyBatchOnAClosedWorkspace(t *testing.T) {
	ctx := context.Background()
	author := newSyntheticReplica(t)
	ws, _ := batchTestApp(t)
	envs := batchOps(t, ws, author, 2)

	if err := ws.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := ws.ApplyBatch(ctx, envs); !errors.Is(err, ErrClosed) {
		t.Fatalf("ApplyBatch on a closed workspace = %v, want ErrClosed", err)
	}
}

// isOperationFault is the line between "this peer sent one bad operation" and
// "the database is broken". Getting it wrong in the second direction turns a
// full disk into a report that everybody is sending garbage.
func TestIsOperationFault(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"reject", Reject(ReasonBadSignature, "x"), true},
		{"wrapped reject", errors.New("outer: " + Reject(ReasonBadSignature, "x").Error()), false},
		{"wrapped with %w", wrapErr(Reject(ReasonMalformedPayload, "x")), true},
		{"driver", errors.New("disk I/O error"), false},
		{"cancelled", context.Canceled, false},
		{"deadline", context.DeadlineExceeded, false},
		{"cancelled under a reject", wrapErr(context.Canceled), false},
	}
	for _, c := range cases {
		if got := isOperationFault(c.err); got != c.want {
			t.Errorf("%s: isOperationFault(%v) = %v, want %v", c.name, c.err, got, c.want)
		}
	}
}

func wrapErr(err error) error { return errors.Join(errors.New("context"), err) }

// Coalescing is what keeps a catch-up from repainting a fragment once per
// operation. The union of fields matters as much as the deduplication: a
// fragment that refreshes on one field must not be told the field is unchanged
// because a later operation named the same entity for a different one.
func TestCoalesceNotices(t *testing.T) {
	a := ID{1}
	b := ID{2}

	in := []notice{
		{topic: "t1", entities: []EntityRef{{Model: "Note", ID: a, Fields: []string{"title"}}}},
		{topic: "t1", entities: []EntityRef{{Model: "Note", ID: a, Fields: []string{"body"}}}},
		{topic: "t1", entities: []EntityRef{{Model: "Note", ID: b}}},
		{topic: "t2", entities: []EntityRef{{Model: "Tally", ID: a}}},
	}
	out := coalesceNotices(in)

	if len(out) != 2 {
		t.Fatalf("%d notices, want one per topic", len(out))
	}
	if out[0].topic != "t1" || len(out[0].entities) != 2 {
		t.Fatalf("t1 named %d entities, want 2", len(out[0].entities))
	}
	if got := out[0].entities[0].Fields; len(got) != 2 || got[0] != "title" || got[1] != "body" {
		t.Fatalf("fields = %v, want the union [title body]", got)
	}
	// A different topic naming the same identifier is a different event.
	if out[1].topic != "t2" || len(out[1].entities) != 1 {
		t.Fatalf("t2 = %+v, want one entity", out[1])
	}
}
