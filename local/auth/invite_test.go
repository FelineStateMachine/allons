package auth

import (
	"bytes"
	"crypto/ed25519"
	"errors"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// mintInvite builds an invitation from an admin whose certificate is signed by
// itself for the purposes of these tests — Verify checks the certificate's own
// signature, not the admin's place in a membership log, which is [Authorize]'s
// question.
func mintInvite(t *testing.T, role Role, notAfter HLC, maxUses int) (Invite, ed25519.PrivateKey) {
	t.Helper()
	adminPriv, admin := testKey(1)
	cert := testCert(t, adminPriv, admin, RoleAdmin, 0, 0)
	inv, err := Mint(testWorkspace(0), InviteOptions{Role: role, MaxUses: maxUses}, notAfter,
		"node:relay.example/abcdef", cert, adminPriv)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return inv, adminPriv
}

func TestInviteURLRoundTrip(t *testing.T) {
	inv, _ := mintInvite(t, RoleEditor, 5_000, 2)

	url := inv.URL()
	if !strings.HasPrefix(url, "allons-invite:v1:") {
		t.Fatalf("the URL does not carry DESIGN.md §9.5's scheme: %s", url)
	}
	if !strings.Contains(url, "#") {
		t.Fatal("the secret half is missing from the URL")
	}

	got, err := ParseInvite(url)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got.ID != inv.ID || got.Pub != inv.Pub || got.Role != inv.Role ||
		got.NotAfter != inv.NotAfter || got.MaxUses != inv.MaxUses || got.Ticket != inv.Ticket {
		t.Fatalf("round trip changed the invitation\n got %+v\nwant %+v", got, inv)
	}
	if !got.Priv.Equal(inv.Priv) {
		t.Fatal("the private half did not survive the round trip")
	}
}

func TestInviteStringRedactsTheSecret(t *testing.T) {
	inv, _ := mintInvite(t, RoleReader, 5_000, 0)
	if strings.Contains(inv.String(), strings.ToLower(encoding.EncodeToString(inv.Priv.Seed()))) {
		t.Fatal("String() printed the invitation's private key")
	}
	if !strings.Contains(inv.String(), "redacted") {
		t.Fatal("String() did not say that something was withheld")
	}
	// URL is the method that emits it, and it is named so that emitting it is
	// a choice.
	if !strings.Contains(inv.URL(), strings.ToLower(encoding.EncodeToString(inv.Priv.Seed()))) {
		t.Fatal("URL() withheld the private key the joining device needs")
	}
}

func TestParseInviteRejectsCorruption(t *testing.T) {
	inv, _ := mintInvite(t, RoleEditor, 5_000, 0)
	url := inv.URL()
	body := url[len("allons-invite:v1:"):]
	body, secret, _ := strings.Cut(body, "#")

	cases := map[string]string{
		"a flipped character in the body": "allons-invite:v1:" + flip(body) + "#" + secret,
		"a truncated body":                "allons-invite:v1:" + body[:len(body)-8] + "#" + secret,
		"a body that is not base32":       "allons-invite:v1:not-base-32!!" + "#" + secret,
		"no prefix at all":                strings.ToLower(body),
		"another scheme":                  "allons-pair:v1:" + body,
		"a future version":                "allons-invite:v2:" + body,
		"a flipped character in the key":  "allons-invite:v1:" + body + "#" + flip(secret),
		"a truncated key":                 "allons-invite:v1:" + body + "#" + secret[:len(secret)-4],
		"nothing at all":                  "",
	}
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseInvite(s); err == nil {
				t.Fatalf("%s parsed as a valid invitation", name)
			}
		})
	}

	// The version error says so by name, because "that is not an invitation"
	// sends the reader looking for a typo that is not there.
	_, err := ParseInvite("allons-invite:v2:" + body)
	if err == nil || !strings.Contains(err.Error(), "v2") {
		t.Fatalf("a v2 token gave %v, want an error naming the version", err)
	}
}

// flip changes one character of a base32 body to another in the alphabet.
func flip(s string) string {
	if s == "" {
		return "a"
	}
	b := []byte(s)
	i := len(b) / 2
	if b[i] == 'a' {
		b[i] = 'b'
	} else {
		b[i] = 'a'
	}
	return string(b)
}

