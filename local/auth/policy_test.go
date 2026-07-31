package auth

import (
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
)

func testHeader(kind string, replica ReplicaID, seq uint64, hlc HLC) oplog.Header {
	var id OpID
	id[0], id[1], id[2] = byte(seq), byte(hlc), replica[0]
	return oplog.Header{
		OpID:        id,
		WorkspaceID: testWorkspace(0),
		ReplicaID:   replica,
		Seq:         seq,
		HLC:         hlc,
		Kind:        kind,
	}
}

// grantOp builds a grant operation authored by `author`, who presents
// `authorCert` as the capability it is exercising. Who signed that certificate
// is the whole question in these tests — a certificate the author signed for
// itself is the self-signed root, and anything else is a link in a chain — so
// it is built by the caller and passed in.
func grantOp(t *testing.T, author SubjectKey, authorCert Cert,
	subject SubjectKey, role Role, seq uint64, hlc HLC) (oplog.Header, []byte) {
	t.Helper()
	g := Grant{Subject: subject, SubjectUser: testUser(2), Role: role, IssuerCert: authorCert.Marshal()}
	return testHeader(KindGrant, author, seq, hlc), g.Marshal()
}

// ── the default policy ──────────────────────────────────────────────────────

func TestDefaultPolicy(t *testing.T) {
	_, alice := testKey(1)
	ws := testWorkspace(0)

	cases := []struct {
		role  Role
		kind  string
		allow bool
	}{
		// "readers may emit nothing"
		{RoleReader, "notes.update", false},
		{RoleReader, KindGrant, false},
		// "editors may emit any kind not prefixed auth."
		{RoleEditor, "notes.update", true},
		{RoleEditor, KindGrant, false},
		// "admins may emit auth.* except auth.transfer_owner"
		{RoleAdmin, KindGrant, true},
		{RoleAdmin, KindRevoke, true},
		{RoleAdmin, KindTransferOwner, false},
		// "owner only for that" — and everything below it
		{RoleOwner, KindTransferOwner, true},
		{RoleOwner, "notes.update", true},
		// The reserved namespaces, which §3.3's sentence predates.
		{RoleEditor, "policy.limits", false},
		{RoleEditor, "epoch.cut", false},
		{RoleAdmin, "policy.limits", true},
		// §9.5's enrollment, which is authorized by an invitation and not by a
		// role.
		{RoleReader, KindEnroll, true},
	}
	for _, c := range cases {
		a := Actor{ReplicaID: alice, Role: c.role, Workspace: ws}
		err := DefaultPolicy{}.Allow(a, testHeader(c.kind, alice, 1, 100), nil)
		if (err == nil) != c.allow {
			t.Errorf("%s emitting %s: err = %v, want allowed = %v", c.role, c.kind, err, c.allow)
		}
	}
}

func TestDefaultPolicyRefusesAnotherWorkspace(t *testing.T) {
	_, alice := testKey(1)
	a := Actor{ReplicaID: alice, Role: RoleOwner, Workspace: testWorkspace(9)}
	err := DefaultPolicy{}.Allow(a, testHeader("notes.update", alice, 1, 100), nil)
	if err == nil {
		t.Fatal("a capability from another workspace was accepted")
	}
	// Structural: no operation that arrives later makes a capability held
	// somewhere else apply here.
	d := decide(DefaultPolicy{}, a, testHeader("notes.update", alice, 1, 100), NewSnapshot(0))
	if d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}
}

// ── the three dispositions ──────────────────────────────────────────────────

func TestAuthorizeQuarantinesAnUnknownAuthor(t *testing.T) {
	_, owner := testKey(1)
	_, stranger := testKey(7)
	m := NewSnapshot(0, genesisRec(1, owner, 10))

	d := Authorize(nil, testHeader("notes.update", stranger, 1, 100), nil, m)
	if d.Disposition != Quarantine {
		t.Fatalf("got %s, want quarantine — the grant may still be in flight", d)
	}
	if !strings.Contains(d.Reason, "may not have arrived") {
		t.Fatalf("reason %q does not say why it is provisional", d.Reason)
	}
}

