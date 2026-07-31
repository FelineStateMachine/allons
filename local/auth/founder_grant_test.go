package auth

import "testing"

// A workspace's founder must be able to admit somebody.
//
// This is the whole point of the milestone and it is worth its own file,
// because the way it broke is subtle. Decision 3 says a workspace is founded by
// a *self-signed* grant at operation 1 — the root of a trust chain is
// self-signed by construction. The founder's only certificate is therefore
// self-signed, and it stays self-signed forever: nobody outranks the owner, so
// nobody can ever issue it a different one.
//
// So "the carried certificate is self-signed" is not the same question as "this
// operation is founding a workspace", even though at operation 1 the two
// coincide. Reading the first as the second forbids every grant the owner will
// ever issue, for the reason that it is not operation 1 — and the workspace can
// never gain a second member.
//
// What distinguishes them is the subject. A founding grant names its own
// author; an owner admitting somebody names a different replica. The authority
// for the second comes from the membership view, not from the certificate, so
// nothing is taken on trust that was not before: a replica that self-signs a
// certificate claiming Owner and grants a third party still resolves to
// whatever role the *view* holds for it, which for a stranger is none.
func TestTheFounderCanAdmitSomebodyElse(t *testing.T) {
	t.Parallel()

	founderPriv, founder := testKey(1)
	_, joiner := testKey(2)

	// Exactly what founding produces: the owner's self-signed capability.
	founderCert := testCert(t, founderPriv, founder, RoleOwner, 0, 0)
	if !founderCert.SelfSigned() {
		t.Fatal("the founder's own certificate is not self-signed; this test is not testing what it thinks")
	}

	// The workspace as it stands after founding: the owner is a member, by way
	// of the founding operation itself.
	view := NewSnapshot(0, founderRecord(t, founder, founderCert))

	// Operation 2: the owner admits a second device as an editor.
	op, payload := grantOp(t, founder, founderCert, joiner, RoleEditor, 2, 10)

	d := Authorize(DefaultPolicy{}, op, payload, view)
	if d.Disposition != Admit {
		t.Fatalf("the owner could not admit anybody: %v: %s\n"+
			"A founder's certificate is self-signed for its whole life, so treating "+
			"\"self-signed\" as \"founding\" forbids every grant the owner will ever issue "+
			"and the workspace can never gain a second member.",
			d.Disposition, d.Reason)
	}
}

// The narrowing must not open the door it was holding shut.
//
// A self-signed certificate confers nothing by itself. A replica that has never
// been admitted can mint one naming any role it likes, so if that were enough
// to authorize a grant, anyone could write themselves into a workspace by
// forging a certificate for a stranger.
func TestASelfSignedCertificateStillConfersNothingOnAStranger(t *testing.T) {
	t.Parallel()

	strangerPriv, stranger := testKey(3)
	_, victim := testKey(4)

	// A stranger's self-flattering certificate: Owner, signed by nobody but itself.
	strangerCert := testCert(t, strangerPriv, stranger, RoleOwner, 0, 0)

	// A workspace the stranger is not a member of.
	founderPriv, founder := testKey(1)
	founderCert := testCert(t, founderPriv, founder, RoleOwner, 0, 0)
	view := NewSnapshot(0, founderRecord(t, founder, founderCert))

	// Not operation 1, and it names somebody other than its author — so it is
	// not a founding grant, and the stranger's authority must come from the view.
	op, payload := grantOp(t, stranger, strangerCert, victim, RoleEditor, 2, 10)

	d := Authorize(DefaultPolicy{}, op, payload, view)
	if d.Disposition == Admit {
		t.Fatal("a stranger admitted somebody by signing its own certificate — " +
			"a self-signed certificate is a claim, and authority comes from the membership view")
	}
}

// founderRecord is the founding operation as the membership view sees it: a
// self-signed grant naming its own author, at operation 1.
func founderRecord(t *testing.T, founder SubjectKey, cert Cert) Record {
	t.Helper()
	h, payload := grantOp(t, founder, cert, founder, RoleOwner, 1, 0)
	r, err := RecordOf(h, payload)
	if err != nil {
		t.Fatalf("RecordOf: %v", err)
	}
	return r
}
