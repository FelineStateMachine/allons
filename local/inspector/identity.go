package inspector

import (
	"context"
	"database/sql"
	"encoding/hex"
	"sort"
	"strconv"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/diag"
)

// The identity panels of DESIGN.md §14.5, which arrive with §9's mechanism.
//
// Until v0.2.0 the inspector could say which peer was stuck and not *why it was
// refused*, which for an identity system is the whole question. A membership
// change is an ordinary replicated operation, so it is already visible in the
// last-command panel as `auth.grant` — and a hex payload beside a kind string is
// not an answer to "why can Dana's iPad not write". These three panels are:
//
//   - Members — who holds what, since when, until when, and who said so. The
//     provenance columns are the point: `members` is a snapshot of the present
//     (local/identity_api.go says so), and a snapshot with no provenance cannot
//     answer the only question anybody asks of it.
//   - Invites — the outstanding offers, their caps, their usage, and their
//     revocation. Never the secret half: local/identity_api.go's Invites returns
//     [auth.InviteRef] for exactly this reason, and this panel reads the same
//     columns rather than the invitation body.
//   - Governance — the founding grant, the ownership chain, and §9.6's fork.
//
// # Why this reads tables and not local
//
// Everything here is a SELECT against the same query-only handle every other
// panel uses, so no new plumbing crosses the Source interface and a workspace
// whose adapter is a version behind still renders these. It costs one import —
// local/auth — for the role vocabulary, and that import earns its place: the
// alternative is a second copy of "0 reader 1 editor 2 admin 3 owner" in a
// package that has no way to notice when it stops agreeing with the first.
//
// # What these panels must not imply
//
// Four things are missing at v0.2.0 and a panel that renders around them
// silently would be worse than no panel. Each is stated by the panel that would
// otherwise imply it works: `invites` does not replicate, so §9.5's "any peer
// can verify" is false for a peer that never saw the invitation; there is no
// supported way to *join* a workspace, so an invitation is redeemable only by a
// device that already holds the log; a capability that expires has no renewal;
// and a revocation cannot be back-dated, so §9.4's stolen laptop is unreachable
// from the public API.

// ── panel: members ──────────────────────────────────────────────────────────

// MembersPanel is who holds a capability in this workspace now (DESIGN.md §9.2,
// §3.1).
type MembersPanel struct {
	Rows []MemberRow `json:"rows,omitempty"`
	// Total is the number of member rows, which is not the number of *people*:
	// §9.1 keeps the human and the device apart, and one user may hold several
	// replicas.
	Total int `json:"total"`
	// Users is how many distinct user ids those replicas belong to.
	Users int `json:"users"`
	// Revoked lists withdrawn keys with the HLC their authority stopped at.
	// They have no `members` row by construction, so a panel that read only
	// `members` would show a revocation as an absence.
	Revoked []RevokedRow `json:"revoked,omitempty"`
	// Note explains an empty or surprising panel.
	Note string `json:"note,omitempty"`
	Err  string `json:"error,omitempty"`
}

// MemberRow is one capability, with the provenance that makes it checkable.
type MemberRow struct {
	Replica string `json:"replica"`
	// Ours marks this device, which is the row a developer looks for first.
	Ours bool   `json:"ours"`
	User string `json:"user"`
	Role string `json:"role"`
	// RoleValue is the raw column. A role this build cannot name is rendered
	// rather than hidden — an unknown role is exactly the case §10.2's
	// forward-compatibility rules exist for.
	RoleValue int `json:"role_value"`
	// NotBefore and NotAfter are §9.3 rule 5's half-open window, evaluated at
	// an operation's HLC and never against a clock. Zero NotAfter means no
	// expiry.
	NotBefore uint64 `json:"not_before"`
	NotAfter  uint64 `json:"not_after,omitempty"`
	// Expiring reports that this capability has an end, and Expired that the
	// end is below the newest operation this replica holds. "Expired" is
	// therefore a statement about the log, not about the wall clock, which is
	// the only form of it two replicas can agree on.
	Expiring bool `json:"expiring"`
	Expired  bool `json:"expired"`
	// GrantedBy is the key that conferred it; GrantedHLC is when.
	GrantedBy  string `json:"granted_by"`
	GrantedHLC uint64 `json:"granted_hlc"`
	// Via is the operation kind that produced the current record — `auth.grant`
	// for a conferred capability, `auth.enroll` for a redeemed invitation — and
	// Invite is the invitation, when it was one.
	Via    string `json:"via,omitempty"`
	Invite string `json:"invite,omitempty"`
	// SelfSigned marks a capability whose issuer is its own subject. The
	// founding owner is one by construction (ROADMAP decision 3) and no other
	// row should be.
	SelfSigned bool `json:"self_signed"`
	// Note is per-row prose where the row needs it.
	Note string `json:"note,omitempty"`
}

