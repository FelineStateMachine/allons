package sync

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"log/slog"
	stdsync "sync"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
)

// DESIGN.md §8.4's second limit: "10 strikes across sessions ⇒ persistent block
// requiring user action."
//
// It was not persistent. The ledger lived in this process, so quitting the
// application forgave every blocked peer — which made the second limit buy
// nothing at all, because a peer that wanted ten free strikes only had to
// outlast one launch. `peer_strikes` existed from 0002_identity.sql and nothing
// read or wrote it.
//
// "Simulated restart" below means what a restart actually is for this
// mechanism: the same store, a new ledger with no memory of anything.

// fakeStrikeStore stands in for the workspace's `peer_strikes` table. The real
// SQL is exercised separately, against a real database, in package local; what
// this isolates is the ledger's own behaviour across a restart, which is the
// part with the logic in it.
type fakeStrikeStore struct {
	mu   stdsync.Mutex
	rows map[transport.EndpointID]PeerStrike
	// loadErr makes the store unreadable, for the one case where refusing to
	// start is the correct behaviour.
	loadErr error
	// saves counts writes, so a test can tell "persisted" from "happened to
	// still be in memory".
	saves int
}

func newFakeStrikeStore() *fakeStrikeStore {
	return &fakeStrikeStore{rows: map[transport.EndpointID]PeerStrike{}}
}

func (s *fakeStrikeStore) LoadPeerStrikes(context.Context) ([]PeerStrike, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	out := make([]PeerStrike, 0, len(s.rows))
	for _, r := range s.rows {
		out = append(out, r)
	}
	return out, nil
}

func (s *fakeStrikeStore) SavePeerStrike(_ context.Context, rec PeerStrike) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saves++
	// The contract in Log: an empty record forgets the endpoint.
	if rec.Strikes == 0 && !rec.Blocked && rec.QuarantinedUntil.IsZero() {
		delete(s.rows, rec.Endpoint)
		return nil
	}
	s.rows[rec.Endpoint] = rec
	return nil
}

func (s *fakeStrikeStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rows)
}

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testLedger(store strikeStore, now func() time.Time) *strikeLedger {
	return newStrikeLedger(DefaultStrikeLimit, DefaultPersistentStrikeLimit,
		DefaultStrikeQuarantine, now, store, quietLogger())
}

// The whole point of the unit, stated as one test: ten strikes, a restart, and
// the peer is still blocked.
func TestAPersistentBlockSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	store := newFakeStrikeStore()
	clock := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	ep := transport.EndpointID{'h', 'o', 's', 't', 'i', 'l', 'e'}

	before := testLedger(store, now)
	if err := before.load(ctx); err != nil {
		t.Fatalf("load an empty ledger: %v", err)
	}
	for i := 0; i < DefaultPersistentStrikeLimit; i++ {
		v := before.record(ctx, ep, StrikeBadSignature)
		if i == DefaultPersistentStrikeLimit-1 && !v.Blocked {
			t.Fatalf("strike %d did not reach the persistent limit", i+1)
		}
	}
	if ok, _ := before.admit(ep); ok {
		t.Fatal("a blocked endpoint was admitted before the restart, so the test proves nothing")
	}
	if store.count() != 1 {
		t.Fatalf("the store holds %d records, want 1 — the block was never written down", store.count())
	}

	// The restart. A new ledger, no memory, the same store.
	after := testLedger(store, now)
	if err := after.load(ctx); err != nil {
		t.Fatalf("load the ledger after a restart: %v", err)
	}

	ok, why := after.admit(ep)
	if ok {
		t.Fatal("a restart forgave a blocked peer: the across-sessions limit of " +
			"DESIGN.md §8.4 buys nothing if quitting the application clears it")
	}
	if why == "" {
		t.Error("a refused endpoint must carry a reason a user can read (DESIGN.md §14.1)")
	}
	strikes, _, blocked := after.state(ep)
	if !blocked {
		t.Error("the block did not survive")
	}
	if strikes != DefaultPersistentStrikeLimit {
		t.Errorf("strikes after the restart = %d, want %d", strikes, DefaultPersistentStrikeLimit)
	}
}

