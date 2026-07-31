package local

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// ── the registry union ──────────────────────────────────────────────────────

// The framework's reducers have to reach the map tx.apply dispatches on, and
// until v0.2.0 there was no mechanism by which they could: Schema.Reducers is
// generated from an application's own schema directory.
func TestFrameworkReducersJoinTheApplicationRegistry(t *testing.T) {
	app, _ := authTestApp(t)

	for _, kind := range []string{
		KindAuthGrant, KindAuthRevoke, KindAuthRetire, KindAuthRotate,
		KindAuthTransferOwner, KindAuthEnroll, KindAuthForkResolved,
	} {
		r, ok := app.impl.reducers[kind]
		if !ok {
			t.Errorf("%s has no reducer: an application registry never contains one, so if the "+
				"union does not add it every membership operation quarantines", kind)
			continue
		}
		if r.Kind() != kind {
			t.Errorf("the reducer registered for %q declares %q", kind, r.Kind())
		}
	}

	// And the kinds whose mechanism is a later milestone still have none, so a
	// peer's `epoch.cut` is retained and forwarded rather than guessed at.
	for _, kind := range []string{KindEpochCut, KindDataPurge, KindPolicyLimits} {
		if _, ok := app.impl.reducers[kind]; ok {
			t.Errorf("%s has a reducer and its mechanism has not been written", kind)
		}
	}
}

// An application that claims a reserved kind must not win, and must not lose
// quietly either.
//
// Losing quietly is the dangerous half: the application's reducer would simply
// never run, its tests would pass against its own repository calls, and the
// mismatch would surface as membership behaving unlike the code that appears to
// implement it. Winning is worse — an operation arriving from a peer would be
// reduced by application code.
func TestAnApplicationCannotOverrideAReservedReducer(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             Reducers{KindAuthGrant: impostorReducer{}},
	}

	_, err := Open(ctx, cfg)
	if err == nil {
		t.Fatal("Open accepted an application reducer for auth.grant")
	}
	for _, want := range []string{KindAuthGrant, "impostorReducer", "framework vocabulary", "auth"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q:\n%v", want, err)
		}
	}
}

// The refusal covers every reserved namespace, not only the seven kinds that
// have a framework reducer today. A reducer for `epoch.cut` collides with
// nothing right now and would collide at v0.5.0 — by which time it is somebody's
// shipped application.
func TestTheReservedRefusalCoversKindsWithNoReducerYet(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             Reducers{KindEpochCut: epochImpostor{}},
	}
	_, err := Open(ctx, cfg)
	if err == nil {
		t.Fatal("Open accepted an application reducer for epoch.cut")
	}
	if !strings.Contains(err.Error(), KindEpochCut) {
		t.Errorf("the refusal does not name the kind:\n%v", err)
	}
}

type impostorReducer struct{}

func (impostorReducer) Kind() string          { return KindAuthGrant }
func (impostorReducer) SchemaVersion() uint32 { return 1 }
func (impostorReducer) MinReadable() uint32   { return 1 }
func (impostorReducer) Apply(*Tx, OpHeader, []byte) (Touched, error) {
	return TouchedEverything(), nil
}

type epochImpostor struct{}

func (epochImpostor) Kind() string          { return KindEpochCut }
func (epochImpostor) SchemaVersion() uint32 { return 1 }
func (epochImpostor) MinReadable() uint32   { return 1 }
func (epochImpostor) Apply(*Tx, OpHeader, []byte) (Touched, error) {
	return TouchedEverything(), nil
}

// A registry whose key and whose reducer disagree dispatches on one and behaves
// as the other.
func TestARegistryKeyMustMatchItsReducer(t *testing.T) {
	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             Reducers{"notes.update": misfiledReducer{}},
	}
	_, err := Open(context.Background(), cfg)
	if err == nil {
		t.Fatal("Open accepted a reducer filed under a kind it does not claim")
	}
	if !strings.Contains(err.Error(), "notes.update") || !strings.Contains(err.Error(), "notes.create") {
		t.Errorf("the refusal should name both kinds:\n%v", err)
	}
}

type misfiledReducer struct{}

func (misfiledReducer) Kind() string          { return "notes.create" }
func (misfiledReducer) SchemaVersion() uint32 { return 1 }
func (misfiledReducer) MinReadable() uint32   { return 1 }
func (misfiledReducer) Apply(*Tx, OpHeader, []byte) (Touched, error) {
	return TouchedRows(), nil
}

