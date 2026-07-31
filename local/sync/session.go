package sync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// errPeerBye is a clean close: the peer said goodbye and gave a reason. It is
// distinguished from an I/O error so the reconnect loop does not report a
// deliberate shutdown as a network fault.
var errPeerBye = errors.New("sync: peer closed the session")

// errEjected ends a session that reached the strike limit (DESIGN.md §8.4). It
// is separate from a refusal because the peer was a member in good standing when
// the session started; what went wrong is what it sent afterwards.
var errEjected = errors.New("sync: peer ejected on the strike limit")

// session is one peer relationship: DESIGN.md §8.3's state machine, from
// Handshaking through CatchingUp and Live to Draining.
//
// One goroutine per stream discipline (§8.2), plus one per limit that has to be
// enforced while the others are busy (§8.4): a control reader, a control writer,
// an acceptor for operation streams and another for stray bidirectional ones, a
// datagram reader, the anti-entropy timer, the push loop, the applier, the
// acknowledgement coalescer, and a progress watchdog.
//
// Splitting them is not concurrency for its own sake. It is what stops a large
// operation transfer from delaying an ACK — the property §8.2 asks the transport
// for, and which this layer would otherwise throw away one level up — and it is
// what lets the applier be the thing that blocks when the disk is slow, while the
// reader goes on being the thing that stops reading.
type session struct {
	e    *Engine
	peer *peer
	conn transport.Conn
	ctrl transport.Stream

	desc     Descriptor
	remote   oplog.ReplicaID
	neg      negotiation
	maxFrame int

	// throttle is this replica's ingest budget (DESIGN.md §16.1), shared with
	// any other session to the same replica. Nil means unlimited.
	throttle *throttle

	// inflight bounds operations read from the wire and not yet durable. Full
	// means the reader stops, which is how the pressure reaches the sender rather
	// than this process's heap (DESIGN.md §8.4).
	inflight *inflightGate

	// inbound carries decoded batches from the stream readers to the single
	// applier. One applier, because the store has one writer (DESIGN.md §6) and
	// two goroutines contending for it would only queue in SQLite instead.
	inbound chan opBatch

	// outbox serializes control-stream writes. The control reader must never
	// block on a write — if it did, two peers each waiting to write to the
	// other would wedge — so everything it wants to send goes here and one
	// writer goroutine drains it.
	outbox chan wire.Frame

	// ackDue asks the acknowledgement loop to consider sending. Depth one: the
	// signal is a hint, and an ACK carries the full head set, so coalescing two
	// requests into one loses nothing (DESIGN.md §8.3).
	ackDue chan struct{}

	// kick asks for an immediate anti-entropy round, which is what SyncNow
	// does (DESIGN.md §3.6).
	kick chan struct{}

	// pushKick asks for an immediate push of locally authored operations.
	// A dedicated loop rather than a goroutine per commit, because the
	// alternative is adding to a WaitGroup from outside the session's own
	// goroutines, which races with the wait that shutdown performs.
	pushKick chan struct{}

	// writeMu guards direct writes to the control stream: the handshake, which
	// happens before the writer goroutine exists, and the final Bye, which
	// happens after it has gone.
	writeMu stdsync.Mutex

	// jobs are the per-request goroutines (serving a WANT, reading an inbound
	// stream). They are waited on at shutdown so a closed engine leaves nothing
	// running.
	jobs stdsync.WaitGroup

	mu stdsync.Mutex
	// pushed is the highest sequence number of *our own* replica we have
	// streamed to this peer. It starts at what their HELLO claimed, so
	// reconnecting to a peer that is already current does not replay history
	// at it.
	pushed uint64
	// progress is when we last heard anything from this peer. It is liveness,
	// not usefulness: anti-entropy runs every 30 s, so silence for
	// SessionTimeout means the peer is gone however healthy the socket looks
	// (DESIGN.md §16.1).
	progress time.Time
	// ackOps counts operations made durable since the last ACK, and lastAck when
	// that was. Together they are §8.3's "at most every 2 s or every 64 ops".
	ackOps  int
	lastAck time.Time
	// opStreams is how many inbound operation streams are open right now
	// (DESIGN.md §8.4's "2 op").
	opStreams int
}

// opBatch is one frame's worth of decoded operations on its way to the applier,
// carrying the inflight charge that must be released when it is durable.
type opBatch struct {
	envs []oplog.Envelope
}

// run drives one session to completion. It returns when the connection ends,
// the context is cancelled, or the peer says Bye.
func (s *session) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)

	// A transport.Stream has no read deadline — deliberately, because deadlines
	// are a transport concern (DESIGN.md §2) — so the only way to unblock a
	// reader is to close the connection.
	closeConn := stdsync.OnceFunc(func() {
		_ = s.conn.CloseWith(transport.CloseNormal, "session ended")
	})

	// Draining, DESIGN.md §8.3: say why we are going *before* the connection
	// dies, so the peer shows a reason instead of a timeout. Doing it from the
	// context rather than from the return path is what makes it happen for a
	// cancelled parent, a Pause, and an ordinary error alike.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		<-ctx.Done()
		s.peer.set(PeerDraining, "")
		s.sayBye(transport.CloseNormal, "session ended")
		closeConn()
	}()
	// Registered before cancel so that it runs after it: waiting for the drain
	// before cancelling the context it waits on would deadlock.
	defer func() {
		<-drained
		s.jobs.Wait()
		s.peer.set(PeerIdle, "")
	}()
	defer cancel()

	// A peer that connects and then says nothing must not hold a goroutine
	// forever (DESIGN.md §16.1).
	handshakeTimer := time.AfterFunc(s.e.opts.HandshakeTimeout, closeConn)
	err := s.handshake(ctx)
	handshakeTimer.Stop()
	if err != nil {
		var refusal *handshakeRefusal
		if errors.As(err, &refusal) {
			s.peer.set(PeerIncompatible, refusal.reason)
		} else {
			s.peer.set(PeerBackoff, err.Error())
		}
		return err
	}

	errc := make(chan error, 10)
	var wg stdsync.WaitGroup
	spawn := func(name string, f func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := f(ctx)
			if err != nil && ctx.Err() == nil && !errors.Is(err, errPeerBye) {
				s.e.log.Debug("sync loop ended",
					slog.String("loop", name),
					slog.String(diag.AttrPeer, s.remote.Short()),
					slog.String("err", err.Error()))
			}
			errc <- err
		}()
	}
	// One goroutine per stream discipline (DESIGN.md §8.2). They are separate
	// so that a long operation transfer cannot delay an ACK, which is the
	// property the transport provides and this layer would otherwise discard.
	spawn("control-write", s.writeControl)
	spawn("control-read", s.readControl)
	spawn("ops", s.acceptOps)
	spawn("datagram", s.readDatagrams)
	spawn("anti-entropy", s.antiEntropy)
	spawn("push", s.pushLoop)
	spawn("apply", s.applyLoop)
	spawn("streams", s.reapExtraStreams)
	spawn("ack", s.ackLoop)
	spawn("watchdog", s.watchdog)

	select {
	case err = <-errc:
	case <-ctx.Done():
		err = ctx.Err()
	}

	cancel()
	<-drained
	wg.Wait()
	return err
}

