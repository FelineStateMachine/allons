package local

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// The author-facing half of DESIGN.md §9, from outside the framework's own
// harnesses.
//
// What these pin is that membership is reachable through the public API and that
// reaching it changes nothing about how it is authorized: a grant issued by
// Workspace.Grant is admitted or refused by auth.Authorize on exactly the terms
// an inbound grant is, and the refusal an editor gets is the pipeline's rather
// than a check in local/identity_api.go. Every test below therefore asserts an
// outcome — an operation applied, a member listed, a transaction rolled back —
// and never that a particular function was called.

// devices returns n replicas of one workspace, device 0 being the one that
// founded it and holds the capability the founding grant conferred.
//
// It copies the seed's directory, which is the harness DESIGN.md §9.5's
// invitations are meant to replace and cannot yet: a workspace identifier is the
// hash of its genesis operation, `App.JoinWorkspace` does not exist, and
// [Workspace.Enroll] joins a log this device already holds rather than fetching
// one. So the copy is still how a second device *gets* the workspace, and what
// the tests below exercise is what happens after it has one.
//
// Each device gets a fixed clock a minute apart, so that "device 2 authored after
// device 1" is a property of the harness rather than of how fast the machine ran.
// §9.5's usage cap is counted over operations strictly below an enrollment's HLC,
// and two enrollments in the same millisecond would both see an empty count.
func devices(t *testing.T, n int) []*Workspace {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	base := time.Date(2026, 7, 31, 9, 0, 0, 0, time.UTC)

	build := func(dir string, i int) Config {
		cfg := testConfig(t)
		cfg.DataDir = dir
		cfg.Clock = func() time.Time { return base.Add(time.Duration(i) * time.Minute) }
		cfg.Schema = Schema{
			AppSchemaVersion:     1,
			AppSchemaMinReadable: 1,
			Reducers:             MustReducers(counterReducer{}),
			Fingerprint:          counterFingerprint,
		}
		return cfg
	}

	// The seed founds the workspace and creates the one application table these
	// tests write to, before anything is copied — so every replica inherits the
	// same schema and the same founding grant.
	seedDir := filepath.Join(root, "seed")
	seed := openTestApp(t, build(seedDir, 0))
	seedWS, ok := seed.Active()
	if !ok {
		t.Fatal("AutoWorkspace is the default bootstrap")
	}
	if err := seedWS.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	id := seedWS.ID()
	if err := seed.Close(ctx); err != nil {
		t.Fatal(err)
	}

	out := make([]*Workspace, n)
	for i := range out {
		dir := filepath.Join(root, fmt.Sprintf("replica-%d", i))
		copyDir(t, seedDir, dir)
		// Device 0 keeps the copied key, so it *is* the founding device. Every
		// other one gets a fresh signing identity, which is what makes them
		// different devices rather than one device with several databases.
		if i > 0 {
			if err := os.Remove(filepath.Join(dir, "workspaces", id.String(), "keys", "replica.key")); err != nil {
				t.Fatalf("clear replica %d's copied key: %v", i, err)
			}
		}
		app := openTestApp(t, build(dir, i))
		w, ok := app.Active()
		if !ok || w.ID() != id {
			t.Fatalf("replica %d opened %v, want workspace %s", i, ok, id.Short())
		}
		if i > 0 {
			// A new key on a copied database inherits the other device's
			// sequence counter. See resetSequence.
			resetSequence(t, w)
		}
		out[i] = w
	}
	for i := 1; i < n; i++ {
		if out[i].impl.replicaID == out[0].impl.replicaID {
			t.Fatalf("replica %d signed with the founder's key, so it is not a second device", i)
		}
	}
	return out
}

// deliver hands one replica's operation to another, which is what replication
// would do and this harness has no engine for.
func deliver(t *testing.T, from *Workspace, id OpID, to *Workspace) ApplyResult {
	t.Helper()
	got, err := to.Apply(context.Background(), logEnvelope(t, from, id))
	if err != nil {
		t.Fatalf("deliver %s to %s: %v", id.Short(), to.impl.replicaID.Short(), err)
	}
	return got
}

