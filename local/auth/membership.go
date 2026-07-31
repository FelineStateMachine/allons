package auth

import (
	"fmt"
	"sort"

	"github.com/FelineStateMachine/allons/local/oplog"
)

// Membership, and DESIGN.md §9.3's conflict rules as pure functions over a set
// of records.
//
// "Membership is the one place where last writer wins is dangerous." The five
// rules are quoted verbatim beside the functions that implement them. Each is a
// function of (records, subject, HLC) and nothing else: no clock, no database,
// no network. That is what lets §9.4's re-evaluation pass replay the same
// decisions over already-applied operations and reach the same answers — a rule
// that consulted anything outside its arguments would give one answer on the
// live path and a different one on the replay, and the difference would be
// materialised state that no test comparing fully-synced replicas can see.

// Member is one row of the materialized membership view — `members` in
// 0001_framework.sql, field for field, minus the workspace id the caller
// already knows. It is what `Workspace.Members` returns (DESIGN.md §3.1).
type Member struct {
	ReplicaID ReplicaID
	UserID    UserID
	Role      Role
	NotBefore HLC
	NotAfter  HLC // zero = no expiry, matching the NULL in the schema
	GrantedBy SubjectKey
	// GrantedHLC is when the grant was authored, which is also the HLC at
	// which any expiry on GrantedBy's own capability is judged.
	GrantedHLC HLC
	// Cert is the signed capability, retained verbatim (0001_framework.sql:38)
	// — the issuer's bytes, not this build's re-encoding of them, so that an
	// audit years from now checks the signature that was actually made.
	Cert []byte
}

// Record is one membership-affecting operation, reduced to what §9.3's rules
// need. It is deliberately flat and payload-free: the rules are set operations
// over facts, and a rule that had to decode a payload would be a rule that
// could fail.
//
// The set is unordered and duplicates are harmless — every rule below is a
// minimum, a maximum, or an existence test, so applying it twice changes
// nothing. That is the same property that makes reducers commutative
// (DESIGN.md §7.3) and it is required here for the same reason: records arrive
// in whatever order peers relay them.
type Record struct {
	OpID OpID
	Kind string // one of the seven auth.* kinds
	Seq  uint64 // the authoring replica's sequence number, for the genesis rule
	HLC  HLC    // when the operation was authored

	// Issuer is the operation's author: `envelope.replica_id`. For the
	// self-signed genesis grant it equals Subject.
	Issuer SubjectKey
	// Subject is the key the operation is about. For a rotation it is the new
	// key; see From.
	Subject SubjectKey
	// SubjectUser is the human the subject belongs to, as asserted by the
	// issuer.
	SubjectUser UserID

	// Role is what a grant or an enrollment confers. An enrollment's role
	// comes from the invitation it redeems, not from its payload, which is
	// why [EnrollRecord] takes the invitation and [RecordOf] refuses to guess.
	Role Role
	// NotBefore and NotAfter bound a grant's window, half-open, zero NotAfter
	// meaning no expiry.
	NotBefore HLC
	NotAfter  HLC

	// Effective is a revocation's or a retirement's effective HLC: operations
	// at or after it do not count (0001_framework.sql:57).
	Effective HLC

	// From is a rotation's old key — the one whose authority moves to Subject.
	From SubjectKey

	// InviteID is the invitation an enrollment redeemed, so that "who let this
	// device in" is answerable from the history alone (DESIGN.md §9.5).
	InviteID InviteID
}

