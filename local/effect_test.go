package local

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The outbox exists to close one window: the instant between "the operation is
// durable" and "the effect will fire" (DESIGN.md §7.6). Every test here is
// about that window or about what happens when something goes wrong inside it,
// and the one the milestone is judged on kills a real process inside it.

const countersDDL = `CREATE TABLE counters (
  workspace_id BLOB NOT NULL,
  replica_id   BLOB NOT NULL,
  pos          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, replica_id)
) STRICT`

// testEffect is an effect whose behaviour the test supplies. Everything the
// framework decides — scope, classification, retries — is data here, so a test
// reads as the property it is asserting.
type testEffect struct {
	name    string
	scope   EffectScope
	visible bool
	run     func(context.Context, EffectRecord) error
}

func (e *testEffect) Name() string       { return e.name }
func (e *testEffect) Scope() EffectScope { return e.scope }
func (e *testEffect) UserVisible() bool  { return e.visible }
func (e *testEffect) Run(ctx context.Context, rec EffectRecord) error {
	if e.run == nil {
		return nil
	}
	return e.run(ctx, rec)
}

func effectSchema() Schema {
	return Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(counterReducer{}),
		Migrations:           MigrationList{{Number: 1, Name: "counters", SQL: countersDDL}},
		Fingerprint:          counterFingerprint,
	}
}

func effectTestApp(t *testing.T, policy EffectPolicy, effects ...Effect) (*App, *Workspace) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Schema = effectSchema()
	app := openTestApp(t, cfg)
	if err := app.UseEffects(MustEffects(effects...), policy); err != nil {
		t.Fatalf("UseEffects: %v", err)
	}
	ws, ok := app.Active()
	if !ok {
		t.Fatal("no active workspace")
	}
	return app, ws
}

// commitInc emits one counter operation and returns its id.
func commitInc(t *testing.T, ws *Workspace, n int64) OpID {
	t.Helper()
	var id OpID
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		var err error
		id, err = tx.Emit("test.inc", encodeInc(n))
		return err
	}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	return id
}

type outboxRow struct {
	ID        int64
	Effect    string
	IdemKey   []byte
	Attempts  int
	State     EffectState
	LastError string
}