// ── handshake ───────────────────────────────────────────────────────────────

func (s *session) handshake(ctx context.Context) error {
	s.peer.set(PeerHandshaking, "")

	desc, err := s.e.lg.Descriptor(ctx)
	if err != nil {
		return err
	}
	heads, err := s.e.lg.Heads(ctx)
	if err != nil {
		return err
	}
	s.desc = desc

	localEP := s.e.tr.EndpointID()
	remoteEP := s.conn.Remote()

	// Our nonce never leaves this function: what goes on the wire is the binding,
	// which commits to it (DESIGN.md §8.1). Keeping the nonce local is what makes
	// the commitment worth anything — a nonce a peer can read is a nonce a peer
	// can replay.
	nonce, err := newNonce()
	if err != nil {
		return err
	}
	binding := channelBinding(localEP, remoteEP, nonce)
	hash := desc.SchemaHash

	hello := &wire.Hello{
		WorkspaceID:     [32]byte(desc.WorkspaceID),
		ReplicaID:       [32]byte(desc.ReplicaID),
		ChannelBinding:  binding[:],
		Proof:           helloProof(s.e.opts.SigningKey, binding),
		MembershipCert:  desc.MembershipCert,
		ProtocolVersion: wire.Version,
		ProtocolMin:     wire.VersionMin,
		SchemaVersion:   desc.SchemaVersion,
		SchemaMinRead:   desc.SchemaMinReadable,
		SchemaHash:      hash[:],
		EpochID:         desc.EpochID,
		Heads:           wireHeads(heads),
		Features:        s.e.features,
		MaxFrame:        uint32(s.e.opts.MaxFrame),
		ReplicaClass:    wire.ReplicaClassFull,
	}

	// Both sides send before either reads: the handshake costs no round trip
	// (DESIGN.md §8.3).
	if err := s.writeDirect(wire.Of(hello)); err != nil {
		return err
	}
	peerHello, err := expect(s, ctx, func(m wire.Message) (*wire.Hello, bool) {
		h, ok := m.(*wire.Hello)
		return h, ok
	})
	if err != nil {
		return err
	}

	neg, ack, strike := negotiate(localHello{
		desc:     desc,
		maxFrame: s.e.opts.MaxFrame,
		features: s.e.features,
		localEP:  localEP,
		remoteEP: remoteEP,
		binding:  binding,
	}, peerHello)

	// Membership, DESIGN.md §9.2, and it is asked of the log rather than of the
	// certificate because only the log knows whether the certificate's issuer
	// ever held what it conferred. negotiate has already done the half that
	// needs nobody else — the certificate decodes, verifies under the key it
	// names, and is for this workspace — so what is left is the question a
	// stranger's self-signed certificate cannot answer.
	//
	// A refusal here earns no strike. "Not a member yet" is the ordinary state
	// of a device between being invited and its grant arriving, and a durable
	// block for it (§8.4, now surviving a restart) would make the invitation
	// unredeemable by the peer that issued it.
	if ack.Accepted {
		adm, err := s.e.lg.AdmitPeer(ctx, PeerIdentity{
			Replica:  oplog.ReplicaID(peerHello.ReplicaID),
			Endpoint: remoteEP,
			Cert:     peerHello.MembershipCert,
		})
		switch {
		case err != nil:
			// The store could not be read. That is not the peer's fault and must
			// not be recorded as if it were: no strike, no semantic backoff, and
			// the session ends on the network budget.
			return fmt.Errorf("sync: decide whether %s is a member: %w",
				oplog.ReplicaID(peerHello.ReplicaID).Short(), err)
		case !adm.Admitted:
			ack = &wire.HelloAck{
				Accepted: false,
				Code:     transport.CloseNotAMember,
				Reason:   adm.Reason,
			}
		}
	}

	// The mutual proof. By now both nonces exist — as commitments, one in each
	// HELLO — so this signature covers a value that cannot recur between two
	// connections, which is exactly what HELLO's own proof cannot do
	// (DESIGN.md §8.1).
	if ack.Accepted {
		ack.SessionProof = sessionProof(s.e.opts.SigningKey, neg.SessionBinding)
	}
	if err := s.writeDirect(wire.Of(ack)); err != nil {
		return err
	}
	if !ack.Accepted {
		return s.refuse(ctx, peerHello.ReplicaID, ack.Code, ack.Reason, strike)
	}

	peerAck, err := expect(s, ctx, func(m wire.Message) (*wire.HelloAck, bool) {
		a, ok := m.(*wire.HelloAck)
		return a, ok
	})
	if err != nil {
		return err
	}
	if !peerAck.Accepted {
		s.peer.set(PeerIncompatible, peerAck.Reason)
		return &handshakeRefusal{
			code:   peerAck.Code,
			reason: "the other device refused the handshake: " + peerAck.Reason,
		}
	}
	// A handshake that reaches here without a verifiable session proof is either
	// a replay of a recorded one or a build that does not implement the binding.
	// Both are refused for the same reason: a session whose freshness nobody can
	// demonstrate is one where "this peer is who it claims" rests on the
	// transport alone, and DESIGN.md §9.1 exists precisely so that it does not.
	if !verifyProof(peerHello.ReplicaID, wire.DomainSession, neg.SessionBinding, peerAck.SessionProof) {
		return s.refuse(ctx, peerHello.ReplicaID, transport.CloseBadProof,
			"the other device's session proof does not cover this connection's nonces",
			StrikeBadSignature)
	}

	s.remote = oplog.ReplicaID(peerHello.ReplicaID)
	s.neg = neg
	s.maxFrame = neg.MaxFrame
	if int(peerAck.MaxFrame) > 0 && int(peerAck.MaxFrame) < s.maxFrame {
		s.maxFrame = int(peerAck.MaxFrame)
	}
	s.throttle = s.e.throttleFor(s.remote)
	s.peer.identify(s.remote, neg.Degraded)
	s.noteProgress()

	// What they already hold of ours bounds what a push has to send. Without
	// this, every reconnection would stream our whole history at a peer that
	// has all of it.
	for _, h := range peerHello.Heads {
		if oplog.ReplicaID(h.ReplicaID) == desc.ReplicaID {
			s.mu.Lock()
			s.pushed = h.ContiguousSeq
			s.mu.Unlock()
		}
	}

	s.e.log.Info("session established",
		slog.String(diag.AttrPeer, s.remote.Short()),
		slog.String(diag.AttrWorkspace, desc.WorkspaceID.Short()),
		slog.Uint64("protocol", uint64(neg.Protocol)))

	// The handshake was itself an anti-entropy round: their HELLO carried
	// their heads. Deriving WANTs from it here is what makes a session that
	// never sees another frame still converge (DESIGN.md §8.3).
	return s.consumeHeads(ctx, peerHello.Heads)
}

