package local

import (
	"fmt"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// The seven `auth.*` reducers (DESIGN.md §9.2).
//
// Membership is not a side channel: these are ordinary reducers over ordinary
// operations, reached through the same tx.apply a note update goes through, so a
// membership change made locally and one relayed by a peer are the same event
// (DESIGN.md rule 2, §7.4). What they do is decode with local/auth's codecs and
// hand the result to local/membership.go. They contain no rule: what a grant
// *means* is DESIGN.md §9.3's business and local/auth's code, and a second
// opinion here would be a second answer for two replicas to disagree about.
//
// # What they assume, and who has to have done it
//
// A reducer runs at step 4 of DESIGN.md §7.4, after step 5's authorization.
// Nothing in this file re-checks a signature, a certificate or a role: by the
// time Apply is called the operation has been admitted, and re-deciding here
// would be a second implementation of auth.Authorize — the one that gets
// forgotten when the first one changes.
//
// That is a load-bearing assumption and it is not yet true on every path.
// ROADMAP decision 2: the quarantine drain calls reducers directly, bypassing
// tx.apply, so registering these reducers opens an unauthenticated way to confer
// a role until the drain authorizes too. These reducers are safe to call from
// both paths in the sense that they write the same rows either way — they are
// pure functions of the payload and the stored records — but "safe to call" is
// not "safe to reach". The check belongs at the entry points, both of them.
//
// # What they report
//
// Every one of them reports [TouchedRows] with no rows, which is a claim and not
// a shrug: they write `membership_history`, `members`, `revocations` and
// nothing else, and no projection is derived from those. A projection sees the
// entities of an application's models (local/projection.go), and there is no way
// to declare one over a framework table. Reporting [TouchedEverything] instead
// would be correct-but-costly in the loudest possible way — it makes a whole
// transaction's projection refresh a full recompute (local/tx.go's touchedAll),
// which is exactly the per-batch cost docs/gate-a.md §7.4 measures at 99 ms.

// frameworkSchemaAny is what every framework reducer declares as the schema
// version it can read.
//
// tx.apply quarantines an operation when `env.SchemaVer > reducer.SchemaVersion()`,
// and `env.SchemaVer` is the *application's* schema version — emit.go stamps
// every envelope with `cfg.Schema.AppSchemaVersion`, framework operations
// included, because there is one envelope format and it has one version field.
// An `auth.*` payload does not vary with it: those seven formats are frozen by
// the framework (DESIGN.md §10.2, local/auth). So a framework reducer that
// declared any finite number would quarantine every membership operation in
// every application whose schema version is above that number — silently, since
// quarantine is the designed and correct-looking response to "too new".
//
// The value is the largest uint32 rather than zero because the comparison is
// one-sided: this is the ceiling, and there is no floor to state.
const frameworkSchemaAny = ^uint32(0)

// frameworkReducer supplies the two version answers all seven share, so that
// adding the eighth cannot accidentally answer them differently.
type frameworkReducer struct{}

// SchemaVersion implements [Reducer]. See frameworkSchemaAny.
func (frameworkReducer) SchemaVersion() uint32 { return frameworkSchemaAny }

// MinReadable implements [Reducer]. Zero: there is no older payload for these
// kinds, because v0.2.0 is the release that puts them in the field for the first
// time (local/auth's package comment).
func (frameworkReducer) MinReadable() uint32 { return 0 }

// frameworkReducers is the framework's own registry: the reducers that are not
// generated from an application's schema because they are not an application's
// to define.
//
// The list is the mechanism's whole input — see [Schema.reducerRegistry] for how
// it joins the application's, and what happens when the two collide.
func frameworkReducers() []Reducer {
	return []Reducer{
		grantReducer{},
		revokeReducer{},
		retireReducer{},
		rotateReducer{},
		transferOwnerReducer{},
		enrollReducer{},
		forkResolvedReducer{},
	}
}

// authHeader narrows a reducer's header to the one local/auth reads. The two
// structs carry the same eight fields and are separate types for the reason
// OpHeader's own comment gives: generated code lives in the application's module
// and must depend on one small struct rather than on the wire format.
func authHeader(h OpHeader) oplog.Header {
	return oplog.Header{
		OpID:        oplog.OpID(h.OpID),
		WorkspaceID: oplog.WorkspaceID(h.WorkspaceID),
		ReplicaID:   oplog.ReplicaID(h.ReplicaID),
		Seq:         h.Seq,
		HLC:         oplog.HLC(h.HLC),
		SchemaVer:   h.SchemaVer,
		EpochID:     h.EpochID,
		Kind:        h.Kind,
	}
}

// authRecord is the shared first step: decode the payload into the flat record
// DESIGN.md §9.3's rules work over.
//
// The decode is local/auth's, never repeated here. A payload that fails it never
// reaches materialized state — Apply's error takes the operation down with it,
// which for malformed bytes is the same verdict auth.Authorize reaches
// (Forbid: "the bytes do not change").
func authRecord(h OpHeader, payload []byte) (auth.Record, error) {
	rec, err := auth.RecordOf(authHeader(h), payload)
	if err != nil {
		return auth.Record{}, fmt.Errorf("local: reduce %s: %w", h.Kind, err)
	}
	return rec, nil
}

// noCert is what goes in `membership_history.cert` for the operations DESIGN.md
// §9.2 gives no `issuer_cert`: a revocation, a retirement, a rotation, a fork
// resolution. Their authority is resolved from the log at their own HLC, so
// there are no bytes to retain, and an empty blob says that. It fails
// auth.UnmarshalCert loudly (every field is required), where 32 zero bytes would
// decode as a certificate conferring reader.
var noCert = []byte{}

// ── auth.grant ──────────────────────────────────────────────────────────────

type grantReducer struct{ frameworkReducer }

// Kind implements [Reducer].
func (grantReducer) Kind() string { return KindAuthGrant }

// Apply records a grant and the certificate the granter carried.
//
// The certificate is retained verbatim — `members.cert BLOB NOT NULL, the signed
// capability, retained verbatim` (0001_framework.sql:38) — so that an audit
// years from now checks the signature the issuer actually made rather than this
// build's re-encoding of it. That is also why the payload is decoded twice here:
// auth.RecordOf owns the mapping from payload to record and does not carry the
// certificate, and duplicating that mapping to save one decode of a rare
// operation would be trading a correctness seam for nothing.
func (grantReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	g, err := auth.UnmarshalGrant(payload)
	if err != nil {
		return TouchedRows(), fmt.Errorf("local: reduce %s: %w", h.Kind, err)
	}
	rec, err := authRecord(h, payload)
	if err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(), recordMembership(tx, rec, g.IssuerCert)
}

// ── auth.revoke ─────────────────────────────────────────────────────────────

type revokeReducer struct{ frameworkReducer }

// Kind implements [Reducer].
func (revokeReducer) Kind() string { return KindAuthRevoke }

// Apply records a revocation in both places that hold one.
//
// What it deliberately does not do is DESIGN.md §9.4's re-evaluation pass. A
// revocation with a retroactive `effective_hlc` invalidates operations already
// applied, and unwinding them means scanning `ops` for the subject, marking them
// `applied = 0` and recomputing the affected entities from the log — work that
// belongs to the apply path, in the transaction that applied this operation, and
// not to a reducer whose contract is to write the rows its own payload
// describes. Recording the revocation is what makes that pass possible; running
// it is the next unit's.
func (revokeReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	v, err := auth.UnmarshalRevoke(payload)
	if err != nil {
		return TouchedRows(), fmt.Errorf("local: reduce %s: %w", h.Kind, err)
	}
	rec, err := authRecord(h, payload)
	if err != nil {
		return TouchedRows(), err
	}
	if err := recordMembership(tx, rec, noCert); err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(), recordRevocation(tx, rec, v.Reason)
}

// ── auth.retire ─────────────────────────────────────────────────────────────

type retireReducer struct{ frameworkReducer }

// Kind implements [Reducer].
func (retireReducer) Kind() string { return KindAuthRetire }

// Apply records a retirement, and changes no capability.
//
// A retirement is not a revocation: the replica left, it was not expelled, so
// its past operations stay valid and its member row stays put — auth.RetiredAt
// is a separate question from auth.RevokedAt for exactly this reason. What the
// record unblocks is compaction (DESIGN.md §12.2), which arrives at v0.5.0 per
// local/vocabulary.go's milestone map.
//
// The reducer exists now rather than then because the alternative is worse: with
// no reducer the kind quarantines, and a retirement that sat unapplied would be
// re-applied by the drain of whichever build finally has one, long after the
// device it describes stopped being interesting.
func (retireReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	rec, err := authRecord(h, payload)
	if err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(), recordMembership(tx, rec, noCert)
}

// ── auth.rotate ─────────────────────────────────────────────────────────────

type rotateReducer struct{ frameworkReducer }

// Kind implements [Reducer].
func (rotateReducer) Kind() string { return KindAuthRotate }

// Apply records a key rotation.
//
// The record names the new key as its subject and the old one in `from_key`, and
// that second column is what makes the rotation mean anything: local/auth
// resolves a key with no grant of its own by finding the rotation into it and
// asking what the old key held *at the moment the rotation was authored*. A
// record without the old key would be a new key that appeared holding a role
// nobody granted it.
//
// Nothing about the old key changes. "Rotation must not break the verifiability
// of operations the old key already signed" (local/vocabulary.go), so its member
// row, its grants and its signatures all stand.
func (rotateReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	rec, err := authRecord(h, payload)
	if err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(), recordMembership(tx, rec, noCert)
}

// ── auth.transfer_owner ─────────────────────────────────────────────────────

type transferOwnerReducer struct{ frameworkReducer }

// Kind implements [Reducer].
func (transferOwnerReducer) Kind() string { return KindAuthTransferOwner }

// Apply records one link in the ownership chain (DESIGN.md §9.3 rule 3).
//
// It records the link and resolves nothing. Which chain wins, and whether two of
// them are live, is auth.ResolveOwner's answer over the whole record set, and it
// changes as transfers arrive — so a reducer that wrote down "X is the owner"
// would be writing down an answer that a later delivery makes wrong, in a table
// that is append-only.
func (transferOwnerReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	rec, err := authRecord(h, payload)
	if err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(), recordMembership(tx, rec, noCert)
}

// ── auth.enroll ─────────────────────────────────────────────────────────────

type enrollReducer struct{ frameworkReducer }

// Kind implements [Reducer].
func (enrollReducer) Kind() string { return KindAuthEnroll }

// Apply records a device joining by redeeming an invitation (DESIGN.md §9.5).
//
// It needs the invitation, and the payload does not carry it: an enrollment's
// role lives in the invitation it redeems and not in its own four fields, which
// is why auth.RecordOf refuses this kind by name rather than defaulting the role
// to reader. So the invitation is looked up, and an enrollment whose invitation
// this replica has not seen is an error rather than a record.
//
// That is not the same as refusing the enrollment. auth.Authorize *quarantines*
// an enrollment it cannot resolve an invitation for — it is a "not yet", the
// invitation may arrive later — and reaching this reducer without one means the
// apply path did not ask. The error says so, because the alternative is to guess
// a role, and a guessed role is a membership decision made by a `switch`
// statement.
func (enrollReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	e, err := auth.UnmarshalEnroll(payload)
	if err != nil {
		return TouchedRows(), fmt.Errorf("local: reduce %s: %w", h.Kind, err)
	}
	inv, ok, err := loadInvite(tx.Context(), tx.Read(), tx.WorkspaceID(), e.InviteID)
	if err != nil {
		return TouchedRows(), err
	}
	if !ok {
		return TouchedRows(), fmt.Errorf(
			"local: reduce %s: invitation %s has not been observed, so the role it confers "+
				"is unknown — an enrollment must be authorized before it is reduced, and "+
				"auth.Authorize quarantines this case rather than admitting it",
			h.Kind, e.InviteID)
	}

	// The invitation is retained as this record's capability. It is the signed
	// statement that conferred the role — `sig_by_admin` proves an admin
	// authorised `invite_pub` at role R until `not_after` — and it is what an
	// audit needs to answer "who let this device in" from the row alone
	// (DESIGN.md §9.5). The invite_id in the same row answers it by name; the
	// bytes are what make the answer checkable.
	rec := auth.EnrollRecord(authHeader(h), e, inv)
	return TouchedRows(), recordMembership(tx, rec, inv.Marshal())
}

// ── auth.fork_resolved ──────────────────────────────────────────────────────

type forkResolvedReducer struct{ frameworkReducer }

// Kind implements [Reducer].
func (forkResolvedReducer) Kind() string { return KindAuthForkResolved }

// Apply records a human's acknowledgement of an ownership fork (DESIGN.md §9.6).
//
// Recording it is all this does. "Applying it clears the freeze mesh-wide" — but
// there is no freeze to clear yet: `GovernanceFrozen` is a workspace state
// nothing in this build enters or reports, and the operations §9.6 says a frozen
// workspace refuses are refused by nothing. The record is what a build that has
// the freeze will read to know the fork was settled and by which chain, and it
// is worth writing now for the reason the whole frozen vocabulary is: a
// resolution emitted into a mesh where some replicas record it and some drop it
// is a fork that is resolved in some places.
func (forkResolvedReducer) Apply(tx *Tx, h OpHeader, payload []byte) (Touched, error) {
	rec, err := authRecord(h, payload)
	if err != nil {
		return TouchedRows(), err
	}
	return TouchedRows(), recordMembership(tx, rec, noCert)
}