func TestAuthorizeQuarantinesARevokedAuthor(t *testing.T) {
	_, owner := testKey(1)
	_, mallory := testKey(2)
	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, mallory, RoleEditor, 20, 0, 0),
		revokeRec(3, owner, mallory, 500, 100),
	)
	// §9.4 marks exactly these applied=0 and keeps them for audit.
	if d := Authorize(nil, testHeader("notes.update", mallory, 5, 150), nil, m); d.Disposition != Quarantine {
		t.Fatalf("got %s, want quarantine", d)
	}
	// And an operation from before the effective HLC is still fine, which is
	// the whole of §9.4's retroactive boundary.
	if d := Authorize(nil, testHeader("notes.update", mallory, 4, 90), nil, m); d.Disposition != Admit {
		t.Fatalf("got %s, want admit for an operation below effective_hlc", d)
	}
}

func TestAuthorizeQuarantinesARoleTooLow(t *testing.T) {
	_, owner := testKey(1)
	_, reader := testKey(2)
	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, reader, RoleReader, 20, 0, 0),
	)
	d := Authorize(nil, testHeader("notes.update", reader, 1, 100), nil, m)
	if d.Disposition != Quarantine {
		// Provisional on purpose: a promotion authored before this operation
		// may not have reached us yet.
		t.Fatalf("got %s, want quarantine", d)
	}
}

func TestAuthorizeForbidsAMalformedPayload(t *testing.T) {
	_, owner := testKey(1)
	m := NewSnapshot(0, genesisRec(1, owner, 10))
	d := Authorize(nil, testHeader(KindGrant, owner, 2, 100), []byte{0xff, 0xff}, m)
	if d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid — malformed bytes do not become well-formed later", d)
	}
}

// ── the self-signed genesis grant ───────────────────────────────────────────

func TestGenesisGrantAcceptedAtSeqOne(t *testing.T) {
	priv, alice := testKey(1)
	h, payload := grantOp(t, alice, testCert(t, priv, alice, RoleOwner, 0, 0), alice, RoleOwner, 1, 100)

	d := Authorize(nil, h, payload, NewSnapshot(0))
	if d.Disposition != Admit {
		t.Fatalf("got %s, want admit: a workspace's first owner is a self-signed grant as operation 1", d)
	}
	if d.Actor.Role != RoleOwner || d.Actor.ReplicaID != alice {
		t.Fatalf("actor %+v, want alice as owner", d.Actor)
	}
}

func TestGenesisGrantRejectedAtSeqTwo(t *testing.T) {
	priv, alice := testKey(1)
	h, payload := grantOp(t, alice, testCert(t, priv, alice, RoleOwner, 0, 0), alice, RoleOwner, 2, 100)

	d := Authorize(nil, h, payload, NewSnapshot(0))
	if d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid: operation 2 cannot found a workspace", d)
	}
	if !strings.Contains(d.Reason, "operation 1") {
		t.Fatalf("reason %q does not name the rule", d.Reason)
	}
}

func TestGenesisGrantRejectedWhenAuthorIsNotSubject(t *testing.T) {
	priv, alice := testKey(1)
	_, bob := testKey(2)
	// A self-signed certificate, operation 1, but granting somebody else: the
	// root of a chain confers on itself or it is not a root.
	h, payload := grantOp(t, alice, testCert(t, priv, alice, RoleOwner, 0, 0), bob, RoleOwner, 1, 100)

	// Not admitted is the property. The *disposition* is quarantine rather than
	// forbid, and that is deliberate.
	//
	// This operation is not a founding grant — founding names its own author —
	// so it is an ordinary grant from an author who currently holds no
	// capability, and decision 1's rule is that a failure depending on the
	// membership view quarantines while one depending on the operation's own
	// bytes forbids. Alice holding nothing is a fact about the view.
	//
	// It is also not academic. A later grant to Alice carrying a `not_before`
	// at or below 100 authorizes this operation retroactively — the same
	// mechanism the v0.1.0 upgrade path depends on — so forbidding it would
	// permanently refuse something that can still become legitimate, and would
	// leave a permanent gap in Alice's `contiguous_seq` for the drain to never
	// fill.
	d := Authorize(nil, h, payload, NewSnapshot(0))
	if d.Disposition == Admit {
		t.Fatalf("got %s: a self-signed grant naming somebody other than its author "+
			"founded a workspace", d)
	}
	if _, founded := NewSnapshot(0).Genesis(); founded {
		t.Fatal("the workspace reports a founder after a grant that was not admitted")
	}
}