// refuse ends a handshake we are rejecting, striking when the caller says the
// refusal is one DESIGN.md §8.4 counts.
//
// Only identity failures are strikes. An incompatible protocol version or an
// unreadable schema is a peer that is old, not a peer that is hostile, and
// ejecting it would break exactly the mixed-version mesh §10.2 goes out of its
// way to keep converging.
//
// The strike is a parameter and no longer derived from the close code, which is
// what this did until v0.2.0. [transport.CloseNotAMember] now covers a peer with
// no capability, a peer whose capability does not verify, a HELLO for another
// workspace and a peer the log does not know, and only some of those are the
// peer's doing — see negotiate and checkCapability. Deriving a *durable* block
// from a code that means four things would eject devices for being a version
// behind.
func (s *session) refuse(ctx context.Context, replica [32]byte, code uint32, reason string, strike StrikeReason) error {
	peer := oplog.ReplicaID(replica)
	s.peer.set(PeerIncompatible, reason)
	s.e.log.Warn("handshake refused",
		slog.String(diag.AttrPeer, peer.Short()),
		slog.Uint64("close_code", uint64(code)),
		// The reason code is what a diagnostics query groups by; the prose beside
		// it is what a user reads (DESIGN.md §14.2). A refusal that carried only
		// the prose would be a support call nobody can aggregate.
		slog.String(diag.AttrReasonCode, refusalCode(code)),
		slog.String("reason", reason))

	if strike != "" {
		if err := s.strike(ctx, peer, strike, reason); err != nil {
			return err
		}
	}
	_ = s.conn.CloseWith(code, reason)
	return &handshakeRefusal{code: code, reason: reason}
}

// refusalCode maps a close code onto DESIGN.md §14.2's closed set, for the log
// line only.
//
// §14.2's codes describe why an *operation* was refused, and a handshake refuses
// no operation, so most codes here are borrowed rather than exact. Only the two
// that fit are used and everything else is left blank: inventing a code for
// "protocol too old" would put a value in a field no rejection produced, and
// §14.2's set is closed precisely so that a query over it means something.
func refusalCode(code uint32) string {
	switch code {
	case transport.CloseNotAMember:
		return string(diag.ReasonUnauthorized)
	case transport.CloseSchemaHashMismatch:
		return string(diag.ReasonSchemaHashMismatch)
	default:
		return ""
	}
}

// expect reads control frames until one is of the wanted type. Frames carrying
// a message this build does not know are skipped rather than fatal, which is
// what lets a later protocol version add one (DESIGN.md §10.1).
//
// A function rather than a method because Go does not permit type parameters on
// methods.
func expect[T any](s *session, ctx context.Context, want func(wire.Message) (T, bool)) (T, error) {
	var zero T
	for {
		f, err := wire.ReadFrame(s.ctrl, s.e.opts.MaxFrame)
		if errors.Is(err, wire.ErrUnknownMessage) {
			continue
		}
		if err != nil {
			// A malformed or oversize frame is a strike even before identity is
			// established (DESIGN.md §8.4). The strike is recorded against the
			// endpoint, which is the only thing known about the sender at this
			// point — see strikeLedger for why that is the right key.
			fatal, resume := s.strikeForFrameError(ctx, oplog.ReplicaID{}, err)
			if fatal != nil {
				return zero, fatal
			}
			if resume {
				continue
			}
			return zero, err
		}
		if v, ok := want(f.Msg); ok {
			return v, nil
		}
		if b, ok := f.Msg.(*wire.Bye); ok {
			return zero, errors.New("sync: peer closed during handshake: " + b.Reason)
		}
	}
}

// ── strikes ─────────────────────────────────────────────────────────────────

