package auth

import (
	"crypto/ed25519"
	"errors"
	"testing"
)

func testCert(t *testing.T, priv ed25519.PrivateKey, subject SubjectKey, role Role, notBefore, notAfter HLC) Cert {
	t.Helper()
	c := Cert{
		Workspace:   testWorkspace(0),
		Subject:     subject,
		SubjectUser: testUser(1),
		Role:        role,
		NotBefore:   notBefore,
		NotAfter:    notAfter,
	}
	if err := c.Sign(priv); err != nil {
		t.Fatalf("sign: %v", err)
	}
	return c
}

func TestCertSignVerify(t *testing.T) {
	priv, pub := testKey(1)
	_, subject := testKey(2)

	c := testCert(t, priv, subject, RoleEditor, 0, 0)
	if c.Issuer != pub {
		t.Fatal("Sign did not fill the issuer from the key")
	}
	if err := c.Verify(); err != nil {
		t.Fatalf("a freshly signed certificate did not verify: %v", err)
	}
	if c.SelfSigned() {
		t.Fatal("a certificate issued to somebody else reported as self-signed")
	}

	self := testCert(t, priv, pub, RoleOwner, 0, 0)
	if !self.SelfSigned() {
		t.Fatal("issuer == subject did not report as self-signed")
	}
}

func TestCertSignRefusesAForeignIssuer(t *testing.T) {
	priv, _ := testKey(1)
	_, other := testKey(2)
	c := Cert{Workspace: testWorkspace(0), Subject: other, Issuer: other, Role: RoleEditor}
	if err := c.Sign(priv); !errors.Is(err, ErrMalformed) {
		t.Fatalf("signing under a key that is not the issuer gave %v", err)
	}
}

func TestCertVerifyRejectsTampering(t *testing.T) {
	priv, _ := testKey(1)
	_, subject := testKey(2)
	c := testCert(t, priv, subject, RoleEditor, 10, 100)

	// Every field is covered. Promotion is the interesting one: a certificate
	// whose role could be edited in flight is not a capability.
	for name, mutate := range map[string]func(*Cert){
		"role":         func(c *Cert) { c.Role = RoleOwner },
		"subject":      func(c *Cert) { c.Subject[0] ^= 1 },
		"workspace":    func(c *Cert) { c.Workspace[0] ^= 1 },
		"not_after":    func(c *Cert) { c.NotAfter = 1 << 40 },
		"not_before":   func(c *Cert) { c.NotBefore = 0 },
		"subject_user": func(c *Cert) { c.SubjectUser[0] ^= 1 },
		"issuer":       func(c *Cert) { c.Issuer[0] ^= 1 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := c
			mutate(&bad)
			if err := bad.Verify(); !errors.Is(err, ErrBadSignature) {
				t.Fatalf("editing %s left the certificate verifying: %v", name, err)
			}
		})
	}
}

// DESIGN.md §9.3 rule 5, at the certificate: "A capability that expired
// yesterday still validates ops authored the day before."
func TestCertValidAtIsHLCNotWallClock(t *testing.T) {
	priv, _ := testKey(1)
	_, subject := testKey(2)
	c := testCert(t, priv, subject, RoleEditor, 100, 200)

	cases := []struct {
		at   HLC
		want bool
	}{
		{99, false},
		{100, true},  // not_before is inclusive
		{199, true},  //
		{200, false}, // not_after is exclusive: the window is half-open
		{1 << 40, false},
	}
	for _, c2 := range cases {
		if got := c.ValidAt(c2.at); got != c2.want {
			t.Fatalf("ValidAt(%d) = %v, want %v", c2.at, got, c2.want)
		}
	}

	// The sentence itself: an operation authored inside the window verifies no
	// matter how long ago that was, because nothing here reads a clock.
	if !c.ValidAt(150) {
		t.Fatal("an operation authored inside the window stopped validating")
	}

	// Zero not_after is no expiry, matching `members.not_after NULL`.
	forever := testCert(t, priv, subject, RoleEditor, 0, 0)
	if !forever.ValidAt(1 << 47) {
		t.Fatal("a certificate with no expiry expired")
	}
}