// The envelope carries the *application's* schema version, framework operations
// included, and an `auth.*` payload does not vary with it. A framework reducer
// that declared a finite version would quarantine every membership operation in
// every application above that number — silently, because quarantine is the
// correct-looking answer to "too new".
func TestMembershipOperationsDoNotQuarantineAtAHigherAppSchemaVersion(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	cfg.Schema = Schema{AppSchemaVersion: 7, AppSchemaMinReadable: 1}
	app := openTestApp(t, cfg)
	ws, _ := app.Active()

	found(t, ws)

	var n int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ops WHERE kind = ? AND applied = 0`, auth.KindGrant).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d membership operations quarantined at app schema version 7", n)
	}
}

// ── what the reducers write ─────────────────────────────────────────────────

func TestGrantIsRecordedAndResolves(t *testing.T) {
	ctx := context.Background()
	_, ws := authTestApp(t)
	found(t, ws)

	v := viewOf(t, ws)
	owner := auth.SubjectKey(ws.impl.replicaID)
	role, ok := v.RoleAt(owner, auth.HLC(ws.impl.clock.Now()))
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	if !ok || role != auth.RoleOwner {
		t.Fatalf("RoleAt = (%s, %v), want owner", role, ok)
	}
	if got, seen := v.Genesis(); !seen || got != owner {
		t.Errorf("Genesis = (%s, %v), want the founding replica", got.Short(), seen)
	}

	// The certificate is retained verbatim, which is what makes an audit years
	// from now check the signature the issuer actually made.
	var cert []byte
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT cert FROM membership_history WHERE workspace_id = ? AND kind = ?`,
		ws.impl.id, auth.KindGrant).Scan(&cert); err != nil {
		t.Fatal(err)
	}
	c, err := auth.UnmarshalCert(cert)
	if err != nil {
		t.Fatalf("the retained certificate does not decode: %v", err)
	}
	if err := c.Verify(); err != nil {
		t.Errorf("the retained certificate does not verify: %v", err)
	}
	if !c.SelfSigned() {
		t.Error("a founding certificate is self-signed by construction")
	}
}

