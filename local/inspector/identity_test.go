package inspector_test

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/inspector"
)

// The identity panels, driven against a real workspace with real `auth.*`
// operations in its log.
//
// Two of these tests write rows into `membership_history` and `peer_strikes`
// directly, and that is deliberate rather than a shortcut. An ownership fork
// needs two `auth.transfer_owner` operations out of one owner and there is no
// public API that emits even one; a strike ledger row needs the sync engine to
// have refused somebody. What is under test here is the panel's *reading* — the
// derivation, the classification, the sentence a developer acts on — and
// inserting the rows a reducer would have written is the only way to reach it
// without reimplementing the reducer. Every other test below goes through
// Workspace.Grant, Workspace.Invite and Workspace.RevokeDevice, which is the
// real path.

// ── members ─────────────────────────────────────────────────────────────────

// The founding owner is a member, and the panel says which kind of member: a
// self-signed grant at operation 1 is the root of the trust chain by
// construction (ROADMAP decision 3), and a row that showed "self-signed" with no
// explanation would read like a forgery.
func TestMembersPanelNamesTheFoundingOwner(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	p := h.workspace().Members
	if p.Err != "" {
		t.Fatalf("members panel failed: %s", p.Err)
	}
	if p.Total != 1 {
		t.Fatalf("a freshly founded workspace has %d members, want exactly its founder", p.Total)
	}
	row := p.Rows[0]
	switch {
	case row.Replica != h.replicaID():
		t.Errorf("the member is %s and this device is %s", row.Replica, h.replicaID())
	case !row.Ours:
		t.Error("the founding row is not marked as this device's")
	case row.Role != "owner":
		t.Errorf("the founder holds %q, want owner", row.Role)
	case !row.SelfSigned:
		t.Error("the founding grant is not reported as self-signed, which is what it is")
	case row.Expiring:
		t.Error("the founding capability reports an expiry; nothing renews one, so an " +
			"owner with a window would lock itself out on a timer")
	case row.Note == "":
		t.Error("a self-signed capability is rendered with no explanation")
	}
}

// A conferred capability carries its provenance. `members` is a snapshot of the
// present, so "who said so" is the only thing that makes a role checkable.
func TestMembersPanelCarriesProvenanceForAConferredRole(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()

	subject := newReplicaKey(t)
	if err := h.ws.Grant(ctx, subject, auth.RoleEditor); err != nil {
		t.Fatalf("grant editor: %v", err)
	}

	p := h.workspace().Members
	row, ok := memberRow(p, hex.EncodeToString(subject[:]))
	if !ok {
		t.Fatalf("the granted device is not in the members panel: %+v", p.Rows)
	}
	if row.Role != "editor" {
		t.Errorf("role %q, want editor", row.Role)
	}
	if row.GrantedBy != h.replicaID() {
		t.Errorf("granted_by is %s, want the granting device %s", row.GrantedBy, h.replicaID())
	}
	if row.SelfSigned {
		t.Error("a grant from another key is reported as self-signed")
	}
	if row.Via != local.KindAuthGrant {
		t.Errorf("the record that produced this row is reported as %q, want %s",
			row.Via, local.KindAuthGrant)
	}
	if p.Users < 1 {
		t.Error("the panel counts no users, and §9.1 keeps the human and the device apart " +
			"precisely so that count means something")
	}
}

// A revoked device leaves `members` entirely, so a panel that read only that
// table would render a revocation as an absence — which is the one thing a
// support engineer must not be shown.
func TestMembersPanelShowsARevocationRatherThanAnAbsence(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()

	subject := newReplicaKey(t)
	if err := h.ws.Grant(ctx, subject, auth.RoleEditor); err != nil {
		t.Fatalf("grant editor: %v", err)
	}
	if err := h.ws.RevokeDevice(ctx, subject, 0, "laptop stolen"); err != nil {
		t.Fatalf("revoke: %v", err)
	}

	p := h.workspace().Members
	if _, ok := memberRow(p, hex.EncodeToString(subject[:])); ok {
		t.Error("a revoked device still has a members row")
	}
	var found bool
	for _, r := range p.Revoked {
		if r.Key != hex.EncodeToString(subject[:]) {
			continue
		}
		found = true
		if r.Reason != "laptop stolen" {
			t.Errorf("the revocation reason is %q", r.Reason)
		}
		if r.Effective == 0 {
			t.Error("the revocation has no effective HLC, so its reach is unstated")
		}
		// This revocation was issued with a zero effective HLC, which means
		// "from this transaction" — so it reaches back over nothing and the
		// panel must not dress it up as §9.4's stolen laptop. The retroactive
		// case has its own coverage; what is asserted here is that the flag
		// tracks the revocation's actual reach rather than being decorative.
		if r.Retroactive {
			t.Error("a revocation effective from its own transaction is reported as " +
				"retroactive, so the flag is not measuring reach")
		}
		if r.WasInvite {
			t.Error("a revoked device is reported as a revoked invitation")
		}
	}
	if !found {
		t.Errorf("the revoked key is in neither list: %+v", p)
	}
}