// RecordOf builds a [Record] from an operation's header and payload.
//
// It refuses `auth.enroll`: an enrollment's role lives in the invitation it
// redeems and not in its own four fields, and a record that defaulted the role
// would default it to reader — plausible, silent, and wrong for every
// invitation issued at anything else. [EnrollRecord] takes the invitation and
// cannot be called without it.
func RecordOf(h oplog.Header, payload []byte) (Record, error) {
	r := Record{OpID: h.OpID, Kind: h.Kind, Seq: h.Seq, HLC: h.HLC, Issuer: h.ReplicaID}
	switch h.Kind {
	case KindGrant:
		g, err := UnmarshalGrant(payload)
		if err != nil {
			return Record{}, err
		}
		r.Subject, r.SubjectUser, r.Role = g.Subject, g.SubjectUser, g.Role
		r.NotBefore, r.NotAfter = g.NotBefore, g.NotAfter
	case KindRevoke:
		v, err := UnmarshalRevoke(payload)
		if err != nil {
			return Record{}, err
		}
		r.Subject, r.Effective = v.Subject, v.Effective
	case KindRetire:
		t, err := UnmarshalRetire(payload)
		if err != nil {
			return Record{}, err
		}
		r.Subject, r.Effective = t.Subject, t.Effective
	case KindRotate:
		o, err := UnmarshalRotate(payload)
		if err != nil {
			return Record{}, err
		}
		r.From, r.Subject = o.Old, o.New
	case KindTransferOwner:
		t, err := UnmarshalTransfer(payload)
		if err != nil {
			return Record{}, err
		}
		r.Subject, r.Role = t.NewOwner, RoleOwner
	case KindForkResolved:
		f, err := UnmarshalForkResolved(payload)
		if err != nil {
			return Record{}, err
		}
		r.Subject = f.Owner
	case KindEnroll:
		return Record{}, fmt.Errorf("auth: an %s record needs the invitation it redeems — "+
			"use EnrollRecord", KindEnroll)
	default:
		return Record{}, fmt.Errorf("auth: %q is not a membership operation", h.Kind)
	}
	return r, nil
}

// EnrollRecord builds the record for an enrollment, which needs the invitation
// to know what role was conferred (DESIGN.md §9.5).
func EnrollRecord(h oplog.Header, e Enroll, inv Invite) Record {
	return Record{
		OpID:        h.OpID,
		Kind:        h.Kind,
		Seq:         h.Seq,
		HLC:         h.HLC,
		Issuer:      h.ReplicaID,
		Subject:     e.ReplicaID,
		SubjectUser: e.UserID,
		Role:        inv.Role,
		NotBefore:   h.HLC,
		NotAfter:    inv.NotAfter,
		InviteID:    e.InviteID,
	}
}

// MembershipView is the membership snapshot an authorization decision is made
// against (DESIGN.md §3.3). Every method takes the HLC to answer as of, because
// DESIGN.md §9.2 evaluates authorization "against the membership view as of
// `op.hlc`, which is what makes forwarded ops verifiable long after their
// author disconnects: the receiver needs only the op and the (replicated,
// durable) membership history — never a live conversation with the author."
type MembershipView interface {
	// RoleAt reports the subject's effective role at that HLC.
	RoleAt(SubjectKey, HLC) (Role, bool)
	// RevokedAt reports whether the subject's authority had been withdrawn by
	// that HLC.
	RevokedAt(SubjectKey, HLC) bool
	// EpochFloor is the current epoch's floor: history below it has been
	// compacted away and cannot be re-evaluated (DESIGN.md §12.1).
	EpochFloor() HLC
}

// InviteLookup is an optional second face of a [MembershipView], for the one
// question `Enroll`'s four spelled fields cannot answer on their own.
//
// DESIGN.md §9.5 says "any peer can verify" an enrollment — `sig_by_admin`
// proves the admin authorised `invite_pub`, `invite_sig` proves the holder had
// the invitation — but `Enroll{invite_id, replica_id, user_id, invite_sig}`
// carries neither the invitation nor its public key, and DESIGN describes no
// mechanism by which a third peer obtains one. Rather than invent a wire field
// for a format that is about to be frozen, the lookup is an interface: a view
// that has seen the invitation can answer, and a view that has not makes the
// enrollment quarantine until it has (see [Authorize]), which is the same
// answer this package gives to every other "not yet" question.
type InviteLookup interface {
	// InviteAt returns the invitation with that id, if this replica has
	// observed it.
	InviteAt(InviteID, HLC) (Invite, bool)

	// EnrollmentsBefore counts the enrollments against that invitation this
	// replica has observed strictly before the given HLC. It is what makes
	// §9.5's advisory cap enforceable at all: "peers refuse enrollments beyond
	// it *once they have observed* that many". The count is deliberately of
	// what *this* replica has seen — a partitioned peer will see fewer, and
	// the honest number is the one we have.
	//
	// It cannot separate two enrollments that share an HLC, which is why
	// [EnrollmentOrder] exists. A view that implements only this one is not
	// wrong; it is one that admits both halves of an exact tie.
	EnrollmentsBefore(InviteID, HLC) int
}