// strike records one protocol violation and reports whether the session is
// over (DESIGN.md §8.4).
//
// It logs at WARN with the peer's replica identity and a stable reason code,
// which §14.2 requires and which is the whole diagnostic value of the mechanism:
// "this device was ejected" is only actionable next to *what it did*.
func (s *session) strike(ctx context.Context, replica oplog.ReplicaID, reason StrikeReason, detail string) error {
	ep := s.conn.Remote()
	v := s.e.strikes.record(ctx, ep, reason)

	s.e.log.Warn("peer strike",
		slog.String(diag.AttrPeer, replica.Short()),
		slog.String("endpoint", shortEndpoint(ep)),
		slog.String(diag.AttrReasonCode, string(reason)),
		slog.Int("session_strikes", v.Session),
		slog.Int("total_strikes", v.Total),
		slog.String("detail", detail))

	if !v.Eject {
		return nil
	}
	why := fmt.Sprintf("this device sent invalid data %d times (%s)", v.Total, reason)
	if v.Blocked {
		why = fmt.Sprintf("this device sent invalid data %d times across sessions (%s) "+
			"and will not be contacted again until you allow it", v.Total, reason)
	}
	s.peer.set(PeerEjected, why)
	s.e.log.Warn("peer ejected",
		slog.String(diag.AttrPeer, replica.Short()),
		slog.String("endpoint", shortEndpoint(ep)),
		slog.String(diag.AttrReasonCode, string(reason)),
		slog.Bool("blocked", v.Blocked))
	_ = s.conn.CloseWith(transport.CloseStrikeLimit, why)
	return fmt.Errorf("%w: %s", errEjected, why)
}

// strikeForFrameError turns a frame-level read failure into the right strike and
// says whether the reader may carry on.
//
// The three cases are deliberately not one.
//
// A **malformed** frame is bytes that did not decode, and the reader is still
// aligned: the length prefix was honoured, so exactly one frame was consumed and
// the next one starts where it should. Carrying on is therefore both possible and
// right — one corrupted frame among thousands should cost a strike and a
// retransmission, not a session — and it is what makes DESIGN.md §8.4's "3
// strikes" a limit on a *session* rather than a limit that only the
// across-sessions counter can ever reach.
//
// An **oversize** frame is different in a way that matters: the declared length
// was refused *before* the body was read, so those bytes are still in the stream
// and there is no way to find the next boundary. The connection has to go.
//
// An **I/O error** is the network. It costs no strike at all, because a flaky
// link is nobody's misbehaviour and ejecting a peer for one would tell a user
// their own laptop was hostile.
func (s *session) strikeForFrameError(ctx context.Context, replica oplog.ReplicaID, err error) (fatal error, resume bool) {
	switch {
	case errors.Is(err, wire.ErrTooLarge):
		return s.strike(ctx, replica, StrikeOversizeFrame, err.Error()), false
	case errors.Is(err, wire.ErrMalformed):
		serr := s.strike(ctx, replica, StrikeMalformedFrame, err.Error())
		return serr, serr == nil
	default:
		return nil, false
	}
}

// ── control stream ──────────────────────────────────────────────────────────

func (s *session) writeDirect(f wire.Frame) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return wire.WriteFrame(s.ctrl, f, s.maxFrame)
}

// send queues a control frame. It blocks on a full outbox rather than dropping,
// because the writer goroutine never blocks on anything the reader needs.
func (s *session) send(ctx context.Context, f wire.Frame) error {
	select {
	case s.outbox <- f:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *session) writeControl(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case f := <-s.outbox:
			if err := s.writeDirect(f); err != nil {
				return err
			}
		}
	}
}

func (s *session) readControl(ctx context.Context) error {
	for {
		f, err := wire.ReadFrame(s.ctrl, s.maxFrame)
		switch {
		case errors.Is(err, wire.ErrUnknownMessage):
			continue
		case err != nil:
			fatal, resume := s.strikeForFrameError(ctx, s.remote, err)
			if fatal != nil {
				return fatal
			}
			if resume {
				continue
			}
			return err
		}
		s.noteProgress()
		if err := s.handle(ctx, f.Msg); err != nil {
			return err
		}
	}
}

func (s *session) handle(ctx context.Context, m wire.Message) error {
	switch msg := m.(type) {
	case *wire.Want:
		s.jobs.Add(1)
		go func() {
			defer s.jobs.Done()
			s.serveWant(ctx, msg)
		}()
		return nil

	case *wire.Ack:
		return s.handleAck(ctx, msg)

	case *wire.Status:
		return s.handleStatus(ctx, msg)

	case *wire.Bye:
		s.e.log.Info("peer said goodbye",
			slog.String(diag.AttrPeer, s.remote.Short()),
			slog.Uint64("close_code", uint64(msg.Code)),
			slog.String("reason", msg.Reason))
		return errPeerBye

	case *wire.Hello, *wire.HelloAck:
		// This protocol has no second handshake, so a HELLO here is a frame the
		// state machine has no place for: DESIGN.md §8.4's "malformed frames".
		// Striking rather than merely erroring matters because renegotiation is
		// the cheapest way to make a peer redo the expensive part of a session.
		if err := s.strike(ctx, s.remote, StrikeMalformedFrame,
			"a hello arrived on an established session"); err != nil {
			return err
		}
		return errors.New("sync: unexpected hello on an established session")

	default:
		// Blob, snapshot, and peer gossip: defined in the vocabulary, not
		// spoken until v0.2.0 and v0.5.0. Ignoring them is the defined
		// absence behaviour of an unnegotiated feature (DESIGN.md §10.1).
		return nil
	}
}

func (s *session) handleAck(ctx context.Context, a *wire.Ack) error {
	durable := localHeads(a.Durable)
	if err := s.e.lg.RecordAck(ctx, s.remote, durable); err != nil {
		return err
	}
	s.peer.recordAck(durable, s.e.now())

	// A peer that has acknowledged our operations does not need them pushed
	// again after a reconnect.
	s.mu.Lock()
	for _, h := range durable {
		if h.Replica == s.desc.ReplicaID && h.Contiguous > s.pushed {
			s.pushed = h.Contiguous
		}
	}
	s.mu.Unlock()
	return nil
}