// ── invites ─────────────────────────────────────────────────────────────────

// The invitations panel shows the offer and never the secret. The assertion is
// on the whole serialised panel rather than on a field, because "no secret here"
// is a claim about everything that reaches a browser or a paste buffer.
func TestInvitesPanelShowsTheOfferAndNoSecret(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()

	inv, err := h.ws.Invite(ctx, auth.InviteOptions{
		Role: auth.RoleEditor, Expires: time.Hour, MaxUses: 1, Label: "one seat",
	})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}

	p := h.workspace().Invites
	if p.Err != "" {
		t.Fatalf("invites panel failed: %s", p.Err)
	}
	if p.Total != 1 || p.Live != 1 {
		t.Fatalf("panel reports total=%d live=%d, want one live invitation", p.Total, p.Live)
	}
	row := p.Rows[0]
	switch {
	case row.ID != inv.ID.String():
		t.Errorf("the panel lists invitation %s and Invite returned %s", row.ID, inv.ID)
	case row.Role != "editor":
		t.Errorf("role %q, want editor", row.Role)
	case row.MaxUses != 1:
		t.Errorf("max_uses %d, want the cap that was asked for", row.MaxUses)
	case row.Uses != 0:
		t.Errorf("uses %d on an invitation nobody has redeemed", row.Uses)
	case row.NotAfter == 0:
		t.Error("the invitation has no not_after; §9.5 says an invitation always expires")
	case row.Label != "one seat":
		t.Errorf("label %q", row.Label)
	}

	encoded, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	// The secret half of the URL is everything after the '#'. It exists exactly
	// once, in the value Invite returned, and must not be recoverable from any
	// surface built out of the table.
	secret := inv.URL()
	if i := strings.IndexByte(secret, '#'); i >= 0 {
		secret = secret[i+1:]
	}
	if len(secret) < 16 {
		t.Fatalf("the invitation URL carries no secret fragment to check for: %q", inv.URL())
	}
	if strings.Contains(string(encoded), secret) {
		t.Error("the invitations panel serialises the invitation's secret half")
	}
	if len(inv.Priv) > 0 && strings.Contains(string(encoded), hex.EncodeToString(inv.Priv)) {
		t.Error("the invitations panel serialises the invitation's private key")
	}
}

// The three things the panel must not let a reader assume. They are on the panel
// and not only in the documentation, because the moment somebody is looking at
// this list is the moment they are about to paste a link into a chat window.
func TestInvitesPanelStatesWhatAnInvitationCannotDo(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	p := h.workspace().Invites
	if p.Replicates {
		t.Error("the panel claims invitations replicate. `invites` does not replicate at " +
			"v0.2.0 and §9.5's \"any peer can verify\" is false for a peer that never saw one")
	}
	joined := strings.ToLower(strings.Join(p.Caveats, "\n"))
	for _, want := range []string{"does not replicate", "joinworkspace", "advisory"} {
		if !strings.Contains(joined, want) {
			t.Errorf("the caveats do not mention %q:\n%s", want, strings.Join(p.Caveats, "\n"))
		}
	}
}

