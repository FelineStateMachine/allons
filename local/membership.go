package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/FelineStateMachine/allons/local/auth"
)

// The durable membership view, and the only writer of the membership tables.
//
// local/auth holds DESIGN.md §9.3's rules as pure functions over a set of
// records and says where the other half lives: "The durable view over `members`,
// `membership_history` and `revocations` is SQL and lives above this package."
// This is that file. It feeds the rules and does not restate them — every
// question about who may do what is answered by calling into local/auth, and a
// second implementation of rule 1 or rule 2 down here would be a second answer
// for two replicas to disagree about.
//
// # One source of truth, two derived views
//
//	membership_history  the records. Append-only, never compacted, and the only
//	                    thing authorization reads.
//	members             who holds a capability now. Recomputed from the records;
//	                    read by the members list and `allons inspect`.
//	revocations         the revocations, keyed by public key (§9.5, decision 5).
//	                    Recorded because 0001 defines it and the sync layer wants
//	                    it; also recomputed rather than accumulated.
//
// Authorization never reads `members`. It cannot: `members` is a snapshot of
// *now* and DESIGN.md §9.2 evaluates every decision "against the membership view
// as of `op.hlc`". A revocation with a retroactive `effective_hlc` (§9.4's
// stolen laptop) makes those two answers differ for exactly the operations that
// matter most.
//
// # What each lookup costs on the apply path
//
// Every operation applied — domain operations included — asks this view for the
// author's role. So the cost of these three statements is a cost every
// operation pays, and docs/gate-a.md §7.4 is what happens when that cost is
// assumed rather than stated: a projection whose row counts were flat turned out
// to be quadratic because the numbers counted rows *returned* and could not see
// rows examined.
//
//	RoleAt / RevokedAt   one seek + short range scan on
//	                     membership_history(workspace_id, subject, hlc), plus one
//	                     seek on the partial governance index. Both bounded by
//	                     the number of membership operations naming one key —
//	                     a handful — and independent of the size of `ops`.
//	                     Repeated per rotation hop, bounded at maxRotationChain.
//	InviteAt             one primary-key lookup on invites.
//	EnrollmentsBefore    one range scan on the partial invite index.
//	EpochFloor           one primary-key lookup, cached for the view's lifetime.
//
// There is deliberately no statement here that reads membership_history without
// a `subject`, an `invite_id`, or the governance predicate in its WHERE clause.

// maxRotationChain bounds how far the loader walks back through key rotations
// when it assembles a record set.
//
// local/auth bounds its own walk at 128 hops and this must not be smaller, or
// the loader would hand the rules a record set they could still walk off the end
// of — which reads as "no capability", which quarantines a legitimate operation.
// A device that rotates monthly for a decade is 120 hops.
const maxRotationChain = 128

// membershipView is [auth.MembershipView], [auth.InviteLookup] and
// [auth.GenesisView] over one workspace's rows.
//
// It memoizes what it reads, so it is scoped to one authorization decision or
// one apply and is thrown away afterwards. That is not an optimisation detail,
// it is the same property auth.Snapshot documents: a view that could change
// between two questions would make the second answer depend on when it was
// asked, and DESIGN.md §9.4's re-evaluation pass replays those questions
// expecting the same answers.
type membershipView struct {
	ctx context.Context
	q   ReadTx
	ws  WorkspaceID

	gov     []auth.Record
	govOK   bool
	floor   auth.HLC
	floorOK bool
	by      map[auth.SubjectKey][]auth.Record

	// err is the first storage failure this view hit.
	//
	// [auth.MembershipView]'s methods return no error, and they must not: they
	// are pure questions about a snapshot. So a database that cannot be read
	// answers "nothing is known", which quarantines — safe, and silent. The
	// caller checks Err after the decision and turns a storage failure back into
	// a storage failure, rather than reporting an unreadable disk as an
	// unauthorized peer.
	err error
}

// newMembershipView opens a view over q, which may be a workspace's read pool
// or a transaction handle. Inside a transaction it sees that transaction's own
// uncommitted writes, which is what lets a reducer bring `members` into step
// with a record it has just written.
func newMembershipView(ctx context.Context, q ReadTx, ws WorkspaceID) *membershipView {
	return &membershipView{ctx: ctx, q: q, ws: ws, by: map[auth.SubjectKey][]auth.Record{}}
}

