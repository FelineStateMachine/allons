package auth

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

// ── fixtures ────────────────────────────────────────────────────────────────

// testKey returns a deterministic keypair. Deterministic because a test that
// fails only sometimes is a test nobody trusts, and because the golden vectors
// below have to be reproducible on every machine forever.
func testKey(n byte) (ed25519.PrivateKey, SubjectKey) {
	priv := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{n}, ed25519.SeedSize))
	return priv, SubjectKey(priv.Public().(ed25519.PublicKey))
}

func testWorkspace(n byte) WorkspaceID {
	var ws WorkspaceID
	for i := range ws {
		ws[i] = byte(i) + n
	}
	return ws
}

func testOpID(n byte) OpID {
	var id OpID
	for i := range id {
		id[i] = byte(i)*3 + n
	}
	return id
}

func testUser(n byte) UserID {
	var u UserID
	for i := range u {
		u[i] = byte(i)*5 + n
	}
	return u
}

// ── the golden vector ───────────────────────────────────────────────────────

// goldenGrantHex is the encoding of goldenGrant, written out literally.
//
// CHANGING THIS CONSTANT CHANGES WHAT EVERY `auth.grant` IN THE FIELD MEANS.
// It is not a snapshot to re-record when the encoder changes; it is the
// encoder's specification, and DESIGN.md §10.2 forbids reusing a kind string
// with changed payload semantics. If this test fails, the change that broke it
// needs a new kind, not a fix here.
//
// Read left to right:
//
//	0a 20 <32B>      field 1 subject_replica
//	12 20 <32B>      field 2 subject_user
//	18 02            field 3 role       = admin (2)
//	20 c0 c4 07      field 4 not_before = 123456
//	28 a0 9b 08      field 5 not_after  = 134560
//	32 08 <8B>       field 6 issuer_cert (a stand-in, not a real Cert)
const goldenGrantHex = "0a20404142434445464748494a4b4c4d4e4f505152535455565758595a5b5c5d5e5f" +
	"122000050a0f14191e23282d32373c41464b50555a5f64696e73787d82878c91969b" +
	"1802" +
	"20c0c407" +
	"28a09b08" +
	"3208cafebabedeadbeef"

func goldenGrant() Grant {
	var subject SubjectKey
	for i := range subject {
		subject[i] = byte(0x40 + i)
	}
	var user UserID
	for i := range user {
		user[i] = byte(i * 5)
	}
	return Grant{
		Subject:     subject,
		SubjectUser: user,
		Role:        RoleAdmin,
		NotBefore:   123_456,
		NotAfter:    134_560,
		IssuerCert:  []byte{0xca, 0xfe, 0xba, 0xbe, 0xde, 0xad, 0xbe, 0xef},
	}
}

func TestGoldenGrantEncoding(t *testing.T) {
	got := hex.EncodeToString(goldenGrant().Marshal())
	if got != goldenGrantHex {
		t.Fatalf("the auth.grant encoding changed.\n got %s\nwant %s\n\n"+
			"This is a frozen wire format (DESIGN.md §10.2). If the change is "+
			"deliberate it needs a new kind, not a new golden vector.", got, goldenGrantHex)
	}
}

// ── round trips ─────────────────────────────────────────────────────────────

// payload is one of the seven, plus the two formats that are not operations.
// The interface exists only so one table can drive every round-trip check;
// nothing in the package needs it.
type payload struct {
	name    string
	encode  func() []byte
	decode  func([]byte) (any, error)
	subject any
}