func outboxRows(t *testing.T, ws *Workspace) []outboxRow {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(),
		`SELECT id, effect, idem_key, attempts, state, COALESCE(last_error, '')
		   FROM effect_outbox ORDER BY id`)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	defer rows.Close()

	var out []outboxRow
	for rows.Next() {
		var r outboxRow
		var state int
		if err := rows.Scan(&r.ID, &r.Effect, &r.IdemKey, &r.Attempts, &state, &r.LastError); err != nil {
			t.Fatal(err)
		}
		r.State = EffectState(state)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// ── scope ───────────────────────────────────────────────────────────────────

// An operation applies on every replica, so an effect that reached the outside
// world would fire once per device. OnLocalCommit is the scope that stops it,
// and this is the assertion that it does (DESIGN.md §7.6).
//
// The two replicas are two workspaces, and the envelope is rebuilt rather than
// shared: an envelope names the workspace it belongs to and is correctly
// refused elsewhere. What is held constant is that one operation is authored
// here and the other arrives from somebody else, which is exactly what scope
// discriminates on.
func TestScopeDecidesWhichReplicaQueues(t *testing.T) {
	ctx := context.Background()
	app, authoring := effectTestApp(t, EffectPolicy{},
		&testEffect{name: "test.local", scope: OnLocalCommit},
		&testEffect{name: "test.any", scope: OnAnyApply},
	)

	receiving, err := app.CreateWorkspace(ctx, "Second")
	if err != nil {
		t.Fatal(err)
	}

	// The authoring replica: a local commit.
	mine := commitInc(t, authoring, 3)

	// The receiving replica: the same work, authored elsewhere.
	author := newSyntheticReplica(t)
	env := author.sign(t, receiving, 1, 3)
	if got, err := receiving.Apply(ctx, env); err != nil || got != Applied {
		t.Fatalf("apply = %v, %v; want Applied", got, err)
	}

	// Filtered to the one operation each side is about. Both workspaces also
	// hold membership operations — a founding grant, and the grant that admitted
	// the peer (DESIGN.md §9.3) — and those are local commits that queue effects
	// of their own, which says nothing about scope.
	local := queuedNames(forOp(outboxRows(t, authoring), mine))
	remote := queuedNames(forOp(outboxRows(t, receiving), OpID(env.OpID)))

	if len(local) != 2 || !local["test.local"] || !local["test.any"] {
		t.Errorf("authoring replica queued %v, want both effects", local)
	}
	if len(remote) != 1 || !remote["test.any"] {
		t.Errorf("receiving replica queued %v, want only the OnAnyApply effect — "+
			"an OnLocalCommit effect that fires on every replica sends the same email once per device", remote)
	}
}

// forOp keeps the outbox rows one operation queued. The default idem_key is
// op_id ‖ effect name, so the operation is its prefix.
func forOp(rows []outboxRow, id OpID) []outboxRow {
	var out []outboxRow
	for _, r := range rows {
		if len(r.IdemKey) >= len(id) && string(r.IdemKey[:len(id)]) == string(id[:]) {
			out = append(out, r)
		}
	}
	return out
}

func queuedNames(rows []outboxRow) map[string]bool {
	out := map[string]bool{}
	for _, r := range rows {
		out[r.Effect] = true
	}
	return out
}

// The default idem_key is op_id ‖ effect name, so duplicate delivery of one
// operation queues one row. The UNIQUE constraint is what enforces it, not a
// check anywhere in the dispatcher.
func TestDuplicateDeliveryQueuesTheEffectOnce(t *testing.T) {
	ctx := context.Background()
	_, ws := effectTestApp(t, EffectPolicy{}, &testEffect{name: "test.any", scope: OnAnyApply})

	author := newSyntheticReplica(t)
	env := author.sign(t, ws, 1, 5)

	if got, _ := ws.Apply(ctx, env); got != Applied {
		t.Fatalf("first apply = %v, want Applied", got)
	}
	if got, _ := ws.Apply(ctx, env); got != AlreadyApplied {
		t.Fatalf("second apply = %v, want AlreadyApplied", got)
	}

	rows := forOp(outboxRows(t, ws), OpID(env.OpID))
	if len(rows) != 1 {
		t.Fatalf("outbox holds %d rows for this operation, want 1 — "+
			"the same operation queued its effect twice", len(rows))
	}
	want := defaultIdemKey(OpID(env.OpID), "test.any")
	if string(rows[0].IdemKey) != string(want) {
		t.Errorf("idem_key = %x, want op_id‖name %x", rows[0].IdemKey, want)
	}
}

// Queueing the same key twice by hand collapses the same way, which is what
// makes a re-run of a command that queues an effect safe.
func TestQueueIsIdempotentOnItsKey(t *testing.T) {
	ctx := context.Background()
	_, ws := effectTestApp(t, EffectPolicy{}, &testEffect{name: "test.any", scope: OnAnyApply})

	for range 2 {
		if err := ws.Commit(ctx, func(tx *Tx) error {
			return tx.Queue("test.any", []byte("invite:alice"), []byte("payload"))
		}); err != nil {
			t.Fatal(err)
		}
	}
	if rows := outboxRows(t, ws); len(rows) != 1 {
		t.Fatalf("outbox holds %d rows, want 1", len(rows))
	}
}

func TestQueueRefusesAnUnregisteredEffect(t *testing.T) {
	_, ws := effectTestApp(t, EffectPolicy{}, &testEffect{name: "test.any", scope: OnAnyApply})

	err := ws.Commit(context.Background(), func(tx *Tx) error {
		return tx.Queue("test.nobody", []byte("k"), nil)
	})
	if err == nil || !strings.Contains(err.Error(), "test.nobody") {
		t.Fatalf("err = %v, want a refusal naming the unregistered effect", err)
	}
}

// ── dispatch ────────────────────────────────────────────────────────────────

// The effect runs, it sees the record it was queued with, and the row ends up
// done.
func TestDispatcherRunsAQueuedEffect(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var seen []EffectRecord
	app, ws := effectTestApp(t, EffectPolicy{}, &testEffect{
		name:  "test.local",
		scope: OnLocalCommit,
		run: func(_ context.Context, rec EffectRecord) error {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, rec)
			return nil
		},
	})
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}

	opID := commitInc(t, ws, 7)

	waitFor(t, "the effect to run", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) == 1
	})

	mu.Lock()
	rec := seen[0]
	mu.Unlock()

	if rec.Effect != "test.local" {
		t.Errorf("Effect = %q", rec.Effect)
	}
	if rec.Attempts != 0 {
		t.Errorf("Attempts = %d on the first try, want 0", rec.Attempts)
	}
	if rec.Op.OpID != opID {
		t.Errorf("Op.OpID = %s, want %s", rec.Op.OpID.Short(), opID.Short())
	}
	if rec.Op.Kind != "test.inc" {
		t.Errorf("Op.Kind = %q, want test.inc", rec.Op.Kind)
	}

	waitFor(t, "the row to be marked done", func() bool {
		st, err := ws.EffectStatus(ctx)
		return err == nil && st.Done == 1 && st.Pending == 0 && st.Running == 0
	})
}