// A revoked invitation is still listed, marked, and explained. Removing it would
// be the wrong answer to "why was that link refused".
func TestInvitesPanelMarksARevokedInvitation(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()

	inv, err := h.ws.Invite(ctx, auth.InviteOptions{Role: auth.RoleReader, Expires: time.Hour})
	if err != nil {
		t.Fatalf("mint an invitation: %v", err)
	}
	if err := h.ws.RevokeInvite(ctx, inv.ID); err != nil {
		t.Fatalf("revoke the invitation: %v", err)
	}

	w := h.workspace()
	if len(w.Invites.Rows) != 1 {
		t.Fatalf("a revoked invitation is no longer listed: %+v", w.Invites)
	}
	row := w.Invites.Rows[0]
	if !row.Revoked {
		t.Error("the invitation is not marked revoked")
	}
	if w.Invites.Live != 0 {
		t.Errorf("live=%d with the only invitation revoked", w.Invites.Live)
	}
	if row.Note == "" {
		t.Error("a revoked invitation carries no explanation of what revoking it did " +
			"to the devices that already joined")
	}
	// ROADMAP decision 5: an invitation is revoked by revoking its public key, so
	// it lands in the same table a revoked device does. The members panel has to
	// tell the two apart or a revoked link reads as an expelled colleague.
	var sawInvite bool
	for _, r := range w.Members.Revoked {
		if r.WasInvite {
			sawInvite = true
		}
	}
	if !sawInvite {
		t.Error("the revoked-keys list does not distinguish a revoked invitation from a " +
			"revoked device, and ROADMAP decision 5 makes both the same 32 bytes")
	}
}

// ── governance and the ownership fork ───────────────────────────────────────

// A workspace nobody has transferred: a founder, no transfers, and a sentence
// saying so. An empty transfer list with no note reads as "the panel is broken".
func TestGovernancePanelReportsAnUnforkedChain(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	g := h.workspace().Governance
	if g.Err != "" {
		t.Fatalf("governance panel failed: %s", g.Err)
	}
	if g.Founder != h.replicaID() {
		t.Errorf("founder %s, want this device %s", g.Founder, h.replicaID())
	}
	if g.Forked {
		t.Error("an untouched workspace reports an ownership fork")
	}
	if g.Note == "" {
		t.Error("a chain with no transfers is rendered with no explanation")
	}
}

// DESIGN.md §9.6: one owner, two transfers, two branches. This is the condition
// that freezes governance, and a freeze whose cause is invisible is a workspace
// that has silently stopped accepting membership changes.
func TestGovernancePanelDetectsAnOwnershipFork(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	first, second := newReplicaKey(t), newReplicaKey(t)
	h.forkOwnership(first, second)

	w := h.workspace()
	g := w.Governance
	if !g.Forked {
		t.Fatalf("two transfers out of one owner did not register as a fork: %+v", g)
	}
	if len(g.Transfers) != 2 {
		t.Fatalf("the panel lists %d transfers, want both", len(g.Transfers))
	}
	for _, tr := range g.Transfers {
		if !tr.Branching {
			t.Errorf("transfer to %s is not marked as a branch point", tr.To)
		}
	}
	want := []string{hex.EncodeToString(first[:]), hex.EncodeToString(second[:])}
	for _, k := range want {
		if !contains(g.Claimants, k) {
			t.Errorf("claimant %s is missing from %v", k, g.Claimants)
		}
	}

	// The whole reason this panel exists: §9.6's fork has to reach the workspace
	// state, or the freeze is a thing that happens with no explanation anywhere.
	if w.Status.State != diag.GovernanceFrozen {
		t.Errorf("the workspace reports state=%s with a forked ownership chain, want %s",
			w.Status.State, diag.GovernanceFrozen)
	}
	if !strings.Contains(w.Status.StateReason, "transfer") {
		t.Errorf("the state gives no cause: %q", w.Status.StateReason)
	}
}

// ── the status the log actually supports ────────────────────────────────────