func (s *session) handleStatus(ctx context.Context, st *wire.Status) error {
	switch st.Hint {
	case wire.HintHeadsRequest:
		// Reply first, so the requester learns our heads even if we have
		// nothing to ask for. An exchange where only the side that is behind
		// speaks is an exchange that converges in one direction.
		heads, err := s.e.lg.Heads(ctx)
		if err != nil {
			return err
		}
		reply := &wire.Status{
			Hint:    wire.HintHeadsReply,
			Heads:   wireHeads(heads),
			EpochID: s.desc.EpochID,
		}
		if err := s.send(ctx, wire.Of(reply)); err != nil {
			return err
		}
		// An anti-entropy round is also a durability report. Without this, a
		// peer that happens never to receive an operation never ACKs, and
		// "fully synchronized" — defined in DESIGN.md §14.1 over peer_acks —
		// could never become true for it however current it actually is.
		s.requestAck()
		return s.consumeHeads(ctx, st.Heads)

	case wire.HintHeadsReply:
		s.requestAck()
		return s.consumeHeads(ctx, st.Heads)

	case wire.HintHeadBumped:
		// The datagram hint. It is a shortcut past the anti-entropy interval
		// and nothing more: dropping every one of these costs latency and
		// changes no outcome (DESIGN.md §8.2).
		return s.consumeHeads(ctx, []wire.Head{{
			ReplicaID:     st.ReplicaID,
			ContiguousSeq: st.Seq,
		}})

	default:
		return nil
	}
}

// consumeHeads is the CatchingUp rule of DESIGN.md §8.3: compare their heads
// with ours, ask for the difference in bounded chunks, and go Live when there
// is nothing left to ask for.
func (s *session) consumeHeads(ctx context.Context, remote []wire.Head) error {
	if s.neg.RefuseTheirOps {
		// Their schema is below what our reducers read. We cannot interpret
		// their operations, so we do not ask for them — but we still serve
		// ours, which they will store unapplied and forward
		// (DESIGN.md §10.2).
		s.peer.set(PeerLive, "the other device runs a schema this one can no longer read")
		return nil
	}

	local, err := s.e.lg.Heads(ctx)
	if err != nil {
		return err
	}
	ranges := wantRanges(local, localHeads(remote), s.e.opts.MaxWantSpan)
	if len(ranges) == 0 {
		s.peer.set(PeerLive, "")
		return nil
	}
	s.peer.set(PeerCatchingUp, "")

	return s.send(ctx, wire.Of(&wire.Want{
		Ranges:  ranges,
		EpochID: s.desc.EpochID,
	}))
}

// ── serving operations ──────────────────────────────────────────────────────

// opBatchBytes is the byte half of DESIGN.md §8.3's batch bound: "≤ 256 ops or
// 512 KiB per batch, whichever first".
//
// Both halves are needed and only one is obvious. A workspace whose operations
// carry large payloads would put 256 of them in one frame, overrun the
// negotiated MaxFrame, and stop transferring — a workspace that never converges
// because its documents are big, which is not a failure any amount of retrying
// fixes. One envelope always fits on its own: MaxOpPayload is 256 KiB against a
// 1 MiB default frame (DESIGN.md §16.1).
const opBatchBytes = 512 << 10

// writeOps splits envelopes into frames bounded by both the operation count and
// the byte budget, and writes them to one stream.
//
// The count bound here is the *wire* one, MaxOpsPerFrame, and not the size of an
// apply transaction: a sender's frame budget and a receiver's lock hold are
// different decisions that happen to have started life as one number
// (docs/gate-a.md §7).
func (s *session) writeOps(w io.Writer, envs []oplog.Envelope) error {
	batch := &wire.Ops{More: true}
	size := 0

	flush := func() error {
		if len(batch.Envelopes) == 0 {
			return nil
		}
		if err := wire.WriteFrame(w, wire.Of(batch), s.maxFrame); err != nil {
			return err
		}
		batch = &wire.Ops{More: true}
		size = 0
		return nil
	}

	for _, e := range envs {
		b := e.Marshal()
		full := len(batch.Envelopes) >= s.e.opts.MaxOpsPerFrame || size+len(b) > opBatchBytes
		if full && len(batch.Envelopes) > 0 {
			if err := flush(); err != nil {
				return err
			}
		}
		batch.Envelopes = append(batch.Envelopes, b)
		size += len(b)
	}
	return flush()
}

// serveWant streams the requested operations on one unidirectional stream.
//
// Unidirectional because the sender never needs a reply on it: durability comes
// back out of band as an ACK on the control stream, which is the decoupling
// that makes ACK mean fsynced rather than received (DESIGN.md §8.2).
func (s *session) serveWant(ctx context.Context, w *wire.Want) {
	uni, err := s.conn.OpenUni(ctx)
	if err != nil {
		return
	}
	defer uni.Close()

	batch := s.e.opts.MaxOpsPerFrame
	for _, r := range w.Ranges {
		replica := oplog.ReplicaID(r.ReplicaID)
		from := r.FromSeq
		for from <= r.ToSeq {
			envs, err := s.e.lg.Range(ctx, replica, from, r.ToSeq, batch)
			if err != nil {
				s.e.log.Warn("could not read operations for a peer",
					slog.String(diag.AttrPeer, s.remote.Short()),
					slog.String(diag.AttrReplica, replica.Short()),
					slog.String("err", err.Error()))
				return
			}
			if len(envs) == 0 {
				break
			}
			if err := s.writeOps(uni, envs); err != nil {
				return
			}
			from = envs[len(envs)-1].Seq + 1
		}
	}

	// An explicit terminator, so the receiver can tell "the run finished" from
	// "the stream broke". A truncated transfer is harmless — anti-entropy will
	// ask again — but it must not be mistaken for a complete one.
	_ = wire.WriteFrame(uni, wire.Of(&wire.Ops{More: false}), s.maxFrame)
}

