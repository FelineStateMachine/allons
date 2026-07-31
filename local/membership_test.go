package local

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/store"
)

// The case that breaks in the field is the upgrade, not the fresh install.
//
// A v0.1.0 workspace has a `workspaces` row, a `local_identity`, an operation
// log with real work in it, and no membership at all — v0.1.0 wrote no
// membership row of any kind. If 0002 does not land on that database, or lands
// and leaves the local replica without a capability, then every operation the
// user authors afterwards is authored by a key with no role, and DESIGN.md
// §7.4's step 5 has nothing to admit it with.

// v010Database builds what a v0.1.0 replica leaves on disk: migration 0001
// applied and recorded, a workspace, a local identity, and operations.
//
// It applies 0001 by hand rather than through Migrate, because Migrate applies
// every framework migration it knows about and the whole point is to have a
// database that stopped at 1. The bookkeeping row is written with the real
// SHA-256 of the shipped file, so the checksum check in migrateAxis sees exactly
// what it would see on a real upgrade — a mismatch there refuses the whole run,
// which is a failure mode this test would otherwise not reach.
func v010Database(t *testing.T, ops int) (*store.DB, WorkspaceID, ReplicaID, UserID) {
	t.Helper()
	ctx := context.Background()

	sqlText, err := os.ReadFile(filepath.Join("store", "migrations", "0001_framework.sql"))
	if err != nil {
		t.Fatalf("read the shipped 0001: %v", err)
	}

	db, err := store.Open(ctx, store.Options{Path: filepath.Join(t.TempDir(), "app.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close(ctx) })

	var ws WorkspaceID
	var replica ReplicaID
	var user UserID
	rand.Read(ws[:])
	rand.Read(replica[:])
	rand.Read(user[:])

	sum := sha256.Sum256(sqlText)
	err = db.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, string(sqlText)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS _allons_migrations (
			  axis TEXT NOT NULL, number INTEGER NOT NULL, name TEXT NOT NULL,
			  sha256 TEXT NOT NULL, applied_at INTEGER NOT NULL,
			  PRIMARY KEY (axis, number)) STRICT`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO _allons_migrations (axis, number, name, sha256, applied_at)
			 VALUES ('framework', 1, 'framework', ?, ?)`,
			hex.EncodeToString(sum[:]), time.Now().UnixMilli()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_meta (key, value) VALUES (?, '1')`, store.FrameworkVersionKey); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO workspaces (workspace_id, name, genesis_op, created_hlc, epoch_id)
			 VALUES (?, 'Personal', x'', 1, ?)`, ws, make([]byte, 32)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO local_identity (rowid_guard, user_id, replica_id, endpoint_id, device_label, created_at)
			 VALUES (1, ?, ?, ?, 'laptop', 1)`, user, replica, make([]byte, 32)); err != nil {
			return err
		}
		for i := 1; i <= ops; i++ {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO ops (op_id, workspace_id, replica_id, seq, hlc, schema_ver, epoch_id,
				                  kind, payload, signature, received_at, applied)
				 VALUES (?, ?, ?, ?, ?, 1, ?, 'notes.update', x'00', x'00', 1, 1)`,
				bytesOf(byte(i)), ws, replica, i, 1000+i, make([]byte, 32)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("build the v0.1.0 database: %v", err)
	}
	return db, ws, replica, user
}

func bytesOf(b byte) []byte {
	out := make([]byte, 32)
	out[0] = b
	return out
}

func TestIdentityMigrationUpgradesAWorkspaceThatHasData(t *testing.T) {
	ctx := context.Background()
	db, ws, replica, user := v010Database(t, 5)

	applied, err := db.Migrate(ctx, nil)
	if err != nil {
		t.Fatalf("upgrade a v0.1.0 database: %v", err)
	}
	if len(applied) != 1 || applied[0] != 2 {
		t.Fatalf("Migrate applied %v, want only framework migration 2", applied)
	}
	if v, _, _ := db.Meta(ctx, store.FrameworkVersionKey); v != "2" {
		t.Errorf("%s = %q, want \"2\"", store.FrameworkVersionKey, v)
	}

	// The work that was already there is still there. A migration that dropped
	// or rewrote a row would be the one failure nobody would notice until the
	// user did.
	var n int
	if err := db.Read().QueryRowContext(ctx, `SELECT COUNT(*) FROM ops`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 5 {
		t.Errorf("ops holds %d rows after the upgrade, want 5", n)
	}

	t.Run("the local replica is the owner", func(t *testing.T) {
		var (
			kind                     string
			subject, actor, subjUser []byte
			role, hlc, authorSeq     int64
			notBefore                int64
			notAfter                 sql.NullInt64
			cert                     []byte
		)
		err := db.Read().QueryRowContext(ctx,
			`SELECT kind, subject, actor, subject_user, role, hlc, author_seq, not_before, not_after, cert
			   FROM membership_history WHERE workspace_id = ?`, ws).
			Scan(&kind, &subject, &actor, &subjUser, &role, &hlc, &authorSeq, &notBefore, &notAfter, &cert)
		if err != nil {
			t.Fatalf("the synthesized owner grant is missing: %v", err)
		}
		if kind != auth.KindGrant {
			t.Errorf("kind = %q, want %q", kind, auth.KindGrant)
		}
		if string(subject) != string(replica[:]) || string(actor) != string(replica[:]) {
			t.Error("the founding grant must name its own author as its subject")
		}
		if string(subjUser) != string(user[:]) {
			t.Error("the grant records the local user")
		}
		if auth.Role(role) != auth.RoleOwner {
			t.Errorf("role = %s, want owner", auth.Role(role))
		}
		if authorSeq != 1 {
			t.Errorf("author_seq = %d, want 1 — a self-signed grant founds a workspace only as operation 1", authorSeq)
		}
		if hlc != 0 {
			t.Errorf("hlc = %d, want 0 — a synthesized grant must lose to any real one under §9.3 rule 2", hlc)
		}
		if notBefore != 0 {
			t.Errorf("not_before = %d, want 0 — the capability has to cover the operations "+
				"authored before the upgrade, or the whole log becomes unauthorized", notBefore)
		}
		if notAfter.Valid {
			t.Errorf("not_after = %d, want NULL — nothing renews a capability, so an expiring "+
				"owner is a workspace that locks itself out", notAfter.Int64)
		}
		if len(cert) != 0 {
			t.Errorf("cert is %d bytes, want none — nobody signed this grant", len(cert))
		}
	})

	t.Run("no operation was invented for it", func(t *testing.T) {
		// The synthesized grant is a local materialization, not an operation: it
		// carries no signature, so an `ops` row for it would fail verification on
		// the first peer that received it.
		var n int
		if err := db.Read().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM ops WHERE kind LIKE 'auth.%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Errorf("the migration put %d auth operations in the log; it must put none", n)
		}
	})

	t.Run("the members list shows the owner", func(t *testing.T) {
		var role int64
		if err := db.Read().QueryRowContext(ctx,
			`SELECT role FROM members WHERE workspace_id = ? AND replica_id = ?`, ws, replica).
			Scan(&role); err != nil {
			t.Fatalf("members has no row for the local replica: %v", err)
		}
		if auth.Role(role) != auth.RoleOwner {
			t.Errorf("members role = %s, want owner", auth.Role(role))
		}
	})
}

// The point of the synthesized grant is not the row: it is that DESIGN.md §7.4
// step 5 admits this replica's next operation with no special case for "there
// are no members yet" (ROADMAP decision 3).
func TestUpgradedWorkspaceAuthorizesItsOwnReplica(t *testing.T) {
	ctx := context.Background()
	db, ws, replica, _ := v010Database(t, 3)
	if _, err := db.Migrate(ctx, nil); err != nil {
		t.Fatal(err)
	}

	view := newMembershipView(ctx, db.Read(), ws)
	op := oplog.Header{
		OpID:        oplog.OpID(bytesOf32(9)),
		WorkspaceID: oplog.WorkspaceID(ws),
		ReplicaID:   oplog.ReplicaID(replica),
		Seq:         6,
		HLC:         oplog.HLC(PackHLC(1_700_000_000_000, 0)),
		Kind:        "notes.update",
	}
	got := auth.Authorize(auth.DefaultPolicy{}, op, nil, view)
	if err := view.Err(); err != nil {
		t.Fatalf("the view failed to read: %v", err)
	}
	if got.Disposition != auth.Admit {
		t.Fatalf("Authorize = %v, want admit — an upgraded workspace must keep working", got)
	}
	if got.Actor.Role != auth.RoleOwner {
		t.Errorf("actor role = %s, want owner", got.Actor.Role)
	}

	t.Run("and admits the membership operations an editor could not author", func(t *testing.T) {
		// A revocation needs admin under §3.3's default policy, so this passes
		// only if the resolved role is genuinely owner rather than something the
		// default admits everywhere.
		op := op
		op.Kind = auth.KindRevoke
		var stranger ReplicaID
		rand.Read(stranger[:])
		rv := auth.Revoke{Subject: auth.SubjectKey(stranger), Effective: op.HLC, Reason: "test"}
		d := auth.Authorize(auth.DefaultPolicy{}, op, rv.Marshal(), view)
		if d.Disposition != auth.Admit {
			t.Errorf("Authorize(%s) = %v, want admit", op.Kind, d)
		}
	})

	t.Run("and does not admit a replica nobody granted anything", func(t *testing.T) {
		// The other half. Without this the test above passes for a view that
		// admits everything.
		var stranger ReplicaID
		rand.Read(stranger[:])
		op := op
		op.ReplicaID = oplog.ReplicaID(stranger)
		d := auth.Authorize(auth.DefaultPolicy{}, op, nil, view)
		if d.Disposition != auth.Quarantine {
			t.Errorf("Authorize for an ungranted replica = %v, want quarantine", d)
		}
	})
}

func bytesOf32(b byte) [32]byte {
	var out [32]byte
	out[0] = b
	return out
}

// Every operation applied asks this view for the author's role, so the statement
// behind it must seek rather than scan. docs/gate-a.md §7.4 is what happens when
// a per-operation cost is assumed instead of measured: the row counts were flat
// and the cost was quadratic, because counting rows returned cannot see rows
// examined.
//
// This asserts the plan rather than a timing, because a timing at test size
// would pass for a scan of a small table — which is exactly how the cost that
// grows gets shipped.
func TestMembershipLookupsSeekRatherThanScan(t *testing.T) {
	ctx := context.Background()
	db, ws, replica, _ := v010Database(t, 1)
	if _, err := db.Migrate(ctx, nil); err != nil {
		t.Fatal(err)
	}

	for _, q := range []struct {
		name  string
		sql   string
		args  []any
		index string
	}{
		{
			name:  "the records naming one subject",
			sql:   membershipRecordColumns + ` FROM membership_history WHERE workspace_id = ? AND subject = ? ORDER BY hlc`,
			args:  []any{ws, replica[:]},
			index: "membership_history_subject",
		},
		{
			name:  "the ownership chain",
			sql:   membershipRecordColumns + ` FROM membership_history WHERE workspace_id = ? AND (kind = 'auth.transfer_owner' OR author_seq = 1) ORDER BY hlc`,
			args:  []any{ws},
			index: "membership_history_governance",
		},
		{
			name: "the enrollments against one invitation",
			sql: `SELECT COUNT(*) FROM membership_history
			       WHERE workspace_id = ? AND invite_id = ? AND kind = ? AND hlc < ?`,
			args:  []any{ws, make([]byte, 16), auth.KindEnroll, int64(1)},
			index: "membership_history_invite",
		},
	} {
		t.Run(q.name, func(t *testing.T) {
			plan := queryPlan(t, db, q.sql, q.args...)
			if !strings.Contains(plan, q.index) {
				t.Errorf("plan does not use %s:\n%s", q.index, plan)
			}
			if strings.Contains(plan, "SCAN membership_history") {
				t.Errorf("plan scans the whole table:\n%s", plan)
			}
		})
	}
}

func queryPlan(t *testing.T, db *store.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Read().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()

	var b strings.Builder
	for rows.Next() {
		var id, parent, notUsed int64
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("explain: %v", err)
		}
		fmt.Fprintln(&b, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain: %v", err)
	}
	return b.String()
}

// ── the view over records a workspace actually accumulates ──────────────────

// authTestApp opens a workspace with no application reducers, so the registry it
// runs on is the framework's own.
func authTestApp(t *testing.T) (*App, *Workspace) {
	t.Helper()
	cfg := testConfig(t)
	cfg.Schema = Schema{AppSchemaVersion: 1, AppSchemaMinReadable: 1}
	app := openTestApp(t, cfg)
	ws, ok := app.Active()
	if !ok {
		t.Fatal("AutoWorkspace is the default bootstrap")
	}
	return app, ws
}

// found emits this workspace's self-signed founding grant as operation 1, which
// is what a v0.2.0 workspace does at creation (ROADMAP decision 3) and what the
// migration synthesizes for an upgraded one.
//
// It used to emit that grant. Creating a workspace now emits it —
// local/app_impl.go's foundWorkspace, which authorization made compulsory: a
// workspace whose creator holds no capability quarantines every operation its
// own owner writes. So this asserts rather than acts, and it is kept rather than
// deleted because every caller below depends on the workspace having an owner,
// and a helper saying so reads better than the dependency being invisible.
// Emitting a second self-signed grant is refused, correctly: a founding grant is
// operation 1 and there is only one of those.
func found(t *testing.T, ws *Workspace) {
	t.Helper()
	founder, ok := viewOf(t, ws).Genesis()
	if !ok {
		t.Fatal("the workspace has no founding grant — creating one emits it (foundWorkspace)")
	}
	if founder != auth.SubjectKey(ws.impl.replicaID) {
		t.Fatalf("the workspace was founded by %s, want the creating replica %s",
			founder.Short(), ws.impl.replicaID.Short())
	}
}

// grantPayload builds a grant issued by this workspace's own replica, carrying
// the certificate that says it held what it conferred.
//
// The certificate is signed by the *user* key, and that is a workaround rather
// than a preference. auth.authorizeGrant routes on whether the carried
// certificate is self-signed, and the owner of a workspace founded by a
// self-signed grant holds nothing else — so a grant it issues to a second device
// is routed into the genesis branch and forbidden for not being operation 1.
// Signing the certificate with the user key (DESIGN.md §9.1: "signs device
// records") makes it a link rather than a root, which is what the chain path
// expects. The narrower fix is one line in local/auth/policy.go — take the
// genesis branch only when the certificate is self-signed *and* the grant names
// its own author — and that file belongs to another unit; this is reported
// rather than edited.
func grantPayload(t testing.TB, ws *Workspace, subject auth.SubjectKey, user auth.UserID, role auth.Role, notAfter auth.HLC) []byte {
	t.Helper()
	cert := auth.Cert{
		Workspace:   oplog.WorkspaceID(ws.impl.id),
		Subject:     oplog.ReplicaID(ws.impl.replicaID),
		SubjectUser: auth.UserID(ws.impl.userID),
		Role:        auth.RoleOwner,
	}
	if err := cert.Sign(ws.impl.app.user.priv); err != nil {
		t.Fatal(err)
	}
	g := auth.Grant{
		Subject:     subject,
		SubjectUser: user,
		Role:        role,
		NotAfter:    notAfter,
		IssuerCert:  cert.Marshal(),
	}
	return g.Marshal()
}

func viewOf(t *testing.T, ws *Workspace) *membershipView {
	t.Helper()
	return newMembershipView(context.Background(), ws.Read(), ws.impl.id)
}

func TestMembersIsRecomputedFromTheRecords(t *testing.T) {
	ctx := context.Background()
	_, ws := authTestApp(t)
	found(t, ws)

	// A second device, granted editor by the owner.
	device, devicePriv := newKey(t)
	_ = devicePriv
	var user auth.UserID
	rand.Read(user[:])
	emitAuth(t, ws, auth.KindGrant, grantPayload(t, ws, device, user, auth.RoleEditor, 0))

	v := viewOf(t, ws)
	role, ok := v.RoleAt(device, auth.HLC(ws.impl.clock.Now()))
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	if !ok || role != auth.RoleEditor {
		t.Fatalf("RoleAt = (%s, %v), want editor", role, ok)
	}

	var got int64
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT role FROM members WHERE workspace_id = ? AND replica_id = ?`,
		ws.impl.id, device[:]).Scan(&got); err != nil {
		t.Fatalf("members has no row for the granted device: %v", err)
	}
	if auth.Role(got) != auth.RoleEditor {
		t.Errorf("members role = %s, want editor", auth.Role(got))
	}

	t.Run("a promotion moves it", func(t *testing.T) {
		// §9.3 rule 2 as ROADMAP decision 6 settles it: the later grant wins, so
		// join-then-promote works rather than freezing the device at the role it
		// arrived with.
		emitAuth(t, ws, auth.KindGrant, grantPayload(t, ws, device, user, auth.RoleAdmin, 0))
		v := viewOf(t, ws)
		role, ok := v.RoleAt(device, auth.HLC(ws.impl.clock.Now()))
		if !ok || role != auth.RoleAdmin {
			t.Fatalf("RoleAt after promotion = (%s, %v), want admin", role, ok)
		}
		var got int64
		if err := ws.Read().QueryRowContext(ctx,
			`SELECT role FROM members WHERE workspace_id = ? AND replica_id = ?`,
			ws.impl.id, device[:]).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if auth.Role(got) != auth.RoleAdmin {
			t.Errorf("members role = %s, want admin", auth.Role(got))
		}
	})

	t.Run("a revocation takes it away", func(t *testing.T) {
		rv := auth.Revoke{Subject: device, Effective: auth.HLC(ws.impl.clock.Now()), Reason: "laptop stolen at the airport"}
		emitAuth(t, ws, auth.KindRevoke, rv.Marshal())

		v := viewOf(t, ws)
		at := auth.HLC(ws.impl.clock.Now())
		if _, ok := v.RoleAt(device, at); ok {
			t.Error("RoleAt still resolves a role for a revoked device")
		}
		if !v.RevokedAt(device, at) {
			t.Error("RevokedAt does not see the revocation")
		}

		var n int
		if err := ws.Read().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM members WHERE workspace_id = ? AND replica_id = ?`,
			ws.impl.id, device[:]).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Error("members still lists a revoked device")
		}

		// And the revocation is where the sync layer and DESIGN.md §9.4 look for
		// it, with the reason an admin wrote for the audit record.
		var reason string
		if err := ws.Read().QueryRowContext(ctx,
			`SELECT reason FROM revocations WHERE workspace_id = ? AND replica_id = ?`,
			ws.impl.id, device[:]).Scan(&reason); err != nil {
			t.Fatalf("revocations has no row: %v", err)
		}
		if reason != "laptop stolen at the airport" {
			t.Errorf("reason = %q", reason)
		}

		// The history keeps everything, which is what makes a revocation
		// auditable and a mistaken one repairable.
		var records int
		if err := ws.Read().QueryRowContext(ctx,
			`SELECT COUNT(*) FROM membership_history WHERE workspace_id = ? AND subject = ?`,
			ws.impl.id, device[:]).Scan(&records); err != nil {
			t.Fatal(err)
		}
		if records != 3 {
			t.Errorf("membership_history holds %d records for the device, want 3", records)
		}
	})
}