// A quarantined operation moves the workspace out of Active. §14.1 keeps the two
// distinct precisely because the user needs to know the data is present and not
// visible, and until this the field was a constant.
func TestStatusIsDerivedFromTheLogRatherThanLeftAtActive(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	before := h.workspace()
	if before.Status.State != diag.Active {
		t.Fatalf("a healthy workspace reports %s", before.Status.State)
	}
	if before.Status.QuarantinedOps != 0 {
		t.Fatalf("quarantined_ops = %d on a healthy workspace", before.Status.QuarantinedOps)
	}

	// A signed operation from a key that holds no capability: stored, verified,
	// forwarded, and not reduced (ROADMAP decision 1).
	p := newPeer(t)
	if got, _ := p.send(t, h.ws, 1, "test.unknown", 1, []byte("a kind this build cannot name")); got != local.Quarantined {
		t.Fatalf("an unknown kind applied as %v, want it quarantined", got)
	}

	after := h.workspace()
	if after.Quarantine.Total == 0 {
		t.Fatal("nothing is quarantined, so this test is not exercising what it names")
	}
	if after.Status.QuarantinedOps != after.Quarantine.Total {
		t.Errorf("status reports %d quarantined operations and the log holds %d",
			after.Status.QuarantinedOps, after.Quarantine.Total)
	}
	if after.Status.State != diag.Quarantined {
		t.Errorf("state=%s with %d operations stored unapplied, want %s",
			after.Status.State, after.Quarantine.Total, diag.Quarantined)
	}
	if after.Status.StateReason == "" {
		t.Error("a non-Active state with no reason is not a diagnosis (§14.1)")
	}
	if after.StateNote == "" {
		t.Error("the Source reported active and the log says quarantined, and the panel " +
			"does not say which of the two numbers on the page is derived")
	}
}

// What is still not fed is named rather than rendered as zero. A zero meaning
// "nobody computed this" and a zero meaning "there are none" send a developer to
// two different places.
func TestUnfedStatusFieldsAreNamedRatherThanShownAsZero(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	w := h.workspace()
	joined := strings.Join(w.Unfed, "\n")
	for _, want := range []string{"Conflicts", "Epoch"} {
		if !strings.Contains(joined, want) {
			t.Errorf("%s reads zero and is not on the unfed list:\n%s", want, joined)
		}
	}
	if w.Status.Conflicts != 0 {
		t.Errorf("Conflicts is %d, and no conflict-record table exists to count from",
			w.Status.Conflicts)
	}
}

// ── why a peer was refused ──────────────────────────────────────────────────

// §8.4's ledger is where a machine-readable refusal survives a restart, and the
// peers panel is where somebody looks for it. The row has to carry the code, say
// whether it is one of §14.2's, and explain what to do about it.
func TestPeersPanelReportsWhyAPeerWasRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t)

	endpoint := h.recordStrike(diag.ReasonUnauthorized, 3, true)

	p := h.workspace().Peers
	if len(p.Refusals) != 1 {
		t.Fatalf("the peers panel shows %d refusals, want the one in the ledger", len(p.Refusals))
	}
	r := p.Refusals[0]
	switch {
	case r.Endpoint != endpoint:
		t.Errorf("endpoint %s, want %s", r.Endpoint, endpoint)
	case r.Reason != diag.ReasonUnauthorized:
		t.Errorf("reason_code %q, want %s", r.Reason, diag.ReasonUnauthorized)
	case !r.Known:
		t.Error("unauthorized is one of §14.2's codes and the row says it is not")
	case r.Strikes != 3:
		t.Errorf("strikes %d", r.Strikes)
	case !r.Blocked:
		t.Error("a blocked endpoint is not reported as blocked, and only a person clears one")
	case r.Explain == "":
		t.Error("the refusal has no explanation, which is the only part of it anyone can act on")
	}
	if !strings.Contains(r.Explain, "capability") {
		t.Errorf("the explanation of an unauthorized refusal does not mention a "+
			"capability:\n%s", r.Explain)
	}
	if p.RefusalNote == "" {
		t.Error("nothing explains why a session's own reason_code can be empty while a " +
			"refusal sits in the ledger below it")
	}
}

// A code the ledger holds that this build does not know is shown, not blanked.
// An unknown code is exactly the case a closed set has to survive meeting.
func TestAnUnknownRefusalCodeIsShownRatherThanBlanked(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	h.recordStrike("wormhole_collapsed", 1, false)

	p := h.workspace().Peers
	if len(p.Refusals) != 1 {
		t.Fatalf("%d refusals", len(p.Refusals))
	}
	r := p.Refusals[0]
	if r.Reason != "wormhole_collapsed" {
		t.Errorf("reason %q, want the value the ledger holds", r.Reason)
	}
	if r.Known {
		t.Error("an invented code is reported as one of §14.2's")
	}
	if !strings.Contains(r.Explain, "no explanation") {
		t.Errorf("the panel invents an explanation for a code it does not know:\n%s", r.Explain)
	}
}

