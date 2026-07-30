package pairing_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/pairing"
	"github.com/FelineStateMachine/allons/local/transport"
)

// These tests are about the offer as an artefact: what it says, what it refuses,
// and what redeeming one does. The claim that a redeemed offer *actually pairs
// two replicas* is not made here — it is made in local/sync/pair_iroh_test.go,
// over the real transport, because a test that stubbed the transport and asserted
// a struct field would be asserting that this file's encoder round-trips.

var (
	testWorkspace  = oplog.WorkspaceID{0xab, 0xcd, 0xef, 0x01, 0x02}
	otherWorkspace = oplog.WorkspaceID{0x99}
	testTicket     = transport.Ticket("allons-sim:" + strings.Repeat("ab", 32))
)

func at(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func mint(t *testing.T, o pairing.Options) pairing.Offer {
	t.Helper()
	if o.Now == nil {
		o.Now = func() time.Time { return at("2026-07-29T12:00:00Z") }
	}
	off, err := pairing.Mint(testWorkspace, testTicket, o)
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	return off
}

func TestOfferRoundTrips(t *testing.T) {
	t.Parallel()
	want := mint(t, pairing.Options{Name: "Personal"})

	got, err := pairing.Parse(want.Encode())
	if err != nil {
		t.Fatalf("parse the offer just encoded: %v", err)
	}
	if got.Workspace != want.Workspace {
		t.Errorf("workspace: got %s, want %s", got.Workspace, want.Workspace)
	}
	if got.ID != want.ID {
		t.Errorf("offer id: got %s, want %s", got.ID, want.ID)
	}
	if got.Ticket != want.Ticket {
		t.Errorf("ticket: got %q, want %q", got.Ticket, want.Ticket)
	}
	if got.Name != "Personal" {
		t.Errorf("name: got %q, want %q", got.Name, "Personal")
	}
	if !got.NotAfter.Equal(want.NotAfter) {
		t.Errorf("expiry: got %s, want %s", got.NotAfter, want.NotAfter)
	}
	if got.Fingerprint() != want.Fingerprint() {
		t.Errorf("fingerprint: got %s, want %s", got.Fingerprint(), want.Fingerprint())
	}
}

// The default lifetime is DESIGN.md §9.5's, and it is asserted rather than
// assumed because it is the only bound on a bearer token that cannot be revoked.
func TestDefaultLifetimeIsTwentyFourHours(t *testing.T) {
	t.Parallel()
	now := at("2026-07-29T12:00:00Z")
	o := mint(t, pairing.Options{})
	if want := now.Add(24 * time.Hour); !o.NotAfter.Equal(want) {
		t.Fatalf("expiry: got %s, want %s", o.NotAfter, want)
	}
	if pairing.DefaultLifetime != 24*time.Hour {
		t.Fatalf("DefaultLifetime is %s; DESIGN.md §9.5 says 24h", pairing.DefaultLifetime)
	}
}

// A lifetime over the ceiling is refused rather than clamped: shortening an
// expiry silently would make the offer die at a moment nobody chose.
func TestMintRefusesAnOverlongLifetime(t *testing.T) {
	t.Parallel()
	_, err := pairing.Mint(testWorkspace, testTicket, pairing.Options{Lifetime: 30 * 24 * time.Hour})
	if err == nil {
		t.Fatal("minting a 30-day offer succeeded; MaxLifetime is a week")
	}
	if !strings.Contains(err.Error(), "ceiling") {
		t.Errorf("the refusal does not name the ceiling: %v", err)
	}
}

// Parse deliberately does not enforce the window: "this expired yesterday" is a
// more useful sentence than "that is not an offer", and only a decoder that
// succeeds can produce it.
func TestParseAcceptsAnExpiredOffer(t *testing.T) {
	t.Parallel()
	o := mint(t, pairing.Options{})

	got, err := pairing.Parse(o.Encode())
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !got.Expired(at("2026-08-05T12:00:00Z")) {
		t.Fatal("an offer minted for 24h is not reported as expired a week later")
	}
	if got.Expired(at("2026-07-29T13:00:00Z")) {
		t.Fatal("an offer minted for 24h is reported as expired an hour later")
	}
}

func TestRedeemRefusesAnExpiredOffer(t *testing.T) {
	t.Parallel()
	o := mint(t, pairing.Options{})
	adder := &recordingAdder{}

	err := pairing.Redeem(context.Background(), adder, o, testWorkspace, at("2026-07-31T12:00:00Z"))
	if !errors.Is(err, pairing.ErrExpired) {
		t.Fatalf("redeeming an expired offer: got %v, want ErrExpired", err)
	}
	// The point of checking before dialing: an expired token costs no network,
	// and no peer is left in the engine to retry forever.
	if adder.calls != 0 {
		t.Fatalf("an expired offer still added %d peers", adder.calls)
	}
}

func TestRedeemRefusesAnotherWorkspace(t *testing.T) {
	t.Parallel()
	o := mint(t, pairing.Options{})
	adder := &recordingAdder{}

	err := pairing.Redeem(context.Background(), adder, o, otherWorkspace, at("2026-07-29T13:00:00Z"))
	if !errors.Is(err, pairing.ErrOtherWorkspace) {
		t.Fatalf("redeeming an offer for another workspace: got %v, want ErrOtherWorkspace", err)
	}
	if adder.calls != 0 {
		t.Fatalf("a mismatched offer still added %d peers", adder.calls)
	}
	// Both identifiers, because "wrong workspace" without saying which two is a
	// message that cannot be acted on (DESIGN.md §14.6).
	if !strings.Contains(err.Error(), testWorkspace.Short()) ||
		!strings.Contains(err.Error(), otherWorkspace.Short()) {
		t.Errorf("the refusal names neither workspace: %v", err)
	}
}

func TestRedeemPassesTheTicketThrough(t *testing.T) {
	t.Parallel()
	o := mint(t, pairing.Options{})
	adder := &recordingAdder{}

	if err := pairing.Redeem(context.Background(), adder, o, testWorkspace, at("2026-07-29T13:00:00Z")); err != nil {
		t.Fatalf("redeem: %v", err)
	}
	if adder.calls != 1 || adder.last != testTicket {
		t.Fatalf("the engine was handed %d tickets, last %q", adder.calls, adder.last)
	}
}

// An offer is a bearer token and this asserts it, rather than leaving the
// property to the documentation: two redemptions of one string both succeed.
// Single-use is not enforceable without an online authority (DESIGN.md §9.5), so
// the test that would prove otherwise cannot exist — what can exist is one that
// stops the property being quietly changed and believed to be a fix.
func TestAnOfferCanBeRedeemedTwice(t *testing.T) {
	t.Parallel()
	o := mint(t, pairing.Options{})
	adder := &recordingAdder{}
	now := at("2026-07-29T13:00:00Z")

	for i := range 2 {
		if err := pairing.Redeem(context.Background(), adder, o, testWorkspace, now); err != nil {
			t.Fatalf("redemption %d: %v", i+1, err)
		}
	}
	if adder.calls != 2 {
		t.Fatalf("two redemptions produced %d AddPeer calls", adder.calls)
	}
}

func TestParseRefusals(t *testing.T) {
	t.Parallel()
	good := mint(t, pairing.Options{Name: "Personal"}).Encode()

	cases := []struct {
		name, token, says string
	}{
		{"empty", "", "does not begin with"},
		{"prose", "have a look at this link", "does not begin with"},
		{"an invitation", "allons-invite:v1:aabbcc", "does not begin with"},
		{"a later version", "allons-pair:v2:aabbcc", "this build reads"},
		{"truncated body", good[:len(good)-8], "checksum"},
		{"one flipped character", flip(good), "checksum"},
		{"not base32", "allons-pair:v1:!!!!!!!!", "base32"},
		{"too short", "allons-pair:v1:aaaa", "too short"},
		{"absurdly long", "allons-pair:v1:" + strings.Repeat("a", 32<<10), "limit"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			_, err := pairing.Parse(c.token)
			if !errors.Is(err, pairing.ErrMalformed) {
				t.Fatalf("got %v, want ErrMalformed", err)
			}
			if !strings.Contains(err.Error(), c.says) {
				t.Errorf("the refusal does not say %q: %v", c.says, err)
			}
		})
	}
}

