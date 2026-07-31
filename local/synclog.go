package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/FelineStateMachine/allons/local/auth"
	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/sync"
)

// The production [sync.Log]: the workspace side of replication.
//
// `sync` must not import `local` — `local` imports `sync` (DESIGN.md §2) — so
// the engine reaches the operation log through an interface, and this is the
// implementation. Its five methods are the entire authority the replication
// engine has over a workspace: it can read heads, read ranges, apply a batch,
// and record an acknowledgement. It cannot write a row, skip the reducer, or
// decide that an operation it just relayed was acceptable.
//
// # One reducer, and this is where that is kept
//
// Apply goes through [Workspace.ApplyBatch], which is the same pipeline
// [Tx.Emit] takes for a locally authored operation: duplicate check, verify,
// interpretability, reduce, projections, effects, clock (local/emit.go's
// `apply`). There is no remote-only path and there must never be one — DESIGN.md
// rule 2 is that local and remote writes reach materialized state the same way,
// because the moment two paths exist, the moment they disagree is the moment one
// replica is silently wrong.
//
// # What the counts mean, and why rejection is not an error
//
// [sync.ApplyReport] separates "the batch succeeded" from "every operation in it
// was acceptable", and the separation is load-bearing. A batch of two hundred
// operations containing one bad signature must apply the other hundred and
// ninety-nine and must also cost the sender a strike (DESIGN.md §8.4): returning
// an error for the batch would hand any member a cheap denial of service, and
// returning success would let a peer send garbage for free. So per-operation
// refusals travel in the report as stable reason codes, and only a failure of the
// store itself is an error — which ends the session, correctly, because a full
// disk is not a peer's fault and cannot be fixed by talking to it.
type syncLog struct{ ws *workspaceImpl }

var _ sync.Log = (*syncLog)(nil)

// Descriptor is what HELLO announces about this workspace (DESIGN.md §8.1).
func (l *syncLog) Descriptor(ctx context.Context) (sync.Descriptor, error) {
	w := l.ws
	cert, err := l.capability(ctx)
	if err != nil {
		return sync.Descriptor{}, err
	}
	return sync.Descriptor{
		WorkspaceID: oplog.WorkspaceID(w.id),
		ReplicaID:   oplog.ReplicaID(w.replicaID),
		EpochID:     w.epochID,
		// The schema triple is what decides whether two builds may exchange
		// operations at all: a differing hash at equal version is a hard reject,
		// because two builds that disagree about what a payload means diverge
		// while reporting success (DESIGN.md §10.2).
		SchemaVersion:     w.app.cfg.Schema.AppSchemaVersion,
		SchemaMinReadable: w.app.cfg.Schema.AppSchemaMinReadable,
		SchemaHash:        w.app.cfg.Schema.Hash,
		// The capability this device presents, so a peer that has never heard of
		// us can start authorizing us without a third party (DESIGN.md §9.2).
		// Empty when this replica holds no membership at all, which is a real
		// state — a fresh key in a copied workspace, or a device between an
		// invitation and its grant — and one every peer will refuse the session
		// for, correctly.
		MembershipCert: cert,
	}, nil
}