// lastOpOfKind is the most recent operation of a kind this replica authored.
// Grant, Enroll and their siblings return no operation id — they are commands
// rather than emitters — so a test that needs the envelope reads it back.
func lastOpOfKind(t *testing.T, ws *Workspace, kind string) OpID {
	t.Helper()
	var id OpID
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT op_id FROM ops WHERE workspace_id = ? AND replica_id = ? AND kind = ?
		  ORDER BY seq DESC LIMIT 1`,
		ws.ID(), ws.impl.replicaID, kind).Scan(&id); err != nil {
		t.Fatalf("%s authored no %s: %v", ws.impl.replicaID.Short(), kind, err)
	}
	return id
}

func memberRole(t *testing.T, ws *Workspace, replica ReplicaID) (auth.Role, bool) {
	t.Helper()
	members, err := ws.Members(context.Background())
	if err != nil {
		t.Fatalf("list members: %v", err)
	}
	for _, m := range members {
		if ReplicaID(m.ReplicaID) == replica {
			return m.Role, true
		}
	}
	return 0, false
}

func countOps(t *testing.T, ws *Workspace, kind string) int {
	t.Helper()
	var n int
	if err := ws.Read().QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM ops WHERE workspace_id = ? AND kind = ?`, ws.ID(), kind).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ── granting ────────────────────────────────────────────────────────────────

// The gap this whole unit closes: before Grant there was no supported way to add
// a second person to a workspace, and the operations of a device nobody had
// granted were stored unapplied forever (ROADMAP decision 1).
func TestTheOwnerGrantsASecondReplicaAndItsOperationsApply(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer := newStranger(t)

	if err := ws.Grant(ctx, ReplicaID(peer.pub), auth.RoleEditor); err != nil {
		t.Fatalf("the owner could not confer a role: %v", err)
	}
	role, ok := memberRole(t, ws, ReplicaID(peer.pub))
	if !ok || role != auth.RoleEditor {
		t.Fatalf("Members = (%s, %v), want editor — the grant reduced into `members`", role, ok)
	}

	// The point of the grant, and the only thing that proves it was a real
	// operation rather than a row: the peer's work now applies.
	got, err := ws.Apply(ctx, peer.inc(t, ws, 1, 5))
	if err != nil {
		t.Fatalf("apply the peer's operation: %v", err)
	}
	if got != Applied {
		t.Fatalf("apply = %v, want Applied — a granted replica's operations are reduced", got)
	}
	if n := counterTotal(t, ws); n != 5 {
		t.Errorf("counters total = %d, want 5", n)
	}

	// And it is one operation in the log, signed by this replica, not a write
	// behind the pipeline's back. Two: the founding grant and this one.
	if n := countOps(t, ws, KindAuthGrant); n != 2 {
		t.Errorf("%d auth.grant operations, want 2 — the founding grant and this one", n)
	}
}

// An editor calling Grant fails the way any unauthorized author fails: through
// DESIGN.md §7.4 step 5, which quarantines a grant from a role that may not
// confer one (DefaultPolicy needs admin). There is no check in
// local/identity_api.go that could disagree with the one the apply path makes.
//
// What the caller sees is an error rather than silence, and that is the whole of
// [Tx.emitMembership]: tx.apply reports a quarantine as success because for an
// *inbound* operation it is one, and for an operation this device just authored
// it is not.
func TestAnEditorCannotConferARole(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 2)
	owner, editor := devs[0], devs[1]

	if err := owner.Grant(ctx, editor.impl.replicaID, auth.RoleEditor); err != nil {
		t.Fatalf("the owner could not confer a role: %v", err)
	}
	if got := deliver(t, owner, lastOpOfKind(t, owner, KindAuthGrant), editor); got != Applied {
		t.Fatalf("the grant reached the editor as %v, want Applied", got)
	}
	if role, ok := memberRole(t, editor, editor.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Fatalf("the editor holds (%s, %v), want editor", role, ok)
	}

	before := countOps(t, editor, KindAuthGrant)
	err := editor.Grant(ctx, ReplicaID(newStranger(t).pub), auth.RoleEditor)
	if err == nil {
		t.Fatal("an editor conferred a role: DefaultPolicy gives auth.grant to admins and above")
	}
	var rej *RejectError
	if !errors.As(err, &rej) || rej.Reason != ReasonUnauthorized {
		t.Fatalf("Grant = %v, want a RejectError carrying %s", err, ReasonUnauthorized)
	}
	if !strings.Contains(err.Error(), "editor") {
		t.Errorf("the refusal does not say what this device holds: %v", err)
	}

	// Rolled back, not stored: emitMembership returns the error out of the
	// commit closure, so the unadmitted grant never reaches the log and never
	// replicates. A stored one would be forwarded to every peer.
	if after := countOps(t, editor, KindAuthGrant); after != before {
		t.Errorf("%d auth.grant operations after the refusal, want %d — the transaction "+
			"must roll back so nothing unadmitted is stored or forwarded", after, before)
	}
}