// reapExtraStreams closes every bidirectional stream past the one control
// stream (DESIGN.md §8.4's "max 1 control").
//
// Nothing legitimately opens a second one at v0.1.0: blob and snapshot transfer
// own bidirectional streams (§8.2) and neither exists before v0.3.0 and v0.5.0.
// Leaving them unaccepted rather than closing them would be the wrong kind of
// refusal — the peer would see a stream that is open and silent, and both sides
// would hold its state until the connection died. This is also where those two
// transfers get dispatched when they arrive, which is why it is a loop and not a
// one-line refusal.
func (s *session) reapExtraStreams(ctx context.Context) error {
	for {
		extra, err := s.conn.AcceptBi(ctx)
		if err != nil {
			return err
		}
		s.e.log.Warn("closed an unexpected bidirectional stream",
			slog.String(diag.AttrPeer, s.remote.Short()),
			slog.String(diag.AttrReasonCode, string(diag.ReasonQuotaExceeded)))
		_ = extra.Close()
	}
}

// acceptOps takes each inbound unidirectional stream and reads what arrives on
// it, up to the per-peer stream ceiling of DESIGN.md §8.4.
func (s *session) acceptOps(ctx context.Context) error {
	for {
		rc, err := s.conn.AcceptUni(ctx)
		if err != nil {
			return err
		}

		s.mu.Lock()
		open := s.opStreams
		if open < s.e.opts.MaxOpStreams {
			s.opStreams++
		}
		s.mu.Unlock()

		if open >= s.e.opts.MaxOpStreams {
			// Reset the excess rather than queueing it (DESIGN.md §8.4). Serving
			// it would be worse than refusing: every concurrent stream is another
			// batch competing for the one writer, and a peer that opens fifty
			// would turn its own catch-up into contention.
			s.e.log.Warn("reset an excess operation stream",
				slog.String(diag.AttrPeer, s.remote.Short()),
				slog.String(diag.AttrReasonCode, string(diag.ReasonQuotaExceeded)),
				slog.Int("open", open))
			_ = rc.Close()
			continue
		}

		s.jobs.Add(1)
		go func() {
			defer s.jobs.Done()
			defer func() {
				s.mu.Lock()
				s.opStreams--
				s.mu.Unlock()
			}()
			defer rc.Close()
			if err := s.drainOps(ctx, rc); err != nil && ctx.Err() == nil {
				s.e.log.Debug("operation stream ended",
					slog.String(diag.AttrPeer, s.remote.Short()),
					slog.String("err", err.Error()))
			}
		}()
	}
}

// drainOps reads batches off one stream and hands them to the applier.
//
// This is where DESIGN.md §8.4's backpressure lives, and the ordering is the
// design: charge the ingest budget, then take room in the bounded queue, and
// only then read the next frame. While there is no room this goroutine is
// parked, nothing is read, and the transport's flow control carries the pressure
// back to the sender — which is the entire reason operations travel on streams
// rather than datagrams (§8.2). The tempting alternative, reading everything and
// queueing it, moves a month of somebody else's backlog into this process's heap,
// where it is unbounded and invisible until the allocator gives up.
func (s *session) drainOps(ctx context.Context, r io.Reader) error {
	// An operation stream that goes quiet mid-transfer is abandoned rather than
	// waited on forever (DESIGN.md §16.1's StreamIdleTimeout). Closing the reader
	// is what unblocks it: a transport.Stream has no deadline, deliberately
	// (DESIGN.md §2). Anti-entropy will ask for the rest.
	idle := time.AfterFunc(s.e.opts.StreamIdleTimeout, func() {
		if c, ok := r.(io.Closer); ok {
			_ = c.Close()
		}
	})
	defer idle.Stop()

	for {
		f, err := wire.ReadFrame(r, s.maxFrame)
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return nil
		case errors.Is(err, wire.ErrUnknownMessage):
			continue
		case err != nil:
			fatal, resume := s.strikeForFrameError(ctx, s.remote, err)
			if fatal != nil {
				return fatal
			}
			if resume {
				continue
			}
			return err
		}
		idle.Reset(s.e.opts.StreamIdleTimeout)
		s.noteProgress()

		ops, ok := f.Msg.(*wire.Ops)
		if !ok {
			if serr := s.strike(ctx, s.remote, StrikeMalformedFrame,
				"an operation stream carried something else"); serr != nil {
				return serr
			}
			return errors.New("sync: an operation stream carried something else")
		}
		// The frozen cap of DESIGN.md §8.1. A frame over it is refused rather
		// than trimmed: trimming would silently drop operations a compliant
		// sender never sent, and anti-entropy re-requests whatever this stream
		// does not deliver.
		if len(ops.Envelopes) > wire.MaxOpsPerFrame {
			if serr := s.strike(ctx, s.remote, StrikeOversizeFrame,
				fmt.Sprintf("an ops frame carried %d envelopes, limit %d",
					len(ops.Envelopes), wire.MaxOpsPerFrame)); serr != nil {
				return serr
			}
			return errors.New("sync: an ops frame carried more envelopes than the protocol allows")
		}
		if len(ops.Envelopes) > 0 {
			if err := s.queueOps(ctx, ops.Envelopes); err != nil {
				return err
			}
		}
		if !ops.More {
			return nil
		}
	}
}

