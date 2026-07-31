package sync_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	stdsync "sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
	sync "github.com/FelineStateMachine/allons/local/sync"
)

// A replica for these tests is a real *local.App with a real SQLite workspace,
// because the assertions are about convergence and convergence is a claim about
// materialized state. Workspace.Fingerprint is what checks it: comparing rows by
// hand would prove that two databases agree about the rows the test remembered
// to look at (DESIGN.md §13.3).

// ── the smallest genuine CRDT ───────────────────────────────────────────────

// counterReducer accumulates per replica, so applying operations in any order,
// any number of times, lands on the same total. A merge rule that needed
// ordering would make every one of these tests pass or fail for the wrong
// reason.
type counterReducer struct{}

func (counterReducer) Kind() string          { return "test.inc" }
func (counterReducer) SchemaVersion() uint32 { return 1 }
func (counterReducer) MinReadable() uint32   { return 1 }

func (counterReducer) Apply(tx *local.Tx, h local.OpHeader, payload []byte) (local.Touched, error) {
	if len(payload) != 8 {
		return local.TouchedRows(), local.Reject("malformed_payload", "want 8 bytes")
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
	// Exactly the row written. Sync is the path the report exists for: there is no
	// repository call behind a peer's operation, so a reducer that did not report
	// would leave every state projection on this replica recomputing from scratch
	// once per batch (DESIGN.md §7.5).
	var id local.ID
	copy(id[:], h.ReplicaID[:])
	return local.TouchedRows(local.EntityRef{
		Model: "counters", ID: id, Fields: []string{"pos"},
	}), nil
}

func encodeInc(n int64) []byte {
	b := make([]byte, 8)
	for i := 7; i >= 0; i-- {
		b[i] = byte(n)
		n >>= 8
	}
	return b
}

var counterFingerprint = []local.FingerprintTable{{
	Table:   "counters",
	Columns: []string{"replica_id", "pos"},
	Key:     []string{"replica_id"},
}}

// schemaHash pins the generated build. Both replicas run the same one, which is
// what makes them eligible to sync at all (DESIGN.md §10.2).
var schemaHash = [32]byte{0x5c, 0x4e, 0x11, 0xa}

func testSchema() local.Schema {
	return local.Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Hash:                 schemaHash,
		Reducers:             local.MustReducers(counterReducer{}),
		Fingerprint:          counterFingerprint,
	}
}

// ── a replica ───────────────────────────────────────────────────────────────

type replica struct {
	t   *testing.T
	app *local.App
	ws  *local.Workspace
	log *wsLog

	key ed25519.PrivateKey
	id  oplog.ReplicaID

	// founder is the device that admitted this replica, kept so that a test
	// needing one more member — a hand-written peer, say — can ask for a grant
	// without reloading keys off disk.
	founder *founder
}