// A record set assembled from two queries must not contain the same record
// twice, and the reason is not tidiness.
//
// auth.longestChain reads two transfers out of one owner as an ownership fork
// (DESIGN.md §9.6), and a fork freezes every `auth.*` operation across the mesh
// until a human acknowledges it. A transfer that appears once because it names
// the subject and again because it is a governance record would be exactly that
// — a fork invented by the shape of a SELECT.
func TestLoadingRecordsDoesNotInventAnOwnershipFork(t *testing.T) {
	ctx := context.Background()
	_, ws := authTestApp(t)
	found(t, ws)

	newOwner, _ := newKey(t)
	tr := auth.Transfer{NewOwner: newOwner}
	copy(tr.PrevOwnerSig[:], ed25519.Sign(ws.impl.signingKey,
		tr.SigningInput(oplog.WorkspaceID(ws.impl.id), auth.SubjectKey(ws.impl.replicaID))))
	transferID := emitAuth(t, ws, auth.KindTransferOwner, tr.Marshal())

	v := viewOf(t, ws)
	at := auth.HLC(ws.impl.clock.Now())
	o := auth.ResolveOwner(v.records(newOwner), at)
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	if !o.Found || o.Owner != newOwner {
		t.Fatalf("ResolveOwner = (%s, found %v), want the new owner", o.Owner.Short(), o.Found)
	}
	if o.Forked {
		t.Errorf("the ownership chain reports a fork with %d claimants and one transfer was made",
			len(o.Claimants))
	}

	// §9.6: a capability granted under a branch is recorded with that branch, so
	// that grandfathering has something to point at.
	device, _ := newKey(t)
	var user auth.UserID
	rand.Read(user[:])
	grantID := emitAuth(t, ws, auth.KindGrant, grantPayload(t, ws, device, user, auth.RoleEditor, 0))

	var branch []byte
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT branch FROM membership_history WHERE workspace_id = ? AND op_id = ?`,
		ws.impl.id, grantID).Scan(&branch); err != nil {
		t.Fatal(err)
	}
	if string(branch) != string(transferID[:]) {
		t.Errorf("the grant records branch %x, want the head of the chain in force (%s)",
			branch, transferID.Short())
	}
}

func newKey(t *testing.T) (auth.SubjectKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return auth.SubjectKey(pub), priv
}

// emitAuth authors a framework operation from this workspace, through the same
// signing and apply path an application operation takes.
func emitAuth(t testing.TB, ws *Workspace, kind string, payload []byte) OpID {
	t.Helper()
	var id OpID
	if err := ws.impl.commit(context.Background(), func(tx *Tx) error {
		var err error
		id, err = tx.emitAny(kind, payload)
		return err
	}); err != nil {
		t.Fatalf("emit %s: %v", kind, err)
	}
	return id
}
