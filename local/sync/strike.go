package sync

import (
	"context"
	"fmt"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/transport"
)

// The strike system, DESIGN.md §8.4.
//
//	each session accumulates strikes for malformed frames, bad signatures,
//	unauthorized ops, oversize frames, and unknown workspace_id. 3 strikes ⇒
//	close + 15 min quarantine of that EndpointId; 10 strikes across sessions ⇒
//	persistent block requiring user action.
//
// The shape of that sentence is what this file implements, and the two limits do
// different jobs. Three-per-session ends a conversation that has gone wrong: a
// truncated frame or a corrupted stream is a fault, not an attack, and the
// answer to a fault is to stop and reconnect. Ten-across-sessions is what stops
// the reconnection loop being the attack — a peer that earns three strikes,
// waits out its quarantine, and comes back to earn three more is not having bad
// luck, and after ten it needs a human to say it is welcome again.
//
// What a strike is deliberately *not*: a reason to discard an operation. A bad
// envelope among two hundred costs that envelope and a strike, never the batch
// (DESIGN.md §8.4 — letting one bad operation tear down a session hands any
// member a cheap denial of service). Strikes bound how long we keep listening to
// a peer that is producing nonsense; they never change what we do with the
// operations that were fine.

// StrikeReason is why a peer earned a strike: the five causes named by
// DESIGN.md §8.4.
//
// Four of the five already have a spelling in `local/diag`, which owns
// DESIGN.md §14.2's closed set of reason codes, and they are taken from there
// rather than re-declared — a strike logged as "frame_too_large" and a rejection
// logged as "oversize_frame" would split one support query in two. The fifth,
// unknown_workspace, has no §14.2 code because §14.2's codes describe what
// happened to an *operation* and this one happens before any operation exists.
type StrikeReason string

const (
	// StrikeMalformedFrame is a frame or envelope that cannot be decoded, or one
	// that arrived where the state machine has no place for it.
	StrikeMalformedFrame = StrikeReason(diag.ReasonMalformedFrame)
	// StrikeOversizeFrame is a frame larger than the negotiated MaxFrame. It is
	// distinct from malformed because the peer may be perfectly well-formed and
	// simply ignoring what it agreed to.
	StrikeOversizeFrame = StrikeReason(diag.ReasonFrameTooLarge)
	// StrikeBadSignature is an operation whose signature does not verify.
	StrikeBadSignature = StrikeReason(diag.ReasonBadSignature)
	// StrikeUnauthorizedOp is an operation its author had no capability to
	// write.
	StrikeUnauthorizedOp = StrikeReason(diag.ReasonUnauthorized)
	// StrikeUnknownWorkspace is a claim about a workspace the peer had no
	// business making: a capability signed for one workspace and presented to
	// another.
	//
	// It is deliberately *not* earned by a HELLO that merely names another
	// workspace. One endpoint serves every workspace on the device
	// (DESIGN.md §1) and the demultiplexer in front of the engine picks which
	// workspace reads a connection before HELLO is decoded, so a mismatch there
	// is at least as likely to be this device's routing as the peer's fault —
	// see negotiate. What remains here is the part the peer signed.
	StrikeUnknownWorkspace StrikeReason = "unknown_workspace"
)

// strikeForReject maps a rejection reported by Log.Apply onto a strike, and
// reports whether it is one at all.
//
// Most rejections are not the peer's fault in the sense §8.4 means. An unknown
// kind or a schema too new is a mixed-version mesh working exactly as §10.2
// designs it; a clock drift is a clock; an operation below the epoch floor is
// history the peer could not have known was gone. Striking for those would eject
// precisely the peers the design goes out of its way to keep talking. What earns
// a strike is a claim that cannot be honest: a signature that does not verify, a
// capability the author never held, a payload outside the limits both sides
// agreed on.
func strikeForReject(code string) (StrikeReason, bool) {
	switch code {
	case string(diag.ReasonBadSignature):
		return StrikeBadSignature, true
	case string(diag.ReasonUnauthorized):
		return StrikeUnauthorizedOp, true
	case "workspace_mismatch":
		return StrikeUnknownWorkspace, true
	case "malformed_payload", "payload_too_large":
		return StrikeMalformedFrame, true
	default:
		return "", false
	}
}