// capability reads the certificate this replica presents in HELLO.
//
// # Which bytes, and what they actually say
//
// `members.cert` is "the signed capability, retained verbatim"
// (0001_framework.sql:38) and it is the certificate the *granter* carried when
// conferring this replica's role — local/auth_reduce.go stores `Grant.IssuerCert`
// — not a certificate whose subject is this replica. For the founder those are
// the same document, because a workspace's first owner grants itself
// (ROADMAP decision 3). For every other member they are not, and DESIGN.md §8.1's
// "our capability" therefore has no exact byte sequence at v0.2.0: a grant is an
// operation, and nothing in §9.2's frozen formats mints a certificate *about* the
// device being granted. This sends the bytes that exist and the one thing they
// genuinely establish is that this replica's membership descends from a
// certificate somebody signed.
//
// That gap is why the receiving side does not try to chain this to an owner from
// the bytes alone. It checks what a certificate can prove on its own
// (local/sync/handshake.go, checkCapability) and asks the log for the rest
// (AdmitPeer below). Reported rather than papered over: minting a subject
// certificate at grant time would be a new field in a frozen payload, which is
// not this unit's to add.
func (l *syncLog) capability(ctx context.Context) ([]byte, error) {
	var cert []byte
	err := l.ws.store.Read().QueryRowContext(ctx,
		`SELECT cert FROM members WHERE workspace_id = ? AND replica_id = ?`,
		l.ws.id, ReplicaID(l.ws.replicaID)).Scan(&cert)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// No row means no capability, which is a fact and not a failure: this
		// replica has not been granted anything yet. Sending nothing is what lets
		// the peer say so in words rather than timing out.
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("local: read this replica's capability: %w", err)
	}

	// Send it only if it is one.
	//
	// `members.cert` does not always hold a certificate. An enrollment stores
	// the *invitation* there (local/auth_reduce.go), deliberately, because an
	// audit answering "who let this device in" needs the checkable bytes and not
	// just the invite_id beside them. An invitation is not an auth.Cert and does
	// not decode as one — their field 2 differs, 16 bytes against 32 — so
	// presenting it makes the peer's checkCapability fail to decode, which is
	// StrikeMalformedFrame.
	//
	// That is worse than useless: the engine redials, §8.4's persistent limit is
	// reached, and the block becomes durable and clearable only by a person.
	// Enrolling would make this device permanently unreachable by the very peer
	// that invited it, and it would do so on that peer's ledger. A device that
	// has not enrolled sends nothing and is merely refused, so enrolling would
	// leave it strictly worse off than doing nothing at all.
	//
	// Sending nothing is the honest answer: this replica has no certificate that
	// names it as subject, because nothing mints one (ROADMAP, "Hello.MembershipCert
	// proves less than §9.2 asks"). It is refused as a non-member, in words,
	// costing no strike — which is what an absent capability already means here.
	if len(cert) > 0 {
		if _, err := auth.UnmarshalCert(cert); err != nil {
			l.ws.app.log.Debug("not presenting a membership capability: the stored bytes are not a certificate",
				slog.String("workspace", l.ws.id.Short()),
				slog.String("replica", ReplicaID(l.ws.replicaID).Short()),
				slog.String("err", err.Error()))
			return nil, nil
		}
	}
	return cert, nil
}

// AdmitPeer decides whether a peer may hold a session (DESIGN.md §9.2).
//
// # Which clock, and why the answer is "none"
//
// The question is answered from `members`, which local/membership.go recomputes
// from the record set on every membership operation: a subject's role is
// resolved at the newest record naming it, so the table is a pure function of the
// replicated log and of nothing else. Two replicas holding the same log agree
// about who is a member without either consulting a clock.
//
// That is deliberate rather than convenient. DESIGN.md §9.3 rule 5 evaluates a
// capability's window at the *operation's* HLC precisely so that two receivers
// reach the same verdict about the same operation forever. A handshake has no
// operation and therefore no HLC, so there is no correct instant to evaluate a
// window at, and both available substitutes are wrong: wall clock contradicts
// rule 5 and hands the decision to whichever device has the worse clock, and this
// replica's own HLC reading would make one device refuse a peer that another
// device is happily talking to, for a reason neither could explain. Expiry and
// revocation still stop a session — they remove the `members` row — but as a
// consequence of what the log says, never of what a clock says.
//
// # What a refusal costs, and what it does not
//
// A refusal is not a strike. "Not a member yet" is the ordinary condition of a
// device between an invitation and the grant that answers it, and DESIGN.md
// §8.4's block is now durable, so striking here would let a device make itself
// permanently unreachable by being early.
func (l *syncLog) AdmitPeer(ctx context.Context, peer sync.PeerIdentity) (sync.Admission, error) {
	var role int64
	err := l.ws.store.Read().QueryRowContext(ctx,
		`SELECT role FROM members WHERE workspace_id = ? AND replica_id = ?`,
		l.ws.id, ReplicaID(peer.Replica)).Scan(&role)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return sync.Admission{
			Reason: "this workspace has no record that " + peer.Replica.Short() +
				" is a member; it needs a capability from an admin or an owner",
		}, nil
	case err != nil:
		// Returned, not converted into a refusal. A database that cannot be read
		// is not a peer that is not a member, and recording one as the other would
		// put a device in the peers panel as unauthorized because a disk was busy.
		return sync.Admission{}, fmt.Errorf("local: read the membership of %s: %w",
			peer.Replica.Short(), err)
	}
	return sync.Admission{Admitted: true, Role: auth.Role(role).String()}, nil
}

