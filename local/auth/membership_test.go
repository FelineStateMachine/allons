package auth

import "testing"

// The five conflict rules of DESIGN.md §9.3, one test each, quoting the rule
// they cover. They are the reason membership is not plain LWW, so each one is
// worth failing loudly.

func grantRec(id byte, issuer, subject SubjectKey, role Role, hlc, notBefore, notAfter HLC) Record {
	return Record{
		OpID:      testOpID(id),
		Kind:      KindGrant,
		Seq:       2,
		HLC:       hlc,
		Issuer:    issuer,
		Subject:   subject,
		Role:      role,
		NotBefore: notBefore,
		NotAfter:  notAfter,
	}
}

func genesisRec(id byte, owner SubjectKey, hlc HLC) Record {
	r := grantRec(id, owner, owner, RoleOwner, hlc, 0, 0)
	r.Seq = 1 // the self-signed founding grant is operation 1
	return r
}

func revokeRec(id byte, issuer, subject SubjectKey, hlc, effective HLC) Record {
	return Record{
		OpID:      testOpID(id),
		Kind:      KindRevoke,
		Seq:       3,
		HLC:       hlc,
		Issuer:    issuer,
		Subject:   subject,
		Effective: effective,
	}
}

func transferRec(id byte, from, to SubjectKey, hlc HLC) Record {
	return Record{
		OpID:    testOpID(id),
		Kind:    KindTransferOwner,
		Seq:     4,
		HLC:     hlc,
		Issuer:  from,
		Subject: to,
		Role:    RoleOwner,
	}
}

// Rule 1. "Revoke beats grant at any HLC ≤ the revoke's `effective_hlc`.
// Concurrent grant+revoke ⇒ revoked."
func TestRule1RevokeBeatsGrant(t *testing.T) {
	_, owner := testKey(1)
	_, mallory := testKey(2)

	recs := []Record{
		genesisRec(1, owner, 10),
		grantRec(2, owner, mallory, RoleEditor, 100, 0, 0),
		// The stolen laptop: revoked at T+1h with effective_hlc = T.
		revokeRec(3, owner, mallory, 500, 100),
	}

	if role, ok := RoleAt(recs, mallory, 90); !ok || role != RoleEditor {
		t.Fatalf("before the effective HLC: got (%s,%v), want editor", role, ok)
	}
	if _, ok := RoleAt(recs, mallory, 100); ok {
		t.Fatal("a grant authored at the revocation's effective HLC survived it")
	}
	if _, ok := RoleAt(recs, mallory, 400); ok {
		t.Fatal("the revocation did not beat the grant")
	}
	if !RevokedAt(recs, mallory, 100) {
		t.Fatal("RevokedAt disagrees with RoleAt at the effective HLC")
	}
	if RevokedAt(recs, mallory, 99) {
		t.Fatal("the revocation reached back before its effective HLC")
	}
}

// Rule 1, the other half: a grant authored after the revocation re-admits.
// Without this, a revocation aimed at the wrong key is permanent and there is
// no way back for whoever it hit.
func TestRule1LaterGrantReadmits(t *testing.T) {
	_, owner := testKey(1)
	_, dana := testKey(2)

	recs := []Record{
		genesisRec(1, owner, 10),
		grantRec(2, owner, dana, RoleEditor, 100, 0, 0),
		revokeRec(3, owner, dana, 500, 100),
		grantRec(4, owner, dana, RoleReader, 600, 0, 0),
	}
	role, ok := RoleAt(recs, dana, 700)
	if !ok || role != RoleReader {
		t.Fatalf("after re-admission: got (%s,%v), want reader", role, ok)
	}
	if RevokedAt(recs, dana, 700) {
		t.Fatal("still revoked after a later grant")
	}
}

// Rule 2. "Lower role wins on concurrent grants to the same subject."
//
// Concurrency is only decidable here for grants that share an HLC; see the
// comment on RoleAt for what that costs and why the alternative is worse.
func TestRule2LowerRoleWinsOnConcurrentGrants(t *testing.T) {
	_, owner := testKey(1)
	_, alice := testKey(2)
	_, other := testKey(3)
	_, dana := testKey(4)

	recs := []Record{
		genesisRec(1, owner, 10),
		grantRec(2, alice, dana, RoleAdmin, 100, 0, 0),
		grantRec(3, other, dana, RoleReader, 100, 0, 0),
	}
	role, ok := RoleAt(recs, dana, 200)
	if !ok || role != RoleReader {
		t.Fatalf("concurrent admin+reader: got (%s,%v), want reader", role, ok)
	}

	// And the ordinary case is not broken by it: a promotion authored later
	// takes effect, or nobody could ever be promoted after enrolling.
	recs = append(recs, grantRec(4, alice, dana, RoleEditor, 300, 0, 0))
	role, ok = RoleAt(recs, dana, 400)
	if !ok || role != RoleEditor {
		t.Fatalf("after a later promotion: got (%s,%v), want editor", role, ok)
	}
}