// A failing effect is retried with a growing attempt count and dead-letters at
// MaxAttempts with its last error recorded. Nothing is silently discarded.
func TestRetryClimbsAndDeadLetters(t *testing.T) {
	ctx := context.Background()

	var attempts atomic.Int64
	var mu sync.Mutex
	var observed []int

	policy := EffectPolicy{
		MaxAttempts: 3,
		BaseDelay:   2 * time.Millisecond,
		MaxDelay:    20 * time.Millisecond,
		Timeout:     time.Second,
		RetainDone:  time.Hour,
	}
	app, ws := effectTestApp(t, policy, &testEffect{
		name:    "test.flaky",
		scope:   OnAnyApply,
		visible: true,
		run: func(_ context.Context, rec EffectRecord) error {
			mu.Lock()
			observed = append(observed, rec.Attempts)
			mu.Unlock()
			attempts.Add(1)
			return errors.New("the webhook is down")
		},
	})
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}

	commitInc(t, ws, 1)

	waitFor(t, "the effect to dead-letter", func() bool {
		st, err := ws.EffectStatus(ctx)
		return err == nil && st.Dead == 1
	})

	if got := attempts.Load(); got != 3 {
		t.Errorf("effect ran %d times, want MaxAttempts=3", got)
	}
	mu.Lock()
	seen := append([]int(nil), observed...)
	mu.Unlock()
	for i, a := range seen {
		if a != i {
			t.Errorf("attempt %d saw Attempts = %d, want %d — the count is not climbing", i, a, i)
		}
	}

	rows := outboxRows(t, ws)
	if len(rows) != 1 {
		t.Fatalf("outbox holds %d rows, want 1", len(rows))
	}
	if rows[0].State != EffectDead {
		t.Errorf("state = %s, want dead", rows[0].State)
	}
	if rows[0].Attempts != 3 {
		t.Errorf("attempts = %d, want 3", rows[0].Attempts)
	}
	if !strings.Contains(rows[0].LastError, "webhook is down") {
		t.Errorf("last_error = %q, want the effect's own error", rows[0].LastError)
	}
}

// The backoff schedule itself: the first retry waits BaseDelay, each doubles,
// and MaxDelay caps it.
func TestBackoffDoublesAndCaps(t *testing.T) {
	p := EffectPolicy{BaseDelay: time.Second, MaxDelay: 4 * time.Second}.withDefaults()
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 4 * time.Second}
	for i, w := range want {
		if got := p.backoff(i); got != w {
			t.Errorf("backoff(%d) = %s, want %s", i, got, w)
		}
	}
}

// A row left in `running` by a crash mid-effect must come back. Effects are
// documented idempotent precisely so that re-running one is safe, which is the
// only reason recovery is allowed to be this blunt (DESIGN.md §7.6).
func TestInterruptedRunningRowIsRecoveredOnStart(t *testing.T) {
	ctx := context.Background()

	var ran atomic.Int64
	app, ws := effectTestApp(t, EffectPolicy{}, &testEffect{
		name:  "test.any",
		scope: OnAnyApply,
		run: func(context.Context, EffectRecord) error {
			ran.Add(1)
			return nil
		},
	})

	// Written directly, in the state a SIGKILL between claim and completion
	// leaves behind.
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(
			`INSERT INTO effect_outbox (effect, idem_key, payload, attempts, next_attempt, state)
			 VALUES (?, ?, ?, 0, ?, ?)`,
			"test.any", []byte("stranded"), []byte{}, time.Now().UnixMilli(), int(EffectRunning))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the stranded effect to run", func() bool { return ran.Load() == 1 })
	waitFor(t, "the stranded row to be done", func() bool {
		st, err := ws.EffectStatus(ctx)
		return err == nil && st.Done == 1 && st.Running == 0
	})
}