// RevokedRow is one withdrawn key.
type RevokedRow struct {
	Key string `json:"key"`
	// Effective is the HLC from which nothing signed by this key counts.
	Effective uint64 `json:"effective_hlc"`
	// Retroactive reports that the revocation reaches back before the operation
	// that ordered it — §9.4's stolen laptop, which is the case this whole
	// panel exists to make visible. Reachable from the public API since
	// Workspace.RevokeDevice gained its effective-HLC parameter; it was always
	// false before that, and the panel said so.
	Retroactive bool   `json:"retroactive"`
	Reason      string `json:"reason,omitempty"`
	RevokedBy   string `json:"revoked_by"`
	// WasInvite marks a revoked invitation rather than a revoked device. Both
	// are 32-byte keys and revocation means the same for both (ROADMAP
	// decision 5), so the distinction is a join and not a column.
	WasInvite bool `json:"was_invite"`
}

func membersPanel(ctx context.Context, t Workspace, maxHLC uint64) MembersPanel {
	var p MembersPanel

	rows, err := t.Read.QueryContext(ctx,
		`SELECT m.replica_id, m.user_id, m.role, m.not_before, m.not_after,
		        m.granted_by, m.granted_hlc,
		        (SELECT h.kind FROM membership_history h
		          WHERE h.workspace_id = m.workspace_id AND h.subject = m.replica_id
		          ORDER BY h.hlc DESC, h.seq DESC LIMIT 1),
		        (SELECT h.invite_id FROM membership_history h
		          WHERE h.workspace_id = m.workspace_id AND h.subject = m.replica_id
		            AND h.invite_id IS NOT NULL
		          ORDER BY h.hlc DESC, h.seq DESC LIMIT 1)
		   FROM members m
		  WHERE m.workspace_id = ?
		  ORDER BY m.role DESC, m.replica_id`, hexArg(t.ID))
	if err != nil {
		p.Err = "read the members list: " + err.Error()
		return p
	}
	users := map[string]bool{}
	for rows.Next() {
		var (
			r                         MemberRow
			replica, user, by, invite []byte
			role, notBefore, granted  int64
			// NULL not_after means no expiry (0001_framework.sql), which is the
			// ordinary case for a granted capability and the only case for the
			// founding owner. Scanning it into an int64 fails on the row this
			// panel exists to show first.
			notAfter sql.NullInt64
			via      sql.NullString
		)
		if err := rows.Scan(&replica, &user, &role, &notBefore, &notAfter,
			&by, &granted, &via, &invite); err != nil {
			rows.Close()
			p.Err = "read a member: " + err.Error()
			return p
		}
		r.Replica = hex.EncodeToString(replica)
		r.Ours = r.Replica == t.Replica
		r.User = hex.EncodeToString(user)
		r.RoleValue = int(role)
		r.Role = roleName(role)
		r.NotBefore = uint64(notBefore)
		r.NotAfter = uint64(notAfter.Int64)
		r.GrantedBy = hex.EncodeToString(by)
		r.GrantedHLC = uint64(granted)
		r.Via = via.String
		if len(invite) > 0 {
			r.Invite = inviteIDText(invite)
		}
		r.SelfSigned = r.GrantedBy == r.Replica
		r.Expiring = r.NotAfter != 0
		// Against the log's own newest reading, never against time.Now: §9.3
		// rule 5 is evaluated at an operation's HLC precisely so that two
		// replicas reach the same verdict, and a panel that used the wall clock
		// would disagree with the authorization check it is describing.
		r.Expired = r.Expiring && maxHLC >= r.NotAfter
		switch {
		case r.Expired:
			r.Note = "this capability's window closed at hlc " +
				strconv.FormatUint(r.NotAfter, 10) + " — operations authored at or after " +
				"it are refused, and DESIGN specifies no renewal (§9.4), so nothing " +
				"reopens it but a fresh grant"
		case r.SelfSigned && r.GrantedHLC == 0:
			r.Note = "the founding owner: a self-signed grant as operation 1 " +
				"(ROADMAP decision 3), or the row 0002 synthesized for an upgraded " +
				"v0.1.0 workspace"
		case r.SelfSigned:
			r.Note = "self-signed and not the founding grant — a capability nobody " +
				"above this key conferred"
		}
		users[r.User] = true
		p.Rows = append(p.Rows, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		p.Err = "read the members list: " + err.Error()
		return p
	}
	p.Total = len(p.Rows)
	p.Users = len(users)

	p.Revoked = revokedRows(ctx, t)
	if p.Total == 0 && p.Err == "" {
		p.Note = "no device holds a capability in this workspace. A workspace founded " +
			"by this build has an owner as operation 1, so an empty list means either " +
			"the founding grant has not replicated here or the membership reducers did " +
			"not run"
	}
	return p
}

func revokedRows(ctx context.Context, t Workspace) []RevokedRow {
	// The authoring HLC comes from membership_history, because `revocations`
	// records the *reach* and not the moment. Both are needed for one question
	// worth answering on sight: a revocation whose effective_hlc sits below the
	// operation that ordered it is §9.4's retroactive one, and every operation
	// the subject authored in between has been un-applied.
	rows, err := t.Read.QueryContext(ctx,
		`SELECT r.replica_id, r.effective_hlc, COALESCE(r.reason, ''), r.revoked_by,
		        EXISTS (SELECT 1 FROM invites i
		                 WHERE i.workspace_id = r.workspace_id AND i.invite_pub = r.replica_id),
		        (SELECT MIN(h.hlc) FROM membership_history h
		          WHERE h.workspace_id = r.workspace_id AND h.kind = 'auth.revoke'
		            AND h.subject = r.replica_id AND h.effective_hlc = r.effective_hlc)
		   FROM revocations r
		  WHERE r.workspace_id = ?
		  ORDER BY r.effective_hlc DESC`, hexArg(t.ID))
	if err != nil {
		return nil
	}
	defer rows.Close()

	var out []RevokedRow
	for rows.Next() {
		var (
			r         RevokedRow
			key, by   []byte
			effective int64
			isInvite  int
			authored  *int64
		)
		if err := rows.Scan(&key, &effective, &r.Reason, &by, &isInvite, &authored); err != nil {
			return out
		}
		r.Key = hex.EncodeToString(key)
		r.Effective = uint64(effective)
		r.RevokedBy = hex.EncodeToString(by)
		r.WasInvite = isInvite != 0
		r.Retroactive = authored != nil && uint64(*authored) > r.Effective
		out = append(out, r)
	}
	return out
}

// ── panel: invites ──────────────────────────────────────────────────────────

// InvitesPanel is DESIGN.md §9.5's outstanding offers.
//
// It never carries a secret, and that is structural rather than a filter applied
// on the way out: the `invites` table has no column for an invitation's private
// half (0002_identity.sql says why), so there is nothing here to leak. The URL a
// person pastes exists exactly once, at the moment Workspace.Invite returns.
type InvitesPanel struct {
	Rows  []InviteRow `json:"rows,omitempty"`
	Total int         `json:"total"`
	// Live counts invitations that are neither revoked, nor spent, nor past
	// their not_after as of the newest operation this replica holds.
	Live int `json:"live"`
	// Replicates reports whether the invitation table travels between peers. It
	// is false at v0.2.0 and it is a field rather than prose because a UI that
	// rendered this panel without it would be asserting §9.5's "any peer can
	// verify", which is not true here.
	Replicates bool `json:"replicates"`
	// Caveats are the things this panel must not let a reader assume.
	Caveats []string `json:"caveats,omitempty"`
	Note    string   `json:"note,omitempty"`
	Err     string   `json:"error,omitempty"`
}

// InviteRow is one invitation as it is safe to display.
type InviteRow struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	// RoleValue is the raw column, for a role this build cannot name.
	RoleValue int    `json:"role_value"`
	Label     string `json:"label,omitempty"`
	// NotAfter is the HLC the invitation stops being redeemable at. An
	// invitation always expires (§9.5), so this is never zero in a well-formed
	// row.
	NotAfter uint64 `json:"not_after"`
	Expired  bool   `json:"expired"`
	// MaxUses is §9.5's advisory cap, zero for unbounded, and Uses is how many
	// enrollments *this replica has observed* against it — which is the honest
	// number, since a partitioned peer has seen fewer and no replica can know
	// the total (ROADMAP decision 4).
	MaxUses uint32 `json:"max_uses"`
	Uses    int    `json:"uses"`
	Spent   bool   `json:"spent"`
	Revoked bool   `json:"revoked"`
	// IssuedBy is the admin key from the issuer's certificate, and IssuedHLC is
	// when this replica minted or first observed the invitation.
	IssuedBy  string `json:"issued_by"`
	IssuedHLC uint64 `json:"issued_hlc"`
	// Redeemers are the replicas that enrolled against this invitation, which is
	// §9.5's "who let this device in is always answerable".
	Redeemers []string `json:"redeemers,omitempty"`
	Note      string   `json:"note,omitempty"`
}