// The other side of the same coin: revocation removes the capability, through
// the same path.
func TestRevokeDeviceRemovesTheMember(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)
	peer := newStranger(t)

	if err := ws.Grant(ctx, ReplicaID(peer.pub), auth.RoleEditor); err != nil {
		t.Fatal(err)
	}
	if err := ws.RevokeDevice(ctx, ReplicaID(peer.pub), 0, "laptop stolen at the airport"); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	if role, ok := memberRole(t, ws, ReplicaID(peer.pub)); ok {
		t.Errorf("the revoked device still holds %s — `members` is recomputed from the records", role)
	}

	var reason string
	if err := ws.Read().QueryRowContext(ctx,
		`SELECT reason FROM revocations WHERE workspace_id = ? AND replica_id = ?`,
		ws.ID(), peer.pub[:]).Scan(&reason); err != nil {
		t.Fatalf("no revocation row: %v", err)
	}
	if reason != "laptop stolen at the airport" {
		t.Errorf("reason = %q — it is prose for the audit record and is retained verbatim", reason)
	}
}

// A device may always retire itself, and retiring is not being expelled: the
// capability stands, which is what separates DESIGN.md §12.2 from §9.4.
func TestADeviceRetiresItselfAndKeepsItsCapability(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	if err := ws.Retire(ctx, ws.impl.replicaID); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if n := countOps(t, ws, KindAuthRetire); n != 1 {
		t.Fatalf("%d auth.retire operations, want 1", n)
	}
	if role, ok := memberRole(t, ws, ws.impl.replicaID); !ok || role != auth.RoleOwner {
		t.Errorf("after retiring, the owner holds (%s, %v) — a retirement withdraws no "+
			"capability, so its past operations stay verifiable", role, ok)
	}
}

// ── invitations ─────────────────────────────────────────────────────────────

// The invitation crosses as a *string*, so the encoder, the decoder, the admin
// signature and the fragment carrying the secret half are all on the path. A
// struct handed over directly would skip four of the five things that can break.
func TestAnInvitationRoundTripsThroughItsURL(t *testing.T) {
	ctx := context.Background()
	_, ws := emitTestApp(t)

	inv, err := ws.Invite(ctx, auth.InviteOptions{
		Role:    auth.RoleEditor,
		Expires: time.Hour,
		MaxUses: 2,
		Label:   "Dana's laptop",
	})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}

	parsed, err := auth.ParseInvite(inv.URL())
	if err != nil {
		t.Fatalf("parse the invitation this device just minted: %v", err)
	}
	if parsed.ID != inv.ID || parsed.Pub != inv.Pub || parsed.Role != inv.Role ||
		parsed.NotAfter != inv.NotAfter || parsed.MaxUses != inv.MaxUses {
		t.Fatalf("the round trip changed the invitation:\n  minted %+v\n  parsed %+v", inv, parsed)
	}
	if len(parsed.Priv) == 0 {
		t.Fatal("the secret half did not survive the URL — the part after the '#' is what redeems it")
	}
	if parsed.NotAfter <= auth.HLC(ws.impl.clock.Last()) {
		t.Errorf("the invitation expires at %d, at or before the clock's current reading",
			parsed.NotAfter)
	}

	// String() is the form that goes in a log line, and it must not be the form
	// that joins the workspace.
	if strings.Contains(inv.String(), strings.ToLower(inv.URL()[strings.Index(inv.URL(), "#")+1:])) {
		t.Error("Invite.String() leaks the secret half, which is what makes logging one safe")
	}

	// The observable half: what a page or `allons inspect invites` renders.
	refs, err := ws.Invites(ctx)
	if err != nil {
		t.Fatalf("list invitations: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("%d invitations listed, want 1", len(refs))
	}
	switch {
	case refs[0].ID != inv.ID:
		t.Errorf("listed invitation %s, want %s", refs[0].ID, inv.ID)
	case refs[0].Label != "Dana's laptop":
		t.Errorf("label = %q — it is local to this device and never replicated", refs[0].Label)
	case refs[0].MaxUses != 2 || refs[0].Uses != 0:
		t.Errorf("uses = %d of %d, want 0 of 2", refs[0].Uses, refs[0].MaxUses)
	case refs[0].Revoked:
		t.Error("a freshly minted invitation is reported as revoked")
	}
}