// EnrollmentOrder is an optional third face of a [MembershipView]: the same
// count [InviteLookup.EnrollmentsBefore] gives, taken over §9.3's total order
// rather than over the HLC alone.
//
// It is a separate interface rather than an eighth method on [InviteLookup]
// because adding a method to a published interface silently unimplements it:
// the enrollment path reaches the lookup through a type assertion, and a view
// that stopped satisfying it would quarantine every enrollment in the workspace
// while reporting only that the invitation could not be resolved.
//
// # Why the ordering has to be total
//
// §9.5's cap is enforced by counting the enrollments that come *before* this
// one, and "before" has to be a total order or the count is not a function of
// the record set. Two enrollments at one HLC each count zero predecessors and
// each are admitted, on every replica — which converges, but spends a one-use
// invitation twice on a tie that (HLC, op_id) can separate perfectly well. The
// order is the one §9.3 rule 2 already uses ([later]); there is deliberately not
// a second one.
type EnrollmentOrder interface {
	// EnrollmentsPreceding counts the enrollments against that invitation this
	// replica has admitted that sort below (hlc, op) — the operation's own
	// record, if it has one, is never counted.
	EnrollmentsPreceding(id InviteID, hlc HLC, op OpID) int
}

// ── the pure rules ──────────────────────────────────────────────────────────

// RoleAt is §9.3 rules 1, 2 and 5 together — the effective role of a subject at
// an HLC, over a set of records.
//
// Rule 1: "Revoke beats grant at any HLC ≤ the revoke's `effective_hlc`.
// Concurrent grant+revoke ⇒ revoked." A grant authored at or before a
// revocation's effective HLC is beaten by it from that HLC onward, whatever
// order the two arrived in. A grant authored *after* it is a re-admission and
// stands, which is what makes a mistaken revocation repairable — without it, a
// typo in a subject key would permanently expel whoever it hit.
//
// Rule 5: "Expiry is evaluated at op HLC, not wall clock." A grant's window is
// half-open [not_before, not_after) and `at` is an operation's HLC.
//
// Rule 2: "Lower role wins on concurrent grants to the same subject." This is
// the rule that cannot be implemented as written, and the departure is the
// package's largest: *concurrency is not decidable from the records*. Two
// grants authored on partitioned devices carry different HLCs and nothing here
// distinguishes them from a promotion issued last week — an HLC is a total
// order, not a causal one (DESIGN.md §7.2). Taking the minimum over every
// effective grant would be the literal reading and it breaks the ordinary case:
// a device enrolled as a reader and promoted by an admin an hour later would
// stay a reader until the enrolment expired, because both grants are effective
// and reader is lower. So what is implemented is: the grants are ordered by
// (HLC, op_id) and the latest wins, with rule 2 applied among grants sharing
// the winner's HLC, which is as far as "concurrent" is decidable here. The
// safety this gives up is bounded by rule 1: taking privilege *away* is a
// revocation, and a revocation beats every grant it covers unconditionally.
func RoleAt(recs []Record, subject SubjectKey, at HLC) (Role, bool) {
	return roleAt(recs, subject, at, 0)
}

