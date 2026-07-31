package sync

import (
	"crypto/ed25519"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// The capability half of the handshake, DESIGN.md §8.1's `membership_cert` and
// §9.2's "a peer that has never heard of us can authorize us without a third
// party".
//
// Every test here goes through negotiate, which is a pure function: no clock, no
// database, no connection. That is the whole reason the certificate checks live
// there rather than behind the Log — a refusal that needed a database to
// reproduce is a refusal nobody will write a test for.

// testCapability mints a certificate the way a granting admin would: a separate
// issuer key, the subject named explicitly, and a signature over the canonical
// body.
func testCapability(t *testing.T, ws oplog.WorkspaceID, subject [32]byte) []byte {
	t.Helper()
	_, issuer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	cert := auth.Cert{
		Workspace: ws,
		Subject:   auth.SubjectKey(subject),
		Role:      auth.RoleEditor,
	}
	if err := cert.Sign(issuer); err != nil {
		t.Fatalf("sign a capability: %v", err)
	}
	return cert.Marshal()
}

// A peer with nothing to show is refused, in words, rather than left to a
// timeout and a backoff. This is the case CloseNotAMember was defined for at
// v0.1.0 and never produced.
func TestNegotiateRefusesAPeerWithNoCapability(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) { h.MembershipCert = nil })

	_, ack, strike := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a peer presenting no capability at all was accepted")
	}
	if ack.Code != transport.CloseNotAMember {
		t.Errorf("code = %d, want CloseNotAMember (%d)", ack.Code, transport.CloseNotAMember)
	}
	// The reason is the difference between a peers panel that says "refused, it
	// has no capability for this workspace" and one that says nothing at all
	// (DESIGN.md §14.1).
	if !strings.Contains(ack.Reason, "capability") {
		t.Errorf("reason = %q, want it to name the capability", ack.Reason)
	}
	// No strike, deliberately. A v0.1.0 build sends no certificate because none
	// existed, and a device between an invitation and its grant has none to send
	// — and the block of DESIGN.md §8.4 now survives a restart, so a strike here
	// would make being early a permanent condition.
	if strike != "" {
		t.Errorf("strike = %q; an absent capability must not be one, or a "+
			"version skew earns a durable block", strike)
	}
}

// A capability the peer holds legitimately gets through, and gets through with
// everything else about the handshake unchanged.
func TestNegotiateAcceptsAPeerWithACapability(t *testing.T) {
	local, remote, _, _ := testHello(t, nil)

	n, ack, strike := negotiate(local, remote)
	if !ack.Accepted {
		t.Fatalf("a peer with a valid capability was refused: %s", ack.Reason)
	}
	if strike != "" {
		t.Errorf("strike = %q on an accepted handshake", strike)
	}
	if n.SessionBinding == ([32]byte{}) {
		t.Error("an accepted negotiation must settle the session binding")
	}
}

// Bytes that are not a certificate are malformed, which is one of DESIGN.md
// §8.4's five strike causes.
func TestNegotiateRefusesACapabilityThatDoesNotDecode(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) {
		h.MembershipCert = []byte{0xff, 0xff, 0xff}
	})

	_, ack, strike := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("bytes that are not a certificate were accepted as one")
	}
	if ack.Code != transport.CloseNotAMember {
		t.Errorf("code = %d, want CloseNotAMember", ack.Code)
	}
	if strike != StrikeMalformedFrame {
		t.Errorf("strike = %q, want %q", strike, StrikeMalformedFrame)
	}
}

// A certificate whose signature does not verify under the key it names as its
// own issuer is a forgery, not a version skew.
func TestNegotiateRefusesACapabilityWhoseSignatureIsWrong(t *testing.T) {
	local, remote, _, them := testHello(t, nil)
	forged := append([]byte(nil), testCapability(t, oplog.WorkspaceID(local.desc.WorkspaceID), them.replica)...)
	// The last field is the signature (auth.Cert field 8), so the final byte is
	// inside it whatever the encoding does with the rest.
	forged[len(forged)-1] ^= 0xff
	remote.MembershipCert = forged

	_, ack, strike := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a capability with a broken signature was accepted")
	}
	if strike != StrikeBadSignature {
		t.Errorf("strike = %q, want %q", strike, StrikeBadSignature)
	}
}