// A token that arrived through software that changed its case is still the token
// that was minted. This is the reason the body is base32 rather than base64.
func TestParseIsCaseInsensitive(t *testing.T) {
	t.Parallel()
	o := mint(t, pairing.Options{Name: "Personal"})

	for _, form := range []string{strings.ToUpper(o.Encode()), strings.ToLower(o.Encode())} {
		got, err := pairing.Parse("  " + form + "\n")
		if err != nil {
			t.Fatalf("parse %s…: %v", form[:20], err)
		}
		if got.Ticket != o.Ticket || got.Workspace != o.Workspace {
			t.Errorf("%s… decoded to a different offer", form[:20])
		}
	}
}

// The fingerprint is for a human comparing two strings, so it has to differ when
// anything that matters differs.
func TestFingerprintCoversWhatItClaims(t *testing.T) {
	t.Parallel()
	base := mint(t, pairing.Options{Name: "Personal"})

	elsewhere := base
	elsewhere.Ticket = transport.Ticket("allons-sim:" + strings.Repeat("cd", 32))
	later := base
	later.NotAfter = base.NotAfter.Add(time.Minute)
	renamed := base
	renamed.Name = "Work"

	if base.Fingerprint() == elsewhere.Fingerprint() {
		t.Error("two different tickets fingerprint the same")
	}
	if base.Fingerprint() == later.Fingerprint() {
		t.Error("two different expiries fingerprint the same")
	}
	// The name is advisory — two devices may legitimately call one workspace
	// different things — so it is deliberately outside the fingerprint.
	if base.Fingerprint() != renamed.Fingerprint() {
		t.Error("the advisory name changes the fingerprint")
	}
}