func TestGenesisGrantQuarantinedWhenTheWorkspaceIsAlreadyFounded(t *testing.T) {
	priv, alice := testKey(1)
	_, bob := testKey(2)
	h, payload := grantOp(t, alice, testCert(t, priv, alice, RoleOwner, 0, 0), alice, RoleOwner, 1, 100)

	// A view that has already seen bob found this workspace. Two foundings is
	// §9.6's ownership fork in its simplest form, and §9.6 contains a fork
	// rather than discarding a claimant's operations.
	m := NewSnapshot(0, genesisRec(9, bob, 5))
	d := Authorize(nil, h, payload, m)
	if d.Disposition != Quarantine {
		t.Fatalf("got %s, want quarantine", d)
	}
}

func TestGenesisGrantRejectedWithABrokenCertificate(t *testing.T) {
	priv, alice := testKey(1)
	cert := testCert(t, priv, alice, RoleOwner, 0, 0)
	cert.Signature[0] ^= 1
	g := Grant{Subject: alice, Role: RoleOwner, IssuerCert: cert.Marshal()}

	d := Authorize(nil, testHeader(KindGrant, alice, 1, 100), g.Marshal(), NewSnapshot(0))
	if d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}
}

// ── grants down the chain ───────────────────────────────────────────────────

func TestGrantByAnAdminIsAdmitted(t *testing.T) {
	ownerPriv, owner := testKey(1)
	_, admin := testKey(2)
	_, dana := testKey(3)

	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, admin, RoleAdmin, 20, 0, 0),
	)
	// The admin's certificate is signed by the owner: one link down the chain.
	h, payload := grantOp(t, admin, testCert(t, ownerPriv, admin, RoleAdmin, 0, 0), dana, RoleEditor, 5, 100)
	if d := Authorize(nil, h, payload, m); d.Disposition != Admit {
		t.Fatalf("got %s, want admit", d)
	}
}

func TestGrantAboveTheIssuersRoleIsQuarantined(t *testing.T) {
	ownerPriv, owner := testKey(1)
	_, admin := testKey(2)
	_, dana := testKey(3)

	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, admin, RoleAdmin, 20, 0, 0),
	)
	// The certificate says admin and the grant confers owner: caught from the
	// bytes, so it is final.
	cert := testCert(t, ownerPriv, admin, RoleAdmin, 0, 0)
	g := Grant{Subject: dana, Role: RoleOwner, IssuerCert: cert.Marshal()}
	d := Authorize(nil, testHeader(KindGrant, admin, 5, 100), g.Marshal(), m)
	if d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}

	// Where the certificate agrees but the view does not, the answer is
	// provisional: the issuer's own promotion may still be in flight.
	cert = testCert(t, ownerPriv, admin, RoleOwner, 0, 0)
	g = Grant{Subject: dana, Role: RoleOwner, IssuerCert: cert.Marshal()}
	d = Authorize(nil, testHeader(KindGrant, admin, 6, 100), g.Marshal(), m)
	if d.Disposition != Quarantine {
		t.Fatalf("got %s, want quarantine", d)
	}
}