// Default strike budgets (DESIGN.md §8.4, §16.1).
const (
	// DefaultStrikeLimit ends a session.
	DefaultStrikeLimit = 3
	// DefaultPersistentStrikeLimit blocks an endpoint until a user says
	// otherwise.
	DefaultPersistentStrikeLimit = 10
	// DefaultStrikeQuarantine is how long an ejected endpoint is refused.
	DefaultStrikeQuarantine = 15 * time.Minute
)

// strikeVerdict is what the ledger decided about one strike.
type strikeVerdict struct {
	// Session is how many strikes this session has now accumulated.
	Session int
	// Total is how many this endpoint has accumulated across sessions.
	Total int
	// Eject means the session limit is reached: close the connection and
	// quarantine the endpoint.
	Eject bool
	// Blocked means the across-sessions limit is reached and only a user can
	// clear it.
	Blocked bool
}

// strikeLedger is per-endpoint strike accounting.
//
// Keyed by EndpointID and not by replica identity, deliberately. A strike is
// usually earned before the handshake has established *which replica* is
// talking — an unknown workspace_id and a bad proof are both pre-identity
// failures — and quarantine is something only the network layer can enforce
// anyway (DESIGN.md §9.1 keeps the two identities apart for the opposite
// reason, and this is the case where the endpoint is the right key).
//
// # What survives a restart, and what must not
//
// Until v0.2.0 the whole ledger lived in this process, so a restart forgave a
// blocked peer and the second of §8.4's two limits bought nothing: a peer that
// wanted ten free strikes only had to outlast one launch of the application.
// `peer_strikes` (0002_identity.sql) is where it lives now, reached through
// [Log] — `sync` cannot see SQL, deliberately, and an engine that could write a
// row could write one the reducers never saw.
//
// Three fields are persisted and one is not. The across-sessions total, the
// block, and a running quarantine survive, because each of them is a statement
// about a device rather than about a conversation. The per-session count does
// not: it exists to end a conversation that has gone wrong, and carrying it
// across a restart would treat a truncated frame from last week as evidence
// about this morning.
//
// The in-memory map stays authoritative while the process runs. A write that
// fails is logged and does not fail the strike — a full disk must not be the
// reason a peer sending garbage keeps its session — so the durable half can lag
// the live one by one restart in that case, which is stated rather than hidden.
type strikeLedger struct {
	limit      int
	persistent int
	quarantine time.Duration
	now        func() time.Time
	store      strikeStore
	log        *slog.Logger

	mu stdsync.Mutex
	by map[transport.EndpointID]*strikeRecord
}

// strikeStore is the durable half of the ledger: the two [Log] methods it uses,
// named separately so the ledger's dependency is legible as what it is.
type strikeStore interface {
	LoadPeerStrikes(ctx context.Context) ([]PeerStrike, error)
	SavePeerStrike(ctx context.Context, rec PeerStrike) error
}

type strikeRecord struct {
	session int
	total   int
	until   time.Time
	blocked bool
	reason  StrikeReason
	at      time.Time
}

// durable renders one record for the store. It is taken under the ledger's lock
// and written outside it: the write is I/O, and holding a mutex that the accept
// path takes across a disk write would make one slow write stall every peer.
func (r *strikeRecord) durable(ep transport.EndpointID) PeerStrike {
	return PeerStrike{
		Endpoint:         ep,
		Strikes:          r.total,
		Blocked:          r.blocked,
		QuarantinedUntil: r.until,
		LastReason:       string(r.reason),
		LastStrikeAt:     r.at,
	}
}

func newStrikeLedger(limit, persistent int, quarantine time.Duration, now func() time.Time,
	store strikeStore, log *slog.Logger) *strikeLedger {
	return &strikeLedger{
		limit:      limit,
		persistent: persistent,
		quarantine: quarantine,
		now:        now,
		store:      store,
		log:        log,
		by:         make(map[transport.EndpointID]*strikeRecord),
	}
}

