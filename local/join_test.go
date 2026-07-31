package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
)

// [App.JoinWorkspace], and — in equal measure — what it refuses to do.
//
// Every test here goes through the public call. The point of the unit is that an
// application can hand a pasted string to one method and end up a member, so a
// test that reached for ws.Enroll would be testing the half that already worked.
//
// The clocks matter and are fixed. `devices` gives each replica a clock a minute
// apart (identity_api_test.go), and an invitation's expiry is an HLC compared
// against the joining device's reading — so "expired" and "live" are properties
// of the harness rather than of how fast the machine ran.

// joinerAndIssuer returns an issuing device that founded the workspace and a
// second device that holds the same log and no capability in it.
//
// That second state is the *only* one [App.JoinWorkspace] can complete from, and
// it is reached by copying the directory — which is what `devices` does, and what
// DESIGN.md §18 phase 4's snapshot-first join would replace. Naming it here keeps
// the harness's role visible: these tests exercise the redemption, and the thing
// that would have obtained the log is the thing that does not exist.
func joinerAndIssuer(t *testing.T) (issuer *Workspace, joiner *App, joinerWS *Workspace) {
	t.Helper()
	devs := devices(t, 2)
	return devs[0], devs[1].impl.app.pub, devs[1]
}

// strangerApp is a device that holds no workspace at all, with a clock inside
// the lifetime `devices` mints invitations under.
//
// It is what makes the *ordering* of [App.JoinWorkspace]'s checks measurable.
// [Workspace.Enroll] repeats the signature, secret-half and expiry checks, so on
// a device that holds the workspace a test cannot tell which of the two made
// them. On a device that does not, the refusal for the missing workspace sits
// between them, and only the pre-flight can produce the specific message.
func strangerApp(t *testing.T) *App {
	t.Helper()
	cfg := testConfig(t)
	cfg.Clock = func() time.Time { return time.Date(2026, 7, 31, 9, 1, 0, 0, time.UTC) }
	cfg.Bootstrap = CustomBootstrap("/")
	return openTestApp(t, cfg)
}

// The headline: a device with an invitation holds the workspace and is a member
// of it, from the pasted string alone.
func TestJoiningWithAnInvitationMakesThisDeviceAMember(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, joinerWS := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}
	if _, ok := memberRole(t, joinerWS, joinerWS.impl.replicaID); ok {
		t.Fatal("the joining device already holds a capability, so this test measures nothing")
	}

	// The URL, not the struct. Everything an application is handed is a string
	// somebody pasted, and parsing is where the secret half and the signature
	// are checked.
	parsed, err := auth.ParseInvite(inv.URL())
	if err != nil {
		t.Fatalf("parse the invitation: %v", err)
	}

	ws, err := joiner.JoinWorkspace(ctx, parsed)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if ws.ID() != WorkspaceID(inv.Workspace) {
		t.Fatalf("joined %s, want the invitation's workspace %s",
			ws.ID().Short(), inv.Workspace.Short())
	}
	// Holds the workspace...
	if _, err := joiner.OpenWorkspace(ctx, ws.ID()); err != nil {
		t.Fatalf("the joined workspace does not open: %v", err)
	}
	// ...*and* is a member of it, which is the half v0.1.0 pairing never had.
	role, ok := memberRole(t, ws, ws.impl.replicaID)
	if !ok {
		t.Fatal("the device joined and holds no capability — that is the half-joined " +
			"workspace this call exists to prevent")
	}
	if role != auth.RoleEditor {
		t.Fatalf("the device holds %s, want the %s the invitation confers", role, auth.RoleEditor)
	}

	// And the enrollment is one real operation, not a row written behind the
	// pipeline's back.
	if n := countOps(t, ws, KindAuthEnroll); n != 1 {
		t.Fatalf("%d auth.enroll operations in the log, want 1", n)
	}

	// Which the issuing device admits when it is handed it, so the membership
	// this device believes in is one its issuer would agree with.
	if got := deliver(t, ws, lastOpOfKind(t, ws, KindAuthEnroll), issuer); got != Applied {
		t.Fatalf("the issuer applied the join as %v, want Applied", got)
	}
	if role, ok := memberRole(t, issuer, ws.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Fatalf("the issuer records the joiner as (%s, %v), want editor", role, ok)
	}
}