// LoadPeerStrikes reads the durable half of DESIGN.md §8.4's ledger.
//
// The table has existed since 0002_identity.sql and nothing read or wrote it
// until now, so a persistent block — the one §8.4 says "requires user action" —
// was cleared by quitting the application. That made the second of the two limits
// buy nothing: a peer wanting ten free strikes only had to outlast one launch.
func (l *syncLog) LoadPeerStrikes(ctx context.Context) ([]sync.PeerStrike, error) {
	rows, err := l.ws.store.Read().QueryContext(ctx,
		`SELECT endpoint_id, strikes, blocked, quarantined_until, last_reason, last_strike_at
		   FROM peer_strikes WHERE workspace_id = ? ORDER BY endpoint_id`, l.ws.id)
	if err != nil {
		return nil, fmt.Errorf("local: read the peer strike ledger: %w", err)
	}
	defer rows.Close()

	var out []sync.PeerStrike
	for rows.Next() {
		var (
			endpoint          []byte
			strikes, blocked  int64
			until, lastStrike sql.NullInt64
			reason            sql.NullString
		)
		if err := rows.Scan(&endpoint, &strikes, &blocked, &until, &reason, &lastStrike); err != nil {
			return nil, fmt.Errorf("local: read the peer strike ledger: %w", err)
		}
		rec := sync.PeerStrike{
			Strikes:    int(strikes),
			Blocked:    blocked != 0,
			LastReason: reason.String,
		}
		copy(rec.Endpoint[:], endpoint)
		if until.Valid {
			rec.QuarantinedUntil = time.UnixMilli(until.Int64)
		}
		if lastStrike.Valid {
			rec.LastStrikeAt = time.UnixMilli(lastStrike.Int64)
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SavePeerStrike persists one endpoint's record, or forgets it.
//
// It writes through the store rather than through [Workspace.Commit], for the
// reason RecordAck gives: `peer_strikes` is framework bookkeeping, no operation
// is authored, no reducer runs, and going through Commit would refresh every
// state projection with an empty changed-set — a full read-model rebuild for a
// row that says a peer sent a bad frame.
//
// A record with nothing in it deletes the row. That is the shape [sync.Log]
// specifies, and the reason to honour it literally is that Engine.Unblock is a
// user saying "this device is welcome again": a row left behind saying zero
// strikes would be indistinguishable from a device that has never misbehaved,
// which is exactly what the user asked for, so storing it would be storing
// nothing at a cost.
func (l *syncLog) SavePeerStrike(ctx context.Context, rec sync.PeerStrike) error {
	forget := rec.Strikes == 0 && !rec.Blocked && rec.QuarantinedUntil.IsZero()
	err := l.ws.store.Write(ctx, func(tx *sql.Tx) error {
		if forget {
			_, err := tx.ExecContext(ctx,
				`DELETE FROM peer_strikes WHERE workspace_id = ? AND endpoint_id = ?`,
				l.ws.id, rec.Endpoint[:])
			return err
		}
		_, err := tx.ExecContext(ctx,
			`INSERT INTO peer_strikes
			   (workspace_id, endpoint_id, strikes, blocked, quarantined_until,
			    last_reason, last_strike_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)
			 ON CONFLICT (workspace_id, endpoint_id) DO UPDATE SET
			   strikes = excluded.strikes, blocked = excluded.blocked,
			   quarantined_until = excluded.quarantined_until,
			   last_reason = excluded.last_reason,
			   last_strike_at = excluded.last_strike_at`,
			l.ws.id, rec.Endpoint[:], int64(rec.Strikes), boolInt(rec.Blocked),
			nullMillis(rec.QuarantinedUntil), nullText(rec.LastReason),
			nullMillis(rec.LastStrikeAt))
		return err
	})
	if err != nil {
		return fmt.Errorf("local: record strikes for endpoint %s: %w",
			diag.ShortID(rec.Endpoint[:]), err)
	}
	return nil
}

// boolInt renders a Go bool for a STRICT table's INTEGER column, which is what
// 0002_identity.sql declares `blocked` as.
func boolInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// nullMillis renders a zero time as NULL rather than as the Unix epoch, because
// `quarantined_until INTEGER, NULL = not quarantined` and 1970 would read as a
// quarantine that expired fifty years ago — the same value, a different claim.
func nullMillis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

// Heads reports how much of each replica's sequence this workspace holds.
//
// Contiguous and Max are both read, and only Contiguous crosses the wire: a peer
// that believed a gap was filled would stop offering the operation that fills it
// (DESIGN.md §8.3). Max is what lets a UI say "3 of 200 operations behind".
func (l *syncLog) Heads(ctx context.Context) ([]sync.Head, error) {
	rows, err := l.ws.store.Read().QueryContext(ctx,
		`SELECT replica_id, contiguous_seq, max_seq FROM peer_heads
		  WHERE workspace_id = ? ORDER BY replica_id`, l.ws.id)
	if err != nil {
		return nil, fmt.Errorf("local: read heads: %w", err)
	}
	defer rows.Close()

	var out []sync.Head
	for rows.Next() {
		var raw []byte
		var contiguous, max int64
		if err := rows.Scan(&raw, &contiguous, &max); err != nil {
			return nil, fmt.Errorf("local: read heads: %w", err)
		}
		var id oplog.ReplicaID
		copy(id[:], raw)
		out = append(out, sync.Head{
			Replica:    id,
			Contiguous: uint64(contiguous),
			Max:        uint64(max),
		})
	}
	return out, rows.Err()
}

// Range returns operations authored by one replica in [fromSeq, toSeq].
//
// It deliberately does not filter on `applied`. A quarantined operation — one
// whose kind this build does not know, or whose schema version is beyond what its
// reducer reads — is stored, verified, and *forwardable* (DESIGN.md §10.2), and
// forwarding it is what turns a device that is a version behind from a liability
// into a relay. Filtering here would make the middle device in a three-device
// household the reason the other two never converge.
//
// A hole in the range is not an error. The point of being asked is that somebody
// has the operations and we do not.
func (l *syncLog) Range(ctx context.Context, replica oplog.ReplicaID, fromSeq, toSeq uint64, limit int) ([]oplog.Envelope, error) {
	rows, err := l.ws.store.Read().QueryContext(ctx,
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload, signature
		   FROM ops
		  WHERE workspace_id = ? AND replica_id = ? AND seq >= ? AND seq <= ?
		  ORDER BY seq
		  LIMIT ?`,
		l.ws.id, ReplicaID(replica), int64(fromSeq), int64(toSeq), limit)
	if err != nil {
		return nil, fmt.Errorf("local: read operations: %w", err)
	}
	defer rows.Close()

	var out []oplog.Envelope
	for rows.Next() {
		var (
			env                     oplog.Envelope
			opID, repID, epoch, sig []byte
			seq, hlc, schemaVer     int64
		)
		if err := rows.Scan(&opID, &repID, &seq, &hlc, &schemaVer,
			&epoch, &env.Kind, &env.Payload, &sig); err != nil {
			return nil, fmt.Errorf("local: read operations: %w", err)
		}
		copy(env.OpID[:], opID)
		copy(env.ReplicaID[:], repID)
		copy(env.EpochID[:], epoch)
		copy(env.Signature[:], sig)
		// The workspace is this one by the WHERE clause, so it is filled from
		// the workspace rather than read back per row: an envelope that carried
		// a different one could not have been stored here.
		env.WorkspaceID = oplog.WorkspaceID(l.ws.id)
		env.Seq = uint64(seq)
		env.HLC = oplog.HLC(hlc)
		env.SchemaVer = uint32(schemaVer)
		out = append(out, env)
	}
	return out, rows.Err()
}

// Apply reduces a batch of inbound operations and returns once they are durable.
//
// # Exactly how durable, stated precisely
//
// This returns after the SQLite transaction commits, and the engine sends ACK
// only after it returns. DESIGN.md §6 runs WAL with `synchronous=NORMAL`, under
// which a commit survives this *process* dying and is not on the platter until
// the next checkpoint. So the ACK this enables truthfully means "committed", which
// is strictly weaker than §8.2's "fsynced".
//
// Nothing before v0.5.0 depends on the difference, and the entry that owns it is
// "ACK promises committed, not on the platter" in docs/deferred.md — where it is
// assigned to compaction, because the compaction floor of §12.2 is the first
// thing that deletes operations on the strength of an ACK. It is not quietly
// fixed here: the remedy is `synchronous=FULL` on this connection or a checkpoint
// before the ACK, both of which belong to whoever owns the store and both of
// which change exactly the number docs/gate-a.md measures.
//
// What this method must not do is *claim* more. Returning early, or returning
// after an in-memory write, would produce a perfectly working system whose floor
// at v0.5.0 deletes operations no peer actually holds.
func (l *syncLog) Apply(ctx context.Context, envelopes []oplog.Envelope) (sync.ApplyReport, error) {
	res, err := l.ws.applyBatch(ctx, envelopes)

	report := sync.ApplyReport{
		Applied:        res.Applied,
		AlreadyApplied: res.AlreadyApplied,
		Quarantined:    res.Quarantined,
	}
	// One code per refused operation, in input order, because the engine's strike
	// accounting distinguishes them: a bad signature is a strike and a payload
	// this build cannot read is not (DESIGN.md §8.4, §14.2).
	for _, e := range res.Errors {
		report.Rejected = append(report.Rejected, rejectCode(e))
	}
	if err != nil {
		// ApplyBatch reports what earlier chunks committed alongside the error, so
		// the counts are kept rather than zeroed: a caller that discarded them
		// would re-request operations that are already durable, which is free but
		// makes "how far behind is this peer" wrong while it happens.
		return report, err
	}
	return report, nil
}

// rejectCode is the stable reason code behind one per-operation refusal.
//
// The engine reacts to the code and never to the message: the message is for a
// human and the code is what decides whether a peer earns a strike
// (DESIGN.md §14.2). An error carrying no [RejectError] is not one operation's
// fault, so it gets no code — and [sync.ApplyReport] treats an empty code as
// "refused, no strike", which is the conservative reading.
func rejectCode(err error) string {
	var re *RejectError
	if errors.As(err, &re) {
		return string(re.Reason)
	}
	return ""
}

// RecordAck stores what a peer told us it holds durably.
//
// This is the evidence behind "fully synchronized" in the UI (DESIGN.md §14.1)
// and behind the compaction floor at §12.2, which is why it is written to disk
// rather than kept in memory: a floor computed from acknowledgements that a
// restart forgot would be a floor that deletes operations still owed to a peer.
//
// It writes through the store directly rather than through [Workspace.Commit],
// and the reason is not tidiness. `peer_acks` is framework bookkeeping, not
// materialized domain state: no operation is authored, no reducer runs, and
// nothing an application queries changes. Going through Commit would take a clock
// reading, persist it, and — the expensive part — refresh every state projection
// with an empty changed-set, which DESIGN.md §7.5 reads as "recompute
// everything". At §8.3's ACK rate that is a full read-model rebuild every two
// seconds per peer, for a write that touches one row.
func (l *syncLog) RecordAck(ctx context.Context, peer oplog.ReplicaID, durable []sync.Head) error {
	if len(durable) == 0 {
		return nil
	}
	at := l.ws.app.now().UnixMilli()
	err := l.ws.store.Write(ctx, func(tx *sql.Tx) error {
		for _, h := range durable {
			// MAX rather than assignment: acknowledgements can arrive out of
			// order across sessions, and a later ACK that reported less would
			// otherwise walk the floor backwards.
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO peer_acks (workspace_id, peer_replica, replica_id, acked_seq, acked_at)
				 VALUES (?, ?, ?, ?, ?)
				 ON CONFLICT (workspace_id, peer_replica, replica_id) DO UPDATE SET
				   acked_seq = MAX(peer_acks.acked_seq, excluded.acked_seq),
				   acked_at  = excluded.acked_at`,
				l.ws.id, ReplicaID(peer), ReplicaID(h.Replica), int64(h.Contiguous), at); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("local: record acknowledgement from %s: %w", peer.Short(), err)
	}
	return nil
}