// A capability is bound to one workspace (auth.Cert.Workspace) so that one
// issued where an attacker is an owner cannot be presented where they are not.
func TestNegotiateRefusesACapabilityForAnotherWorkspace(t *testing.T) {
	local, remote, _, them := testHello(t, nil)
	remote.MembershipCert = testCapability(t, oplog.WorkspaceID{0xaa}, them.replica)

	_, ack, strike := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a capability for another workspace was accepted here")
	}
	if ack.Code != transport.CloseNotAMember {
		t.Errorf("code = %d, want CloseNotAMember", ack.Code)
	}
	// A strike, unlike the HELLO-level workspace mismatch below: the
	// demultiplexer can misroute a connection, but nobody but the peer can sign
	// a capability for one workspace and present it to another.
	if strike != StrikeUnknownWorkspace {
		t.Errorf("strike = %q, want %q", strike, StrikeUnknownWorkspace)
	}
}

// Multi-workspace inbound routing, the sync half.
//
// One endpoint serves every workspace on a device (DESIGN.md §1) and the App's
// demultiplexer chooses which engine reads a connection *before* HELLO is
// decoded (local/endpoint.go). So an engine that finds itself holding a HELLO
// for workspace B must refuse it — it holds A's log, A's key and A's membership,
// and applying B's operations into A is the one outcome worse than refusing —
// and must not treat the misrouting as the peer's misbehaviour.
//
// Before v0.2.0 it did: the refusal produced CloseNotAMember, and refuse()
// derived StrikeUnknownWorkspace from that code. Three misrouted dials
// quarantined the endpoint for fifteen minutes and ten blocked it, which since
// this unit is a *durable* block would have survived every restart — a peer that
// is a perfectly good member of B, permanently unreachable, because A saw it
// first.
func TestNegotiateRefusesAHelloForAnotherWorkspaceWithoutStriking(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) { h.WorkspaceID[1] = 0xff })

	_, ack, strike := negotiate(local, remote)
	if ack.Accepted {
		t.Fatal("a hello naming another workspace was accepted")
	}
	if ack.Code != transport.CloseNotAMember {
		t.Errorf("code = %d, want CloseNotAMember", ack.Code)
	}
	if strike != "" {
		t.Errorf("strike = %q; a misrouted connection is this device's routing, "+
			"not the peer's misbehaviour", strike)
	}
	if !strings.Contains(ack.Reason, local.desc.WorkspaceID.Short()) {
		t.Errorf("reason = %q, want it to name the workspace this connection reached "+
			"so a user can tell misrouting from a stranger", ack.Reason)
	}
}

// The certificate is checked before the version fields, and the order is the
// specification: telling a peer to upgrade before establishing that it is a
// member leaks which workspaces this device holds (see negotiate).
func TestNegotiateChecksTheCapabilityBeforeTheVersions(t *testing.T) {
	local, remote, _, _ := testHello(t, func(h *wire.Hello) {
		h.MembershipCert = nil
		h.ProtocolVersion = wire.VersionMin - 1
	})

	_, ack, _ := negotiate(local, remote)
	if ack.Code != transport.CloseNotAMember {
		t.Fatalf("code = %d, want the capability refusal to come first", ack.Code)
	}
}

// DESIGN.md §9.3 rule 5 evaluates a capability's window at the *operation's*
// HLC. A handshake has no operation, so negotiate evaluates no window at all —
// see checkCapability for the argument. This pins that decision: a certificate
// whose window is nowhere near any plausible clock still opens a session, and
// the window is enforced per operation and in `members` instead.
func TestNegotiateDoesNotEvaluateTheCapabilityWindow(t *testing.T) {
	local, remote, _, them := testHello(t, nil)

	_, issuer, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	cert := auth.Cert{
		Workspace: oplog.WorkspaceID(local.desc.WorkspaceID),
		Subject:   auth.SubjectKey(them.replica),
		Role:      auth.RoleEditor,
		NotBefore: 1,
		NotAfter:  2, // half-open, so this covers exactly HLC 1 and nothing else
	}
	if err := cert.Sign(issuer); err != nil {
		t.Fatal(err)
	}
	remote.MembershipCert = cert.Marshal()

	if _, ack, _ := negotiate(local, remote); !ack.Accepted {
		t.Fatalf("the handshake evaluated the capability window: %s\n"+
			"There is no HLC to evaluate it at (DESIGN.md §9.3 rule 5), so the "+
			"window belongs to the apply path and to `members`.", ack.Reason)
	}
}