// Joining twice is not destructive, and costs nothing the second time.
//
// The measure is the operation count rather than the role, because the damage a
// second redemption would do is invisible in the role: it would spend another of
// DESIGN.md §9.5's advisory uses, which is the number an admin caps an invitation
// with.
func TestJoiningTwiceEmitsNothingTheSecondTime(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, _ := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 1,
	})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	first, err := joiner.JoinWorkspace(ctx, inv)
	if err != nil {
		t.Fatalf("first join: %v", err)
	}
	second, err := joiner.JoinWorkspace(ctx, inv)
	if err != nil {
		t.Fatalf("second join: %v — joining twice must not be an error", err)
	}
	if first.ID() != second.ID() {
		t.Fatalf("the two joins returned different workspaces: %s and %s",
			first.ID().Short(), second.ID().Short())
	}
	if n := countOps(t, second, KindAuthEnroll); n != 1 {
		t.Fatalf("%d auth.enroll operations after joining twice, want 1 — a second "+
			"redemption spends another of the invitation's advisory uses", n)
	}
	if role, ok := memberRole(t, second, second.impl.replicaID); !ok || role != auth.RoleEditor {
		t.Fatalf("after joining twice the device holds (%s, %v), want editor", role, ok)
	}
}

// The refusal, and the fact that it leaves nothing behind.
//
// This is the milestone gap stated as a test. A device that does not hold the log
// cannot be filled from an invitation, because the enrollment cannot be authored
// into an empty log and the log cannot be fetched — see local/join.go. What must
// never happen is the half-joined workspace: a directory, a database and a
// replica key for a workspace with no history in it.
func TestJoinRefusesToCreateAWorkspaceItCannotFill(t *testing.T) {
	ctx := context.Background()
	issuer, _, _ := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	// A device that has never seen this workspace, with a clock inside the
	// invitation's lifetime so that expiry is not what refuses it.
	cfg := testConfig(t)
	cfg.Clock = func() time.Time { return time.Date(2026, 7, 31, 9, 1, 0, 0, time.UTC) }
	cfg.Bootstrap = CustomBootstrap("/")
	fresh := openTestApp(t, cfg)

	ws, err := fresh.JoinWorkspace(ctx, inv)
	if err == nil {
		t.Fatalf("a device holding no copy of workspace %s joined it anyway (%s) — "+
			"nothing in this build can transfer a log", inv.Workspace.Short(), ws.ID().Short())
	}
	if !errors.Is(err, ErrNoSnapshotJoin) {
		t.Fatalf("refused with %v, want ErrNoSnapshotJoin so a handler can tell "+
			"\"this needs the other device\" from \"that invitation is not valid\"", err)
	}
	// The error has to name the milestone, because "not supported" sends the
	// reader looking for a flag.
	if !strings.Contains(err.Error(), "§18 phase 4") ||
		!strings.Contains(err.Error(), "snapshot-first join") {
		t.Errorf("the refusal does not name DESIGN.md §18 phase 4's snapshot-first join:\n%v", err)
	}

	// Nothing on disk, and nothing in the index.
	for _, ref := range fresh.Workspaces() {
		if ref.ID == WorkspaceID(inv.Workspace) {
			t.Fatalf("the refused join left workspace %s in the index", ref.ID.Short())
		}
	}
	dir := filepath.Join(fresh.DataDir(), "workspaces", WorkspaceID(inv.Workspace).String())
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("the refused join left %s on disk (stat err %v) — a database for a "+
			"workspace with no history is worse than no database", dir, err)
	}
}

// A tampered invitation is refused as tampered, not as something else.
//
// The ordering is what is under test. The bytes are checked before the workspace
// is looked up, so a forged invitation to a workspace this device does not hold
// says "forged" — the message that leads somewhere — rather than "this build
// cannot obtain a workspace".
func TestJoinRefusesATamperedInvitation(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, _ := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleReader, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	// The upgrade an attacker would want: reader to owner, signature untouched.
	forged := inv
	forged.Role = auth.RoleOwner

	_, err = joiner.JoinWorkspace(ctx, forged)
	if err == nil {
		t.Fatal("an invitation whose role was raised after signing was redeemed")
	}
	if !errors.Is(err, auth.ErrBadSignature) {
		t.Fatalf("refused with %v, want auth.ErrBadSignature", err)
	}
	if errors.Is(err, ErrNoSnapshotJoin) {
		t.Fatal("a forged invitation was reported as a missing snapshot mechanism")
	}
	if n := countOps(t, joiner.impl.open[WorkspaceID(inv.Workspace)].pub, KindAuthEnroll); n != 0 {
		t.Fatalf("%d enrollments were authored for a forged invitation, want 0", n)
	}

	// The ordering, which is the half [Workspace.Enroll] cannot cover. Enroll
	// verifies the invitation too, so on a device that *holds* the workspace the
	// checks above pass whether or not JoinWorkspace makes them. On a device
	// that does not, the refusal for the missing workspace sits between them —
	// so without the pre-flight a forged invitation would be reported as "this
	// build cannot obtain a workspace", which sends the reader nowhere.
	_, err = strangerApp(t).JoinWorkspace(ctx, forged)
	if err == nil {
		t.Fatal("a device holding nothing accepted a forged invitation")
	}
	if !errors.Is(err, auth.ErrBadSignature) {
		t.Fatalf("a forged invitation to a workspace this device does not hold was refused "+
			"with %v, want auth.ErrBadSignature — the bytes are checked before the "+
			"workspace is looked up", err)
	}
	if errors.Is(err, ErrNoSnapshotJoin) {
		t.Fatal("a forged invitation was reported as a missing snapshot mechanism")
	}
}