// queueOps decodes a frame's envelopes, charges the limits, and hands the batch
// to the applier.
func (s *session) queueOps(ctx context.Context, raw [][]byte) error {
	if s.neg.RefuseTheirOps {
		return nil
	}

	// The ingest rate limit of DESIGN.md §16.1, charged against the bytes that
	// actually arrived. It only ever delays: §16.1a's rule is that anything
	// which could reject or quarantine must be replicated policy, because two
	// replicas with different rejection thresholds diverge in materialized state
	// while their logs agree — a partition by configuration that no convergence
	// test comparing synced replicas would ever see.
	bytes := 0
	for _, b := range raw {
		bytes += len(b)
	}
	if wait := s.throttle.take(bytes); wait > 0 {
		s.e.log.Debug("throttling a peer's ingest",
			slog.String(diag.AttrPeer, s.remote.Short()),
			slog.Duration("wait", wait),
			slog.Int("bytes", bytes))
		if !sleep(ctx, wait) {
			return ctx.Err()
		}
	}

	envs := make([]oplog.Envelope, 0, len(raw))
	for _, b := range raw {
		env, err := oplog.Unmarshal(b)
		if err != nil {
			// A malformed envelope costs that envelope and a strike, never the
			// batch: refusing the rest over one bad one would hand any member a
			// cheap denial of service (DESIGN.md §8.4).
			if serr := s.strike(ctx, s.remote, StrikeMalformedFrame, err.Error()); serr != nil {
				return serr
			}
			continue
		}
		envs = append(envs, env)
	}
	if len(envs) == 0 {
		return nil
	}

	if !s.inflight.acquire(ctx, len(envs)) {
		return ctx.Err()
	}
	select {
	case s.inbound <- opBatch{envs: envs}:
		return nil
	case <-ctx.Done():
		s.inflight.release(len(envs))
		return ctx.Err()
	}
}

// applyLoop is the single writer's side of the session: one goroutine, so that
// two inbound streams cannot contend for the store's one write connection
// (DESIGN.md §6).
func (s *session) applyLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case batch := <-s.inbound:
			if err := s.applyBatch(ctx, batch); err != nil {
				return err
			}
		}
	}
}

// applyBatch applies one frame's operations in transaction-sized chunks.
//
// The chunk is MaxApplyBatch and not the frame's own size, and the difference is
// the point. A transaction holds the single writer for its whole life
// (DESIGN.md §6), so its size is the ceiling on how long a keystroke can be made
// to wait behind a peer's backlog (§19.1) — and docs/gate-a.md §4.1 measured that
// ceiling: 64 operations is 15 ms and 256 is 70 ms, while also being 16% faster
// overall because a smaller transaction does not spill the page cache
// mid-commit. The frame carries what the wire allows; this loop decides what the
// disk does with it.
func (s *session) applyBatch(ctx context.Context, batch opBatch) error {
	envs := batch.envs
	limit := s.e.opts.MaxApplyBatch

	for start := 0; start < len(envs); start += limit {
		chunk := envs[start:min(start+limit, len(envs))]

		report, err := s.e.lg.Apply(ctx, chunk)
		// The charge is released whatever happened: these operations are no
		// longer between the wire and the disk, and holding their budget after a
		// failure would shrink the queue by a little on every error until the
		// session stalled for reasons nothing could explain.
		s.inflight.release(len(chunk))
		if err != nil {
			return err
		}

		for _, code := range report.Rejected {
			reason, striking := strikeForReject(code)
			if !striking {
				continue
			}
			if serr := s.strike(ctx, s.remote, reason, "rejected operation: "+code); serr != nil {
				return serr
			}
		}

		s.mu.Lock()
		s.ackOps += report.Applied + report.AlreadyApplied + report.Quarantined
		s.mu.Unlock()
	}

	// ACK only now. Apply has returned, which by the Log contract means the
	// operations are on disk — ACK means fsynced, not received
	// (DESIGN.md §8.2). Sending it any earlier would make the compaction floor
	// at v0.5.0 delete operations no peer actually holds, and nothing would
	// detect it until the data was gone.
	s.requestAck()
	return nil
}

// ── acknowledgement ─────────────────────────────────────────────────────────

// requestAck asks the acknowledgement loop to send when the rate limit allows.
// Dropping the signal on a full channel is safe and is not the same as dropping
// an ACK: an ACK reports the whole head set, so one covers every request that
// coalesced into it.
func (s *session) requestAck() {
	select {
	case s.ackDue <- struct{}{}:
	default:
	}
}

// ackLoop coalesces acknowledgement to DESIGN.md §8.3's "at most every 2 s or
// every 64 ops".
//
// Coalescing and not dropping. An ACK is what feeds `peer_acks`, which is both
// "fully synchronized" in the UI (§14.1) and the compaction floor (§12.2), so an
// ACK that never arrives is a floor that never advances — a far worse failure
// than one that arrives two seconds late. The loop therefore always sends
// eventually; the limit only decides when.
func (s *session) ackLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.ackDue:
		}
		// Waiting on the interval *and* on further activity, not on the interval
		// alone. An operation count that becomes eligible mid-wait must be able to
		// cut the wait short, or a session configured with a long interval sleeps
		// through the very batch it was about to acknowledge — which is how a
		// rate limit turns into a stall.
		for {
			wait, ready := s.ackDelay()
			if ready {
				break
			}
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil
			case <-s.ackDue:
			case <-timer.C:
			}
			timer.Stop()
		}
		if err := s.sendAck(ctx); err != nil {
			return err
		}
	}
}

// ackDelay reports how long to wait before the next ACK may go, and whether it
// may go now.
func (s *session) ackDelay() (time.Duration, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ackOps >= s.e.opts.AckEveryOps {
		return 0, true
	}
	since := s.e.now().Sub(s.lastAck)
	if since >= s.e.opts.AckInterval {
		return 0, true
	}
	return s.e.opts.AckInterval - since, false
}

func (s *session) sendAck(ctx context.Context) error {
	heads, err := s.e.lg.Heads(ctx)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.ackOps = 0
	s.lastAck = s.e.now()
	s.mu.Unlock()
	return s.send(ctx, wire.Of(&wire.Ack{Durable: wireHeads(heads)}))
}

// ── liveness ────────────────────────────────────────────────────────────────

// noteProgress records that the peer is still talking to us.
func (s *session) noteProgress() {
	s.mu.Lock()
	s.progress = s.e.now()
	s.mu.Unlock()
}