// maxRotationHops bounds the walk back through key rotations. A device that
// rotates monthly for a decade is 120 hops; the walk also requires strictly
// earlier HLCs at each step, so this is a guard against a malformed record set
// rather than against a legitimate history.
const maxRotationHops = 128

func roleAt(recs []Record, subject SubjectKey, at HLC, hop int) (Role, bool) {
	if role, ok := grantedRoleAt(recs, subject, at); ok {
		return role, true
	}
	// No grant names this key. It may still hold authority it inherited by
	// rotation: local/vocabulary.go's KindAuthRotate "replaces a replica's
	// signing key … Rotation must not break the verifiability of operations
	// the old key already signed", which cuts both ways — the old key's
	// signatures stand, and the new key stands in for it from the rotation
	// onward. The role inherited is the one the old key held *at the moment
	// the rotation was authored*, so a key revoked before it rotated inherits
	// nothing.
	if hop >= maxRotationHops {
		return 0, false
	}
	rot, ok := latestRotationInto(recs, subject, at)
	if !ok {
		return 0, false
	}
	return roleAt(recs, rot.From, rot.HLC, hop+1)
}

// grantedRoleAt resolves the role conferred directly on a subject, with no
// rotation walk.
func grantedRoleAt(recs []Record, subject SubjectKey, at HLC) (Role, bool) {
	beaten := revokedFrom(recs, subject, at)

	var winner Record
	var found bool
	for _, r := range recs {
		if !confersRole(r) || r.Subject != subject {
			continue
		}
		if at < r.NotBefore || (r.NotAfter != 0 && at >= r.NotAfter) {
			continue // rule 5, at op HLC
		}
		if beaten.ok && r.HLC <= beaten.effective {
			continue // rule 1
		}
		if !found || later(r, winner) {
			winner, found = r, true
		}
	}
	if !found {
		return 0, false
	}

	// Rule 2, among the grants the total order cannot separate.
	role := winner.Role
	for _, r := range recs {
		if !confersRole(r) || r.Subject != subject || r.HLC != winner.HLC {
			continue
		}
		if at < r.NotBefore || (r.NotAfter != 0 && at >= r.NotAfter) {
			continue
		}
		if beaten.ok && r.HLC <= beaten.effective {
			continue
		}
		role = Min(role, r.Role)
	}
	return role, true
}

// confersRole reports whether a record grants authority. A transfer confers
// ownership on its subject and is therefore a grant in every sense the rules
// care about; an enrollment confers the invitation's role.
func confersRole(r Record) bool {
	return r.Kind == KindGrant || r.Kind == KindEnroll || r.Kind == KindTransferOwner
}

// later orders two records by (HLC, op_id): the HLC first because that is what
// DESIGN.md §7.2's clock exists to provide, and the op id second because two
// operations can share an HLC and a tie in a convergence rule is a divergence.
func later(a, b Record) bool { return Precedes(b.HLC, b.OpID, a.HLC, a.OpID) }

// Precedes is [later] over the two fields it reads, for the callers that hold an
// operation's (HLC, op_id) and not a [Record] — §9.5's usage cap counts rows in
// a table, and the durable view above this package cannot build a Record for
// each one just to compare two of its fields.
//
// It is exported so that the one ordering has one definition. A second
// implementation of "which of these two operations came first" is a second
// answer for two replicas to disagree about, and this is the comparison §9.3
// rule 2, §9.6's chain tie-break and the enrollment cap all rest on.
func Precedes(hlc HLC, op OpID, otherHLC HLC, otherOp OpID) bool {
	if hlc != otherHLC {
		return hlc < otherHLC
	}
	return string(op[:]) < string(otherOp[:])
}

// revocation is the newest revocation in force against a subject at an HLC.
type revocation struct {
	ok        bool
	effective HLC
}

