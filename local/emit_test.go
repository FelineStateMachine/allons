package local

import (
	"context"
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// These exercise the write path itself — sign, append, reduce — with a
// hand-written reducer standing in for a generated one. The generated
// reducers get their own convergence tests; what is proved here is that the
// pipeline around them is DESIGN.md §7.4 and not an approximation of it.

// counterReducer is the smallest thing that is genuinely a CRDT: per-replica
// accumulation, so applying operations in any order and any number of times
// lands on the same total.
type counterReducer struct{}

func (counterReducer) Kind() string          { return "test.inc" }
func (counterReducer) SchemaVersion() uint32 { return 1 }
func (counterReducer) MinReadable() uint32   { return 1 }

func (counterReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	if len(payload) != 8 {
		return TouchedRows(), Reject(ReasonMalformedPayload, "want 8 bytes")
	}
	var n int64
	for _, b := range payload {
		n = n<<8 | int64(b)
	}
	if _, err := tx.Exec(
		`INSERT INTO counters (workspace_id, replica_id, pos) VALUES (?, ?, ?)
		 ON CONFLICT (workspace_id, replica_id) DO UPDATE SET pos = pos + excluded.pos`,
		tx.WorkspaceID(), h.ReplicaID, n); err != nil {
		return TouchedRows(), err
	}
	// Exactly the one row written, named the way a generated reducer names one:
	// the table, the row's identity, and the columns that moved. A generated
	// reducer has an ID to hand; this table is keyed by replica instead, so
	// counterEntity narrows the replica identifier into one.
	return TouchedRows(counterEntity(h.ReplicaID)), nil
}

// counterEntity is the `counters` row a counter operation writes, as an
// EntityRef.
//
// The table's key is the 32-byte replica identifier and an EntityRef.ID is 16
// bytes, so the leading half stands in for it. That is lossless for the purpose
// — a projection uses the reference to find rows, and no two replicas in any
// test here share a prefix — and it keeps the report a statement about a
// specific row rather than about the table.
func counterEntity(rep ReplicaID) EntityRef {
	var id ID
	copy(id[:], rep[:])
	return EntityRef{Model: "counters", ID: id, Fields: []string{"pos"}}
}

func encodeInc(n int64) []byte {
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = byte(n)
		n >>= 8
	}
	return b
}

var counterFingerprint = []FingerprintTable{{
	Table:   "counters",
	Columns: []string{"replica_id", "pos"},
	Key:     []string{"replica_id"},
}}

func emitTestApp(t *testing.T) (*App, *Workspace) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(counterReducer{}),
		Fingerprint:          counterFingerprint,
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
	return app, ws
}