func allPayloads(t *testing.T) []payload {
	t.Helper()
	_, alice := testKey(1)
	_, bob := testKey(2)
	user := testUser(7)

	grant := goldenGrant()
	revoke := Revoke{Subject: alice, Effective: 987_654_321, Reason: "laptop stolen at the airport"}
	retire := Retire{Subject: bob, Effective: 42}
	rotate := Rotate{Old: alice, New: bob}
	for i := range rotate.Proof {
		rotate.Proof[i] = byte(i)
	}
	transfer := Transfer{NewOwner: bob}
	for i := range transfer.PrevOwnerSig {
		transfer.PrevOwnerSig[i] = byte(255 - i)
	}
	enroll := Enroll{InviteID: NewInviteID(alice), ReplicaID: bob, UserID: user}
	for i := range enroll.InviteSig {
		enroll.InviteSig[i] = byte(i * 2)
	}
	fork := ForkResolved{Owner: alice, ChainHead: testOpID(3)}

	priv, _ := testKey(9)
	cert := Cert{
		Workspace:   testWorkspace(1),
		Subject:     alice,
		SubjectUser: user,
		Role:        RoleOwner,
		NotBefore:   10,
		NotAfter:    0,
	}
	if err := cert.Sign(priv); err != nil {
		t.Fatalf("sign the certificate: %v", err)
	}
	invite := Invite{
		Workspace:  testWorkspace(2),
		ID:         NewInviteID(bob),
		Pub:        bob,
		Role:       RoleEditor,
		NotAfter:   777,
		IssuerCert: cert.Marshal(),
		MaxUses:    3,
		Ticket:     "node:relay.example/abc",
	}
	for i := range invite.AdminSig {
		invite.AdminSig[i] = byte(i + 3)
	}

	return []payload{
		{"grant", grant.Marshal, func(b []byte) (any, error) { return UnmarshalGrant(b) }, grant},
		{"revoke", revoke.Marshal, func(b []byte) (any, error) { return UnmarshalRevoke(b) }, revoke},
		{"retire", retire.Marshal, func(b []byte) (any, error) { return UnmarshalRetire(b) }, retire},
		{"rotate", rotate.Marshal, func(b []byte) (any, error) { return UnmarshalRotate(b) }, rotate},
		{"transfer", transfer.Marshal, func(b []byte) (any, error) { return UnmarshalTransfer(b) }, transfer},
		{"enroll", enroll.Marshal, func(b []byte) (any, error) { return UnmarshalEnroll(b) }, enroll},
		{"fork_resolved", fork.Marshal, func(b []byte) (any, error) { return UnmarshalForkResolved(b) }, fork},
		{"cert", cert.Marshal, func(b []byte) (any, error) { return UnmarshalCert(b) }, cert},
		{"invite", invite.Marshal, func(b []byte) (any, error) { return UnmarshalInvite(b) }, invite},
	}
}

func TestRoundTrip(t *testing.T) {
	for _, p := range allPayloads(t) {
		t.Run(p.name, func(t *testing.T) {
			got, err := p.decode(p.encode())
			if err != nil {
				t.Fatalf("decode: %v", err)
			}
			if !equalPayload(got, p.subject) {
				t.Fatalf("round trip changed the value\n got %+v\nwant %+v", got, p.subject)
			}
		})
	}
}

// equalPayload compares two decoded values. The byte-slice fields (issuer_cert)
// make == unusable, so the comparison goes through the encoding — which is
// exact, because the encoding is unique.
func equalPayload(a, b any) bool {
	ae, aok := a.(interface{ Marshal() []byte })
	be, bok := b.(interface{ Marshal() []byte })
	if !aok || !bok {
		return false
	}
	return bytes.Equal(ae.Marshal(), be.Marshal())
}

func TestDecodeRejectsTruncation(t *testing.T) {
	for _, p := range allPayloads(t) {
		t.Run(p.name, func(t *testing.T) {
			full := p.encode()
			for n := len(full) - 1; n > 0; n-- {
				if _, err := p.decode(full[:n]); err == nil {
					t.Fatalf("%d of %d bytes decoded as a whole %s", n, len(full), p.name)
				} else if !errors.Is(err, ErrMalformed) {
					t.Fatalf("truncation at %d gave %v, want ErrMalformed", n, err)
				}
			}
		})
	}
}