// watchdog ends a session whose peer has gone silent (DESIGN.md §16.1's
// SessionTimeout).
//
// Silence and not idleness: anti-entropy re-exchanges heads every thirty
// seconds, so a session that has heard nothing for thirty minutes is not a quiet
// workspace, it is a connection the transport has not noticed is dead. Holding
// it open costs a session slot out of MaxPeerSessions and makes Peers() claim a
// device is reachable when it is not — which is exactly the collapse of two
// distinct states DESIGN.md §14.1 forbids.
func (s *session) watchdog(ctx context.Context) error {
	// Checked several times per timeout so that the reported overshoot is a
	// fraction of the limit rather than up to twice it.
	tick := s.e.opts.SessionTimeout / 4
	if tick <= 0 {
		tick = time.Second
	}
	t := time.NewTicker(tick)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
		s.mu.Lock()
		last := s.progress
		s.mu.Unlock()
		if idle := s.e.now().Sub(last); idle >= s.e.opts.SessionTimeout {
			why := fmt.Sprintf("no response for %s", idle.Round(time.Second))
			s.peer.set(PeerBackoff, why)
			s.e.log.Warn("session timed out",
				slog.String(diag.AttrPeer, s.remote.Short()),
				slog.String("reason", why))
			_ = s.conn.CloseWith(transport.CloseNormal, why)
			return errors.New("sync: " + why)
		}
	}
}

// ── datagrams ───────────────────────────────────────────────────────────────

func (s *session) readDatagrams(ctx context.Context) error {
	for {
		b, err := s.conn.RecvDatagram(ctx)
		if err != nil {
			return err
		}
		f, err := wire.UnmarshalFrame(b)
		if err != nil {
			// A datagram that will not decode costs nothing and earns nothing.
			// Datagrams are unauthenticated hints that anyone on the path can
			// forge or truncate (DESIGN.md §8.2), so striking for one would let a
			// third party eject a peer neither of us has any complaint about.
			continue
		}
		st, ok := f.Msg.(*wire.Status)
		if !ok {
			continue
		}
		s.noteProgress()
		if err := s.handleStatus(ctx, st); err != nil {
			return err
		}
	}
}

// ── anti-entropy ────────────────────────────────────────────────────────────

// antiEntropy re-exchanges heads on a timer. This is the correctness backstop
// of DESIGN.md §8.3: if every push is lost and every datagram dropped, this
// loop alone converges the system, because each round re-derives the WANTs from
// first principles rather than from anything a previous round remembered.
func (s *session) antiEntropy(ctx context.Context) error {
	timer := time.NewTimer(s.e.antiEntropyDelay())
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.kick:
		case <-timer.C:
		}
		if err := s.exchangeHeads(ctx); err != nil {
			return err
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.e.antiEntropyDelay())
	}
}

func (s *session) exchangeHeads(ctx context.Context) error {
	heads, err := s.e.lg.Heads(ctx)
	if err != nil {
		return err
	}
	return s.send(ctx, wire.Of(&wire.Status{
		Hint:    wire.HintHeadsRequest,
		Heads:   wireHeads(heads),
		EpochID: s.desc.EpochID,
	}))
}

// syncNow asks for an immediate round without waiting for the timer. A full
// kick channel already means a round is pending, so dropping is right.
func (s *session) syncNow() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// ── pushing ─────────────────────────────────────────────────────────────────

// pushLoop streams locally authored operations when the engine says there are
// some. It is one of the session's own goroutines, so shutdown waits for it.
func (s *session) pushLoop(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-s.pushKick:
			s.push(ctx)
		}
	}
}

// notifyPush asks for a push without blocking. A full channel already means a
// push is pending, and a push is an optimisation — coalescing two of them into
// one costs nothing (DESIGN.md §8.3).
func (s *session) notifyPush() {
	select {
	case s.pushKick <- struct{}{}:
	default:
	}
}

// push streams operations this replica has authored since the last push, and
// sends the datagram hint.
//
// Everything here is latency, not correctness. Delete it and the system still
// converges, one anti-entropy interval later — which is exactly the shape
// DESIGN.md §8.3 asks for, and the reason the fault matrix can drop every push
// and every datagram and still assert convergence.
func (s *session) push(ctx context.Context) {
	if s.e.opts.DisablePush {
		return
	}
	heads, err := s.e.lg.Heads(ctx)
	if err != nil {
		return
	}
	var head uint64
	for _, h := range heads {
		if h.Replica == s.desc.ReplicaID {
			head = h.Contiguous
		}
	}

	s.mu.Lock()
	from := s.pushed + 1
	s.mu.Unlock()
	if head < from {
		return
	}

	uni, err := s.conn.OpenUni(ctx)
	if err != nil {
		return
	}
	batch := s.e.opts.MaxOpsPerFrame
	for from <= head {
		envs, err := s.e.lg.Range(ctx, s.desc.ReplicaID, from, head, batch)
		if err != nil || len(envs) == 0 {
			break
		}
		if err := s.writeOps(uni, envs); err != nil {
			break
		}
		from = envs[len(envs)-1].Seq + 1
	}
	_ = wire.WriteFrame(uni, wire.Of(&wire.Ops{More: false}), s.maxFrame)
	_ = uni.Close()

	s.mu.Lock()
	if from-1 > s.pushed {
		s.pushed = from - 1
	}
	s.mu.Unlock()

	// The hint, best effort. ErrTooLarge and a dropped datagram have the same
	// consequence — one anti-entropy interval of latency — so neither is worth
	// reporting.
	hint := &wire.Status{
		Hint:      wire.HintHeadBumped,
		ReplicaID: [32]byte(s.desc.ReplicaID),
		Seq:       head,
		EpochID:   s.desc.EpochID,
	}
	_ = s.conn.SendDatagram(wire.Of(hint).Marshal())
}

func (s *session) sayBye(code uint32, reason string) {
	_ = s.writeDirect(wire.Of(&wire.Bye{Code: code, Reason: reason}))
}