// The one that catches holding the write connection. An effect doing network
// I/O for a second must not stall the next keystroke: the dispatcher claims in
// one transaction, runs outside any transaction, and records in another.
func TestSlowEffectDoesNotBlockCommit(t *testing.T) {
	ctx := context.Background()

	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var once sync.Once

	app, ws := effectTestApp(t, EffectPolicy{Timeout: 30 * time.Second}, &testEffect{
		name:  "test.slow",
		scope: OnAnyApply,
		run: func(runCtx context.Context, _ EffectRecord) error {
			once.Do(func() { started <- struct{}{} })
			select {
			case <-release:
			case <-runCtx.Done():
			}
			return nil
		},
	})
	defer close(release)

	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	commitInc(t, ws, 1)

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the effect never started")
	}

	// The effect is inside Run right now. A commit must not wait for it.
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		err := ws.Commit(ctx, func(tx *Tx) error {
			_, err := tx.Emit("test.inc", encodeInc(2))
			return err
		})
		if err != nil {
			done <- -1
			return
		}
		done <- time.Since(start)
	}()

	select {
	case took := <-done:
		if took < 0 {
			t.Fatal("the concurrent commit failed")
		}
		if took > 2*time.Second {
			t.Errorf("commit took %s while an effect was running — "+
				"the dispatcher is holding the write connection across Run", took)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a commit blocked behind a running effect — " +
			"the dispatcher is holding the write connection across Run")
	}
}

// Shutdown is bounded (DESIGN.md §16.4). An effect that will not finish gets a
// grace period, then a cancellation, and quit never waits on it beyond that.
func TestCloseWithAnEffectInFlightReturnsPromptly(t *testing.T) {
	ctx := context.Background()

	started := make(chan struct{}, 1)
	var cancelled atomic.Bool
	var once sync.Once

	// A Timeout well past the shutdown budget, so what bounds Close is the
	// grace period and the cancellation rather than the effect's own deadline.
	app, ws := effectTestApp(t, EffectPolicy{Timeout: 30 * time.Second}, &testEffect{
		name:  "test.stuck",
		scope: OnAnyApply,
		run: func(runCtx context.Context, _ EffectRecord) error {
			once.Do(func() { started <- struct{}{} })
			<-runCtx.Done()
			cancelled.Store(true)
			return runCtx.Err()
		},
	})
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	commitInc(t, ws, 1)

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the effect never started")
	}

	start := time.Now()
	if err := app.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	took := time.Since(start)

	if took > DefaultLimits().ShutdownTimeout {
		t.Errorf("Close took %s, past the %s shutdown deadline",
			took, DefaultLimits().ShutdownTimeout)
	}
	if !cancelled.Load() {
		t.Error("the in-flight effect was never cancelled")
	}
}

// UserVisible splits the dead-letter policy, and the split has to land
// somewhere a caller can act on (DESIGN.md §7.6, §14.5).
func TestDeadLettersAreClassified(t *testing.T) {
	ctx := context.Background()

	fail := func(context.Context, EffectRecord) error { return errors.New("nope") }
	policy := EffectPolicy{
		MaxAttempts: 1,
		BaseDelay:   time.Millisecond,
		MaxDelay:    time.Millisecond,
		Timeout:     time.Second,
		RetainDone:  time.Hour,
	}
	app, ws := effectTestApp(t, policy,
		&testEffect{name: "test.invite", scope: OnAnyApply, visible: true, run: fail},
		&testEffect{name: "test.reindex", scope: OnAnyApply, visible: false, run: fail},
	)
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	commitInc(t, ws, 1)

	var st EffectStatus
	waitFor(t, "both effects to dead-letter", func() bool {
		var err error
		st, err = ws.EffectStatus(ctx)
		return err == nil && st.Dead == 2
	})

	if len(st.UserVisible) != 1 || st.UserVisible[0].Effect != "test.invite" {
		t.Errorf("UserVisible = %+v, want only test.invite — a consequential effect "+
			"that never ran must not be filed as diagnostics", st.UserVisible)
	}
	if len(st.Silent) != 1 || st.Silent[0].Effect != "test.reindex" {
		t.Errorf("Silent = %+v, want only test.reindex", st.Silent)
	}
	if st.UserVisible[0].LastError == "" || st.UserVisible[0].Attempts != 1 {
		t.Errorf("dead letter lost its detail: %+v", st.UserVisible[0])
	}
}