// Err reports the first storage failure the view hit, if any. See the field.
func (v *membershipView) Err() error { return v.err }

func (v *membershipView) fail(err error) {
	if v.err == nil {
		v.err = err
	}
}

// RoleAt implements [auth.MembershipView].
func (v *membershipView) RoleAt(k auth.SubjectKey, at auth.HLC) (auth.Role, bool) {
	return auth.RoleAt(v.records(k), k, at)
}

// RevokedAt implements [auth.MembershipView].
func (v *membershipView) RevokedAt(k auth.SubjectKey, at auth.HLC) bool {
	return auth.RevokedAt(v.records(k), k, at)
}

// EpochFloor implements [auth.MembershipView]: the floor below which history has
// been compacted away (DESIGN.md §12.1). Zero until the first epoch cut, which
// is v0.5.0 — a floor of zero is the honest answer for a workspace whose whole
// history is still present.
func (v *membershipView) EpochFloor() auth.HLC {
	if v.floorOK {
		return v.floor
	}
	v.floorOK = true
	var floor int64
	err := v.q.QueryRowContext(v.ctx,
		`SELECT e.floor_hlc FROM epochs e
		   JOIN workspaces w ON w.workspace_id = e.workspace_id AND w.epoch_id = e.epoch_id
		  WHERE e.workspace_id = ?`, v.ws).Scan(&floor)
	switch {
	case errors.Is(err, sql.ErrNoRows): // no cut yet
	case err != nil:
		v.fail(fmt.Errorf("local: read the epoch floor: %w", err))
	}
	v.floor = auth.HLC(floor)
	return v.floor
}

// Genesis implements [auth.GenesisView]: the subject of the workspace's
// self-signed founding grant, if this replica has seen it.
//
// Answered by handing the governance records to local/auth rather than by a
// query with `author_seq = 1 AND actor = subject AND role = 3` in it. That
// predicate is DESIGN.md §9.3's genesis rule, and a copy of it here would be a
// second definition of what founds a workspace.
func (v *membershipView) Genesis() (auth.SubjectKey, bool) {
	return auth.NewSnapshot(v.EpochFloor(), v.governance()...).Genesis()
}

// InviteAt implements [auth.InviteLookup].
//
// The HLC is not used to hide an invitation this replica holds, for the reason
// auth.Snapshot gives: an invitation not yet observed is one we cannot answer
// about at all, and we answer by not holding it. Expiry is checked by the
// caller, at the operation's HLC (§9.3 rule 5).
func (v *membershipView) InviteAt(id auth.InviteID, _ auth.HLC) (auth.Invite, bool) {
	inv, ok, err := loadInvite(v.ctx, v.q, v.ws, id)
	if err != nil {
		v.fail(err)
		return auth.Invite{}, false
	}
	return inv, ok
}

// EnrollmentsBefore implements [auth.InviteLookup]: how many enrollments against
// this invitation this replica has observed strictly before at.
//
// Counted from rows rather than kept in a column. §9.5's cap is enforced "once
// they have observed that many", so the number is a property of the records we
// hold — and a COUNT over rows keyed by op_id is idempotent under a re-apply,
// where an incremented counter would not be.
func (v *membershipView) EnrollmentsBefore(id auth.InviteID, at auth.HLC) int {
	var n int
	err := v.q.QueryRowContext(v.ctx,
		`SELECT COUNT(*) FROM membership_history
		  WHERE workspace_id = ? AND invite_id = ? AND kind = ? AND hlc < ?`,
		v.ws, id[:], auth.KindEnroll, int64(at)).Scan(&n)
	if err != nil {
		v.fail(fmt.Errorf("local: count enrollments against invitation %s: %w", id, err))
		// Zero would say "the cap is untouched", which admits an enrollment the
		// cap should have stopped. The largest int says the opposite, and the
		// opposite of admitting is quarantining, which is recoverable.
		return int(^uint(0) >> 1)
	}
	return n
}