// revokedFrom finds the newest effective revocation covering `at`. "Newest"
// means the largest effective HLC: two revocations of the same key differ only
// in how far back they reach, and the one that reaches furthest forward is the
// one in force.
func revokedFrom(recs []Record, subject SubjectKey, at HLC) revocation {
	var out revocation
	for _, r := range recs {
		if r.Kind != KindRevoke || r.Subject != subject {
			continue
		}
		if at < r.Effective {
			continue // this revocation has not reached `at` yet
		}
		if !revokeIsEffective(recs, r) {
			continue // rule 4
		}
		if !out.ok || r.Effective > out.effective {
			out = revocation{ok: true, effective: r.Effective}
		}
	}
	return out
}

// revokeIsEffective is §9.3 rule 4: "Admins cannot revoke the owner. Enforced
// structurally in the policy."
//
// It is enforced here as well as in [Authorize], and the redundancy is
// deliberate. The policy stops such an operation being applied on this replica;
// this stops one that was applied by an older build, or that arrived through
// some path a future release adds, from having any effect on the answers the
// rules give. An owner locked out by an admin is not a state a workspace can
// recover from on its own — there is nobody left who may re-grant — so it is
// worth refusing twice.
//
// Ownership at the revocation's effective HLC is resolved from grants and
// transfers only ([ownerAt] does not consult revocations), which is what keeps
// this from being circular.
func revokeIsEffective(recs []Record, rev Record) bool {
	owner, ok := ownerAt(recs, rev.Effective)
	if !ok || owner != rev.Subject {
		return true // not a revocation of the owner
	}
	return rev.Issuer == owner // the owner may stand down; nobody else may push
}

// latestRotationInto finds the newest rotation whose new key is subject.
func latestRotationInto(recs []Record, subject SubjectKey, at HLC) (Record, bool) {
	var out Record
	var found bool
	for _, r := range recs {
		if r.Kind != KindRotate || r.Subject != subject || r.HLC > at {
			continue
		}
		if !found || later(r, out) {
			out, found = r, true
		}
	}
	return out, found
}

// RevokedAt is the other half of rule 1, as `MembershipView` asks it: has this
// key's authority been withdrawn as of that HLC?
//
// A grant authored after the revocation's effective HLC re-admits the subject,
// so this is not simply "a revocation exists". The pair (RoleAt, RevokedAt) is
// consistent by construction: both consult the same revocation and the same
// grants.
func RevokedAt(recs []Record, subject SubjectKey, at HLC) bool {
	rev := revokedFrom(recs, subject, at)
	if !rev.ok {
		return false
	}
	for _, r := range recs {
		if !confersRole(r) || r.Subject != subject {
			continue
		}
		if r.HLC <= rev.effective {
			continue
		}
		if at < r.NotBefore || (r.NotAfter != 0 && at >= r.NotAfter) {
			continue
		}
		return false // re-admitted after the revocation
	}
	return true
}

// RetiredAt reports whether the subject has retired as of that HLC
// (DESIGN.md §12.2). A retirement is not a revocation: the replica left, it was
// not expelled, so its past operations remain valid and only compaction cares.
// The reducer for `auth.retire` is v0.5.0 (local/vocabulary.go's milestone
// map); this function exists so the record has meaning when it lands.
func RetiredAt(recs []Record, subject SubjectKey, at HLC) bool {
	for _, r := range recs {
		if r.Kind == KindRetire && r.Subject == subject && at >= r.Effective {
			return true
		}
	}
	return false
}

// ── ownership, §9.3 rule 3 ──────────────────────────────────────────────────

// Ownership is who owns a workspace at an HLC, and whether the chain that says
// so has forked.
type Ownership struct {
	// Owner is the resolved owner. Valid only when Found.
	Owner SubjectKey
	// Found is false for a record set with no genesis grant — a workspace
	// whose first operation has not arrived, or one created before v0.2.0 and
	// therefore never granted anyone anything.
	Found bool
	// Chain is the op ids of the transfers from the genesis owner to Owner, in
	// order. Empty when the genesis owner still owns it.
	Chain []OpID
	// Forked is true when more than one chain of transfers is live, which is
	// DESIGN.md §9.6's condition for entering `GovernanceFrozen`. The
	// resolution is still deterministic — every replica agrees on Owner — and
	// the freeze exists because the *downstream* damage is not
	// (DESIGN.md §9.6).
	Forked bool
	// Claimants is every distinct key a live chain ends at, sorted, so the UI
	// can show "both claimants, their chains, and who granted what under each"
	// (DESIGN.md §9.6). It has one entry when there is no fork.
	Claimants []SubjectKey
}