// DESIGN.md §9.5's whole reason for existing: the enrollment is signed by the
// invite key rather than by an admin, and a peer that holds the invitation
// admits it with nobody online to ask.
//
// The third replica is the honest half of the same test. `invites` does not
// replicate at v0.2.0, so a peer that never saw the invitation cannot resolve the
// role it confers and quarantines instead. That is the expected behaviour today
// and it is what §9.5's "any peer can verify" is waiting on.
func TestAnEnrollmentIsAdmittedByAPeerThatHasTheInvitation(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 3)
	owner, joiner, bystander := devs[0], devs[1], devs[2]

	inv, err := owner.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}

	if err := joiner.Enroll(ctx, inv); err != nil {
		t.Fatalf("redeem the invitation: %v", err)
	}
	if role, ok := memberRole(t, joiner, joiner.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Fatalf("the joining device holds (%s, %v), want the editor the invitation confers", role, ok)
	}

	enrollment := lastOpOfKind(t, joiner, KindAuthEnroll)
	if got := deliver(t, joiner, enrollment, owner); got != Applied {
		t.Fatalf("the issuing device applied the enrollment as %v, want Applied", got)
	}
	if role, ok := memberRole(t, owner, joiner.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Fatalf("the issuer records the joiner as (%s, %v), want editor", role, ok)
	}
	if refs, err := owner.Invites(ctx); err != nil || len(refs) != 1 || refs[0].Uses != 1 {
		t.Errorf("the issuer counted %v redemptions (err %v), want 1 — the count is over rows "+
			"keyed by op_id, so a re-apply does not spend the invitation twice", refs, err)
	}

	// And the enrolled device's own work now applies at the issuer.
	if got := deliver(t, joiner, emitInc(t, joiner, 7), owner); got != Applied {
		t.Fatalf("the enrolled device's operation applied as %v, want Applied", got)
	}

	// The deferral, asserted rather than described.
	if got := deliver(t, joiner, enrollment, bystander); got != Quarantined {
		t.Fatalf("a peer that never saw the invitation applied the enrollment as %v, want "+
			"Quarantined — invitations do not replicate at v0.2.0, so §9.5's \"any peer can "+
			"verify\" is not yet true of a third device", got)
	}
}

// §9.5's advisory cap, and the two things it does and does not do.
//
// It converges: the issuing device has observed one redemption and refuses the
// second. It does not prevent concurrent overuse: the second joiner, which has
// seen no other redemption, admits its own enrollment perfectly happily. DESIGN
// says first-use-wins is unresolvable without an online authority, and this is
// what that looks like from both ends.
func TestARedemptionPastMaxUsesIsRefusedWhereTheInvitationIsKnown(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 3)
	owner, first, second := devs[0], devs[1], devs[2]

	inv, err := owner.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 1,
	})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}

	if err := first.Enroll(ctx, inv); err != nil {
		t.Fatalf("the first redemption: %v", err)
	}
	if got := deliver(t, first, lastOpOfKind(t, first, KindAuthEnroll), owner); got != Applied {
		t.Fatalf("the first redemption applied as %v, want Applied", got)
	}

	if err := second.Enroll(ctx, inv); err != nil {
		t.Fatalf("the second redemption was refused on the device that has observed none: %v — "+
			"§9.5 makes the cap enforceable only against what a replica has seen", err)
	}
	got := deliver(t, second, lastOpOfKind(t, second, KindAuthEnroll), owner)
	if got != Quarantined {
		t.Fatalf("the issuer applied a second redemption of a single-use invitation as %v, "+
			"want Quarantined", got)
	}
	if role, ok := memberRole(t, owner, second.impl.replicaID); ok {
		t.Errorf("the over-cap device holds %s at the issuer", role)
	}
}