// Rule 3. "Ownership is a chain … Two concurrent transfers fork the chain;
// resolution is (longest chain, then lowest `op_id`)."
func TestRule3OwnershipIsAChain(t *testing.T) {
	_, alice := testKey(1)
	_, bob := testKey(2)
	_, carol := testKey(3)

	recs := []Record{genesisRec(1, alice, 10)}
	if o := ResolveOwner(recs, 100); !o.Found || o.Owner != alice || o.Forked {
		t.Fatalf("genesis owner: got %+v, want alice, unforked", o)
	}

	recs = append(recs, transferRec(2, alice, bob, 50))
	o := ResolveOwner(recs, 100)
	if !o.Found || o.Owner != bob || len(o.Chain) != 1 {
		t.Fatalf("after one transfer: got owner %s chain %d, want bob with one link", o.Owner.Short(), len(o.Chain))
	}
	// As of an HLC before the transfer, alice still owns it: every answer here
	// is as of an HLC, which is what makes a forwarded operation checkable.
	if o := ResolveOwner(recs, 40); o.Owner != alice {
		t.Fatal("a transfer applied retroactively")
	}

	// Two concurrent transfers out of alice. The longer chain wins.
	recs = append(recs,
		transferRec(3, alice, carol, 60),
		transferRec(4, bob, carol, 70),
	)
	o = ResolveOwner(recs, 100)
	if !o.Forked {
		t.Fatal("two transfers out of one owner did not report a fork")
	}
	if len(o.Chain) != 2 || o.Owner != carol {
		t.Fatalf("longest chain: got owner %s over %d links, want carol over 2", o.Owner.Short(), len(o.Chain))
	}
	if len(o.Claimants) != 1 {
		t.Fatalf("both branches end at carol, so there is one claimant, got %d", len(o.Claimants))
	}
}

func TestRule3ForkTieBreaksOnLowestOpID(t *testing.T) {
	_, alice := testKey(1)
	_, bob := testKey(2)
	_, carol := testKey(3)

	// Two chains of equal length out of alice. testOpID(1) < testOpID(9) as
	// byte strings, so bob's transfer wins the tie.
	low := transferRec(1, alice, bob, 50)
	high := transferRec(9, alice, carol, 60)
	if string(low.OpID[:]) >= string(high.OpID[:]) {
		t.Fatal("fixture: expected testOpID(1) to sort below testOpID(9)")
	}

	o := ResolveOwner([]Record{genesisRec(5, alice, 10), high, low}, 100)
	if !o.Forked {
		t.Fatal("no fork reported")
	}
	if o.Owner != bob {
		t.Fatalf("tie-break: got %s, want the lowest op_id's branch (bob)", o.Owner.Short())
	}
	if len(o.Claimants) != 2 {
		t.Fatalf("two live chains, two claimants, got %d", len(o.Claimants))
	}
}

// Rule 4. "Admins cannot revoke the owner. Enforced structurally in the
// policy." Enforced in the rules as well: an owner locked out by an admin is a
// state with nobody left who may repair it.
func TestRule4AdminsCannotRevokeTheOwner(t *testing.T) {
	_, owner := testKey(1)
	_, admin := testKey(2)

	recs := []Record{
		genesisRec(1, owner, 10),
		grantRec(2, owner, admin, RoleAdmin, 20, 0, 0),
		revokeRec(3, admin, owner, 100, 100),
	}
	if RevokedAt(recs, owner, 200) {
		t.Fatal("an admin revoked the owner")
	}
	if role, ok := RoleAt(recs, owner, 200); !ok || role != RoleOwner {
		t.Fatalf("owner after an admin's revocation: got (%s,%v), want owner", role, ok)
	}

	// The owner may stand down: the rule is about who else may push.
	recs = append(recs, revokeRec(4, owner, owner, 300, 300))
	if !RevokedAt(recs, owner, 400) {
		t.Fatal("the owner could not revoke itself")
	}
}