func TestEmitSignsAppendsAndReduces(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	var id OpID
	if err := ws.Commit(ctx, func(tx *Tx) error {
		var err error
		id, err = tx.Emit("test.inc", encodeInc(5))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if id.IsZero() {
		t.Fatal("Emit returned no operation id")
	}

	// The operation is in the log, applied, and signed by this replica.
	var kind string
	var applied int
	var sig []byte
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT kind, applied, signature FROM ops WHERE op_id = ?`, id).
		Scan(&kind, &applied, &sig); err != nil {
		t.Fatalf("operation not in the log: %v", err)
	}
	if kind != "test.inc" || applied != 1 {
		t.Errorf("kind=%q applied=%d, want test.inc/1", kind, applied)
	}
	if len(sig) != 64 {
		t.Errorf("signature is %d bytes, want 64", len(sig))
	}

	// And the reducer ran: the row exists because the reducer wrote it, not
	// because Emit did.
	var pos int64
	if err := ws.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 5 {
		t.Errorf("pos = %d, want 5", pos)
	}
}

// Sequences are gapless and monotonic per replica, which is what lets a peer
// ask for what it is missing as a contiguous range (DESIGN.md §8.3).
func TestSequencesAreGaplessAndDoNotBurnOnRollback(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	for range 3 {
		if err := ws.Commit(ctx, func(tx *Tx) error {
			_, err := tx.Emit("test.inc", encodeInc(1))
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}

	abort := errors.New("abort")
	err := ws.Commit(ctx, func(tx *Tx) error {
		if _, err := tx.Emit("test.inc", encodeInc(1)); err != nil {
			return err
		}
		return abort
	})
	if !errors.Is(err, abort) {
		t.Fatalf("Commit = %v, want the handler's error", err)
	}

	// A rolled-back commit must not burn a sequence number: the hole would be
	// permanent and every peer would wait forever for it to fill.
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("test.inc", encodeInc(1))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	rows, err := ws.Read().QueryContext(ctx, `SELECT seq FROM ops ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()

	var seqs []int64
	for rows.Next() {
		var s int64
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		seqs = append(seqs, s)
	}
	// Five, because operation 1 is the workspace's founding grant (ROADMAP
	// decision 3): the assertion is that the sequence is gapless and that the
	// rolled-back commit burned nothing, not that it starts at a particular
	// operation.
	want := []int64{1, 2, 3, 4, 5}
	if len(seqs) != len(want) {
		t.Fatalf("seqs = %v, want %v", seqs, want)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("seqs = %v, want %v — a rollback burned a sequence number", seqs, want)
		}
	}
}

// Duplicate delivery is free because op_id is a content hash: the second
// arrival costs one primary-key lookup and changes nothing.
func TestDuplicateDeliveryIsAlreadyApplied(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	env := authoredElsewhere(t, ws, 7)

	if got, err := ws.Apply(ctx, env); err != nil || got != Applied {
		t.Fatalf("first apply = %v, %v; want Applied", got, err)
	}
	if got, err := ws.Apply(ctx, env); err != nil || got != AlreadyApplied {
		t.Fatalf("second apply = %v, %v; want AlreadyApplied", got, err)
	}

	var pos int64
	if err := ws.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 7 {
		t.Errorf("pos = %d, want 7 — the duplicate was applied twice", pos)
	}
}

// An operation this build cannot interpret is stored unapplied and kept, not
// discarded. That is what turns an out-of-date peer into a relay rather than a
// dead end (DESIGN.md §10.2).
func TestUnknownKindIsQuarantinedNotRejected(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	env := authoredElsewhere(t, ws, 1)
	env.Kind = "future.thing"
	resign(t, ws, &env)

	got, err := ws.Apply(ctx, env)
	if err != nil {
		t.Fatalf("apply = %v; an unknown kind is not an error", err)
	}
	if got != Quarantined {
		t.Fatalf("apply = %v, want Quarantined", got)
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

// A schema version beyond what our reducer declares readable is quarantined
// for the same reason: guessing at a payload we do not understand is the one
// thing worse than not applying it.
func TestSchemaVersionAheadIsQuarantined(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	env := authoredElsewhere(t, ws, 1)
	env.SchemaVer = 99
	resign(t, ws, &env)

	if got, err := ws.Apply(ctx, env); err != nil || got != Quarantined {
		t.Fatalf("apply = %v, %v; want Quarantined", got, err)
	}
}

func TestTamperedOperationIsRejected(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	env := authoredElsewhere(t, ws, 3)
	env.Payload = encodeInc(3000) // keep the signature, change the effect

	got, err := ws.Apply(ctx, env)
	if got != Rejected {
		t.Fatalf("apply = %v, want Rejected", got)
	}
	var re *RejectError
	if !errors.As(err, &re) || re.Reason != ReasonBadSignature {
		t.Fatalf("err = %v, want a bad_signature rejection", err)
	}

	var n int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ops WHERE kind = 'test.inc'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("a rejected operation must not be stored")
	}
}

// The whole point of one reducer: operations applied in any order, with
// duplicates, land on the same state. This is the framework-level shape of
// DESIGN.md §13.3's permutation test; the generator emits a per-model version.
func TestApplyOrderDoesNotChangeState(t *testing.T) {
	ctx := context.Background()

	// Every replica is its own App with its own workspace, so the operations
	// have to be authored against each one — an envelope names the workspace
	// it belongs to and is correctly refused elsewhere. What is held constant
	// is the authoring identity and the clock readings, which is what makes
	// the resulting states comparable.
	const ops = 8
	author := newSyntheticReplica(t)

	build := func(t *testing.T, order []int) [32]byte {
		t.Helper()
		_, ws := emitTestApp(t)

		envs := make([]oplog.Envelope, ops)
		for i := range envs {
			envs[i] = author.sign(t, ws, uint64(i+1), int64(i+1))
		}
		for _, i := range order {
			if _, err := ws.Apply(ctx, envs[i]); err != nil {
				t.Fatalf("apply: %v", err)
			}
			// Deliver everything twice: a merge that is not idempotent fails
			// here rather than in a rare production race.
			if _, err := ws.Apply(ctx, envs[i]); err != nil {
				t.Fatalf("re-apply: %v", err)
			}
		}
		f, err := ws.Fingerprint(ctx, counterFingerprint)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	forward := make([]int, ops)
	reverse := make([]int, ops)
	for i := range forward {
		forward[i] = i
		reverse[i] = ops - 1 - i
	}
	shuffled := []int{5, 1, 7, 0, 3, 6, 2, 4}

	a := build(t, forward)
	b := build(t, reverse)
	c := build(t, shuffled)

	if a != b || a != c {
		t.Errorf("state depends on delivery order:\n forward  %s\n reverse  %s\n shuffled %s",
			FingerprintHex(a), FingerprintHex(b), FingerprintHex(c))
	}
	// A merge that dropped every write would converge perfectly on an empty
	// database, so agreement alone is not the assertion.
	if empty := build(t, nil); a == empty {
		t.Error("applying eight operations produced the same state as applying none")
	}
}

// syntheticReplica is a signing identity that is not any workspace's own, so
// operations it authors take the genuine inbound path — verification included
// — rather than a shortcut for locally authored work.
type syntheticReplica struct {
	priv ed25519.PrivateKey
	pub  oplog.ReplicaID
}

func newSyntheticReplica(t *testing.T) syntheticReplica {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var id oplog.ReplicaID
	copy(id[:], pub)
	return syntheticReplica{priv: priv, pub: id}
}

// admit grants this replica editor in ws and returns it, so a test reads
// `newSyntheticReplica(t).admit(t, ws)`.
//
// Every test that applies an operation from a synthetic peer predates
// DESIGN.md §7.4 step 5 being implemented, and every one of them means "an
// operation that arrived from a member of this workspace". Since v0.2.0 that has
// to be said rather than assumed: an operation from a replica holding no
// capability is stored unapplied and forwarded (ROADMAP decision 1), which is
// the right answer and not the one those tests are about.
//
// The grant is authored by the workspace's own replica, which the founding grant
// made owner (local/app_impl.go, foundWorkspace). It is idempotent, so the
// envelope builders can call it without counting how many envelopes they build:
// a second grant would be a second operation in a log some of these tests count.
func (r syntheticReplica) admit(t *testing.T, ws *Workspace) syntheticReplica {
	t.Helper()
	admitReplica(t, ws, ReplicaID(r.pub))
	return r
}

// admitReplica grants one key editor in ws, once, and delivers the grant by hand
// to any other replica that has to know about it. See syntheticReplica.admit.
//
// alsoOn is what replication would do and these harnesses have no engine for:
// a grant is an operation, and a peer that has not applied it does not hold the
// capability it confers (DESIGN.md §9.2).
func admitReplica(t testing.TB, ws *Workspace, replica ReplicaID, alsoOn ...*Workspace) {
	t.Helper()
	id, granted := grantNaming(t, ws, replica)
	if !granted {
		id = emitAuth(t, ws, auth.KindGrant,
			grantPayload(t, ws, auth.SubjectKey(replica), auth.UserID{}, auth.RoleEditor, 0))

		// Checked, because a grant emitted by a replica that holds no capability
		// of its own is quarantined rather than refused (ROADMAP decision 1) and
		// emitAuth would return without an error. A helper that let that pass
		// would make every test built on it assert against a workspace where
		// nothing had happened.
		var applied int
		if err := ws.Read().QueryRowContext(context.Background(),
			`SELECT applied FROM ops WHERE op_id = ?`, id).Scan(&applied); err != nil {
			t.Fatalf("the grant is not in the log: %v", err)
		}
		if applied != 1 {
			t.Fatalf("the grant admitting %s was quarantined: the workspace's own replica %s "+
				"holds no capability to confer one", replica.Short(), ws.impl.replicaID.Short())
		}
	}
	if len(alsoOn) == 0 {
		return
	}
	env := logEnvelope(t, ws, id)
	for _, other := range alsoOn {
		got, err := other.Apply(context.Background(), env)
		if err != nil || (got != Applied && got != AlreadyApplied) {
			t.Fatalf("deliver the grant to %s = %v, %v; want it applied",
				other.impl.replicaID.Short(), got, err)
		}
	}
}

// grantNaming returns the operation that granted this key a capability in ws, if
// one has been applied.
func grantNaming(t testing.TB, ws *Workspace, replica ReplicaID) (OpID, bool) {
	t.Helper()
	var id OpID
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT h.op_id FROM membership_history h
		   JOIN members m ON m.workspace_id = h.workspace_id AND m.replica_id = h.subject
		  WHERE h.workspace_id = ? AND h.subject = ? AND h.kind = ?
		  ORDER BY h.hlc DESC LIMIT 1`,
		ws.ID(), replica[:], auth.KindGrant).Scan(&id)
	if err != nil {
		return OpID{}, false
	}
	return id, true
}

// resetSequence clears a copied workspace's replica sequence counter.
//
// Two harnesses here give a second device a workspace by copying the first
// device's data directory and deleting the replica key, so the copy also
// inherits `replica_seq` — which is the *first* device's counter. That row used
// to say 1, because a fresh workspace had authored nothing, and the sharing did
// not show. A workspace's first operation is now its founding grant (ROADMAP
// decision 3), so it says 2, and the second device's first operation would be
// sequence 2 with a permanent hole at 1. A hole is exactly what anti-entropy
// re-requests forever (local/emit.go, advanceHead), so the second device's work
// would never reach the first.
func resetSequence(t testing.TB, ws *Workspace) {
	t.Helper()
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`DELETE FROM replica_seq WHERE workspace_id = ?`, ws.ID())
		return err
	}); err != nil {
		t.Fatalf("reset the copied sequence counter: %v", err)
	}
}

// AdmitForTest is admitReplica for the external test package, which cannot
// author framework vocabulary: Tx.Emit refuses a reserved kind by design
// (local/emit.go) and there is no public API for conferring a role yet — the
// membership commands are a later unit of v0.2.0. A benchmark whose peer holds
// no capability measures the quarantine path rather than the reducer, so the
// seam is here rather than in the benchmark.
func AdmitForTest(t testing.TB, ws *Workspace, replica ReplicaID, alsoOn ...*Workspace) {
	t.Helper()
	admitReplica(t, ws, replica, alsoOn...)
}

func (r syntheticReplica) sign(t *testing.T, ws *Workspace, seq uint64, n int64) oplog.Envelope {
	t.Helper()
	r.admit(t, ws)
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(ws.ID()),
		ReplicaID:   r.pub,
		Seq:         seq,
		HLC:         oplog.HLC(PackHLC(1_700_000_000_000+uint64(n), 0)),
		SchemaVer:   1,
		Kind:        "test.inc",
		Payload:     encodeInc(n),
	}
	if err := env.Sign(r.priv); err != nil {
		t.Fatal(err)
	}
	return env
}

// signKind is sign for a caller that cares which kind is on the envelope rather
// than which payload it carries.
func (r syntheticReplica) signKind(t *testing.T, ws *Workspace, seq uint64, kind string) oplog.Envelope {
	t.Helper()
	env := r.sign(t, ws, seq, int64(seq))
	env.Kind = kind
	if err := env.Sign(r.priv); err != nil { // re-sign: the kind is signed input
		t.Fatal(err)
	}
	return env
}

// ── helpers ─────────────────────────────────────────────────────────────────

// authoredElsewhere builds an envelope signed by a *different* replica, so
// applying it exercises the genuine inbound path rather than a shortcut. The
// signature is real; only the authorship is synthetic.
//
// The sequence number is offset past the founding grant, which is this replica's
// operation 1 in every workspace it creates (local/app_impl.go, foundWorkspace).
// Without the offset the envelope collides with it on the (workspace, replica,
// seq) uniqueness constraint and the insert is silently ignored — the operation
// would appear to apply and would not be in the log.
func authoredElsewhere(t *testing.T, ws *Workspace, n int64) oplog.Envelope {
	t.Helper()
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(ws.ID()),
		ReplicaID:   oplog.ReplicaID(ws.impl.replicaID),
		Seq:         uint64(n) + 1,
		HLC:         oplog.HLC(PackHLC(uint64(1_700_000_000_000+n), 0)),
		SchemaVer:   1,
		Kind:        "test.inc",
		Payload:     encodeInc(n),
	}
	if err := env.Sign(ws.impl.signingKey); err != nil {
		t.Fatal(err)
	}
	return env
}

func resign(t *testing.T, ws *Workspace, env *oplog.Envelope) {
	t.Helper()
	if err := env.Sign(ws.impl.signingKey); err != nil {
		t.Fatal(err)
	}
}

func TestEmitRejectsAMalformedKind(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("NotAKind", encodeInc(1))
		return err
	})
	if err == nil {
		t.Fatal("a malformed kind must be refused")
	}
	if !strings.Contains(err.Error(), "kind") {
		t.Errorf("error should name the problem, got: %v", err)
	}
}

// An application cannot author framework vocabulary.
//
// The failure this prevents is delayed rather than immediate, which is what
// makes it worth a test: `auth.grant` has no reducer today, so an emitted one
// would be *quarantined* — stored unapplied and forwarded to peers, signed by
// this replica. It does nothing until v0.2.0 ships a membership reducer, at
// which point every peer that receives it grants membership. So the refusal has
// to be at the authoring boundary, and it has to be checked, because nothing
// downstream of here can tell that operation from a real one.
func TestEmitRefusesFrameworkVocabulary(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	for _, kind := range FrameworkKinds {
		err := ws.Commit(ctx, func(tx *Tx) error {
			_, err := tx.Emit(kind, encodeInc(1))
			return err
		})
		if err == nil {
			t.Fatalf("Emit(%q) was accepted; an application must not author framework operations", kind)
		}
		var rej *RejectError
		if !errors.As(err, &rej) {
			t.Fatalf("Emit(%q) should be a rejection, got %T: %v", kind, err, err)
		}
		if rej.Reason != ReasonUnauthorized {
			t.Errorf("Emit(%q) reason = %q, want %q", kind, rej.Reason, ReasonUnauthorized)
		}
		if !strings.Contains(err.Error(), kind) {
			t.Errorf("error should name the kind, got: %v", err)
		}
	}

	// The refusal must not have cost the operation log anything: a refused emit
	// happens before the sequence number is claimed, so a subsequent legitimate
	// emit gets seq 1 and not seq 11.
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("counter.inc", encodeInc(1))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var seq int64
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT MIN(seq) FROM ops WHERE replica_id = ?`, ws.impl.replicaID).Scan(&seq); err != nil {
		t.Fatal(err)
	}
	if seq != 1 {
		t.Errorf("first surviving operation has seq %d, want 1 — a refused emit consumed "+
			"sequence numbers, which leaves permanent gaps a peer will wait on", seq)
	}
}

// FrameworkVocabulary's Implemented flag has to match what actually happens to
// an inbound operation of that kind.
//
// The flag is otherwise a hand-maintained boolean that starts out false for all
// ten kinds and stays false until somebody remembers to change it — and the
// person who forgets is the person implementing membership at v0.2.0, at which
// point `protocol-check` reports "quarantined until v0.2.0" for a kind that this
// build reduces. So the flag is checked against the behaviour: a kind marked
// unimplemented must quarantine, and one marked implemented must not.
//
// When this fails during a later milestone, the fix is to flip the flag, and the
// failure is the reminder.
func TestVocabularyStatusMatchesBehaviour(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	author := newSyntheticReplica(t)

	for i, status := range FrameworkVocabulary() {
		outcome, err := ws.Apply(ctx, author.signKind(t, ws, uint64(i+1), status.Kind))
		if err != nil {
			// The payload here is synthetic and decodes as nothing in
			// particular, so a real reducer refuses it. That refusal is itself
			// the evidence this test wants: an *unimplemented* kind never
			// reaches a decoder, it quarantines on the way in. So a decode
			// error proves the kind is implemented, and the only wrong outcome
			// is a kind marked unimplemented that got far enough to complain
			// about its bytes.
			if !status.Implemented {
				t.Errorf("%s is marked unimplemented but a reducer decoded its payload "+
					"and rejected it (%v) — an unimplemented kind quarantines without "+
					"ever looking at the bytes, so the flag is wrong", status.Kind, err)
			}
			continue
		}
		switch {
		case status.Implemented && outcome == Quarantined:
			t.Errorf("%s is marked implemented but quarantined — either the reducer is not "+
				"registered or the flag is wrong", status.Kind)
		case !status.Implemented && outcome != Quarantined:
			t.Errorf("%s is marked unimplemented but this build %v it. Set Implemented on "+
				"its KindStatus: protocol-check currently tells operators it is quarantined "+
				"until %s.", status.Kind, outcome, status.Milestone)
		}
	}
}

// Filling a gap releases everything already held above it.
//
// Applying 1, 2, 4, 3 must leave the contiguous head at 4, not 3. Advancing by
// one is not wrong for convergence — we would re-request an operation we
// already hold, and a duplicate costs one primary-key lookup — but it makes
// the "behind" count in DESIGN.md §8.3 and §14.1 permanently pessimistic, and
// a progress indicator that never reaches the end is worse than none.
func TestFillingAGapReleasesEverythingAboveIt(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	author := newSyntheticReplica(t)

	head := func() (contiguous, max int64) {
		t.Helper()
		if err := ws.Read().QueryRowContext(ctx,
			`SELECT contiguous_seq, max_seq FROM peer_heads WHERE replica_id = ?`,
			ReplicaID(author.pub)).Scan(&contiguous, &max); err != nil {
			t.Fatal(err)
		}
		return
	}

	deliver := func(seq uint64) {
		t.Helper()
		if _, err := ws.Apply(ctx, author.sign(t, ws, seq, int64(seq))); err != nil {
			t.Fatalf("apply seq %d: %v", seq, err)
		}
	}

	deliver(1)
	deliver(2)
	if c, m := head(); c != 2 || m != 2 {
		t.Fatalf("after 1,2: contiguous=%d max=%d, want 2/2", c, m)
	}

	// A gap: 4 arrives before 3. The frontier moves, the contiguous head
	// cannot.
	deliver(4)
	if c, m := head(); c != 2 || m != 4 {
		t.Fatalf("after 4: contiguous=%d max=%d, want 2/4 — max tracks the frontier", c, m)
	}

	// 3 fills the gap, and 4 was already in hand.
	deliver(3)
	if c, m := head(); c != 4 || m != 4 {
		t.Errorf("after 3: contiguous=%d max=%d, want 4/4 — filling the gap must release 4", c, m)
	}
}

// The same, for a run longer than one: 5,6,7 held behind a gap at 4.
func TestFillingAGapReleasesALongRun(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	author := newSyntheticReplica(t)

	for _, seq := range []uint64{1, 2, 3, 5, 6, 7} {
		if _, err := ws.Apply(ctx, author.sign(t, ws, seq, int64(seq))); err != nil {
			t.Fatal(err)
		}
	}
	var c, m int64
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT contiguous_seq, max_seq FROM peer_heads WHERE replica_id = ?`,
		ReplicaID(author.pub)).Scan(&c, &m); err != nil {
		t.Fatal(err)
	}
	if c != 3 || m != 7 {
		t.Fatalf("before the fill: contiguous=%d max=%d, want 3/7", c, m)
	}

	if _, err := ws.Apply(ctx, author.sign(t, ws, 4, 4)); err != nil {
		t.Fatal(err)
	}
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT contiguous_seq, max_seq FROM peer_heads WHERE replica_id = ?`,
		ReplicaID(author.pub)).Scan(&c, &m); err != nil {
		t.Fatal(err)
	}
	if c != 7 {
		t.Errorf("contiguous=%d, want 7 — one operation released a run of four", c)
	}
}