func TestDecodeRejectsTrailingGarbage(t *testing.T) {
	junk := map[string][]byte{
		// A repeat of field 1: well-formed protobuf, out of ascending order.
		"repeated field 1": {byte(1<<3 | wireBytes), 0x00},
		// A field number this message does not define.
		"unknown field 15": {byte(15<<3 | wireVarint), 0x01},
		// Not a tag at all.
		"field number zero": {0x00},
		// A dangling tag with no value.
		"truncated tag": {byte(2<<3 | wireBytes)},
	}
	for _, p := range allPayloads(t) {
		for name, tail := range junk {
			t.Run(p.name+"/"+name, func(t *testing.T) {
				b := append(p.encode(), tail...)
				if _, err := p.decode(b); err == nil {
					t.Fatalf("%s decoded with %s appended", p.name, name)
				} else if !errors.Is(err, ErrMalformed) {
					t.Fatalf("got %v, want ErrMalformed", err)
				}
			})
		}
	}
}

func TestDecodeRejectsMissingField(t *testing.T) {
	// A grant with fields 1 to 5 and no issuer_cert. Nothing is omitted by the
	// encoder, so a message missing a field was not produced by it — and
	// defaulting the absent field is how a sender chooses which checks it
	// faces.
	full := goldenGrant().Marshal()
	cut := full[:len(full)-sizeBytesField(len(goldenGrant().IssuerCert))]
	if _, err := UnmarshalGrant(cut); err == nil {
		t.Fatal("a grant with no issuer_cert decoded")
	} else if !strings.Contains(err.Error(), "missing field") {
		t.Fatalf("got %v, want a missing-field error", err)
	}
}

func TestDecodeRejectsNonMinimalVarint(t *testing.T) {
	// role = 2, spelled 0x82 0x00 instead of 0x02. Both mean two to a liberal
	// decoder, and two spellings of one message means two signatures over what
	// a reader would call the same statement.
	full := goldenGrant().Marshal()
	i := bytes.Index(full, []byte{byte(grantRole<<3 | wireVarint), 0x02})
	if i < 0 {
		t.Fatal("could not find the role field in the golden grant")
	}
	bad := append([]byte{}, full[:i+1]...)
	bad = append(bad, 0x82, 0x00)
	bad = append(bad, full[i+2:]...)
	if _, err := UnmarshalGrant(bad); err == nil {
		t.Fatal("a non-minimal varint decoded")
	} else if !strings.Contains(err.Error(), "non-minimal") {
		t.Fatalf("got %v, want a non-minimal varint error", err)
	}
}

func TestDecodeRejectsUnknownRole(t *testing.T) {
	// role = 4. A build that stored it would have to guess what it permits,
	// and guessing upward is a hole.
	full := goldenGrant().Marshal()
	i := bytes.Index(full, []byte{byte(grantRole<<3 | wireVarint), 0x02})
	bad := append([]byte{}, full...)
	bad[i+1] = 0x04
	if _, err := UnmarshalGrant(bad); err == nil {
		t.Fatal("role 4 decoded")
	} else if !errors.Is(err, ErrMalformed) {
		t.Fatalf("got %v, want ErrMalformed", err)
	}
}

func TestDecodeRejectsWrongLengthKey(t *testing.T) {
	// A 31-byte subject. Not something to left-pad: it is a message from
	// something that is not this encoder.
	r := Revoke{Effective: 1}
	full := r.Marshal()
	bad := append([]byte{byte(revokeSubject<<3 | wireBytes), 31}, make([]byte, 31)...)
	bad = append(bad, full[2+32:]...)
	if _, err := UnmarshalRevoke(bad); err == nil {
		t.Fatal("a 31-byte subject decoded")
	} else if !strings.Contains(err.Error(), "want 32") {
		t.Fatalf("got %v, want a length error naming 32", err)
	}
}

func TestDecodeBoundsReasonAndCert(t *testing.T) {
	long := Revoke{Effective: 1, Reason: strings.Repeat("x", MaxReason+1)}
	if _, err := UnmarshalRevoke(long.Marshal()); err == nil {
		t.Fatal("an over-long reason decoded")
	}
	big := Grant{IssuerCert: make([]byte, MaxCert+1)}
	if _, err := UnmarshalGrant(big.Marshal()); err == nil {
		t.Fatal("an over-long issuer_cert decoded")
	}
}