// ResolveOwner is §9.3 rule 3: "Ownership is a chain. `Transfer` must carry a
// signature from the current owner. Two concurrent transfers fork the chain;
// resolution is (longest chain, then lowest `op_id`)."
//
// The chain starts at the workspace's genesis grant — the self-signed grant
// that is operation 1 of its author's log (see [Authorize]) — and each
// step is a transfer authored by the key that holds ownership at that point,
// strictly later than the step before it. Strictly later is what makes the walk
// terminate: a cycle of transfers would otherwise be a chain of infinite
// length, and "longest chain wins" would be a rule an attacker could satisfy by
// looping.
//
// Signature verification is *not* done here: these are records, and a record
// only exists because [Authorize] admitted the operation that produced it. What
// this function decides is which of several admitted chains is the one.
func ResolveOwner(recs []Record, at HLC) Ownership {
	genesis, ok := genesisOwner(recs)
	if !ok {
		return Ownership{}
	}
	chain, owner, terminals, forked := longestChain(recs, genesis, 0, at)
	sortKeys(terminals)
	return Ownership{
		Owner:     owner,
		Found:     true,
		Chain:     chain,
		Forked:    forked,
		Claimants: terminals,
	}
}

// ownerAt is ResolveOwner reduced to its answer, for the rules that need it.
func ownerAt(recs []Record, at HLC) (SubjectKey, bool) {
	o := ResolveOwner(recs, at)
	return o.Owner, o.Found
}

// genesisOwner finds the subject of the workspace's self-signed genesis grant.
// A record set should hold exactly one; if it somehow holds several, the lowest
// op id is chosen so that two replicas facing the same broken history at least
// agree with each other.
//
// The role is required to be owner, which [Authorize] does not require: a
// self-signed grant at operation 1 conferring anything less is a valid
// operation and simply founds no ownership chain. Reading it as a root would
// make an editor the head of the chain rule 3 walks, and every transfer
// afterwards would resolve against it.
func genesisOwner(recs []Record) (SubjectKey, bool) {
	var out Record
	var found bool
	for _, r := range recs {
		if r.Kind != KindGrant || r.Seq != 1 || r.Issuer != r.Subject || r.Role != RoleOwner {
			continue
		}
		if !found || string(r.OpID[:]) < string(out.OpID[:]) {
			out, found = r, true
		}
	}
	return out.Subject, found
}

// longestChain walks the transfers, returning the winning chain, the key it
// ends at, every distinct key a live chain ends at, and whether any owner along
// the way signed more than one transfer.
//
// A fork is a *branch point*, not two distinct final owners: two transfers out
// of one owner that happen to converge on the same person still mean two people
// once believed they were handing over, and DESIGN.md §9.6's freeze is about
// the grants made under each belief, not about the endpoint.
func longestChain(recs []Record, from SubjectKey, after, at HLC) (chain []OpID, owner SubjectKey, terminals []SubjectKey, forked bool) {
	next := make([]Record, 0, 4)
	for _, r := range recs {
		if r.Kind == KindTransferOwner && r.Issuer == from && r.HLC > after && r.HLC <= at {
			next = append(next, r)
		}
	}
	if len(next) == 0 {
		return nil, from, []SubjectKey{from}, false
	}
	forked = len(next) > 1
	// Sorted by op id so that the tie-break — "then lowest op_id" — falls out
	// of taking the first strictly-longer chain rather than out of a
	// comparison written twice.
	sort.Slice(next, func(i, j int) bool {
		return string(next[i].OpID[:]) < string(next[j].OpID[:])
	})

	seen := map[SubjectKey]bool{}
	for _, t := range next {
		sub, subOwner, subTerms, subForked := longestChain(recs, t.Subject, t.HLC, at)
		forked = forked || subForked
		for _, k := range subTerms {
			if !seen[k] {
				seen[k] = true
				terminals = append(terminals, k)
			}
		}
		if len(sub)+1 > len(chain) {
			chain = append([]OpID{t.OpID}, sub...)
			owner = subOwner
		}
	}
	return chain, owner, terminals, forked
}