func TestGrantWithAnExpiredCertificateIsForbidden(t *testing.T) {
	ownerPriv, owner := testKey(1)
	_, admin := testKey(2)
	_, dana := testKey(3)

	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, admin, RoleAdmin, 20, 0, 0),
	)
	// The certificate covers [0,50) and the operation claims HLC 100. Rule 5
	// is about the operation's HLC, and this operation's own HLC is outside
	// its own certificate — a contradiction in the bytes, not a stale view.
	cert := testCert(t, ownerPriv, admin, RoleAdmin, 0, 50)
	g := Grant{Subject: dana, Role: RoleEditor, IssuerCert: cert.Marshal()}
	d := Authorize(nil, testHeader(KindGrant, admin, 5, 100), g.Marshal(), m)
	if d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}

	// The same certificate authorizes an operation authored while it was live,
	// however long ago that was. This is the forwarded-op property.
	g = Grant{Subject: dana, Role: RoleEditor, IssuerCert: cert.Marshal()}
	d = Authorize(nil, testHeader(KindGrant, admin, 4, 40), g.Marshal(), m)
	if d.Disposition != Admit {
		t.Fatalf("got %s, want admit for an operation authored inside the window", d)
	}
}

func TestGrantWithSomebodyElsesCertificateIsForbidden(t *testing.T) {
	ownerPriv, owner := testKey(1)
	_, admin := testKey(2)
	_, other := testKey(4)
	_, dana := testKey(3)

	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, admin, RoleAdmin, 20, 0, 0),
		grantRec(3, owner, other, RoleAdmin, 20, 0, 0),
	)
	// A certificate for `other`, presented by `admin`.
	cert := testCert(t, ownerPriv, other, RoleAdmin, 0, 0)
	g := Grant{Subject: dana, Role: RoleEditor, IssuerCert: cert.Marshal()}
	d := Authorize(nil, testHeader(KindGrant, admin, 5, 100), g.Marshal(), m)
	if d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}
}

// ── revocation, rotation, transfer ──────────────────────────────────────────

func TestRevokeOfTheOwnerByAnAdminIsRefused(t *testing.T) {
	_, owner := testKey(1)
	_, admin := testKey(2)

	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, admin, RoleAdmin, 20, 0, 0),
	)
	v := Revoke{Subject: owner, Effective: 100, Reason: "no"}
	d := Authorize(nil, testHeader(KindRevoke, admin, 5, 200), v.Marshal(), m)
	if d.Disposition == Admit {
		t.Fatal("an admin revoked the owner")
	}
	if !strings.Contains(d.Reason, "cannot revoke the owner") {
		t.Fatalf("reason %q does not name rule 4", d.Reason)
	}
}

func TestRotationNeedsBothKeys(t *testing.T) {
	_, owner := testKey(1)
	oldPriv, oldKey := testKey(2)
	otherPriv, _ := testKey(5)
	_, newKey := testKey(3)
	ws := testWorkspace(0)

	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, oldKey, RoleAdmin, 20, 0, 0),
	)

	r := Rotate{Old: oldKey, New: newKey}
	copy(r.Proof[:], ed25519.Sign(oldPriv, r.SigningInput(ws)))
	// The envelope is signed by the new key: it is announcing itself.
	d := Authorize(nil, testHeader(KindRotate, newKey, 1, 100), r.Marshal(), m)
	if d.Disposition != Admit {
		t.Fatalf("got %s, want admit", d)
	}
	if d.Actor.ReplicaID != newKey || d.Actor.Role != RoleAdmin {
		t.Fatalf("actor %+v, want the new key at the old key's role", d.Actor)
	}

	// A proof from a third key proves nothing about the key being replaced.
	bad := Rotate{Old: oldKey, New: newKey}
	copy(bad.Proof[:], ed25519.Sign(otherPriv, bad.SigningInput(ws)))
	if d := Authorize(nil, testHeader(KindRotate, newKey, 1, 100), bad.Marshal(), m); d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}

	// And the envelope must be the new key's.
	if d := Authorize(nil, testHeader(KindRotate, oldKey, 1, 100), r.Marshal(), m); d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}
}

