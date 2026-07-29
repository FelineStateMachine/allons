package sync

import (
	"context"
	"errors"
	"io"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/transport"
	"github.com/FelineStateMachine/allons/local/wire"
)

// errPeerBye is a clean close: the peer said goodbye and gave a reason. It is
// distinguished from an I/O error so the reconnect loop does not report a
// deliberate shutdown as a network fault.
var errPeerBye = errors.New("sync: peer closed the session")

// session is one peer relationship: DESIGN.md §8.3's state machine, from
// Handshaking through CatchingUp and Live to Draining.
//
// Six goroutines, one per stream discipline (§8.2): a control reader, a control
// writer, a unidirectional-stream acceptor, a datagram reader, the anti-entropy
// timer, and the push loop. Splitting them is not concurrency for its own sake
// — it is what stops a large operation transfer from delaying an ACK, which is
// the property §8.2 asks the transport for and would otherwise be thrown away
// one layer up.
type session struct {
	e    *Engine
	peer *peer
	conn transport.Conn
	ctrl transport.Stream

	desc     Descriptor
	remote   oplog.ReplicaID
	neg      negotiation
	maxFrame int

	// outbox serializes control-stream writes. The control reader must never
	// block on a write — if it did, two peers each waiting to write to the
	// other would wedge — so everything it wants to send goes here and one
	// writer goroutine drains it.
	outbox chan wire.Frame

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

	// jobs are the per-request goroutines (serving a WANT, applying an
	// inbound batch). They are waited on at shutdown so a closed engine leaves
	// nothing running.
	jobs stdsync.WaitGroup

	mu stdsync.Mutex
	// pushed is the highest sequence number of *our own* replica we have
	// streamed to this peer. It starts at what their HELLO claimed, so
	// reconnecting to a peer that is already current does not replay history
	// at it.
	pushed uint64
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
		s.peer.set(PeerBackoff, err.Error())
		return err
	}

	errc := make(chan error, 6)
	var wg stdsync.WaitGroup
	spawn := func(name string, f func(context.Context) error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := f(ctx)
			if err != nil && ctx.Err() == nil && !errors.Is(err, errPeerBye) {
				s.e.log.Debug("sync loop ended",
					slog.String("loop", name),
					slog.String("peer", s.remote.Short()),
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

	local := s.e.tr.EndpointID()
	remote := s.conn.Remote()
	binding := channelBinding(local, remote)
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
	peerHello, err := expect(s, func(m wire.Message) (*wire.Hello, bool) {
		h, ok := m.(*wire.Hello)
		return h, ok
	})
	if err != nil {
		return err
	}

	// Their binding is ours with the endpoints swapped, because they computed
	// it from their own point of view.
	neg, ack := negotiate(localHello{
		desc:     desc,
		maxFrame: s.e.opts.MaxFrame,
		features: s.e.features,
		binding:  channelBinding(remote, local),
	}, peerHello)

	if err := s.writeDirect(wire.Of(ack)); err != nil {
		return err
	}
	if !ack.Accepted {
		s.peer.set(PeerIncompatible, ack.Reason)
		s.e.log.Warn("handshake refused",
			slog.String("peer", oplog.ReplicaID(peerHello.ReplicaID).Short()),
			slog.Uint64("reason_code", uint64(ack.Code)),
			slog.String("reason", ack.Reason))
		_ = s.conn.CloseWith(ack.Code, ack.Reason)
		return errors.New("sync: " + ack.Reason)
	}

	peerAck, err := expect(s, func(m wire.Message) (*wire.HelloAck, bool) {
		a, ok := m.(*wire.HelloAck)
		return a, ok
	})
	if err != nil {
		return err
	}
	if !peerAck.Accepted {
		s.peer.set(PeerIncompatible, peerAck.Reason)
		return errors.New("sync: peer refused the handshake: " + peerAck.Reason)
	}

	s.remote = oplog.ReplicaID(peerHello.ReplicaID)
	s.neg = neg
	s.maxFrame = neg.MaxFrame
	if int(peerAck.MaxFrame) > 0 && int(peerAck.MaxFrame) < s.maxFrame {
		s.maxFrame = int(peerAck.MaxFrame)
	}
	s.peer.identify(s.remote, neg.Degraded)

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
		slog.String("peer", s.remote.Short()),
		slog.String("workspace", desc.WorkspaceID.Short()),
		slog.Uint64("protocol", uint64(neg.Protocol)))

	// The handshake was itself an anti-entropy round: their HELLO carried
	// their heads. Deriving WANTs from it here is what makes a session that
	// never sees another frame still converge (DESIGN.md §8.3).
	return s.consumeHeads(ctx, peerHello.Heads)
}

// expect reads control frames until one is of the wanted type. Frames carrying
// a message this build does not know are skipped rather than fatal, which is
// what lets a later protocol version add one (DESIGN.md §10.1).
//
// A function rather than a method because Go does not permit type parameters on
// methods.
func expect[T any](s *session, want func(wire.Message) (T, bool)) (T, error) {
	var zero T
	for {
		f, err := wire.ReadFrame(s.ctrl, s.e.opts.MaxFrame)
		if errors.Is(err, wire.ErrUnknownMessage) {
			continue
		}
		if err != nil {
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
			return err
		}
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
			slog.String("peer", s.remote.Short()),
			slog.Uint64("reason_code", uint64(msg.Code)),
			slog.String("reason", msg.Reason))
		return errPeerBye

	case *wire.Hello, *wire.HelloAck:
		// A second handshake on an established session is not something this
		// protocol has; treating it as a strike is v0.1-d's job.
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
		if err := s.sendAck(ctx); err != nil {
			return err
		}
		return s.consumeHeads(ctx, st.Heads)

	case wire.HintHeadsReply:
		if err := s.sendAck(ctx); err != nil {
			return err
		}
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
		full := len(batch.Envelopes) >= s.e.opts.MaxOpsPerBatch || size+len(b) > opBatchBytes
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

	batch := s.e.opts.MaxOpsPerBatch
	for _, r := range w.Ranges {
		replica := oplog.ReplicaID(r.ReplicaID)
		from := r.FromSeq
		for from <= r.ToSeq {
			envs, err := s.e.lg.Range(ctx, replica, from, r.ToSeq, batch)
			if err != nil {
				s.e.log.Warn("could not read operations for a peer",
					slog.String("peer", s.remote.Short()),
					slog.String("replica", replica.Short()),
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

// acceptOps takes each inbound unidirectional stream and applies what arrives
// on it.
func (s *session) acceptOps(ctx context.Context) error {
	for {
		rc, err := s.conn.AcceptUni(ctx)
		if err != nil {
			return err
		}
		s.jobs.Add(1)
		go func() {
			defer s.jobs.Done()
			defer rc.Close()
			if err := s.drainOps(ctx, rc); err != nil && ctx.Err() == nil {
				s.e.log.Debug("operation stream ended",
					slog.String("peer", s.remote.Short()),
					slog.String("err", err.Error()))
			}
		}()
	}
}

// drainOps reads batches until the stream ends, applying each one before
// reading the next.
//
// Applying inline is the backpressure (DESIGN.md §8.4): while the reducer is
// working nobody reads this stream, and the transport's own flow control
// propagates that to the sender. The bounded inbound channel and the strike
// accounting in §8.4 refine this at v0.1-d; what they must not change is that
// the pressure ends up on the sender rather than in this process's heap.
func (s *session) drainOps(ctx context.Context, r io.Reader) error {
	for {
		f, err := wire.ReadFrame(r, s.maxFrame)
		switch {
		case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
			return nil
		case errors.Is(err, wire.ErrUnknownMessage):
			continue
		case err != nil:
			return err
		}
		ops, ok := f.Msg.(*wire.Ops)
		if !ok {
			return errors.New("sync: an operation stream carried something else")
		}
		if len(ops.Envelopes) > 0 {
			if err := s.applyBatch(ctx, ops.Envelopes); err != nil {
				return err
			}
		}
		if !ops.More {
			return nil
		}
	}
}

func (s *session) applyBatch(ctx context.Context, raw [][]byte) error {
	if s.neg.RefuseTheirOps {
		return nil
	}

	envs := make([]oplog.Envelope, 0, len(raw))
	for _, b := range raw {
		env, err := oplog.Unmarshal(b)
		if err != nil {
			// LEFT FOR v0.1-d: a malformed envelope is a strike under
			// DESIGN.md §8.4. Until strike accounting exists, it is dropped
			// and logged with the reason code support will grep for.
			s.e.log.Warn("dropped a malformed operation",
				slog.String("peer", s.remote.Short()),
				slog.String("reason_code", "malformed_envelope"))
			continue
		}
		envs = append(envs, env)
	}
	if len(envs) == 0 {
		return nil
	}

	// One call for the whole batch. Per-operation transactions during catch-up
	// are the difference between seconds and hours for a peer that has been
	// offline for a month.
	if err := s.e.lg.Apply(ctx, envs); err != nil {
		return err
	}

	// ACK only now. Apply has returned, which by the Log contract means the
	// operations are on disk — ACK means fsynced, not received
	// (DESIGN.md §8.2). Sending it any earlier would make the compaction floor
	// at v0.5.0 delete operations no peer actually holds, and nothing would
	// detect it until the data was gone.
	return s.sendAck(ctx)
}

func (s *session) sendAck(ctx context.Context) error {
	heads, err := s.e.lg.Heads(ctx)
	if err != nil {
		return err
	}
	// LEFT FOR v0.1-d: DESIGN.md §8.3 rate-limits ACK to every 2 s or every
	// 64 operations. One per batch is correct and merely chatty.
	return s.send(ctx, wire.Of(&wire.Ack{Durable: wireHeads(heads)}))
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
			continue
		}
		st, ok := f.Msg.(*wire.Status)
		if !ok {
			continue
		}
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
	batch := s.e.opts.MaxOpsPerBatch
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