func TestInviteVerifyCatchesTampering(t *testing.T) {
	inv, _ := mintInvite(t, RoleReader, 5_000, 1)
	if err := inv.Verify(); err != nil {
		t.Fatalf("a freshly minted invitation did not verify: %v", err)
	}

	// Every one of these is a privilege escalation if the signature does not
	// cover it. max_uses and the ticket are the two fields numbered *after*
	// the signature, so this is the test that says they are covered anyway.
	for name, mutate := range map[string]func(*Invite){
		"role":      func(i *Invite) { i.Role = RoleOwner },
		"max_uses":  func(i *Invite) { i.MaxUses = 1000 },
		"ticket":    func(i *Invite) { i.Ticket = "node:attacker.example/xyz" },
		"not_after": func(i *Invite) { i.NotAfter = 1 << 40 },
		"workspace": func(i *Invite) { i.Workspace[0] ^= 1 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := inv
			mutate(&bad)
			if err := bad.Verify(); err == nil {
				t.Fatalf("editing %s left the invitation verifying", name)
			}
		})
	}

	// The id is derived, so a mismatched pair is unrepresentable rather than
	// merely unlikely.
	bad := inv
	bad.ID[0] ^= 1
	if err := bad.Verify(); !errors.Is(err, ErrMalformed) && !errors.Is(err, ErrBadSignature) {
		t.Fatalf("an invitation whose id is not derived from its key verified: %v", err)
	}
}

func TestInviteCannotConferMoreThanTheIssuerHolds(t *testing.T) {
	adminPriv, admin := testKey(1)
	cert := testCert(t, adminPriv, admin, RoleEditor, 0, 0)
	if _, err := Mint(testWorkspace(0), InviteOptions{Role: RoleAdmin}, 1000, "", cert, adminPriv); err == nil {
		t.Fatal("an editor minted an admin invitation")
	}
}

func TestMintRefusesAnInvitationWithNoExpiry(t *testing.T) {
	adminPriv, admin := testKey(1)
	cert := testCert(t, adminPriv, admin, RoleAdmin, 0, 0)
	if _, err := Mint(testWorkspace(0), InviteOptions{}, 0, "", cert, adminPriv); err == nil {
		t.Fatal("minted a permanent bearer credential")
	}
}

func TestInviteOptionDefaults(t *testing.T) {
	// DESIGN.md §9.5: "Default expiry is 24 hours and default role is reader.
	// Admins must opt into longer or higher."
	o := InviteOptions{}.WithDefaults()
	if o.Role != RoleReader {
		t.Fatalf("default role is %s, want reader", o.Role)
	}
	if o.Expires != DefaultInviteLifetime {
		t.Fatalf("default expiry is %s, want %s", o.Expires, DefaultInviteLifetime)
	}
}

// ── enrollment ──────────────────────────────────────────────────────────────

// enrollWith builds the enrollment a joining device would emit.
func enrollWith(t *testing.T, inv Invite, joiner SubjectKey, user UserID) []byte {
	t.Helper()
	e := Enroll{InviteID: inv.ID, ReplicaID: joiner, UserID: user}
	copy(e.InviteSig[:], ed25519.Sign(inv.Priv, e.SigningInput(inv.Workspace)))
	return e.Marshal()
}

func TestEnrollmentIsAuthorizedByTheInvitationAndNotByARole(t *testing.T) {
	_, admin := testKey(1) // mintInvite signs with key 1
	_, joiner := testKey(6)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 0)

	m := NewSnapshot(0,
		genesisRec(1, admin, 10),
	).WithInvites(inv)

	h := testHeader(KindEnroll, joiner, 1, 1_000)
	d := Authorize(nil, h, enrollWith(t, inv, joiner, testUser(3)), m)
	if d.Disposition != Admit {
		t.Fatalf("got %s, want admit — no admin needs to be online (§9.5)", d)
	}
	if d.Actor.Role != RoleEditor || d.Actor.ReplicaID != joiner {
		t.Fatalf("actor %+v, want the joiner at the invitation's role", d.Actor)
	}
}