// "Revoking an invite is a `Revoke` on `invite_pub`, which invalidates future
// enrollments" (§9.5) — and, as everywhere else here, invalidates them where the
// revocation has been observed.
func TestRevokingAnInvitationStopsLaterEnrollments(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 2)
	owner, joiner := devs[0], devs[1]

	inv, err := owner.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if err := owner.RevokeInvite(ctx, inv.ID); err != nil {
		t.Fatalf("revoke the invitation: %v", err)
	}
	refs, err := owner.Invites(ctx)
	if err != nil || len(refs) != 1 || !refs[0].Revoked {
		t.Fatalf("Invites = %v (err %v), want one invitation reported revoked", refs, err)
	}

	// The joiner has not seen the revocation, so it redeems; the issuer has, so
	// it does not admit it.
	if err := joiner.Enroll(ctx, inv); err != nil {
		t.Fatalf("redeem: %v", err)
	}
	if got := deliver(t, joiner, lastOpOfKind(t, joiner, KindAuthEnroll), owner); got != Quarantined {
		t.Fatalf("the issuer applied an enrollment against a revoked invitation as %v, want "+
			"Quarantined — a revocation the joiner has not seen may still reach it, so this "+
			"is a \"not yet\" rather than a refusal", got)
	}

	if err := owner.RevokeInvite(ctx, auth.NewInviteID(auth.SubjectKey{})); !errors.Is(err, ErrNotFound) {
		t.Errorf("revoking an unknown invitation = %v, want ErrNotFound", err)
	}
}

// An invitation cannot be redeemed from the public form, which is what makes the
// public form safe to show.
func TestAnInvitationWithoutItsSecretHalfCannotBeRedeemed(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 2)
	owner, joiner := devs[0], devs[1]

	inv, err := owner.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	public := inv
	public.Priv = nil
	if err := joiner.Enroll(ctx, public); err == nil {
		t.Fatal("an invitation with no secret half was redeemed")
	} else if !strings.Contains(err.Error(), "secret half") {
		t.Errorf("the refusal does not name what is missing: %v", err)
	}
	if n := countOps(t, joiner, KindAuthEnroll); n != 0 {
		t.Errorf("%d enrollments authored, want 0", n)
	}
}

// The certificate an issuer carries has to say what the issuer actually holds.
//
// It is not what confers anything — auth.authorizeGrant resolves the author's
// role from the membership view, so a self-signed claim to Owner still confers
// nothing (auth's TestASelfSignedCertificateStillConfersNothingOnAStranger). What
// an inflated claim would buy is a *silently useless* invitation: auth.Mint bounds
// a delegation by the certificate it is delegated from, so an editor whose
// certificate claimed Owner would mint an admin invitation that every peer
// quarantines, including the device that minted it. Refusing at the mint is the
// difference between one clear sentence now and a join that never works later.
//
// This test exists because a mutation that made issuerCert claim Owner survived
// everything else in this file.
func TestAnEditorCannotMintAnInvitationAboveItsOwnRole(t *testing.T) {
	ctx := context.Background()
	devs := devices(t, 2)
	owner, editor := devs[0], devs[1]

	if err := owner.Grant(ctx, editor.impl.replicaID, auth.RoleEditor); err != nil {
		t.Fatal(err)
	}
	if got := deliver(t, owner, lastOpOfKind(t, owner, KindAuthGrant), editor); got != Applied {
		t.Fatalf("the grant reached the editor as %v, want Applied", got)
	}

	_, err := editor.Invite(ctx, auth.InviteOptions{Role: auth.RoleAdmin, Expires: time.Hour})
	if err == nil {
		t.Fatal("an editor minted an admin invitation — a delegated capability cannot " +
			"exceed the one it is delegated from")
	}
	if !strings.Contains(err.Error(), "editor") || !strings.Contains(err.Error(), "admin") {
		t.Errorf("the refusal does not name both roles: %v", err)
	}

	// The editor may still invite at or below what it holds, so the bound is a
	// bound and not a ban.
	if _, err := editor.Invite(ctx, auth.InviteOptions{Role: auth.RoleReader, Expires: time.Hour}); err != nil {
		t.Errorf("an editor could not invite a reader: %v", err)
	}
}

// ── the policy seam ─────────────────────────────────────────────────────────