// A quarantine is a wall-clock deadline, so it has to survive a restart too —
// otherwise the fifteen minutes of DESIGN.md §8.4 are fifteen minutes or until
// the peer's next dial makes us restart, whichever is shorter.
func TestARunningQuarantineSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	store := newFakeStrikeStore()
	clock := time.Date(2026, 7, 31, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { return clock }
	ep := transport.EndpointID{'n', 'o', 'i', 's', 'y'}

	before := testLedger(store, now)
	if err := before.load(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < DefaultStrikeLimit; i++ {
		before.record(ctx, ep, StrikeMalformedFrame)
	}

	after := testLedger(store, now)
	if err := after.load(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, why := after.admit(ep); ok {
		t.Fatal("a restart cut a quarantine short")
	} else if why == "" {
		t.Error("a quarantined endpoint must say for how long")
	}

	// And it ends on its own, which is the difference between a quarantine and a
	// block: only one of the two needs a user.
	clock = clock.Add(DefaultStrikeQuarantine + time.Second)
	if ok, why := after.admit(ep); !ok {
		t.Errorf("the quarantine outlived its deadline: %s", why)
	}
}

// Clearing is the user action §8.4 requires, and it has to reach the disk for
// the same reason the block does: a block a user cleared and a restart restored
// is worse than one that never cleared, because they have already been told it
// worked.
func TestClearingABlockSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	store := newFakeStrikeStore()
	now := time.Now
	ep := transport.EndpointID{'f', 'o', 'r', 'g', 'i', 'v', 'e', 'n'}

	before := testLedger(store, now)
	if err := before.load(ctx); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < DefaultPersistentStrikeLimit; i++ {
		before.record(ctx, ep, StrikeUnauthorizedOp)
	}
	before.clear(ctx, ep)
	if store.count() != 0 {
		t.Fatalf("the store still holds %d records after a clear", store.count())
	}

	after := testLedger(store, now)
	if err := after.load(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, why := after.admit(ep); !ok {
		t.Errorf("a cleared block came back after a restart: %s", why)
	}
}

// The per-session count is deliberately not persisted: it ends a conversation
// that has gone wrong, and a conversation does not survive a restart. Carrying
// it would let a truncated frame from last week eject a session this morning
// after two more.
func TestThePerSessionCountIsNotPersisted(t *testing.T) {
	ctx := context.Background()
	store := newFakeStrikeStore()
	now := time.Now
	ep := transport.EndpointID{'l', 'o', 's', 's', 'y'}

	before := testLedger(store, now)
	if err := before.load(ctx); err != nil {
		t.Fatal(err)
	}
	// Two strikes: below the session limit of three, so nothing is ejected.
	before.record(ctx, ep, StrikeMalformedFrame)
	before.record(ctx, ep, StrikeMalformedFrame)

	after := testLedger(store, now)
	if err := after.load(ctx); err != nil {
		t.Fatal(err)
	}
	if ok, _ := after.admit(ep); !ok {
		t.Fatal("two strikes are not an ejection, restart or no restart")
	}
	v := after.record(ctx, ep, StrikeMalformedFrame)
	if v.Total != 3 {
		t.Errorf("total after the restart = %d, want 3: the across-sessions count is what persists", v.Total)
	}
	if v.Eject {
		t.Error("the per-session count was restored from disk, so one more strike ended a " +
			"session that has seen exactly one")
	}
}

// ── the engine reads it before it can be reached ────────────────────────────

// startOnlyLog is a Log that answers what Start needs and nothing else. Every
// other method is unreachable in these tests, and says so rather than returning
// a plausible zero value.
type startOnlyLog struct{ store *fakeStrikeStore }

func (l startOnlyLog) Descriptor(context.Context) (Descriptor, error) {
	return Descriptor{}, errors.New("not used in this test")
}
func (l startOnlyLog) Heads(context.Context) ([]Head, error) { return nil, nil }
func (l startOnlyLog) Range(context.Context, oplog.ReplicaID, uint64, uint64, int) ([]oplog.Envelope, error) {
	return nil, nil
}
func (l startOnlyLog) Apply(context.Context, []oplog.Envelope) (ApplyReport, error) {
	return ApplyReport{}, nil
}
func (l startOnlyLog) RecordAck(context.Context, oplog.ReplicaID, []Head) error { return nil }
func (l startOnlyLog) AdmitPeer(context.Context, PeerIdentity) (Admission, error) {
	return Admission{Admitted: true}, nil
}
func (l startOnlyLog) LoadPeerStrikes(ctx context.Context) ([]PeerStrike, error) {
	return l.store.LoadPeerStrikes(ctx)
}
func (l startOnlyLog) SavePeerStrike(ctx context.Context, rec PeerStrike) error {
	return l.store.SavePeerStrike(ctx, rec)
}

func testEngine(t *testing.T, lg Log) *Engine {
	t.Helper()
	_, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	e, err := New(Options{
		Log:        lg,
		Transport:  idleTransport{closed: make(chan struct{})},
		SigningKey: key,
		Logger:     quietLogger(),
	})
	if err != nil {
		t.Fatalf("new engine: %v", err)
	}
	return e
}

// idleTransport accepts nothing and dials nothing: these tests are about what
// Start does before either could happen.
type idleTransport struct{ closed chan struct{} }

func (t idleTransport) EndpointID() transport.EndpointID { return transport.EndpointID{} }
func (t idleTransport) Dial(context.Context, transport.Addr) (transport.Conn, error) {
	return nil, errors.New("no dialing in this test")
}
func (t idleTransport) Accept(ctx context.Context) (transport.Conn, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.closed:
		return nil, transport.ErrClosed
	}
}
func (t idleTransport) Ticket(context.Context) (transport.Ticket, error) { return "", nil }
func (t idleTransport) Close(context.Context) error {
	close(t.closed)
	return nil
}

// Start reads the ledger before the accept loop exists. If it read it later, or
// lazily, there would be a window in which a blocked peer is admitted — and that
// window is exactly when a peer that has been dialing us for fifteen minutes
// arrives.
func TestStartLoadsTheDurableLedgerBeforeAcceptingAnything(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store := newFakeStrikeStore()
	ep := transport.EndpointID{'k', 'n', 'o', 'w', 'n'}
	store.rows[ep] = PeerStrike{Endpoint: ep, Strikes: 12, Blocked: true, LastReason: "bad_signature"}

	e := testEngine(t, startOnlyLog{store: store})
	if err := e.Start(ctx); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = e.Close(context.Background()) })

	if ok, why := e.strikes.admit(ep); ok {
		t.Fatal("the engine started without reading the durable strike ledger")
	} else if why == "" {
		t.Error("a blocked endpoint must carry a reason")
	}
}

// A ledger that cannot be read is a ledger whose blocks cannot be honoured.
// Starting anyway would silently forgive every blocked peer, which is the defect
// this table exists to fix, reintroduced by the error path.
func TestStartRefusesWhenTheLedgerCannotBeRead(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store := newFakeStrikeStore()
	store.loadErr = errors.New("disk is on fire")

	e := testEngine(t, startOnlyLog{store: store})
	err := e.Start(ctx)
	if err == nil {
		_ = e.Close(context.Background())
		t.Fatal("the engine started with an unreadable strike ledger")
	}
	if !errors.Is(err, store.loadErr) {
		t.Errorf("err = %v, want it to wrap the store's failure", err)
	}
}