// Rule 5. "Expiry is evaluated at op HLC, not wall clock. A capability that
// expired yesterday still validates ops authored the day before."
//
// This is the property that makes a forwarded operation verifiable after its
// author disconnects (§9.2), so the test is written the way the failure would
// present: an operation from inside the window, judged from far outside it.
func TestRule5ExpiryIsAtOpHLC(t *testing.T) {
	_, owner := testKey(1)
	_, dana := testKey(2)

	recs := []Record{
		genesisRec(1, owner, 10),
		grantRec(2, owner, dana, RoleEditor, 100, 100, 200),
	}
	if _, ok := RoleAt(recs, dana, 99); ok {
		t.Fatal("a grant applied before its not_before")
	}
	if role, ok := RoleAt(recs, dana, 199); !ok || role != RoleEditor {
		t.Fatalf("inside the window: got (%s,%v), want editor", role, ok)
	}
	if _, ok := RoleAt(recs, dana, 200); ok {
		t.Fatal("the window is half-open, so not_after itself is outside it")
	}
	if _, ok := RoleAt(recs, dana, 100_000); ok {
		t.Fatal("a long-expired grant still authorized")
	}

	// The sentence from DESIGN, as a test: the same records, asked about an
	// operation authored inside the window, still say yes however late the
	// question is asked. There is no "now" to pass, which is the enforcement.
	if role, ok := RoleAt(recs, dana, 150); !ok || role != RoleEditor {
		t.Fatalf("an operation authored inside the window stopped verifying: (%s,%v)", role, ok)
	}
}

func TestRotationInheritsTheOldKeysRole(t *testing.T) {
	_, owner := testKey(1)
	_, oldKey := testKey(2)
	_, newKey := testKey(3)

	recs := []Record{
		genesisRec(1, owner, 10),
		grantRec(2, owner, oldKey, RoleEditor, 100, 0, 0),
		{OpID: testOpID(3), Kind: KindRotate, Seq: 1, HLC: 200, Issuer: newKey, From: oldKey, Subject: newKey},
	}
	if role, ok := RoleAt(recs, newKey, 300); !ok || role != RoleEditor {
		t.Fatalf("after rotation: got (%s,%v), want editor", role, ok)
	}
	// Before the rotation the new key is nobody. "Rotation must not break the
	// verifiability of operations the old key already signed" cuts both ways:
	// the new key does not retroactively become the author of the old one's.
	if _, ok := RoleAt(recs, newKey, 150); ok {
		t.Fatal("the new key held authority before the rotation")
	}
	// A key revoked before it rotated passes nothing on.
	recs = append(recs, revokeRec(4, owner, oldKey, 190, 150))
	if _, ok := RoleAt(recs, newKey, 300); ok {
		t.Fatal("a revoked key's authority survived a rotation")
	}
}

func TestRetireIsNotRevoke(t *testing.T) {
	_, owner := testKey(1)
	_, dana := testKey(2)

	recs := []Record{
		genesisRec(1, owner, 10),
		grantRec(2, owner, dana, RoleEditor, 100, 0, 0),
		{OpID: testOpID(3), Kind: KindRetire, HLC: 300, Issuer: dana, Subject: dana, Effective: 300},
	}
	if !RetiredAt(recs, dana, 300) {
		t.Fatal("the retirement did not take effect")
	}
	// A retired device left; it was not expelled, so its operations stand.
	if RevokedAt(recs, dana, 400) {
		t.Fatal("a retirement was read as a revocation")
	}
	if role, ok := RoleAt(recs, dana, 400); !ok || role != RoleEditor {
		t.Fatalf("a retirement removed a role: (%s,%v)", role, ok)
	}
}

func TestSnapshotIsAMembershipView(t *testing.T) {
	_, owner := testKey(1)
	var v MembershipView = NewSnapshot(42, genesisRec(1, owner, 10))
	if role, ok := v.RoleAt(owner, 100); !ok || role != RoleOwner {
		t.Fatalf("got (%s,%v), want owner", role, ok)
	}
	if v.EpochFloor() != 42 {
		t.Fatalf("epoch floor: got %d, want 42", v.EpochFloor())
	}
	if v.RevokedAt(owner, 100) {
		t.Fatal("an unrevoked owner reported revoked")
	}
}
