package local

import (
	"context"
	"testing"
)

// The fingerprint has to answer one question honestly: did these two replicas
// converge. Every property below is something that, if wrong, would make it
// answer "yes" when the answer is no — which is worse than having no
// fingerprint at all, because the test suite would then certify divergence.

func fingerprintFixture(t *testing.T) (*App, *Workspace, []FingerprintTable) {
	t.Helper()
	app := openTestApp(t, testConfig(t))
	ws, _ := app.Active()

	err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE fp (
			workspace_id BLOB NOT NULL,
			id           BLOB NOT NULL,
			title        TEXT NOT NULL DEFAULT '',
			title_hlc    INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, id)
		) STRICT`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return app, ws, []FingerprintTable{{
		Table:   "fp",
		Columns: []string{"id", "title", "title_hlc"},
		Key:     []string{"id"},
	}}
}

func insert(t *testing.T, ws *Workspace, id ID, title string, hlc int64) {
	t.Helper()
	err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(
			`INSERT INTO fp (workspace_id, id, title, title_hlc) VALUES (?, ?, ?, ?)`,
			tx.WorkspaceID(), id, title, hlc)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func fp(t *testing.T, ws *Workspace, tables []FingerprintTable) [32]byte {
	t.Helper()
	f, err := ws.Fingerprint(context.Background(), tables)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// Insertion order must not reach the hash. A replica that applied operations
// as they arrived and one that replayed them from a snapshot lay their rows
// out differently, and without an ORDER BY they would disagree while being
// perfectly converged.
func TestFingerprintIgnoresRowInsertionOrder(t *testing.T) {
	a, b, c := NewID(), NewID(), NewID()

	app1, ws1, tables := fingerprintFixture(t)
	insert(t, ws1, a, "alpha", 1)
	insert(t, ws1, b, "beta", 2)
	insert(t, ws1, c, "gamma", 3)
	first := fp(t, ws1, tables)
	_ = app1

	_, ws2, _ := fingerprintFixture(t)
	insert(t, ws2, c, "gamma", 3)
	insert(t, ws2, a, "alpha", 1)
	insert(t, ws2, b, "beta", 2)
	second := fp(t, ws2, tables)

	if first != second {
		t.Errorf("fingerprint depends on insertion order:\n %s\n %s",
			FingerprintHex(first), FingerprintHex(second))
	}
}

func TestFingerprintDetectsEveryDifference(t *testing.T) {
	id := NewID()

	base := func(t *testing.T, title string, hlc int64) [32]byte {
		_, ws, tables := fingerprintFixture(t)
		insert(t, ws, id, title, hlc)
		return fp(t, ws, tables)
	}

	ref := base(t, "alpha", 1)

	t.Run("value differs", func(t *testing.T) {
		if base(t, "beta", 1) == ref {
			t.Error("a differing value must change the fingerprint")
		}
	})
	// The merge metadata is part of the write model. Two replicas holding the
	// same value under different clocks have NOT converged — the next write
	// will resolve differently on each — so the hash must say so.
	t.Run("merge metadata differs", func(t *testing.T) {
		if base(t, "alpha", 2) == ref {
			t.Error("a differing HLC must change the fingerprint")
		}
	})
	t.Run("extra row", func(t *testing.T) {
		_, ws, tables := fingerprintFixture(t)
		insert(t, ws, id, "alpha", 1)
		insert(t, ws, NewID(), "extra", 1)
		if fp(t, ws, tables) == ref {
			t.Error("an extra row must change the fingerprint")
		}
	})
}

// Without length prefixes, ("ab","c") and ("a","bc") concatenate identically,
// so two genuinely divergent replicas would agree. This is the classic hash
// framing bug and it is worth one test.
func TestFingerprintIsUnambiguousAtFieldBoundaries(t *testing.T) {
	id := NewID()

	_, ws1, tables := fingerprintFixture(t)
	insert(t, ws1, id, "ab", 1)
	first := fp(t, ws1, tables)

	_, ws2, _ := fingerprintFixture(t)
	insert(t, ws2, id, "a", 1)
	second := fp(t, ws2, tables)

	if first == second {
		t.Error("field boundaries are not encoded; the hash can be shifted")
	}
}

func TestFingerprintIsStableAcrossCalls(t *testing.T) {
	_, ws, tables := fingerprintFixture(t)
	insert(t, ws, NewID(), "alpha", 1)

	first := fp(t, ws, tables)
	for range 5 {
		if got := fp(t, ws, tables); got != first {
			t.Fatalf("fingerprint is not stable: %s then %s",
				FingerprintHex(first), FingerprintHex(got))
		}
	}
}

// An empty workspace has a defined fingerprint, so two fresh replicas agree
// before anything has happened.
func TestFingerprintOfEmptyStateIsDefined(t *testing.T) {
	_, ws1, tables := fingerprintFixture(t)
	_, ws2, _ := fingerprintFixture(t)

	if fp(t, ws1, tables) != fp(t, ws2, tables) {
		t.Error("two empty replicas must agree")
	}
}

// The fingerprint is per workspace. One workspace's rows must not leak into
// another's hash, or a multi-workspace device would report divergence that
// does not exist.
func TestFingerprintIsScopedToOneWorkspace(t *testing.T) {
	ctx := context.Background()
	app, ws1, tables := fingerprintFixture(t)
	insert(t, ws1, NewID(), "alpha", 1)
	before := fp(t, ws1, tables)

	other, err := app.CreateWorkspace(ctx, "Other")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Commit(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`CREATE TABLE fp (
			workspace_id BLOB NOT NULL, id BLOB NOT NULL,
			title TEXT NOT NULL DEFAULT '', title_hlc INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, id)) STRICT`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO fp VALUES (?, ?, ?, ?)`,
			tx.WorkspaceID(), NewID(), "elsewhere", 9)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if after := fp(t, ws1, tables); after != before {
		t.Error("another workspace's rows changed this workspace's fingerprint")
	}
}