func TestTransferNeedsTheOwnersDetachedSignature(t *testing.T) {
	ownerPriv, owner := testKey(1)
	_, bob := testKey(2)
	ws := testWorkspace(0)

	m := NewSnapshot(0, genesisRec(1, owner, 10))
	tr := Transfer{NewOwner: bob}
	copy(tr.PrevOwnerSig[:], ed25519.Sign(ownerPriv, tr.SigningInput(ws, owner)))
	if d := Authorize(nil, testHeader(KindTransferOwner, owner, 5, 100), tr.Marshal(), m); d.Disposition != Admit {
		t.Fatalf("got %s, want admit", d)
	}

	// Missing or foreign signature: the chain link is not checkable, and a
	// chain of unverifiable links is what §9.6 exists to avoid compounding.
	empty := Transfer{NewOwner: bob}
	if d := Authorize(nil, testHeader(KindTransferOwner, owner, 5, 100), empty.Marshal(), m); d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}

	// An admin cannot transfer ownership at all (§3.3: "owner only for that").
	adminPriv, admin := testKey(3)
	m2 := NewSnapshot(0, genesisRec(1, owner, 10), grantRec(2, owner, admin, RoleAdmin, 20, 0, 0))
	tr2 := Transfer{NewOwner: bob}
	copy(tr2.PrevOwnerSig[:], ed25519.Sign(adminPriv, tr2.SigningInput(ws, admin)))
	if d := Authorize(nil, testHeader(KindTransferOwner, admin, 5, 100), tr2.Marshal(), m2); d.Disposition == Admit {
		t.Fatal("an admin transferred ownership")
	}
}

func TestForkResolvedMustBeSignedByTheWinnerItNames(t *testing.T) {
	_, owner := testKey(1)
	_, bob := testKey(2)
	m := NewSnapshot(0, genesisRec(1, owner, 10))

	f := ForkResolved{Owner: owner}
	if d := Authorize(nil, testHeader(KindForkResolved, owner, 5, 100), f.Marshal(), m); d.Disposition != Admit {
		t.Fatalf("got %s, want admit", d)
	}
	f = ForkResolved{Owner: bob}
	if d := Authorize(nil, testHeader(KindForkResolved, owner, 5, 100), f.Marshal(), m); d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}
}

func TestSelfRetirementNeedsNoPrivilege(t *testing.T) {
	_, owner := testKey(1)
	_, reader := testKey(2)
	m := NewSnapshot(0,
		genesisRec(1, owner, 10),
		grantRec(2, owner, reader, RoleReader, 20, 0, 0),
	)
	self := Retire{Subject: reader, Effective: 100}
	if d := Authorize(nil, testHeader(KindRetire, reader, 5, 100), self.Marshal(), m); d.Disposition != Admit {
		t.Fatalf("got %s, want admit: a device may say it is not coming back", d)
	}
	other := Retire{Subject: owner, Effective: 100}
	if d := Authorize(nil, testHeader(KindRetire, reader, 5, 100), other.Marshal(), m); d.Disposition == Admit {
		t.Fatal("a reader retired somebody else")
	}
}

func TestZeroDecisionIsQuarantine(t *testing.T) {
	// The property the whole three-valued answer rests on: the value a caller
	// gets by forgetting to set one is the one that is never wrong, only
	// costly. Same reason local.Touched's zero value means "recompute
	// everything".
	var d Decision
	if d.Disposition != Quarantine {
		t.Fatalf("the zero Decision is %s, want quarantine", d.Disposition)
	}
}

func TestAuthorizeWithNoViewQuarantines(t *testing.T) {
	_, alice := testKey(1)
	if d := Authorize(nil, testHeader("notes.update", alice, 1, 100), nil, nil); d.Disposition != Quarantine {
		t.Fatalf("got %s, want quarantine", d)
	}
}
