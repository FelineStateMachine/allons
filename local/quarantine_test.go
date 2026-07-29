package local

import (
	"context"
	"testing"
)

// The bargain in DESIGN.md §10.2 has two halves, and the second is the one
// that is easy to ship without: an old build quarantines what it cannot
// interpret, and the *next* build has to go back for it. Without a drain,
// "retained for later" is indistinguishable from "silently discarded", and
// the difference only shows up as missing data weeks after an upgrade.

func TestDrainAppliesWhatTheUpgradeNowUnderstands(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)

	// The build before the upgrade knows nothing about test.inc, so every
	// operation of that kind is stored unapplied.
	cfg.Schema = Schema{AppSchemaVersion: 1, AppSchemaMinReadable: 1, Reducers: Reducers{}}
	old, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ws, _ := old.Active()
	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	author := newSyntheticReplica(t)
	for i := 1; i <= 3; i++ {
		env := author.sign(t, ws, uint64(i), int64(i))
		got, err := ws.Apply(ctx, env)
		if err != nil {
			t.Fatalf("apply: %v", err)
		}
		if got != Quarantined {
			t.Fatalf("apply = %v, want Quarantined on a build that does not know the kind", got)
		}
	}

	counts, err := ws.QuarantineCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n := counts[QuarantineKey{Kind: "test.inc", SchemaVersion: 1}]; n != 3 {
		t.Fatalf("quarantine count = %d, want 3", n)
	}
	if err := old.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// The upgrade: same data directory, a build that now has the reducer.
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(counterReducer{}),
		Fingerprint:          counterFingerprint,
	}
	upgraded, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close(ctx)

	ws2, ok := upgraded.Active()
	if !ok {
		t.Fatal("the workspace should still be active after the upgrade")
	}

	applied, err := ws2.DrainQuarantine(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if applied != 3 {
		t.Fatalf("drained %d operations, want 3", applied)
	}

	// 1+2+3: the work the old build retained is now in materialized state.
	var pos int64
	if err := ws2.Read().QueryRowContext(ctx, `SELECT pos FROM counters`).Scan(&pos); err != nil {
		t.Fatal(err)
	}
	if pos != 6 {
		t.Errorf("pos = %d, want 6 — the drain did not recover the quarantined work", pos)
	}

	// And nothing is left behind.
	counts, err = ws2.QuarantineCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(counts) != 0 {
		t.Errorf("quarantine still holds %v after a full drain", counts)
	}
}

// A drain must be idempotent. Running it twice must not apply anything twice,
// or an upgrade that retried would double every counter it recovered.
func TestDrainIsIdempotent(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	author := newSyntheticReplica(t)
	env := author.sign(t, ws, 1, 4)
	env.SchemaVer = 99 // beyond what our reducer declares readable
	if err := env.Sign(author.priv); err != nil {
		t.Fatal(err)
	}
	if got, _ := ws.Apply(ctx, env); got != Quarantined {
		t.Fatalf("apply = %v, want Quarantined", got)
	}

	// Still beyond us, so the drain leaves it alone rather than guessing.
	if n, err := ws.DrainQuarantine(ctx); err != nil || n != 0 {
		t.Fatalf("drain = %d, %v; a still-unreadable operation must stay quarantined", n, err)
	}
	counts, _ := ws.QuarantineCount(ctx)
	if len(counts) != 1 {
		t.Errorf("the operation should still be retained, got %v", counts)
	}

	// A readable one drains once and only once.
	ok := author.sign(t, ws, 2, 4)
	if got, _ := ws.Apply(ctx, ok); got != Applied {
		t.Fatal("a readable operation should apply immediately, not quarantine")
	}
	before, _ := ws.Fingerprint(ctx, counterFingerprint)
	for range 3 {
		if _, err := ws.DrainQuarantine(ctx); err != nil {
			t.Fatal(err)
		}
	}
	after, _ := ws.Fingerprint(ctx, counterFingerprint)
	if before != after {
		t.Error("repeated drains changed state")
	}
}