// Config.Policy exists and survives Open, and the value it carries is one that
// changes an authorization decision.
//
// What this deliberately does NOT assert is that the framework consults it. It
// does not: local/emit.go's tx.authorize passes auth.DefaultPolicy{} literally,
// and that file belongs to another unit, so the one-line change is reported
// rather than made. The two halves are asserted separately here so that the gap
// between them is one line rather than a claim — and so that this test does not
// have to be rewritten when it closes.
func TestAConfigPolicyIsCarriedAndIsOneAuthorizeWouldObey(t *testing.T) {
	cfg := testConfig(t)
	cfg.Schema = Schema{AppSchemaVersion: 1, AppSchemaMinReadable: 1}
	cfg.Policy = refuseEverything{}
	app := openTestApp(t, cfg)

	if _, ok := app.Config().Policy.(refuseEverything); !ok {
		t.Fatalf("Config.Policy came back as %T, want the policy that was set", app.Config().Policy)
	}

	// The same value, asked directly, refuses what DefaultPolicy admits — so the
	// field carries something with teeth, and only the wiring is outstanding.
	ws, _ := app.Active()
	h := oplog.Header{
		WorkspaceID: oplog.WorkspaceID(ws.ID()),
		ReplicaID:   oplog.ReplicaID(ws.impl.replicaID),
		Seq:         2,
		HLC:         oplog.HLC(ws.impl.clock.Last()),
		Kind:        "test.inc",
	}
	view := newMembershipView(context.Background(), ws.Read(), ws.ID())
	if d := auth.Authorize(auth.DefaultPolicy{}, h, nil, view); d.Disposition != auth.Admit {
		t.Fatalf("the default policy answered %v for the workspace's own owner", d)
	}
	if d := auth.Authorize(app.Config().Policy, h, nil, view); d.Disposition == auth.Admit {
		t.Fatal("the configured policy admitted what it refuses")
	}
}

// And now the framework obeys it.
//
// The test above deliberately stopped short of this claim, because when it was
// written tx.authorize hardwired auth.DefaultPolicy{} and the field was carried
// but never consulted. Asserting the wiring separately is what made that gap
// visible instead of letting a green test imply a promise DESIGN.md §3.3 makes
// and the code did not keep.
func TestTheFrameworkObeysAConfiguredPolicy(t *testing.T) {
	cfg := testConfig(t)
	cfg.Schema = Schema{
		AppSchemaVersion:     1,
		AppSchemaMinReadable: 1,
		Reducers:             MustReducers(counterReducer{}),
	}
	app := openTestApp(t, cfg)
	ws, ok := app.Active()
	if !ok {
		t.Fatal("no active workspace")
	}

	// The table the reducer writes, created before the policy is installed —
	// otherwise an unwired policy fails on the missing table instead of
	// succeeding, and the mutation that proves this test works would pass for
	// the wrong reason.
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counters (
			workspace_id BLOB NOT NULL, replica_id BLOB NOT NULL,
			pos INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (workspace_id, replica_id)) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ws.impl.app.cfg.Policy = refuseEverything{}

	// The workspace's own owner, authoring an ordinary application operation
	// that DefaultPolicy admits and this policy refuses.
	err := ws.Commit(context.Background(), func(tx *Tx) error {
		_, err := tx.Emit("test.inc", encodeInc(1))
		return err
	})
	if err == nil {
		t.Fatal("the configured policy refuses every kind and the commit succeeded — " +
			"Config.Policy is carried but not consulted, so DESIGN.md §3.3's promise " +
			"that an author may override the policy is not kept")
	}
	if !strings.Contains(err.Error(), "emits nothing at all") {
		t.Fatalf("the commit failed for some other reason than the policy: %v", err)
	}
}

// refuseEverything is a policy that says no to everything, structurally.
type refuseEverything struct{}

func (refuseEverything) Allow(_ auth.Actor, op oplog.Header, _ auth.MembershipView) error {
	return fmt.Errorf("%w: this workspace's policy emits nothing at all, %s included",
		auth.ErrForbidden, op.Kind)
}

// emitInc authors a counter operation and returns its id, so a test can hand it
// to another replica.
func emitInc(t *testing.T, ws *Workspace, n int64) OpID {
	t.Helper()
	var id OpID
	if err := ws.Commit(context.Background(), func(tx *Tx) error {
		var err error
		id, err = tx.Emit("test.inc", encodeInc(n))
		return err
	}); err != nil {
		t.Fatalf("emit test.inc: %v", err)
	}
	return id
}