// ── loading records ─────────────────────────────────────────────────────────

// records returns the record set the rules need to answer about one subject:
// every record naming that key, every record naming a key it inherited
// authority from by rotation, and the governance records.
//
// The governance records are always included because §9.3 rule 4 — an admin
// cannot revoke the owner — has to know who the owner is, and that is a question
// about the founding grant and the transfer chain rather than about the subject.
// They are a handful of rows behind a partial index.
func (v *membershipView) records(subject auth.SubjectKey) []auth.Record {
	if recs, ok := v.by[subject]; ok {
		return recs
	}

	seen := map[auth.OpID]struct{}{}
	var out []auth.Record
	add := func(recs []auth.Record) {
		for _, r := range recs {
			// Deduplicated, and not because duplicates are untidy: a transfer
			// that appeared twice would make auth.longestChain see two
			// transfers out of one owner and report an ownership fork
			// (DESIGN.md §9.6) that never happened, which freezes governance
			// across the whole mesh.
			if _, dup := seen[r.OpID]; dup {
				continue
			}
			seen[r.OpID] = struct{}{}
			out = append(out, r)
		}
	}

	// The rotation walk: local/auth resolves a key with no grant of its own by
	// finding the rotation into it and asking about the key it came from, so the
	// records for that older key have to be in the set before it looks.
	frontier := []auth.SubjectKey{subject}
	visited := map[auth.SubjectKey]struct{}{subject: {}}
	for hop := 0; len(frontier) > 0 && hop < maxRotationChain; hop++ {
		var next []auth.SubjectKey
		for _, key := range frontier {
			recs := v.forSubject(key)
			add(recs)
			for _, r := range recs {
				if r.Kind != auth.KindRotate || r.Subject != key {
					continue
				}
				if _, done := visited[r.From]; done {
					continue
				}
				visited[r.From] = struct{}{}
				next = append(next, r.From)
			}
		}
		frontier = next
	}
	add(v.governance())

	v.by[subject] = out
	return out
}

// forSubject reads every membership record naming one key. One seek and a short
// range scan on membership_history(workspace_id, subject, hlc).
func (v *membershipView) forSubject(key auth.SubjectKey) []auth.Record {
	rows, err := v.q.QueryContext(v.ctx,
		membershipRecordColumns+`
		  FROM membership_history
		 WHERE workspace_id = ? AND subject = ?
		 ORDER BY hlc`, v.ws, key[:])
	if err != nil {
		v.fail(fmt.Errorf("local: read membership records for %s: %w", key.Short(), err))
		return nil
	}
	return v.scanRecords(rows, "for "+key.Short())
}

// governance reads the founding grant and every ownership transfer: the whole
// input to DESIGN.md §9.3 rule 3. Cached for the view's lifetime because every
// record set includes it.
func (v *membershipView) governance() []auth.Record {
	if v.govOK {
		return v.gov
	}
	v.govOK = true
	rows, err := v.q.QueryContext(v.ctx,
		membershipRecordColumns+`
		  FROM membership_history
		 WHERE workspace_id = ? AND (kind = 'auth.transfer_owner' OR author_seq = 1)
		 ORDER BY hlc`, v.ws)
	if err != nil {
		v.fail(fmt.Errorf("local: read the ownership chain: %w", err))
		return nil
	}
	v.gov = v.scanRecords(rows, "for the ownership chain")
	return v.gov
}

// membershipRecordColumns is the projection every record read shares, so the
// column order and the scanner cannot drift apart. The WHERE clause is what
// differs, and it is what decides the cost.
const membershipRecordColumns = `SELECT op_id, kind, author_seq, hlc, actor, subject, subject_user,
	       role, not_before, not_after, effective_hlc, from_key, invite_id`

