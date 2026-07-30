package local

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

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
func (l *syncLog) Descriptor(context.Context) (sync.Descriptor, error) {
	w := l.ws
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
		// MembershipCert is empty, and that is not an oversight: there is no
		// `auth` package until v0.2.0, so this device holds no capability to
		// send and no peer could chain one to an owner if it did
		// (DESIGN.md §9.2, and the LEFT FOR note in local/sync/handshake.go).
		// Putting a v0.1.0 invention in the field §9.5's certificate is spoken
		// for would be exactly the payload reuse local/vocabulary.go forbids.
		MembershipCert: nil,
	}, nil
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