func TestMintRefusesAnUnusableOffer(t *testing.T) {
	t.Parallel()
	if _, err := pairing.Mint(oplog.WorkspaceID{}, testTicket, pairing.Options{}); err == nil {
		t.Error("minting for the zero workspace succeeded")
	}
	if _, err := pairing.Mint(testWorkspace, "", pairing.Options{}); err == nil {
		t.Error("minting with no ticket succeeded")
	}
	if _, err := pairing.Mint(testWorkspace, testTicket,
		pairing.Options{Name: strings.Repeat("x", pairing.MaxNameLen+1)}); err == nil {
		t.Error("minting with an oversized name succeeded")
	}
}

// FuzzParse is DESIGN.md §13.4's decoder property for the format this milestone
// adds: no panic and no unbounded allocation on any input, because Parse runs on
// a string a user pasted from somewhere and is the first code to touch it.
func FuzzParse(f *testing.F) {
	f.Add("")
	f.Add("allons-pair:v1:")
	f.Add(mint(&testing.T{}, pairing.Options{Name: "Personal"}).Encode())
	f.Add("allons-pair:v1:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	f.Add("allons-invite:v1:aaaa")

	f.Fuzz(func(t *testing.T, s string) {
		o, err := pairing.Parse(s)
		if err != nil {
			return
		}
		// A successful parse must produce something usable: the two fields
		// redemption dereferences are exactly the two Parse promises.
		if o.Workspace.IsZero() {
			t.Fatalf("parsed %q into the zero workspace", s)
		}
		if o.Ticket == "" {
			t.Fatalf("parsed %q into an offer with no ticket", s)
		}
		if len(o.Name) > pairing.MaxNameLen || len(o.Ticket) > pairing.MaxTicketLen {
			t.Fatalf("parsed %q into over-long fields", s)
		}
		// Re-encoding is the round trip, which also proves the decoder did not
		// silently discard part of what it read.
		again, err := pairing.Parse(o.Encode())
		if err != nil {
			t.Fatalf("re-parsing an offer this package encoded: %v", err)
		}
		if again.Workspace != o.Workspace || again.Ticket != o.Ticket ||
			again.ID != o.ID || !again.NotAfter.Equal(o.NotAfter) || again.Name != o.Name {
			t.Fatalf("re-encoding %q changed it", s)
		}
	})
}

// ── helpers ─────────────────────────────────────────────────────────────────

// recordingAdder is the engine's AddPeer, counted. It stands in for the engine in
// the tests above that are about *refusals* — where the whole assertion is that
// no dial happened — and never in one that claims two replicas paired.
type recordingAdder struct {
	calls int
	last  transport.Ticket
}

func (a *recordingAdder) AddPeer(_ context.Context, t transport.Ticket) error {
	a.calls++
	a.last = t
	return nil
}

// flip changes one character of the body without changing its length, which is
// what a mis-copied token looks like.
func flip(token string) string {
	b := []byte(token)
	i := len(b) - 4
	if b[i] == 'a' {
		b[i] = 'b'
	} else {
		b[i] = 'a'
	}
	return string(b)
}