func TestEnrollmentQuarantinesUntilTheInvitationIsObserved(t *testing.T) {
	_, admin := testKey(1)
	_, joiner := testKey(6)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 0)

	// The same view, without the invitation. The enrollment may arrive first;
	// §9.5's premise is that the admin is not there to ask.
	m := NewSnapshot(0, genesisRec(1, admin, 10))
	d := Authorize(nil, testHeader(KindEnroll, joiner, 1, 1_000), enrollWith(t, inv, joiner, testUser(3)), m)
	if d.Disposition != Quarantine {
		t.Fatalf("got %s, want quarantine", d)
	}
}

func TestEnrollmentAfterExpiryIsForbidden(t *testing.T) {
	_, admin := testKey(1)
	_, joiner := testKey(6)
	inv, _ := mintInvite(t, RoleEditor, 500, 0)
	m := NewSnapshot(0, genesisRec(1, admin, 10)).WithInvites(inv)

	// Rule 5: judged at the enrollment's HLC. Authored before the deadline it
	// stands however slowly it was relayed; authored after, it never does.
	if d := Authorize(nil, testHeader(KindEnroll, joiner, 1, 499), enrollWith(t, inv, joiner, testUser(3)), m); d.Disposition != Admit {
		t.Fatalf("an enrollment authored inside the window: got %s, want admit", d)
	}
	if d := Authorize(nil, testHeader(KindEnroll, joiner, 1, 500), enrollWith(t, inv, joiner, testUser(3)), m); d.Disposition != Forbid {
		t.Fatalf("an enrollment authored after expiry: got %s, want forbid", d)
	}
}

func TestEnrollmentWithAForgedSignatureIsForbidden(t *testing.T) {
	_, admin := testKey(1)
	_, joiner := testKey(6)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 0)
	m := NewSnapshot(0, genesisRec(1, admin, 10)).WithInvites(inv)

	e := Enroll{InviteID: inv.ID, ReplicaID: joiner, UserID: testUser(3)}
	other, _ := testKey(8)
	copy(e.InviteSig[:], ed25519.Sign(other, e.SigningInput(inv.Workspace)))
	if d := Authorize(nil, testHeader(KindEnroll, joiner, 1, 1_000), e.Marshal(), m); d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}
}

func TestEnrollmentOfSomebodyElsesKeyIsForbidden(t *testing.T) {
	_, admin := testKey(1)
	_, joiner := testKey(6)
	_, other := testKey(7)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 0)
	m := NewSnapshot(0, genesisRec(1, admin, 10)).WithInvites(inv)

	// The envelope is signed by `other` and the payload names `joiner`.
	if d := Authorize(nil, testHeader(KindEnroll, other, 1, 1_000), enrollWith(t, inv, joiner, testUser(3)), m); d.Disposition != Forbid {
		t.Fatalf("got %s, want forbid", d)
	}
}

func TestRevokingAnInvitationStopsFurtherEnrollment(t *testing.T) {
	_, admin := testKey(1)
	_, joiner := testKey(6)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 0)

	// "revoking an invite is a `Revoke` on `invite_pub`" (§9.5) — the same
	// record shape as revoking a device, which is the point of keying
	// revocation by key rather than by replica id.
	m := NewSnapshot(0,
		genesisRec(1, admin, 10),
		revokeRec(2, admin, inv.Pub, 900, 900),
	).WithInvites(inv)

	if d := Authorize(nil, testHeader(KindEnroll, joiner, 1, 800), enrollWith(t, inv, joiner, testUser(3)), m); d.Disposition != Admit {
		t.Fatalf("an enrollment authored before the revocation: got %s, want admit", d)
	}
	if d := Authorize(nil, testHeader(KindEnroll, joiner, 1, 1_000), enrollWith(t, inv, joiner, testUser(3)), m); d.Disposition == Admit {
		t.Fatal("an enrollment against a revoked invitation was admitted")
	}
}