// An expired invitation is refused by name, before anything is authored.
//
// DESIGN.md §9.3 rule 5 makes the binding judgement at the enrollment's own HLC
// and auth.authorizeEnroll still makes it. This is the pre-flight, and what it
// buys is the sentence: without it the same invitation fails as "authored and not
// admitted", which tells a user nothing about the link they pasted.
func TestJoinRefusesAnExpiredInvitation(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, joinerWS := joinerAndIssuer(t)

	// One millisecond, which is the shortest lifetime local/identity_api.go will
	// mint. The joining device's clock is a minute ahead of the issuer's, so it
	// is long dead by the time it is redeemed.
	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Millisecond})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	_, err = joiner.JoinWorkspace(ctx, inv)
	if err == nil {
		t.Fatal("an expired invitation was redeemed")
	}
	if !strings.Contains(err.Error(), "expired") {
		t.Fatalf("refused with %v, want a message that says the invitation expired", err)
	}
	if errors.Is(err, ErrNoSnapshotJoin) {
		t.Fatal("an expired invitation was reported as a missing snapshot mechanism")
	}
	if n := countOps(t, joinerWS, KindAuthEnroll); n != 0 {
		t.Fatalf("%d enrollments were authored for an expired invitation, want 0", n)
	}

	// And the ordering: see strangerApp.
	_, err = strangerApp(t).JoinWorkspace(ctx, inv)
	if err == nil {
		t.Fatal("a device holding nothing accepted an expired invitation")
	}
	if !strings.Contains(err.Error(), "expired") {
		t.Fatalf("an expired invitation to a workspace this device does not hold was refused "+
			"with %v, want a message that says it expired — expiry is checked before the "+
			"workspace is looked up", err)
	}
}

// The public half of an invitation is the form to show a third party, and it
// must not redeem.
func TestJoinRefusesAnInvitationWithNoSecretHalf(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, _ := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	// What auth.ParseInvite produces from a URL with the fragment stripped —
	// the form a screenshot or a chat preview leaves behind.
	public, err := auth.ParseInvite(strings.Split(inv.URL(), "#")[0])
	if err != nil {
		t.Fatalf("parse the public half: %v", err)
	}

	_, err = joiner.JoinWorkspace(ctx, public)
	if err == nil {
		t.Fatal("an invitation with no secret half was redeemed, which would make " +
			"showing one equivalent to handing it over")
	}
	if !strings.Contains(err.Error(), "'#'") {
		t.Fatalf("refused with %v, want a message naming the part of the URL that is missing", err)
	}

	// And the ordering: see strangerApp.
	_, err = strangerApp(t).JoinWorkspace(ctx, public)
	if err == nil {
		t.Fatal("a device holding nothing accepted an invitation with no secret half")
	}
	if !strings.Contains(err.Error(), "'#'") {
		t.Fatalf("a public invitation to a workspace this device does not hold was refused "+
			"with %v, want the message naming the missing fragment — the secret half is "+
			"checked before the workspace is looked up", err)
	}
}