// ── the panels are reachable, and they render ───────────────────────────────

func TestTheIdentityPanelsHaveTheirOwnURLs(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.ws.Invite(ctx, auth.InviteOptions{Role: auth.RoleEditor, Expires: time.Hour, Label: "seat"}); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"members", "invites"} {
		rec := h.get("/_allons/dev/panel/" + name)
		if rec.Code != 200 {
			t.Fatalf("GET panel/%s = %d: %s", name, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, name) {
			t.Errorf("the %s panel does not render its own name", name)
		}
	}
	// The index links to them, or nobody finds them.
	index := h.get("/_allons/dev").Body.String()
	for _, name := range []string{"members", "invites"} {
		if !strings.Contains(index, "/panel/"+name) {
			t.Errorf("the index has no link to the %s panel", name)
		}
	}
	if !strings.Contains(index, "seat") {
		t.Error("the index does not render the invitation's label, so the panel is not on it")
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

func newReplicaKey(t *testing.T) local.ReplicaID {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var id local.ReplicaID
	copy(id[:], pub)
	return id
}

func memberRow(p inspector.MembersPanel, replica string) (inspector.MemberRow, bool) {
	for _, r := range p.Rows {
		if r.Replica == replica {
			return r, true
		}
	}
	return inspector.MemberRow{}, false
}

func contains(all []string, want string) bool {
	for _, v := range all {
		if v == want {
			return true
		}
	}
	return false
}

// forkOwnership writes the two `auth.transfer_owner` records DESIGN.md §9.6's
// fork is made of.
//
// Written directly rather than emitted, because there is no API that emits one:
// local/identity_api.go has Grant, RevokeDevice, Retire, Invite, Enroll and
// RevokeInvite, and `auth.transfer_owner` is not among them. The reducer that
// would write these rows is tested in package local; what is tested here is that
// the panel reads them, classifies the branch point, and moves the workspace's
// state — none of which depends on how the rows arrived.
func (h *harness) forkOwnership(first, second local.ReplicaID) {
	h.t.Helper()
	owner, err := hex.DecodeString(h.replicaID())
	if err != nil {
		h.t.Fatal(err)
	}
	if err := h.ws.Commit(context.Background(), func(tx *local.Tx) error {
		for i, to := range []local.ReplicaID{first, second} {
			op := make([]byte, 32)
			op[0] = byte(0xF0 + i)
			if _, err := tx.Exec(
				`INSERT INTO membership_history
				   (workspace_id, seq, op_id, kind, subject, role, effective_hlc, actor, cert,
				    hlc, author_seq, subject_user, not_before, not_after, from_key, invite_id, branch)
				 VALUES (?, (SELECT COALESCE(MAX(seq), 0) + 1 FROM membership_history WHERE workspace_id = ?),
				         ?, ?, ?, 3, 0, ?, x'', ?, 9, NULL, 0, NULL, NULL, NULL, NULL)`,
				tx.WorkspaceID(), tx.WorkspaceID(), op, local.KindAuthTransferOwner,
				to[:], owner, int64(100+i)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		h.t.Fatalf("write the forked ownership chain: %v", err)
	}
}

// recordStrike writes one row of DESIGN.md §8.4's durable ledger, which is what
// the sync engine writes when it refuses a peer. Written directly for the same
// reason forkOwnership is: reaching it through the engine would need a refused
// handshake over a transport, and what is under test is the panel.
func (h *harness) recordStrike(reason diag.ReasonCode, strikes int, blocked bool) string {
	h.t.Helper()
	endpoint := make([]byte, 32)
	for i := range endpoint {
		endpoint[i] = byte(i + 1)
	}
	block := 0
	if blocked {
		block = 1
	}
	if err := h.ws.Commit(context.Background(), func(tx *local.Tx) error {
		_, err := tx.Exec(
			`INSERT INTO peer_strikes
			   (workspace_id, endpoint_id, strikes, blocked, quarantined_until,
			    last_reason, last_strike_at)
			 VALUES (?, ?, ?, ?, NULL, ?, ?)`,
			tx.WorkspaceID(), endpoint, strikes, block, string(reason),
			time.Now().UnixMilli())
		return err
	}); err != nil {
		h.t.Fatalf("write the strike ledger row: %v", err)
	}
	return hex.EncodeToString(endpoint)
}