func TestMaxUsesIsEnforcedAgainstWhatHasBeenObserved(t *testing.T) {
	_, admin := testKey(1)
	_, first := testKey(6)
	_, second := testKey(7)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 1)

	m := NewSnapshot(0, genesisRec(1, admin, 10)).WithInvites(inv)
	h1 := testHeader(KindEnroll, first, 1, 1_000)
	if d := Authorize(nil, h1, enrollWith(t, inv, first, testUser(3)), m); d.Disposition != Admit {
		t.Fatalf("the first redemption: got %s, want admit", d)
	}

	// Once the first enrollment has been observed, the second is refused —
	// "which converges but does not prevent a concurrent overuse", so it is a
	// quarantine and not a hard refusal: the loser of that race did nothing
	// wrong.
	observed := NewSnapshot(0,
		genesisRec(1, admin, 10),
		EnrollRecord(h1, Enroll{InviteID: inv.ID, ReplicaID: first}, inv),
	).WithInvites(inv)
	d := Authorize(nil, testHeader(KindEnroll, second, 1, 2_000), enrollWith(t, inv, second, testUser(4)), observed)
	if d.Disposition != Quarantine {
		t.Fatalf("got %s, want quarantine", d)
	}
	if !strings.Contains(d.Reason, "redeemed") {
		t.Fatalf("reason %q does not name the cap", d.Reason)
	}
}

// The cap is a function of the record set, which is what makes it converge.
//
// Two devices redeem one seat concurrently — ROADMAP decision 6's concurrent,
// the same HLC — and the answer must not depend on which enrollment the replica
// happened to see first. Both directions are asked here because they fail in
// opposite ways: a rule that ordered by arrival admits whichever came first, and
// a rule that ordered by HLC alone admits both.
func TestTheUsageCapSeparatesTwoEnrollmentsAtOneHLC(t *testing.T) {
	_, admin := testKey(1)
	_, a := testKey(6)
	_, b := testKey(7)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 1)

	// Which of the two keys produces the lower op id is a property of the test
	// headers; the claim is that the lower one wins, so the comparison that says
	// which is which is spelled here rather than taken from [Precedes]. A test
	// that asked the function under test which answer to expect would agree with
	// it however it was written, including backwards.
	lowH, highH := testHeader(KindEnroll, a, 1, 1_000), testHeader(KindEnroll, b, 1, 1_000)
	low, high := a, b
	if bytes.Compare(lowH.OpID[:], highH.OpID[:]) > 0 {
		lowH, highH = highH, lowH
		low, high = high, low
	}

	seen := func(h oplog.Header, joiner SubjectKey) *Snapshot {
		return NewSnapshot(0,
			genesisRec(1, admin, 10),
			EnrollRecord(h, Enroll{InviteID: inv.ID, ReplicaID: joiner}, inv),
		).WithInvites(inv)
	}

	if d := Authorize(nil, lowH, enrollWith(t, inv, low, testUser(3)), seen(highH, high)); d.Disposition != Admit {
		t.Errorf("the earlier enrollment got %s where the later one had already been observed — "+
			"the cap counted an arrival rather than a predecessor", d)
	}
	if d := Authorize(nil, highH, enrollWith(t, inv, high, testUser(4)), seen(lowH, low)); d.Disposition != Quarantine {
		t.Errorf("the later enrollment got %s where the earlier one had been observed, want "+
			"quarantine — two enrollments at one HLC both took the one seat", d)
	}
}

// An enrollment does not spend the invitation against itself.
//
// §9.4's pass re-asks this question about operations that have already applied,
// so the record of the enrollment being judged is in the record set when it is
// judged. Counting it would make every admitted enrollment displace itself the
// first time anything re-examined it, which is a workspace that empties out.
func TestAnEnrollmentDoesNotCountItselfAgainstTheCap(t *testing.T) {
	_, admin := testKey(1)
	_, joiner := testKey(6)
	inv, _ := mintInvite(t, RoleEditor, 5_000, 1)

	h := testHeader(KindEnroll, joiner, 1, 1_000)
	m := NewSnapshot(0,
		genesisRec(1, admin, 10),
		EnrollRecord(h, Enroll{InviteID: inv.ID, ReplicaID: joiner}, inv),
	).WithInvites(inv)

	if d := Authorize(nil, h, enrollWith(t, inv, joiner, testUser(3)), m); d.Disposition != Admit {
		t.Fatalf("re-asked about an enrollment already recorded: got %s, want admit", d)
	}
}