func (v *membershipView) scanRecords(rows *sql.Rows, what string) []auth.Record {
	defer rows.Close()

	var out []auth.Record
	for rows.Next() {
		var (
			r                              auth.Record
			opID, actor, subject           []byte
			subjectUser, fromKey, inviteID []byte
			authorSeq, hlc, effective      int64
			role, notBefore, notAfter      sql.NullInt64
		)
		if err := rows.Scan(&opID, &r.Kind, &authorSeq, &hlc, &actor, &subject, &subjectUser,
			&role, &notBefore, &notAfter, &effective, &fromKey, &inviteID); err != nil {
			v.fail(fmt.Errorf("local: read a membership record %s: %w", what, err))
			return out
		}
		copy(r.OpID[:], opID)
		copy(r.Issuer[:], actor)
		copy(r.Subject[:], subject)
		copy(r.SubjectUser[:], subjectUser)
		copy(r.From[:], fromKey)
		copy(r.InviteID[:], inviteID)
		r.Seq = uint64(authorSeq)
		r.HLC = auth.HLC(hlc)
		r.Effective = auth.HLC(effective)
		r.NotBefore = auth.HLC(notBefore.Int64)
		r.NotAfter = auth.HLC(notAfter.Int64)
		if role.Valid {
			if role.Int64 < 0 || !auth.Role(role.Int64).Valid() {
				// A stored role this build does not define is a corrupt row or a
				// row written by a newer build. Refusing beats guessing in
				// either direction: guessing up is a privilege this device never
				// granted, and guessing down is a lockout.
				v.fail(fmt.Errorf("local: membership record %x holds role %d, and this build defines 0..%d",
					opID, role.Int64, auth.RoleOwner))
				return out
			}
			r.Role = auth.Role(role.Int64)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		v.fail(fmt.Errorf("local: read membership records %s: %w", what, err))
	}
	return out
}

// ── writing records ─────────────────────────────────────────────────────────

// recordMembership appends one membership record and brings the derived views
// into step. It is the only writer of membership_history, and every `auth.*`
// reducer goes through it.
//
// It is idempotent by construction rather than by convention: the insert
// conflicts on (workspace_id, op_id) and does nothing, so an operation
// re-delivered, or re-applied by the quarantine drain, adds no second row. That
// matters beyond tidiness — §9.5's usage cap is counted from these rows, so a
// duplicate would spend somebody's invitation twice.
func recordMembership(tx *Tx, rec auth.Record, cert []byte) error {
	v := newMembershipView(tx.Context(), tx.Read(), tx.WorkspaceID())

	// DESIGN.md §9.6: a capability granted under a losing ownership branch stays
	// valid, and "every one is recorded in membership_history with its branch".
	// The branch is the head of the transfer chain in force when the record was
	// applied — an annotation for the fork UI and the diagnostics bundle, always
	// recomputable from the records, and never an authorization input.
	var branch []byte
	if o := auth.ResolveOwner(v.governance(), rec.HLC); o.Found && len(o.Chain) > 0 {
		head := o.Chain[len(o.Chain)-1]
		branch = head[:]
	}
	if err := v.Err(); err != nil {
		return err
	}

	if _, err := tx.Exec(
		`INSERT INTO membership_history
		   (workspace_id, seq, op_id, kind, subject, role, effective_hlc, actor, cert,
		    hlc, author_seq, subject_user, not_before, not_after, from_key, invite_id, branch)
		 VALUES (?,
		         (SELECT COALESCE(MAX(seq), 0) + 1 FROM membership_history WHERE workspace_id = ?),
		         ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (workspace_id, op_id) DO NOTHING`,
		tx.WorkspaceID(), tx.WorkspaceID(),
		rec.OpID[:], rec.Kind, rec.Subject[:], nullRole(rec), int64(rec.Effective),
		rec.Issuer[:], cert, int64(rec.HLC), int64(rec.Seq), nullKey(rec.SubjectUser[:]),
		nullHLC(rec.NotBefore), nullHLC(rec.NotAfter), nullKey(rec.From[:]),
		nullInviteID(rec.InviteID), branch,
	); err != nil {
		return fmt.Errorf("local: record %s for %s: %w", rec.Kind, rec.Subject.Short(), err)
	}
	return refreshMember(tx, rec.Subject)
}

// refreshMember recomputes one subject's row in `members` from the records.
//
// Recomputed rather than edited in place, so the row is a function of the log
// and not of the order the log arrived in. The role is local/auth's answer; the
// remaining columns are provenance for display, taken from the most recent
// record naming the subject.
//
// A subject with no effective capability has no row. That covers revocation and
// expiry alike, and it is why `members` cannot answer a question about the past:
// membership_history keeps every record, and this table keeps who is a member
// now.
func refreshMember(tx *Tx, subject auth.SubjectKey) error {
	v := newMembershipView(tx.Context(), tx.Read(), tx.WorkspaceID())
	recs := v.records(subject)
	if err := v.Err(); err != nil {
		return err
	}

	// "Now" for a subject is the newest record naming it. Taken from the record
	// set rather than from the wall clock or from this replica's own clock,
	// because both of those make the row depend on when it was computed —
	// two replicas holding identical logs would then disagree about who is a
	// member, which is the divergence DESIGN.md §7.3 exists to prevent.
	var at auth.HLC
	for _, r := range recs {
		if r.Subject == subject && r.HLC > at {
			at = r.HLC
		}
	}

	role, ok := auth.RoleAt(recs, subject, at)
	if !ok {
		if _, err := tx.Exec(`DELETE FROM members WHERE workspace_id = ? AND replica_id = ?`,
			tx.WorkspaceID(), subject[:]); err != nil {
			return fmt.Errorf("local: remove member %s: %w", subject.Short(), err)
		}
		return nil
	}

	var (
		actor, cert, subjectUser []byte
		hlc                      int64
		notBefore, notAfter      sql.NullInt64
	)
	err := tx.QueryRow(
		`SELECT actor, hlc, not_before, not_after, cert, subject_user
		   FROM membership_history
		  WHERE workspace_id = ? AND subject = ?
		    AND kind IN (?, ?, ?, ?)
		  ORDER BY hlc DESC, op_id DESC
		  LIMIT 1`,
		tx.WorkspaceID(), subject[:],
		auth.KindGrant, auth.KindEnroll, auth.KindTransferOwner, auth.KindRotate).
		Scan(&actor, &hlc, &notBefore, &notAfter, &cert, &subjectUser)
	if err != nil {
		// Unreachable while auth.RoleAt only says yes on the strength of a
		// record it found in this same set. Reported rather than defaulted,
		// because the two disagreeing means one of them is wrong and a
		// zero-valued member row would hide which.
		return fmt.Errorf("local: %s holds %s and no record confers it: %w", subject.Short(), role, err)
	}
	if len(subjectUser) != len(UserID{}) {
		subjectUser = make([]byte, len(UserID{}))
	}
	// A zero-length BLOB scans back as a nil slice, and a nil slice binds as
	// NULL — so the certificate of a record that carries none (see noCert) would
	// violate `members.cert BLOB NOT NULL` on its way back out. Empty in, empty
	// out.
	if cert == nil {
		cert = []byte{}
	}

	if _, err := tx.Exec(
		`INSERT INTO members
		   (workspace_id, replica_id, user_id, role, not_before, not_after, granted_by, granted_hlc, cert)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (workspace_id, replica_id) DO UPDATE SET
		   user_id = excluded.user_id, role = excluded.role,
		   not_before = excluded.not_before, not_after = excluded.not_after,
		   granted_by = excluded.granted_by, granted_hlc = excluded.granted_hlc,
		   cert = excluded.cert`,
		tx.WorkspaceID(), subject[:], subjectUser, int64(role),
		notBefore.Int64, nullInt(notAfter), actor, hlc, cert); err != nil {
		return fmt.Errorf("local: record member %s: %w", subject.Short(), err)
	}
	return nil
}

// recordRevocation writes the `revocations` row beside the history record.
//
// 0001 defines the table and the sync layer reads it, so it is maintained; it is
// not what authorization consults. The primary key is (workspace, key, effective
// hlc), which makes a re-applied revocation a no-op for the same reason the
// history insert is one.
//
// The certificate column holds nothing. DESIGN.md §9.2's `Revoke` carries no
// `issuer_cert` — the revoking admin's authority is resolved from the log at the
// revocation's HLC, not from bytes it hands over — and an empty blob is the
// honest record of that. It fails auth.UnmarshalCert loudly, where 32 zero bytes
// would decode as a certificate conferring reader.
func recordRevocation(tx *Tx, rec auth.Record, reason string) error {
	_, err := tx.Exec(
		`INSERT INTO revocations (workspace_id, replica_id, effective_hlc, reason, revoked_by, cert)
		 VALUES (?, ?, ?, ?, ?, x'')
		 ON CONFLICT (workspace_id, replica_id, effective_hlc) DO NOTHING`,
		tx.WorkspaceID(), rec.Subject[:], int64(rec.Effective), nullText(reason), rec.Issuer[:])
	if err != nil {
		return fmt.Errorf("local: record the revocation of %s: %w", rec.Subject.Short(), err)
	}
	return nil
}

// ── invitations ─────────────────────────────────────────────────────────────

// putInvite stores an invitation this replica minted or was handed.
//
// The private half is deliberately not stored. It is a bearer credential, the
// device that minted the invitation has no further use for it — the *joining*
// device signs the enrollment — and a column holding one would be a copy of the
// secret sitting in a file the user never thinks about. An invitation whose URL
// was lost is replaced by minting another, which is a smaller cost than keeping
// every invitation's key for as long as the workspace exists.
//
// observed is when this replica learned of it, in its own clock. An invitation
// has no authoring HLC of its own: DESIGN.md §9.5's fields carry `not_after` and
// nothing that says when it was signed.
func putInvite(tx *Tx, inv auth.Invite, observed HLC, label string) error {
	issuer, err := inv.Issuer()
	if err != nil {
		return fmt.Errorf("local: store invitation %s: %w", inv.ID, err)
	}
	_, err = tx.Exec(
		`INSERT INTO invites
		   (workspace_id, invite_id, invite_pub, role, not_after, max_uses, issued_by,
		    issued_hlc, body, label)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (workspace_id, invite_id) DO NOTHING`,
		tx.WorkspaceID(), inv.ID[:], inv.Pub[:], int64(inv.Role), int64(inv.NotAfter),
		int64(inv.MaxUses), issuer[:], int64(observed), inv.Marshal(), nullText(label))
	if err != nil {
		return fmt.Errorf("local: store invitation %s: %w", inv.ID, err)
	}
	return nil
}

// loadInvite reads one invitation by id: a single primary-key lookup.
//
// It decodes the retained body rather than rebuilding an Invite from the
// denormalized columns beside it. Those columns are a cache for the invite list;
// the body is what the admin signed, and a signature checked over anything else
// is a signature checked over this build's opinion of what was signed.
func loadInvite(ctx context.Context, q ReadTx, ws WorkspaceID, id auth.InviteID) (auth.Invite, bool, error) {
	var body []byte
	err := q.QueryRowContext(ctx,
		`SELECT body FROM invites WHERE workspace_id = ? AND invite_id = ?`, ws, id[:]).Scan(&body)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return auth.Invite{}, false, nil
	case err != nil:
		return auth.Invite{}, false, fmt.Errorf("local: read invitation %s: %w", id, err)
	}
	inv, err := auth.UnmarshalInvite(body)
	if err != nil {
		return auth.Invite{}, false, fmt.Errorf("local: stored invitation %s: %w", id, err)
	}
	return inv, true, nil
}

// ── null helpers ────────────────────────────────────────────────────────────
//
// The membership columns that are NULL-able are NULL-able because the absence is
// meaningful: no expiry, no invitation, no rotation source. Writing a zero
// instead would make "expires at HLC 0" and "never expires" the same row.

func nullRole(r auth.Record) any {
	switch r.Kind {
	case auth.KindGrant, auth.KindEnroll, auth.KindTransferOwner:
		return int64(r.Role)
	default:
		return nil
	}
}

func nullHLC(h auth.HLC) any {
	if h == 0 {
		return nil
	}
	return int64(h)
}

func nullKey(k []byte) any {
	for _, b := range k {
		if b != 0 {
			return k
		}
	}
	return nil
}

func nullInviteID(id auth.InviteID) any {
	if id.IsZero() {
		return nil
	}
	return id[:]
}

func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullInt(n sql.NullInt64) any {
	if !n.Valid {
		return nil
	}
	return n.Int64
}