func sortKeys(ks []SubjectKey) {
	sort.Slice(ks, func(i, j int) bool { return string(ks[i][:]) < string(ks[j][:]) })
}

// ── an in-memory view ───────────────────────────────────────────────────────

// Snapshot is a [MembershipView] over a set of records held in memory: what a
// test uses, and what the re-evaluation pass builds when it replays a bounded
// window of history. The durable view over `members`, `membership_history` and
// `revocations` is SQL and lives above this package.
//
// It is read-only after construction. A view that could be mutated between two
// authorization decisions would make the second one depend on when it was
// asked, which is exactly the property §9.4's replay needs to not have.
type Snapshot struct {
	records []Record
	floor   HLC
	invites map[InviteID]Invite
}

// NewSnapshot builds a view over the given records, at the given epoch floor.
func NewSnapshot(floor HLC, records ...Record) *Snapshot {
	return &Snapshot{
		records: append([]Record(nil), records...),
		floor:   floor,
		invites: map[InviteID]Invite{},
	}
}

// WithInvites adds the invitations this view has observed, so that it can also
// serve [InviteLookup]. Returns the same snapshot for chaining.
func (s *Snapshot) WithInvites(invites ...Invite) *Snapshot {
	for _, inv := range invites {
		s.invites[inv.ID] = inv
	}
	return s
}

// Records returns the underlying set. The copy is defensive: a caller that
// appended to the returned slice would be editing an authorization input.
func (s *Snapshot) Records() []Record { return append([]Record(nil), s.records...) }

// RoleAt implements [MembershipView].
func (s *Snapshot) RoleAt(k SubjectKey, at HLC) (Role, bool) { return RoleAt(s.records, k, at) }

// RevokedAt implements [MembershipView].
func (s *Snapshot) RevokedAt(k SubjectKey, at HLC) bool { return RevokedAt(s.records, k, at) }

// EpochFloor implements [MembershipView].
func (s *Snapshot) EpochFloor() HLC { return s.floor }

// InviteAt implements [InviteLookup]. The HLC is taken but not used to hide an
// invitation the view holds: an invitation that had not been observed by that
// HLC is one this replica cannot answer about at all, and it answers by not
// holding it. Expiry is checked by the caller, at the operation's HLC.
func (s *Snapshot) InviteAt(id InviteID, _ HLC) (Invite, bool) {
	inv, ok := s.invites[id]
	return inv, ok
}

// EnrollmentsBefore implements [InviteLookup] by counting enrollment records.
func (s *Snapshot) EnrollmentsBefore(id InviteID, at HLC) int {
	n := 0
	for _, r := range s.records {
		if r.Kind == KindEnroll && r.InviteID == id && r.HLC < at {
			n++
		}
	}
	return n
}

// EnrollmentsPreceding implements [EnrollmentOrder].
func (s *Snapshot) EnrollmentsPreceding(id InviteID, at HLC, op OpID) int {
	n := 0
	for _, r := range s.records {
		if r.Kind == KindEnroll && r.InviteID == id && Precedes(r.HLC, r.OpID, at, op) {
			n++
		}
	}
	return n
}

// Genesis implements [GenesisView]: the subject of the workspace's self-signed
// genesis grant, if this view has seen it.
func (s *Snapshot) Genesis() (SubjectKey, bool) { return genesisOwner(s.records) }