// load reads the durable ledger. The engine calls it once, at Start, before any
// connection can be accepted or dialed.
//
// An error is returned rather than logged and swallowed. A ledger that could not
// be read is a ledger whose blocks cannot be honoured, and starting anyway would
// mean silently forgiving every blocked peer — which is the precise defect this
// table exists to fix, reintroduced by the error path.
func (l *strikeLedger) load(ctx context.Context) error {
	recs, err := l.store.LoadPeerStrikes(ctx)
	if err != nil {
		return fmt.Errorf("sync: read the peer strike ledger: %w", err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, rec := range recs {
		l.by[rec.Endpoint] = &strikeRecord{
			total:   rec.Strikes,
			until:   rec.QuarantinedUntil,
			blocked: rec.Blocked,
			reason:  StrikeReason(rec.LastReason),
			at:      rec.LastStrikeAt,
		}
	}
	return nil
}

// persist writes one endpoint's record, reporting a failure rather than
// returning it. See the type comment for why a failed write does not fail the
// strike.
func (l *strikeLedger) persist(ctx context.Context, rec PeerStrike) {
	if err := l.store.SavePeerStrike(ctx, rec); err != nil {
		l.log.Error("could not persist a peer's strike record, so it will not survive a restart",
			slog.String("endpoint", shortEndpoint(rec.Endpoint)),
			slog.Int("strikes", rec.Strikes),
			slog.Bool("blocked", rec.Blocked),
			slog.String("err", err.Error()))
	}
}

// record adds one strike and reports what it means.
func (l *strikeLedger) record(ctx context.Context, ep transport.EndpointID, reason StrikeReason) strikeVerdict {
	l.mu.Lock()

	r := l.by[ep]
	if r == nil {
		r = &strikeRecord{}
		l.by[ep] = r
	}
	r.session++
	r.total++
	r.reason = reason
	r.at = l.now()

	v := strikeVerdict{Session: r.session, Total: r.total}
	if r.total >= l.persistent {
		r.blocked = true
		v.Blocked = true
	}
	if r.session >= l.limit || v.Blocked {
		v.Eject = true
		// The quarantine starts now rather than when the session finishes
		// closing, because a close is not instantaneous and the peer must not be
		// able to shorten its own penalty by dropping the connection first.
		r.until = l.now().Add(l.quarantine)
		r.session = 0
	}
	rec := r.durable(ep)
	l.mu.Unlock()

	l.persist(ctx, rec)
	return v
}

// admit reports whether an endpoint may hold a session right now, and if not,
// why in words a user can read (DESIGN.md §14.1: "cannot reach it" and "refused
// it" must never render the same).
func (l *strikeLedger) admit(ep transport.EndpointID) (bool, string) {
	l.mu.Lock()
	defer l.mu.Unlock()

	r := l.by[ep]
	switch {
	case r == nil:
		return true, ""
	case r.blocked:
		return false, "this device is blocked after repeated protocol violations; " +
			"clear it from the peers panel to try again"
	case l.now().Before(r.until):
		return false, "this device sent invalid data and is quarantined for " +
			r.until.Sub(l.now()).Round(time.Second).String()
	default:
		return true, ""
	}
}

// beginSession resets the per-session count. The across-sessions total is
// untouched: forgetting it here is exactly the hole the second limit exists to
// close, since a peer could then earn two strikes forever.
func (l *strikeLedger) beginSession(ep transport.EndpointID) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if r := l.by[ep]; r != nil {
		r.session = 0
	}
}

// state reports what the ledger holds for one endpoint, for PeerStatus.
func (l *strikeLedger) state(ep transport.EndpointID) (strikes int, until time.Time, blocked bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.by[ep]
	if r == nil {
		return 0, time.Time{}, false
	}
	if l.now().Before(r.until) {
		until = r.until
	}
	return r.total, until, r.blocked
}

// clear forgives an endpoint entirely: the user action DESIGN.md §8.4's
// persistent block requires.
//
// The durable row goes with it. A block that a user cleared and a restart
// restored would be worse than one that never cleared, because the user has
// already been told it worked.
func (l *strikeLedger) clear(ctx context.Context, ep transport.EndpointID) {
	l.mu.Lock()
	delete(l.by, ep)
	l.mu.Unlock()
	l.persist(ctx, PeerStrike{Endpoint: ep})
}