func TestUnmarshalCopiesTheCert(t *testing.T) {
	// The decoder is handed a reused read buffer on the sync path; a Grant that
	// aliased it would mutate under the reducer.
	b := goldenGrant().Marshal()
	g, err := UnmarshalGrant(b)
	if err != nil {
		t.Fatal(err)
	}
	before := append([]byte(nil), g.IssuerCert...)
	for i := range b {
		b[i] = 0
	}
	if !bytes.Equal(g.IssuerCert, before) {
		t.Fatal("the decoded issuer_cert aliased the input buffer")
	}
}

// ── the detached signatures ─────────────────────────────────────────────────

func TestRotateProofIsByTheOldKey(t *testing.T) {
	oldPriv, oldPub := testKey(1)
	newPriv, newPub := testKey(2)
	ws := testWorkspace(0)

	r := Rotate{Old: oldPub, New: newPub}
	copy(r.Proof[:], ed25519.Sign(oldPriv, r.SigningInput(ws)))
	if err := r.VerifyProof(ws); err != nil {
		t.Fatalf("a proof made by the old key did not verify: %v", err)
	}

	// The new key cannot vouch for itself: anyone can make a keypair, and the
	// question rotation asks is whether the key that already holds authority
	// consents.
	copy(r.Proof[:], ed25519.Sign(newPriv, r.SigningInput(ws)))
	if err := r.VerifyProof(ws); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("a proof made by the new key verified: %v", err)
	}
}

func TestDetachedSignaturesAreBoundToTheWorkspace(t *testing.T) {
	oldPriv, oldPub := testKey(1)
	_, newPub := testKey(2)
	here, elsewhere := testWorkspace(0), testWorkspace(9)

	r := Rotate{Old: oldPub, New: newPub}
	copy(r.Proof[:], ed25519.Sign(oldPriv, r.SigningInput(here)))
	if err := r.VerifyProof(elsewhere); !errors.Is(err, ErrBadSignature) {
		t.Fatal("a proof of possession harvested from one workspace verified in another")
	}

	ownerPriv, ownerPub := testKey(3)
	tr := Transfer{NewOwner: newPub}
	copy(tr.PrevOwnerSig[:], ed25519.Sign(ownerPriv, tr.SigningInput(here, ownerPub)))
	if err := tr.VerifyPrevOwner(here, ownerPub); err != nil {
		t.Fatalf("a transfer signed by the owner did not verify: %v", err)
	}
	if err := tr.VerifyPrevOwner(elsewhere, ownerPub); !errors.Is(err, ErrBadSignature) {
		t.Fatal("a transfer signature verified in another workspace")
	}

	invitePriv, invitePub := testKey(4)
	e := Enroll{InviteID: NewInviteID(invitePub), ReplicaID: newPub, UserID: testUser(1)}
	copy(e.InviteSig[:], ed25519.Sign(invitePriv, e.SigningInput(here)))
	if err := e.VerifyInviteSig(here, invitePub); err != nil {
		t.Fatalf("an enrollment signed by the invite key did not verify: %v", err)
	}
	if err := e.VerifyInviteSig(elsewhere, invitePub); !errors.Is(err, ErrBadSignature) {
		t.Fatal("an enrollment signature verified in another workspace")
	}
}

func TestRecordOfRefusesEnroll(t *testing.T) {
	// An enrollment's role is in the invitation, and a record that defaulted it
	// would default every invitation to reader.
	_, bob := testKey(2)
	h := testHeader(KindEnroll, bob, 1, 100)
	e := Enroll{InviteID: NewInviteID(bob), ReplicaID: bob, UserID: testUser(1)}
	if _, err := RecordOf(h, e.Marshal()); err == nil {
		t.Fatal("RecordOf accepted an enrollment")
	} else if !strings.Contains(err.Error(), "EnrollRecord") {
		t.Fatalf("got %v, want an error naming EnrollRecord", err)
	}
}