func invitesPanel(ctx context.Context, t Workspace, maxHLC uint64) InvitesPanel {
	p := InvitesPanel{
		Replicates: false,
		Caveats: []string{
			"`invites` does not replicate at v0.2.0, so this list is what *this* device " +
				"holds. A peer that never saw an invitation cannot verify an enrollment " +
				"against it and quarantines it instead — DESIGN.md §9.5's \"any peer can " +
				"verify\" is not yet true.",
			"An invitation confers a capability and does not hand over the workspace. " +
				"DESIGN.md §3.1's App.JoinWorkspace does not exist, so the only device that " +
				"can redeem one is a device that already holds a copy of this log.",
			"An invitation's `uses` is what this replica has observed. The cap is " +
				"advisory by DESIGN.md §9.5's own words and two devices redeeming a " +
				"single-use link across a partition is not prevented.",
		},
	}

	rows, err := t.Read.QueryContext(ctx,
		`SELECT i.invite_id, i.role, i.not_after, i.max_uses, i.issued_by, i.issued_hlc,
		        COALESCE(i.label, ''),
		        (SELECT COUNT(*) FROM membership_history h
		          WHERE h.workspace_id = i.workspace_id AND h.invite_id = i.invite_id),
		        EXISTS (SELECT 1 FROM revocations r
		                 WHERE r.workspace_id = i.workspace_id AND r.replica_id = i.invite_pub)
		   FROM invites i
		  WHERE i.workspace_id = ?
		  ORDER BY i.issued_hlc DESC`, hexArg(t.ID))
	if err != nil {
		p.Err = "read the invitations: " + err.Error()
		return p
	}
	var raw [][]byte
	for rows.Next() {
		var (
			r                  InviteRow
			id, by             []byte
			role, notAfter     int64
			maxUses, issuedHLC int64
			uses, revoked      int
		)
		if err := rows.Scan(&id, &role, &notAfter, &maxUses, &by, &issuedHLC,
			&r.Label, &uses, &revoked); err != nil {
			rows.Close()
			p.Err = "read an invitation: " + err.Error()
			return p
		}
		raw = append(raw, id)
		r.ID = inviteIDText(id)
		r.RoleValue = int(role)
		r.Role = roleName(role)
		r.NotAfter = uint64(notAfter)
		r.MaxUses = uint32(maxUses)
		r.IssuedBy = hex.EncodeToString(by)
		r.IssuedHLC = uint64(issuedHLC)
		r.Uses = uses
		r.Revoked = revoked != 0
		r.Expired = r.NotAfter != 0 && maxHLC >= r.NotAfter
		r.Spent = r.MaxUses > 0 && uint32(uses) >= r.MaxUses
		p.Rows = append(p.Rows, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		p.Err = "read the invitations: " + err.Error()
		return p
	}

	for i := range p.Rows {
		p.Rows[i].Redeemers = redeemers(ctx, t, raw[i])
		switch {
		case p.Rows[i].Revoked:
			p.Rows[i].Note = "revoked — future enrollments are refused; the devices " +
				"that already joined stay in, and expelling one is a revocation naming it"
		case p.Rows[i].Expired:
			p.Rows[i].Note = "past its not_after as of the newest operation held here, " +
				"so an enrollment authored at or after that HLC is refused"
		case p.Rows[i].Spent:
			p.Rows[i].Note = "its observed uses have reached max_uses, so this replica " +
				"quarantines further enrollments against it"
		default:
			p.Live++
		}
	}
	p.Total = len(p.Rows)
	if p.Total == 0 {
		p.Note = "this device holds no invitation. That is not a claim about the " +
			"workspace: invitations do not replicate, so another member may hold some"
	}
	return p
}

func redeemers(ctx context.Context, t Workspace, inviteID []byte) []string {
	rows, err := t.Read.QueryContext(ctx,
		`SELECT subject FROM membership_history
		  WHERE workspace_id = ? AND invite_id = ?
		  ORDER BY hlc`, hexArg(t.ID), inviteID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var subject []byte
		if err := rows.Scan(&subject); err != nil {
			return out
		}
		out = append(out, hex.EncodeToString(subject))
	}
	return out
}

// ── panel: governance ───────────────────────────────────────────────────────

// GovernancePanel is DESIGN.md §9.3 rule 3 and §9.6: who founded this workspace,
// where ownership went, and whether the chain forked.
//
// The fork is the reason this panel exists rather than being three more rows on
// the members panel. §9.6 freezes `auth.*` operations when an owner has signed
// more than one transfer, and a freeze that a developer cannot see the cause of
// is a workspace that has silently stopped accepting membership changes.
type GovernancePanel struct {
	// Founder is the subject of the self-signed grant at operation 1.
	Founder string `json:"founder,omitempty"`
	// Transfers is every applied `auth.transfer_owner`, oldest first.
	Transfers []TransferRow `json:"transfers,omitempty"`
	// Forked reports §9.6's condition: some owner signed more than one transfer.
	Forked bool `json:"forked"`
	// Claimants are the keys the live branches end at, when the chain forked.
	Claimants []string `json:"claimants,omitempty"`
	// Resolved counts `auth.fork_resolved` records. Recording one does not clear
	// anything at v0.2.0 and the panel says so rather than implying a cure.
	Resolved int    `json:"resolved"`
	Note     string `json:"note,omitempty"`
	Err      string `json:"error,omitempty"`
}

// TransferRow is one ownership handover.
type TransferRow struct {
	From string `json:"from"`
	To   string `json:"to"`
	HLC  uint64 `json:"hlc"`
	Op   string `json:"op"`
	// Branching marks a transfer signed by an owner who signed another one too,
	// which is the branch point §9.6 is about.
	Branching bool `json:"branching"`
}

func governancePanel(ctx context.Context, t Workspace) GovernancePanel {
	var p GovernancePanel

	// The founding grant, by the same three conditions auth.genesisOwner uses:
	// a grant, at its author's operation 1, self-signed, conferring owner
	// (ROADMAP decision 3). Lowest op id wins if a broken history somehow holds
	// several, so two replicas facing it agree with each other.
	var founder []byte
	err := t.Read.QueryRowContext(ctx,
		`SELECT subject FROM membership_history
		  WHERE workspace_id = ? AND kind = 'auth.grant' AND author_seq = 1
		    AND actor = subject AND role = 3
		  ORDER BY op_id LIMIT 1`, hexArg(t.ID)).Scan(&founder)
	if err == nil {
		p.Founder = hex.EncodeToString(founder)
	}

	rows, err := t.Read.QueryContext(ctx,
		`SELECT actor, subject, hlc, op_id FROM membership_history
		  WHERE workspace_id = ? AND kind = 'auth.transfer_owner'
		  ORDER BY hlc, op_id`, hexArg(t.ID))
	if err != nil {
		p.Err = "read the ownership chain: " + err.Error()
		return p
	}
	byIssuer := map[string]int{}
	for rows.Next() {
		var (
			r            TransferRow
			from, to, op []byte
			hlc          int64
		)
		if err := rows.Scan(&from, &to, &hlc, &op); err != nil {
			rows.Close()
			p.Err = "read an ownership transfer: " + err.Error()
			return p
		}
		r.From = hex.EncodeToString(from)
		r.To = hex.EncodeToString(to)
		r.HLC = uint64(hlc)
		r.Op = hex.EncodeToString(op)
		byIssuer[r.From]++
		p.Transfers = append(p.Transfers, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		p.Err = "read the ownership chain: " + err.Error()
		return p
	}

	// §9.6's fork is a *branch point*, not two distinct final owners: two
	// transfers out of one owner mean two people once believed they were
	// handing over, and the freeze is about the grants made under each belief.
	// This is auth.longestChain's condition, computed from the same rows.
	//
	// A transfer only reaches membership_history if it was authorized, which
	// means its author held owner at its HLC — so "an author with two transfers"
	// and "an owner who signed two transfers" are the same set here.
	claim := map[string]bool{}
	for i := range p.Transfers {
		if byIssuer[p.Transfers[i].From] > 1 {
			p.Transfers[i].Branching = true
			p.Forked = true
			claim[p.Transfers[i].To] = true
		}
	}
	for k := range claim {
		p.Claimants = append(p.Claimants, k)
	}
	sort.Strings(p.Claimants)

	_ = t.Read.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM membership_history
		  WHERE workspace_id = ? AND kind = 'auth.fork_resolved'`,
		hexArg(t.ID)).Scan(&p.Resolved)

	switch {
	case p.Forked && p.Resolved > 0:
		p.Note = "an ownership fork was acknowledged by " + strconv.Itoa(p.Resolved) +
			" auth.fork_resolved record(s). Recording one does not clear the freeze in " +
			"this build — local/auth_reduce.go's forkResolvedReducer records it and says " +
			"so — it is what a build with the freeze will read to know the fork was settled"
	case p.Forked:
		p.Note = "an owner signed more than one ownership transfer (DESIGN.md §9.6). " +
			"Capabilities granted under a losing branch remain valid and are recorded " +
			"with their branch; what §9.6 stops is the fork compounding"
	case len(p.Transfers) == 0 && p.Founder != "":
		p.Note = "ownership has never been transferred: the founding grant still holds it"
	case p.Founder == "":
		p.Note = "no founding grant is visible here. A workspace created by v0.2.0 has " +
			"one as operation 1 (ROADMAP decision 3), so this means it has not replicated " +
			"to this device or the migration that synthesizes it did not run"
	}
	return p
}

// ── the refusal a peer got ──────────────────────────────────────────────────

// RefusalRow is one entry of DESIGN.md §8.4's durable strike ledger, which is
// where a machine-readable refusal reason actually survives.
//
// It is keyed by endpoint and not by replica, matching the ledger: a strike is
// usually earned before the handshake has established which replica is talking
// (0002_identity.sql). That is also why it cannot simply be joined onto a
// session row — see PeersPanel.RefusalNote.
type RefusalRow struct {
	Endpoint string `json:"endpoint"`
	Strikes  int    `json:"strikes"`
	// Blocked is §8.4's across-sessions limit: the endpoint will not be dialled
	// or accepted until a person clears it.
	Blocked bool `json:"blocked"`
	// QuarantinedUntil is when a strike-limit ejection expires, zero when the
	// endpoint is not quarantined.
	QuarantinedUntil time.Time `json:"quarantined_until,omitzero"`
	// Reason is the §14.2 reason code the ledger recorded, which is the same
	// value the log line carries, so a panel and a grep agree.
	Reason diag.ReasonCode `json:"reason_code,omitempty"`
	// Known reports whether Reason is one of §14.2's closed set. A ledger row
	// carrying something else is worth seeing rather than blanking.
	Known    bool      `json:"known"`
	LastAt   time.Time `json:"last_strike_at,omitzero"`
	Explain  string    `json:"explain,omitempty"`
	Replicas []string  `json:"replicas,omitempty"`
}

func refusalRows(ctx context.Context, t Workspace) ([]RefusalRow, error) {
	rows, err := t.Read.QueryContext(ctx,
		`SELECT s.endpoint_id, s.strikes, s.blocked, s.quarantined_until,
		        COALESCE(s.last_reason, ''), s.last_strike_at
		   FROM peer_strikes s
		  WHERE s.workspace_id = ?
		  ORDER BY s.blocked DESC, s.strikes DESC, s.endpoint_id`, hexArg(t.ID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RefusalRow
	for rows.Next() {
		var (
			r              RefusalRow
			endpoint       []byte
			strikes, block int64
			until, at      *int64
			reason         string
		)
		if err := rows.Scan(&endpoint, &strikes, &block, &until, &reason, &at); err != nil {
			return out, err
		}
		r.Endpoint = hex.EncodeToString(endpoint)
		r.Strikes = int(strikes)
		r.Blocked = block != 0
		if until != nil {
			r.QuarantinedUntil = time.UnixMilli(*until)
		}
		if at != nil {
			r.LastAt = time.UnixMilli(*at)
		}
		r.Reason = diag.ReasonCode(reason)
		r.Known = r.Reason.Valid()
		r.Explain = explainRefusal(r.Reason, r.Blocked)
		r.Replicas = endpointReplicas(ctx, t, endpoint)
		out = append(out, r)
	}
	return out, rows.Err()
}

// endpointReplicas resolves an endpoint back to the replicas that have been
// seen at it (`endpoints` is many-to-one, §9.1). It is a hint and labelled as
// one: an endpoint key can rotate without touching membership.
func endpointReplicas(ctx context.Context, t Workspace, endpoint []byte) []string {
	rows, err := t.Read.QueryContext(ctx,
		`SELECT replica_id FROM endpoints
		  WHERE workspace_id = ? AND endpoint_id = ?
		  ORDER BY replica_id`, hexArg(t.ID), endpoint)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id []byte
		if err := rows.Scan(&id); err != nil {
			return out
		}
		out = append(out, hex.EncodeToString(id))
	}
	return out
}

// explainRefusal turns a reason code into one sentence of cause and one of
// action (DESIGN.md §14.6). It maps the codes a *handshake* can produce and
// says so for the rest, rather than inventing an explanation for a code that
// describes an operation.
func explainRefusal(c diag.ReasonCode, blocked bool) string {
	var s string
	switch c {
	case diag.ReasonUnauthorized:
		s = "the peer presented no capability for this workspace, or one that does " +
			"not verify. It needs an auth.grant from an admin or an owner, or an " +
			"invitation to enroll against — until then this is the ordinary state of " +
			"a device that has not been let in yet."
	case diag.ReasonSchemaHashMismatch:
		s = "the peer claims this schema version with a different schema hash, which " +
			"means one of the two builds has edited generator output (§10.2). " +
			"Regenerate and rebuild; no operations flow until the hashes agree."
	case diag.ReasonBadSignature:
		s = "an envelope did not verify against its author's key. Nothing signed by " +
			"that key is admitted, and the peer is striked (§8.4)."
	case diag.ReasonMalformedFrame:
		s = "the bytes did not decode as a frame this protocol version defines."
	case diag.ReasonFrameTooLarge:
		s = "a frame exceeded the negotiated max_frame."
	case diag.ReasonQuotaExceeded:
		s = "a per-peer or global limit was hit. Limits delay rather than reject " +
			"(§16.1a), so this bounds resource use and loses no operation."
	case "":
		return ""
	default:
		s = "the ledger recorded reason code " + string(c) + ", which this build has " +
			"no explanation for."
	}
	if blocked {
		s += " This endpoint has reached §8.4's across-sessions limit and will not be " +
			"dialled or accepted until a person clears it."
	}
	return s
}

// ── shared ──────────────────────────────────────────────────────────────────

// roleName maps the `role` column onto local/auth's vocabulary. The mapping is
// imported rather than repeated: 0001_framework.sql fixes the values and
// auth.Role is the one declaration of what they are called, so a role this
// build cannot name renders as its number instead of as a wrong word.
// inviteIDText renders an invitation identifier the way auth.InviteID does, so
// the panel, Workspace.Invites, and the URL a person pasted all spell the same
// invitation the same way. Hex would be a fourth spelling of a value that
// already has one.
func inviteIDText(b []byte) string {
	var id auth.InviteID
	if len(b) != len(id) {
		return hex.EncodeToString(b)
	}
	copy(id[:], b)
	return id.String()
}

func roleName(v int64) string {
	r := auth.Role(v)
	if v < 0 || !r.Valid() {
		return "role(" + strconv.FormatInt(v, 10) + ")"
	}
	return r.String()
}