// A reducer may be called again for an operation already applied — the drain
// does exactly that. §9.5's usage cap is counted from these rows, so a duplicate
// record would spend somebody's invitation twice.
func TestRecordingAMembershipOperationTwiceWritesOneRow(t *testing.T) {
	ctx := context.Background()
	_, ws := authTestApp(t)
	found(t, ws)

	device, _ := newKey(t)
	var user auth.UserID
	rand.Read(user[:])
	payload := grantPayload(t, ws, device, user, auth.RoleEditor, 0)
	id := emitAuth(t, ws, auth.KindGrant, payload)

	// The same operation, reduced again, exactly as the quarantine drain would.
	h := OpHeader{
		OpID:        id,
		WorkspaceID: ws.impl.id,
		ReplicaID:   ws.impl.replicaID,
		Seq:         2,
		HLC:         ws.impl.clock.Now(),
		Kind:        auth.KindGrant,
	}
	if err := ws.impl.commit(ctx, func(tx *Tx) error {
		_, err := grantReducer{}.Apply(tx, h, payload)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	var n int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM membership_history WHERE workspace_id = ? AND op_id = ?`,
		ws.impl.id, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("membership_history holds %d rows for one operation, want 1", n)
	}
}

// Every auth reducer reports what it wrote, and what it wrote is no row a
// projection tracks.
//
// Both directions matter. Reporting TouchedEverything would make one membership
// operation in a batch turn that whole transaction's projection refresh into a
// full recompute — measured at about 99 ms per batch in docs/gate-a.md §7.4.
// Reporting nothing *knowingly* is the accurate answer, because these reducers
// write only framework tables and a projection is declared over an application's
// models.
func TestAuthReducersReportPreciselyWhatTheyWrote(t *testing.T) {
	ctx := context.Background()
	_, ws := authTestApp(t)
	found(t, ws)

	device, _ := newKey(t)
	var user auth.UserID
	rand.Read(user[:])

	rv := auth.Revoke{Subject: device, Effective: auth.HLC(ws.impl.clock.Now()), Reason: "r"}
	rt := auth.Retire{Subject: device, Effective: auth.HLC(ws.impl.clock.Now())}
	fk := auth.ForkResolved{Owner: auth.SubjectKey(ws.impl.replicaID)}

	cases := []struct {
		reducer Reducer
		payload []byte
	}{
		{grantReducer{}, grantPayload(t, ws, device, user, auth.RoleEditor, 0)},
		{revokeReducer{}, rv.Marshal()},
		{retireReducer{}, rt.Marshal()},
		{forkResolvedReducer{}, fk.Marshal()},
	}
	for i, c := range cases {
		var got Touched
		h := OpHeader{
			OpID:        OpID(bytesOf32(byte(200 + i))),
			WorkspaceID: ws.impl.id,
			ReplicaID:   ws.impl.replicaID,
			Seq:         uint64(10 + i),
			HLC:         ws.impl.clock.Now(),
			Kind:        c.reducer.Kind(),
		}
		if err := ws.impl.commit(ctx, func(tx *Tx) error {
			var err error
			got, err = c.reducer.Apply(tx, h, c.payload)
			return err
		}); err != nil {
			t.Fatalf("%s: %v", h.Kind, err)
		}
		if !got.known {
			t.Errorf("%s reported that it could not enumerate what it wrote, which costs a "+
				"full projection recompute for every membership operation", h.Kind)
		}
		if len(got.rows) != 0 {
			t.Errorf("%s reported %d entity rows; it writes only framework tables", h.Kind, len(got.rows))
		}
	}
}

// A rotation moves a key's authority forward without breaking anything the old
// key signed (local/vocabulary.go's KindAuthRotate).
func TestRotationCarriesTheRoleToTheNewKey(t *testing.T) {
	_, ws := authTestApp(t)
	found(t, ws)

	oldKey := auth.SubjectKey(ws.impl.replicaID)
	newKey, newPriv := newKey(t)
	rot := auth.Rotate{Old: oldKey, New: newKey}
	copy(rot.Proof[:], ed25519.Sign(ws.impl.signingKey, rot.SigningInput(oplog.WorkspaceID(ws.impl.id))))

	// Signed by the *new* key: the new device announces itself.
	applyFrom(t, ws, newPriv, newKey, 1, auth.KindRotate, rot.Marshal())

	v := viewOf(t, ws)
	at := auth.HLC(ws.impl.clock.Now())
	role, ok := v.RoleAt(newKey, at)
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	if !ok || role != auth.RoleOwner {
		t.Fatalf("RoleAt(new key) = (%s, %v), want the role the old key held", role, ok)
	}
	if role, ok := v.RoleAt(oldKey, at); !ok || role != auth.RoleOwner {
		t.Errorf("RoleAt(old key) = (%s, %v): a rotation must not break what the old key already signed", role, ok)
	}
}

// ── enrollment (DESIGN.md §9.5) ─────────────────────────────────────────────

func TestEnrollmentTakesItsRoleFromTheInvitation(t *testing.T) {
	ctx := context.Background()
	_, ws := authTestApp(t)
	found(t, ws)

	inv := mintInvite(t, ws, auth.RoleEditor, 3)
	joiner, joinerPriv := newKey(t)
	var user auth.UserID
	rand.Read(user[:])

	e := auth.Enroll{InviteID: inv.ID, ReplicaID: joiner, UserID: user}
	copy(e.InviteSig[:], ed25519.Sign(inv.Priv, e.SigningInput(oplog.WorkspaceID(ws.impl.id))))
	applyFrom(t, ws, joinerPriv, joiner, 1, auth.KindEnroll, e.Marshal())

	v := viewOf(t, ws)
	role, ok := v.RoleAt(joiner, auth.HLC(ws.impl.clock.Now()))
	if err := v.Err(); err != nil {
		t.Fatal(err)
	}
	if !ok || role != auth.RoleEditor {
		t.Fatalf("RoleAt(joiner) = (%s, %v), want the invitation's role", role, ok)
	}

	// §9.5: "Every enrollment lands in membership_history with the invite_id, so
	// who let this device in is always answerable."
	var got []byte
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT invite_id FROM membership_history WHERE workspace_id = ? AND kind = ?`,
		ws.impl.id, auth.KindEnroll).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if string(got) != string(inv.ID[:]) {
		t.Error("the enrollment record does not name the invitation it redeemed")
	}

	// And the cap is countable from the records, which is what makes it
	// enforceable by a peer rather than by the issuer's private bookkeeping
	// (ROADMAP decision 4).
	if n := v.EnrollmentsBefore(inv.ID, auth.HLC(ws.impl.clock.Now())); n != 1 {
		t.Errorf("EnrollmentsBefore = %d, want 1", n)
	}
	if n := v.EnrollmentsBefore(inv.ID, 1); n != 0 {
		t.Errorf("EnrollmentsBefore(early) = %d, want 0 — the count is as of an HLC", n)
	}
}

// An enrollment whose invitation this replica has never seen has no role to
// confer. auth.Authorize quarantines that case; a reducer that reached it anyway
// must say so rather than default the role to reader.
func TestEnrollmentWithoutTheInvitationRefusesRatherThanGuessing(t *testing.T) {
	ctx := context.Background()
	_, ws := authTestApp(t)
	found(t, ws)

	joiner, _ := newKey(t)
	var user auth.UserID
	rand.Read(user[:])
	var id auth.InviteID
	rand.Read(id[:])
	e := auth.Enroll{InviteID: id, ReplicaID: joiner, UserID: user}

	err := ws.impl.commit(ctx, func(tx *Tx) error {
		h := OpHeader{
			OpID: OpID(bytesOf32(77)), WorkspaceID: ws.impl.id, ReplicaID: ws.impl.replicaID,
			Seq: 2, HLC: ws.impl.clock.Now(), Kind: auth.KindEnroll,
		}
		_, err := enrollReducer{}.Apply(tx, h, e.Marshal())
		return err
	})
	if err == nil {
		t.Fatal("an enrollment with no invitation was reduced; the role it confers is unknown")
	}
	if !strings.Contains(err.Error(), id.String()) {
		t.Errorf("the error should name the invitation:\n%v", err)
	}

	var n int
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM members WHERE workspace_id = ? AND replica_id = ?`,
		ws.impl.id, joiner[:]).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Error("a refused enrollment still made the device a member")
	}
}

// mintInvite mints an invitation from this workspace's replica, acting as the
// admin, and stores it the way the minting device would.
func mintInvite(t *testing.T, ws *Workspace, role auth.Role, maxUses int) auth.Invite {
	t.Helper()
	cert := auth.Cert{
		Workspace:   oplog.WorkspaceID(ws.impl.id),
		Subject:     oplog.ReplicaID(ws.impl.replicaID),
		SubjectUser: auth.UserID(ws.impl.userID),
		Role:        auth.RoleOwner,
	}
	if err := cert.Sign(ws.impl.signingKey); err != nil {
		t.Fatal(err)
	}
	notAfter := auth.HLC(ws.impl.clock.Now()) + 1<<32
	inv, err := auth.Mint(oplog.WorkspaceID(ws.impl.id),
		auth.InviteOptions{Role: role, MaxUses: maxUses}, notAfter, "", cert, ws.impl.signingKey)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := ws.impl.commit(context.Background(), func(tx *Tx) error {
		return putInvite(tx, inv, tx.HLC(), "Dana's laptop")
	}); err != nil {
		t.Fatalf("store the invitation: %v", err)
	}
	return inv
}

// applyFrom applies an operation authored by another device, through the inbound
// path an operation from a peer takes.
func applyFrom(t *testing.T, ws *Workspace, priv ed25519.PrivateKey, pub auth.SubjectKey, seq uint64, kind string, payload []byte) {
	t.Helper()
	env := oplog.Envelope{
		WorkspaceID: oplog.WorkspaceID(ws.impl.id),
		ReplicaID:   oplog.ReplicaID(pub),
		Seq:         seq,
		HLC:         oplog.HLC(ws.impl.clock.Now()),
		SchemaVer:   ws.impl.app.cfg.Schema.AppSchemaVersion,
		EpochID:     ws.impl.epochID,
		Kind:        kind,
		Payload:     payload,
	}
	if err := env.Sign(priv); err != nil {
		t.Fatal(err)
	}
	got, err := ws.Apply(context.Background(), env)
	if err != nil {
		t.Fatalf("apply %s: %v", kind, err)
	}
	if got != Applied {
		t.Fatalf("apply %s = %v, want applied", kind, got)
	}
}