// An enrolled device presents nothing rather than something un-decodable, and
// joining still adds no peer.
//
// # The defect this replaces
//
// `members.cert` does not always hold a certificate: for an enrollment it holds
// the marshalled *invitation* (local/auth_reduce.go, enrollReducer), which is
// deliberate — an audit answering "who let this device in" wants the checkable
// bytes. But `syncLog.capability` presents that column in HELLO, and an
// invitation does not decode as an [auth.Cert]; their field 2 differs, 16 bytes
// against 32. checkCapability scored that as StrikeMalformedFrame, the engine
// redialled, and DESIGN.md §8.4's persistent limit made the block *durable* on
// the peer's side, clearable only by a person.
//
// So enrolling left a device strictly worse off than never enrolling: an
// un-enrolled device presents nothing and is merely refused. `capability` now
// checks that what it found is a certificate before presenting it, and sends
// nothing when it is not.
//
// # What is still true
//
// Nothing mints a certificate whose *subject* is the enrolled device (ROADMAP,
// "Hello.MembershipCert proves less than §9.2 asks"), so there is nothing
// honest for this device to present and it is refused as a non-member — in
// words, costing no strike. That is why [App.JoinWorkspace] still does not dial
// the address the invitation carries: the dial would be refused, and pretending
// otherwise is what this test exists to prevent.
//
// # When this test changes
//
// When a grant or an enrollment mints a certificate naming its subject, this
// device will have something to present, and the last assertion below fails.
// The right response then is to make JoinWorkspace add the invitation's ticket
// as a peer, which is the step DESIGN.md §4.5 describes.
func TestEnrollingMakesThisDeviceUnpresentableToItsPeers(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, _ := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	ws, err := joiner.JoinWorkspace(ctx, inv)
	if err != nil {
		t.Fatalf("join: %v", err)
	}

	// No peer was added, whether or not the invitation carried an address.
	if peers := ws.Sync().Peers(); len(peers) != 0 {
		t.Fatalf("joining added %d peers; dialling from a join earns this device a "+
			"durable block on the peer it dials", len(peers))
	}

	desc, err := (&syncLog{ws: ws.impl}).Descriptor(ctx)
	if err != nil {
		t.Fatalf("read what this device would present in HELLO: %v", err)
	}
	// The property: whatever is presented must decode, so that a device is never
	// struck for bytes the framework itself chose to send.
	if len(desc.MembershipCert) > 0 {
		if _, err := auth.UnmarshalCert(desc.MembershipCert); err != nil {
			t.Fatalf("an enrolled device presents %d bytes that are not a certificate (%v). "+
				"checkCapability scores that as a malformed frame, the engine redials, and "+
				"§8.4's persistent limit makes the block durable on the peer's side — so "+
				"enrolling would leave this device permanently unreachable by the peer that "+
				"invited it", len(desc.MembershipCert), err)
		}
		t.Fatal("an enrolled device now presents a decodable certificate. Something mints " +
			"one naming its subject: make App.JoinWorkspace add the invitation's ticket " +
			"as a peer (DESIGN.md §4.5), and rewrite this test")
	}
}

// The tag-dependent half, asserted where it exists.
//
// An invitation carries the issuing device's transport ticket only in a build
// that has one (DESIGN.md §4.5, §9.5, and local/identity_api.go's Invite, which
// mints without an address when there is no native transport). So the default
// `go build` cannot exercise "there is an address and we did not dial it" at
// all, and this skips rather than pretending to.
//
// Under `-tags iroh` there is an address, and the assertion is that joining
// still adds no peer — which is the decision, not an accident of there being
// nothing to add.
func TestJoinDoesNotDialTheAddressTheInvitationCarries(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, _ := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if inv.Ticket == "" {
		t.Skip("this build has no native transport, so the invitation carries no address " +
			"— run with -tags iroh for the half of this that can be measured")
	}

	ws, err := joiner.JoinWorkspace(ctx, inv)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if peers := ws.Sync().Peers(); len(peers) != 0 {
		t.Fatalf("joining dialled %d peers from an invitation that carried an address; "+
			"dialling earns this device a durable block on the device it dials "+
			"(see local/join.go)", len(peers))
	}
}

// An invitation to a workspace this device holds is redeemed into *that*
// workspace and never into another one it happens to have open.
func TestJoinRedeemsIntoTheWorkspaceTheInvitationNames(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, _ := joinerAndIssuer(t)

	other, err := joiner.CreateWorkspace(ctx, "somewhere else")
	if err != nil {
		t.Fatalf("create a second workspace: %v", err)
	}
	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}

	ws, err := joiner.JoinWorkspace(ctx, inv)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if ws.ID() == other.ID() {
		t.Fatal("the invitation was redeemed into the wrong workspace")
	}
	if n := countOps(t, other, KindAuthEnroll); n != 0 {
		t.Fatalf("%d enrollments landed in the workspace the invitation does not name", n)
	}
}

// A closed App refuses rather than panicking, like every other method on it.
func TestJoinRefusesOnAClosedApp(t *testing.T) {
	ctx := context.Background()
	issuer, joiner, _ := joinerAndIssuer(t)

	inv, err := issuer.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint: %v", err)
	}
	if err := joiner.Close(ctx); err != nil {
		t.Fatalf("close: %v", err)
	}
	if _, err := joiner.JoinWorkspace(ctx, inv); !errors.Is(err, ErrClosed) {
		t.Fatalf("joining on a closed app returned %v, want ErrClosed", err)
	}
}