// The effect is downstream of the operation, never a veto over it. A failing
// effect leaves the state change exactly as durable as it was.
func TestFailingEffectDoesNotRollBackItsOperation(t *testing.T) {
	ctx := context.Background()

	policy := EffectPolicy{
		MaxAttempts: 1,
		BaseDelay:   time.Millisecond,
		MaxDelay:    time.Millisecond,
		Timeout:     time.Second,
		RetainDone:  time.Hour,
	}
	app, ws := effectTestApp(t, policy, &testEffect{
		name:  "test.doomed",
		scope: OnLocalCommit,
		run: func(context.Context, EffectRecord) error {
			return errors.New("this never works")
		},
	})
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}

	opID := commitInc(t, ws, 9)

	waitFor(t, "the effect to dead-letter", func() bool {
		st, err := ws.EffectStatus(ctx)
		return err == nil && st.Dead == 1
	})

	var applied int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT applied FROM ops WHERE op_id = ?`, opID).Scan(&applied); err != nil {
		t.Fatalf("the operation is gone: %v", err)
	}
	if applied != 1 {
		t.Error("the operation is no longer applied")
	}
	var pos int64
	if err := ws.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 9 {
		t.Errorf("pos = %d, want 9 — a failed effect rolled back the state change that queued it", pos)
	}
}

func TestUseEffectsRefusesAfterStart(t *testing.T) {
	ctx := context.Background()
	app, _ := effectTestApp(t, EffectPolicy{}, &testEffect{name: "test.any", scope: OnAnyApply})
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := app.UseEffects(MustEffects(), EffectPolicy{}); err == nil {
		t.Fatal("UseEffects after Start must be refused — the dispatchers are already running")
	}
}

// ── the exit criterion ──────────────────────────────────────────────────────

const (
	effectKillDirEnv    = "ALLONS_EFFECT_KILL_DIR"
	effectKillMarkerEnv = "ALLONS_EFFECT_KILL_MARKER"
)

// markerEffect records that it ran, on disk, so the evidence survives the
// process that produced it. It appends rather than truncates: "ran once" and
// "ran twice" have to be distinguishable, or the at-most-once claim is
// untestable.
type markerEffect struct{ path string }

func (markerEffect) Name() string       { return "test.mark" }
func (markerEffect) Scope() EffectScope { return OnLocalCommit }
func (markerEffect) UserVisible() bool  { return true }

func (e markerEffect) Run(_ context.Context, rec EffectRecord) error {
	f, err := os.OpenFile(e.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s %x\n", rec.Effect, rec.IdemKey)
	return err
}

// openKillApp opens the application the parent and the child both use. It
// takes no *testing.T because the child runs it on its way to being killed.
func openKillApp(ctx context.Context, dir, marker string) (*App, *Workspace, error) {
	app, err := Open(ctx, Config{
		AppID:   "dev.example.kill",
		DataDir: dir,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schema:  effectSchema(),
	})
	if err != nil {
		return nil, nil, err
	}
	if err := app.UseEffects(MustEffects(markerEffect{path: marker}), DefaultEffectPolicy()); err != nil {
		return nil, nil, err
	}
	ws, ok := app.Active()
	if !ok {
		return nil, nil, errors.New("no active workspace")
	}
	return app, ws, nil
}

// TestEffectKillHelperProcess is the child. It is a test only so that the
// parent can re-exec the test binary; the env guard keeps it inert in a normal
// run.
//
// It never calls Start, so no dispatcher exists and the effect cannot have run
// before the kill. Then it kills itself with SIGKILL — uncatchable, no
// deferred Close, no WAL checkpoint, no flush of anything. Whatever the parent
// finds afterwards is what the same transaction as the state change actually
// bought.
func TestEffectKillHelperProcess(t *testing.T) {
	dir := os.Getenv(effectKillDirEnv)
	if dir == "" {
		t.Skip("helper process for TestOnLocalCommitEffectSurvivesKillNine")
	}
	ctx := context.Background()

	_, ws, err := openKillApp(ctx, dir, os.Getenv(effectKillMarkerEnv))
	if err != nil {
		t.Fatalf("child: open: %v", err)
	}
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Emit("test.inc", encodeInc(42))
		return err
	}); err != nil {
		t.Fatalf("child: commit: %v", err)
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
		t.Fatalf("child: kill: %v", err)
	}
	// Unreachable: SIGKILL cannot be caught, blocked, or deferred past.
	select {}
}

// ROADMAP 0.0.3's exit criterion, literally: an OnLocalCommit effect survives
// kill -9 between commit and dispatch.
//
// A real child process commits an operation that queues an effect and is then
// killed with SIGKILL before any dispatcher exists. The parent reopens the
// same data directory three times: once to see the work still queued, once to
// let it run, and once to prove it did not run again.
func TestOnLocalCommitEffectSurvivesKillNine(t *testing.T) {
	if testing.Short() {
		t.Skip("re-execs the test binary")
	}
	ctx := context.Background()

	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "effect.log")

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("locate the test binary: %v", err)
	}
	child := exec.Command(exe, "-test.run=^TestEffectKillHelperProcess$", "-test.v")
	child.Env = append(os.Environ(),
		effectKillDirEnv+"="+dir,
		effectKillMarkerEnv+"="+marker)
	out, err := child.CombinedOutput()

	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("the child exited normally (%v); it was supposed to be killed\n%s", err, out)
	}
	status, ok := exit.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("child exited %v, want death by SIGKILL\n%s", exit, out)
	}

	// The kill landed between commit and dispatch, so nothing ran.
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the effect ran before the kill; this test proves nothing")
	}

	// First reopen, without Start: the work is queued and durable. The commit
	// that queued it was never checkpointed and the process never got to run a
	// deferred anything — the row is here because it was written in the same
	// transaction as the operation.
	app, ws, err := openKillApp(ctx, dir, marker)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	rows := outboxRows(t, ws)
	if len(rows) != 1 || rows[0].Effect != "test.mark" || rows[0].State != EffectPending {
		t.Fatalf("outbox after the kill = %+v, want one pending test.mark row", rows)
	}
	var applied int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ops WHERE applied = 1 AND kind = 'test.inc'`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 1 {
		t.Fatalf("the operation did not survive the kill (%d applied)", applied)
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Second reopen, started: the dispatcher drains what the crash left.
	app, ws, err = openKillApp(ctx, dir, marker)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the recovered effect to run", func() bool { return markerLines(t, marker) == 1 })
	waitFor(t, "the row to be marked done", func() bool {
		st, err := ws.EffectStatus(ctx)
		return err == nil && st.Done == 1 && st.Pending == 0
	})
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// Third reopen: once, not at-least-once. A done row is not reclaimed, and
	// the operation is already in the log so nothing re-queues it.
	app, _, err = openKillApp(ctx, dir, marker)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond)
	if n := markerLines(t, marker); n != 1 {
		t.Fatalf("the effect ran %d times across three starts, want exactly 1", n)
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}
}

func markerLines(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Split(strings.TrimRight(string(b), "\n"), "\n"))
}

// A guard on the helper: the envelope the child commits is authored by its own
// replica, which is what makes the effect OnLocalCommit-eligible at all.
func TestKillHelperCommitsLocallyAuthoredWork(t *testing.T) {
	_, ws := effectTestApp(t, EffectPolicy{}, markerEffect{path: filepath.Join(t.TempDir(), "x")})
	id := commitInc(t, ws, 42)

	rows := outboxRows(t, ws)
	if len(rows) != 1 {
		t.Fatalf("outbox holds %d rows, want 1", len(rows))
	}
	op, ok := opFromIdemKey(rows[0].IdemKey, "test.mark")
	if !ok || op != id {
		t.Errorf("idem_key does not carry the operation id: %x", rows[0].IdemKey)
	}
}