// newWorkspaceTemplate creates one workspace, complete with its materialized
// table, and returns the directory it lives in.
//
// Every replica is then a copy of it with a fresh replica key. That is not a
// shortcut around a missing join flow — joining a workspace is v0.2.0's
// invitation path — it is the honest v0.0.4 equivalent: the same workspace_id,
// the same schema, and two devices with genuinely different signing identities,
// which is everything replication depends on.
func newWorkspaceTemplate(t *testing.T) (dir string, id local.WorkspaceID) {
	t.Helper()
	dir = filepath.Join(t.TempDir(), "template")

	app, err := local.Open(context.Background(), local.Config{
		AppID:   "dev.example.sync",
		DataDir: dir,
		Schema:  testSchema(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("open template: %v", err)
	}
	ws, ok := app.Active()
	if !ok {
		t.Fatal("the default bootstrap must leave a workspace active")
	}
	id = ws.ID()

	if err := ws.Commit(context.Background(), func(tx *local.Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatalf("create materialized table: %v", err)
	}

	if err := app.Close(context.Background()); err != nil {
		t.Fatalf("close template: %v", err)
	}
	return dir, id
}

func newReplica(t *testing.T, template string, id local.WorkspaceID) *replica {
	t.Helper()

	dir := filepath.Join(t.TempDir(), "replica")
	copyTree(t, template, dir)

	// A fresh replica key, so the two devices are two authors rather than one
	// author with two databases. Generating it here also gives the test the
	// private half, which the engine needs in order to sign the HELLO proof.
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	writeKey(t, filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key"), seed)

	userSeed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(userSeed); err != nil {
		t.Fatal(err)
	}
	writeKey(t, filepath.Join(dir, "keys", "user.key"), userSeed)

	key := ed25519.NewKeyFromSeed(seed)
	var rid oplog.ReplicaID
	copy(rid[:], key.Public().(ed25519.PublicKey))

	app, err := local.Open(context.Background(), local.Config{
		AppID:   "dev.example.sync",
		DataDir: dir,
		Schema:  testSchema(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("open replica: %v", err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })

	ws, err := app.OpenWorkspace(context.Background(), id)
	if err != nil {
		t.Fatalf("open workspace: %v", err)
	}

	// The copied database also carries the template's sequence counter, which is
	// the *template's* — and the template has authored operation 1, its founding
	// grant. Left alone, this replica's first operation would be sequence 2 and
	// its log would have a permanent hole at 1, which anti-entropy re-requests
	// forever (local/emit.go, advanceHead) so its work would never reach anybody.
	if err := ws.Commit(context.Background(), func(tx *local.Tx) error {
		_, err := tx.Exec(`DELETE FROM replica_seq WHERE workspace_id = ?`, ws.ID())
		return err
	}); err != nil {
		t.Fatalf("reset the copied sequence counter: %v", err)
	}

	// The founding device grants the new one. See the founder type: without a
	// capability every operation this replica authors would be stored unapplied.
	r := &replica{t: t, app: app, ws: ws, key: key, id: rid}
	r.founder = loadFounder(t, template, id)
	r.founder.grant(t, r)
	r.log = &wsLog{
		ws: ws,
		desc: sync.Descriptor{
			WorkspaceID:       oplog.WorkspaceID(id),
			ReplicaID:         rid,
			SchemaVersion:     1,
			SchemaMinReadable: 1,
			SchemaHash:        schemaHash,
			// The real thing, read from `members` after the founder's grant has
			// been applied — the same bytes local/synclog.go sends. A placeholder
			// stopped working at v0.2.0: a HELLO whose certificate does not decode
			// is refused with CloseNotAMember, which is the point of this unit.
			MembershipCert: memberCert(t, ws, rid),
		},
	}
	return r
}

// memberCert reads the capability this replica presents in HELLO. It is
// deliberately the same query local/synclog.go makes, because a harness that
// invented its own certificate would be testing a handshake no shipped device
// performs.
func memberCert(t *testing.T, ws *local.Workspace, replica oplog.ReplicaID) []byte {
	t.Helper()
	var cert []byte
	err := ws.Read().QueryRowContext(context.Background(),
		`SELECT cert FROM members WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), local.ReplicaID(replica)).Scan(&cert)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		t.Fatalf("read the capability of %s: %v", replica.Short(), err)
	}
	return cert
}

// emit authors one operation locally, the same way a command handler would.
func (r *replica) emit(n int64) {
	r.t.Helper()
	err := r.ws.Commit(context.Background(), func(tx *local.Tx) error {
		_, err := tx.Emit("test.inc", encodeInc(n))
		return err
	})
	if err != nil {
		r.t.Fatalf("emit: %v", err)
	}
}

func (r *replica) fingerprint() [32]byte {
	r.t.Helper()
	f, err := r.ws.Fingerprint(context.Background(), counterFingerprint)
	if err != nil {
		r.t.Fatalf("fingerprint: %v", err)
	}
	return f
}

func (r *replica) heads() map[oplog.ReplicaID]sync.Head {
	r.t.Helper()
	hs, err := r.log.Heads(context.Background())
	if err != nil {
		r.t.Fatalf("heads: %v", err)
	}
	out := make(map[oplog.ReplicaID]sync.Head, len(hs))
	for _, h := range hs {
		out[h.Replica] = h
	}
	return out
}

// ── the Log adapter ─────────────────────────────────────────────────────────

// wsLog is sync.Log over a real workspace.
//
// It lives in the test rather than in the framework because `sync` must not
// import `local` and `local` is the only package that may import both
// (DESIGN.md §2). The production adapter belongs in `local`, alongside the
// wiring that constructs the Engine.
type wsLog struct {
	ws   *local.Workspace
	desc sync.Descriptor

	// acks counts acknowledgements received from peers.
	acks atomic.Int64

	// beforeApply, when set, runs before every batch reaches the workspace,
	// with the batch it is about to apply.
	//
	// It is how two tests observe things that are otherwise invisible: the
	// durability test holds the batch here and asserts the peer stays silent,
	// and the apply-batch test records the sizes it is handed, which is the only
	// place the receiver's transaction size is observable at all.
	beforeApply func([]oplog.Envelope)
}

func (l *wsLog) Descriptor(context.Context) (sync.Descriptor, error) { return l.desc, nil }

func (l *wsLog) Heads(ctx context.Context) ([]sync.Head, error) {
	rows, err := l.ws.Read().QueryContext(ctx,
		`SELECT replica_id, contiguous_seq, max_seq FROM peer_heads
		  WHERE workspace_id = ? ORDER BY replica_id`, l.ws.ID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []sync.Head
	for rows.Next() {
		var raw []byte
		var contiguous, max int64
		if err := rows.Scan(&raw, &contiguous, &max); err != nil {
			return nil, err
		}
		var id oplog.ReplicaID
		copy(id[:], raw)
		out = append(out, sync.Head{Replica: id, Contiguous: uint64(contiguous), Max: uint64(max)})
	}
	return out, rows.Err()
}

func (l *wsLog) Range(ctx context.Context, replica oplog.ReplicaID, from, to uint64, limit int) ([]oplog.Envelope, error) {
	rows, err := l.ws.Read().QueryContext(ctx,
		`SELECT op_id, workspace_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops
		  WHERE workspace_id = ? AND replica_id = ? AND seq >= ? AND seq <= ?
		  ORDER BY seq LIMIT ?`,
		l.ws.ID(), local.ReplicaID(replica), int64(from), int64(to), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []oplog.Envelope
	for rows.Next() {
		var opID, wsID, repID, epoch, payload, sig []byte
		var seq, hlc, schemaVer int64
		var kind string
		if err := rows.Scan(&opID, &wsID, &repID, &seq, &hlc, &schemaVer, &epoch, &kind, &payload, &sig); err != nil {
			return nil, err
		}
		var env oplog.Envelope
		copy(env.OpID[:], opID)
		copy(env.WorkspaceID[:], wsID)
		copy(env.ReplicaID[:], repID)
		copy(env.EpochID[:], epoch)
		copy(env.Signature[:], sig)
		env.Seq = uint64(seq)
		env.HLC = oplog.HLC(hlc)
		env.SchemaVer = uint32(schemaVer)
		env.Kind = kind
		env.Payload = payload
		out = append(out, env)
	}
	return out, rows.Err()
}

func (l *wsLog) Apply(ctx context.Context, envs []oplog.Envelope) (sync.ApplyReport, error) {
	if l.beforeApply != nil {
		l.beforeApply(envs)
	}
	// ApplyBatch, not a loop over Apply: one transaction for the batch is the
	// difference between seconds and hours for a peer that has been offline for
	// a month, and it is the same pipeline either way (local/batch.go).
	//
	// A per-operation rejection is not returned as an error, and must not be:
	// letting one bad envelope among a batch tear the session down would hand any
	// member a cheap denial of service. The reasons come back in the report
	// instead, which is what the engine's strike accounting reads
	// (DESIGN.md §8.4).
	res, err := l.ws.ApplyBatch(ctx, envs)
	report := sync.ApplyReport{
		Applied:        res.Applied,
		AlreadyApplied: res.AlreadyApplied,
		Quarantined:    res.Quarantined,
	}
	for _, e := range res.Errors {
		report.Rejected = append(report.Rejected, rejectCode(e))
	}
	return report, err
}

// rejectCode extracts the stable reason code from a per-operation rejection.
//
// The engine reacts to the code and not to the message, because the message is
// for a human and the code is what decides whether a peer earns a strike
// (DESIGN.md §8.4, §14.2). An error that carries no RejectError is not one
// operation's fault, so it gets no code and no strike.
func rejectCode(err error) string {
	var re *local.RejectError
	if errors.As(err, &re) {
		return string(re.Reason)
	}
	return ""
}

func (l *wsLog) RecordAck(ctx context.Context, peer oplog.ReplicaID, durable []sync.Head) error {
	// Counted because DESIGN.md §8.3's ACK rate limit is a claim about *how many*
	// acknowledgements cross, and the only place that is observable is where they
	// land.
	l.acks.Add(1)
	if len(durable) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	return l.ws.Commit(ctx, func(tx *local.Tx) error {
		for _, h := range durable {
			if _, err := tx.Exec(
				`INSERT INTO peer_acks (workspace_id, peer_replica, replica_id, acked_seq, acked_at)
				 VALUES (?, ?, ?, ?, ?)
				 ON CONFLICT (workspace_id, peer_replica, replica_id) DO UPDATE SET
				   acked_seq = MAX(peer_acks.acked_seq, excluded.acked_seq),
				   acked_at  = excluded.acked_at`,
				tx.WorkspaceID(), local.ReplicaID(peer), local.ReplicaID(h.Replica),
				int64(h.Contiguous), now); err != nil {
				return err
			}
		}
		return nil
	})
}

// ackedSeq reports what this workspace recorded a peer as holding durably.
func (l *wsLog) ackedSeq(t *testing.T, peer, of oplog.ReplicaID) uint64 {
	t.Helper()
	var seq int64
	err := l.ws.Read().QueryRowContext(context.Background(),
		`SELECT acked_seq FROM peer_acks
		  WHERE workspace_id = ? AND peer_replica = ? AND replica_id = ?`,
		l.ws.ID(), local.ReplicaID(peer), local.ReplicaID(of)).Scan(&seq)
	if err == sql.ErrNoRows {
		return 0
	}
	if err != nil {
		t.Fatalf("read peer_acks: %v", err)
	}
	return uint64(seq)
}

// AdmitPeer answers DESIGN.md §9.2's session question from `members`, which is
// what local/synclog.go does and for the reason it gives there: the table is a
// pure function of the replicated log, so the answer needs no clock.
func (l *wsLog) AdmitPeer(ctx context.Context, peer sync.PeerIdentity) (sync.Admission, error) {
	var role int64
	err := l.ws.Read().QueryRowContext(ctx,
		`SELECT role FROM members WHERE workspace_id = ? AND replica_id = ?`,
		l.ws.ID(), local.ReplicaID(peer.Replica)).Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return sync.Admission{
			Reason: "this workspace has no record that " + peer.Replica.Short() + " is a member",
		}, nil
	}
	if err != nil {
		return sync.Admission{}, err
	}
	return sync.Admission{Admitted: true, Role: "member"}, nil
}

// The durable strike ledger of DESIGN.md §8.4, over the real `peer_strikes`
// table so that "survives a restart" means what it says.
func (l *wsLog) LoadPeerStrikes(ctx context.Context) ([]sync.PeerStrike, error) {
	rows, err := l.ws.Read().QueryContext(ctx,
		`SELECT endpoint_id, strikes, blocked, quarantined_until, last_reason, last_strike_at
		   FROM peer_strikes WHERE workspace_id = ? ORDER BY endpoint_id`, l.ws.ID())
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []sync.PeerStrike
	for rows.Next() {
		var (
			endpoint          []byte
			strikes, blocked  int64
			until, lastStrike sql.NullInt64
			reason            sql.NullString
		)
		if err := rows.Scan(&endpoint, &strikes, &blocked, &until, &reason, &lastStrike); err != nil {
			return nil, err
		}
		rec := sync.PeerStrike{
			Strikes: int(strikes), Blocked: blocked != 0, LastReason: reason.String,
		}
		copy(rec.Endpoint[:], endpoint)
		if until.Valid {
			rec.QuarantinedUntil = time.UnixMilli(until.Int64)
		}
		if lastStrike.Valid {
			rec.LastStrikeAt = time.UnixMilli(lastStrike.Int64)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (l *wsLog) SavePeerStrike(ctx context.Context, rec sync.PeerStrike) error {
	return l.ws.Commit(ctx, func(tx *local.Tx) error {
		if rec.Strikes == 0 && !rec.Blocked && rec.QuarantinedUntil.IsZero() {
			_, err := tx.Exec(`DELETE FROM peer_strikes WHERE workspace_id = ? AND endpoint_id = ?`,
				tx.WorkspaceID(), rec.Endpoint[:])
			return err
		}
		var until, at any
		if !rec.QuarantinedUntil.IsZero() {
			until = rec.QuarantinedUntil.UnixMilli()
		}
		if !rec.LastStrikeAt.IsZero() {
			at = rec.LastStrikeAt.UnixMilli()
		}
		blocked := int64(0)
		if rec.Blocked {
			blocked = 1
		}
		_, err := tx.Exec(
			`INSERT INTO peer_strikes
			   (workspace_id, endpoint_id, strikes, blocked, quarantined_until, last_reason, last_strike_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (workspace_id, endpoint_id) DO UPDATE SET
			   strikes = excluded.strikes, blocked = excluded.blocked,
			   quarantined_until = excluded.quarantined_until,
			   last_reason = excluded.last_reason, last_strike_at = excluded.last_strike_at`,
			tx.WorkspaceID(), rec.Endpoint[:], int64(rec.Strikes), blocked, until,
			rec.LastReason, at)
		return err
	})
}

var _ sync.Log = (*wsLog)(nil)

// ── file helpers ────────────────────────────────────────────────────────────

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
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o700)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return err
		}
		return os.WriteFile(dst, b, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("copy workspace template: %v", err)
	}
}

func writeKey(t *testing.T, path string, seed []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, seed, 0o600); err != nil {
		t.Fatal(err)
	}
}

// ── membership, for a harness that has no invitation flow ───────────────────
//
// Every replica here is a copy of one template workspace with a fresh signing
// key, and since v0.2.0 a key that holds no capability has its operations stored
// unapplied rather than reduced (DESIGN.md §7.4 step 5, ROADMAP decision 1). The
// template's founding grant names the template's own key, so without something
// below every replica in this file would author into quarantine and every
// convergence assertion would be comparing two empty databases.
//
// What this does is what an invitation will do by the end of v0.2.0: the device
// that founded the workspace grants each new device, as an ordinary signed
// operation, and that operation is delivered to every replica built from the
// same template. It is written out by hand because there is no public API for
// conferring a role yet — Tx.Emit refuses framework vocabulary by design and
// Workspace.Invite does not exist — so the harness signs the envelope itself.
// This is the one thing here that a real invitation flow would replace.

// founder is the template's own device: the key that founded the workspace, and
// so the only one that may confer a capability on anybody else.
type founder struct {
	key     ed25519.PrivateKey
	userKey ed25519.PrivateKey
	id      oplog.ReplicaID
	ws      local.WorkspaceID

	nextSeq  uint64
	hlc      uint64
	issued   []oplog.Envelope
	replicas []*replica
}

// founders is keyed by template directory, because newReplica is given only
// that. The mutex covers tests that build replicas in parallel.
var (
	foundersMu stdsync.Mutex
	founders   = map[string]*founder{}
)

// loadFounder reads the template's own keys, which the copies overwrite.
func loadFounder(t *testing.T, dir string, id local.WorkspaceID) *founder {
	t.Helper()
	foundersMu.Lock()
	defer foundersMu.Unlock()
	if f, ok := founders[dir]; ok {
		return f
	}
	f := &founder{
		key:     readKey(t, filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key")),
		userKey: readKey(t, filepath.Join(dir, "keys", "user.key")),
		ws:      id,
		// The founding grant is operation 1 and its HLC is the template's own,
		// which is a wall-clock reading; starting well above it keeps every grant
		// authored here later than the operation it descends from.
		nextSeq: 1,
		hlc:     uint64(time.Now().UnixMilli()+1) << 16,
	}
	copy(f.id[:], f.key.Public().(ed25519.PublicKey))
	founders[dir] = f
	return f
}

// grant admits one replica: it receives every grant issued before it existed,
// joins the delivery list, and then gets one of its own.
//
// A capability a peer has not applied authorizes nothing on that peer's side,
// and these tests move operations between replicas by hand as often as through
// an engine.
func (f *founder) grant(t *testing.T, r *replica) {
	t.Helper()
	foundersMu.Lock()
	for _, prior := range f.issued {
		applyGrant(t, r, prior)
	}
	f.replicas = append(f.replicas, r)
	foundersMu.Unlock()
	f.grantKey(t, r.id)
}

// grantKey authors one grant from the founder for any signing key and delivers
// it to every replica built from this template. It returns the founder's own
// certificate: the bytes a device granted this way presents in HELLO, and the
// same ones `members.cert` retains for it (local/synclog.go, capability).
//
// It is separate from grant because a hand-written peer (rawpeer_test.go) has a
// signing key and no workspace, and since v0.2.0 a peer the log does not know is
// refused at the handshake — so those tests need membership without a database.
func (f *founder) grantKey(t *testing.T, subject oplog.ReplicaID) []byte {
	t.Helper()
	foundersMu.Lock()
	defer foundersMu.Unlock()

	var user auth.UserID
	copy(user[:], f.userKey.Public().(ed25519.PublicKey))

	cert := auth.Cert{
		Workspace:   oplog.WorkspaceID(f.ws),
		Subject:     f.id,
		SubjectUser: user,
		Role:        auth.RoleOwner,
	}
	// Signed by the user key rather than by the replica key. A self-signed
	// certificate is the root of a chain, and auth.Authorize reads one carried by
	// a grant that is not operation 1 as a second founding and forbids it — see
	// the note on grantPayload in local/membership_test.go.
	if err := cert.Sign(f.userKey); err != nil {
		t.Fatalf("sign the founder's capability: %v", err)
	}

	f.nextSeq++
	f.hlc++
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(f.ws),
		ReplicaID:   f.id,
		Seq:         f.nextSeq,
		HLC:         oplog.HLC(f.hlc),
		SchemaVer:   1,
		Kind:        auth.KindGrant,
		Payload: auth.Grant{
			Subject:     subject,
			SubjectUser: user,
			Role:        auth.RoleEditor,
			IssuerCert:  cert.Marshal(),
		}.Marshal(),
	}
	if err := env.Sign(f.key); err != nil {
		t.Fatalf("sign the grant: %v", err)
	}

	// Delivered to everybody, so that after this every replica holds the same
	// membership operations whichever order they were built in — which is what
	// lets any pair of them admit each other's sessions.
	f.issued = append(f.issued, env)
	for _, target := range f.replicas {
		applyGrant(t, target, env)
	}
	return cert.Marshal()
}

func applyGrant(t *testing.T, r *replica, env oplog.Envelope) {
	t.Helper()
	got, err := r.ws.Apply(context.Background(), env)
	if err != nil || (got != local.Applied && got != local.AlreadyApplied) {
		t.Fatalf("deliver a grant to %s = %v, %v; want it applied", r.id.Short(), got, err)
	}
}

func readKey(t *testing.T, path string) ed25519.PrivateKey {
	t.Helper()
	seed, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return ed25519.NewKeyFromSeed(seed)
}
