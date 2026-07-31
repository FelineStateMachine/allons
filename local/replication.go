package local

import (
	"context"
	"errors"
	"log/slog"
	stdsync "sync"
	"time"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/oplog"
	"github.com/FelineStateMachine/allons/local/sync"
	"github.com/FelineStateMachine/allons/local/transport"
)

// Where a workspace meets the replication engine (DESIGN.md §3.1, §3.6).
//
// One engine per workspace, over the App's one endpoint (endpoint.go), reading
// and writing the log through the adapter in synclog.go. Everything an
// application is promised about replication — AddPeer, Pause, Resume, SyncNow,
// Heads, Peers — is [sync.Engine]'s own surface, reached through [Workspace.Sync];
// this file is the wiring and the lifecycle, and deliberately adds no methods of
// its own. A framework that wrapped every engine call would be a second API to
// keep in step with §3.6.

// syncDrainBudget is how long shutdown gives the engines to say Bye and collect
// outstanding acknowledgements.
//
// Two seconds, which is DESIGN.md §16.4's figure, and it is a *slice* of the ten
// second overall deadline rather than the whole of it: the checkpoint and the
// database close come after this and must not be squeezed out by a peer that
// stopped answering. A desktop application that hangs on quit is worse than one
// that skips an ACK.
const syncDrainBudget = 2 * time.Second

// Sync returns this workspace's replication engine (DESIGN.md §3.1, §3.6).
//
// It is never nil, and that is a deliberate contract rather than an accident of
// the implementation. There are two states an application could otherwise have to
// defend against — no engine yet, and no network in this build — and both would
// turn every call site into a nil check whose failure mode is a panic in a
// handler.
//
// So the engine always exists. What varies is what it can reach:
//
//   - **Before App.Start, or with Config.Sync.Autostart off**, the engine exists
//     and is not running. Starting it yourself (`ws.Sync().Start(ctx)`) binds the
//     endpoint then — "off" means "not until you ask", never "not available".
//   - **In a build without the native transport** — the default `go build ./...`,
//     which needs no Rust toolchain (DESIGN.md §15.2) — the engine runs and
//     converges with nobody. Heads, Peers, Pause, Resume and SyncNow all behave;
//     AddPeer and Ticket fail with an error that names the build tag. Nothing here
//     substitutes a transport that accepts dials and delivers nothing, because a
//     stub like that would let a convergence test pass over a network that does
//     not exist.
//
// The engine is per workspace because the log is: DESIGN.md §3.1 gives a
// Workspace "one SQLite database, one op log, one sync engine, one replica key".
func (w *Workspace) Sync() *sync.Engine { return w.impl.repl.engine }

// Ticket is how another device reaches this one, as a pairing offer carries it
// (DESIGN.md §9.5). Asking for it binds the endpoint if nothing has yet, because
// asking to be reachable is asking for a socket.
//
// It exists because minting is otherwise unreachable: local/pairing.Mint takes a
// [transport.Ticket] and only the transport that owns the endpoint can produce
// one. Redeeming needs nothing from here — an offer arrives as a string and
// [sync.Engine.AddPeer] consumes it — so this is the half that would otherwise
// leave an application able to join a workspace and unable to invite anyone to
// one.
//
// The ticket is *not* workspace-scoped and cannot be: DESIGN.md §1 gives the App
// one endpoint for every workspace, so two workspaces on one device mint the same
// address. What distinguishes them is the workspace id an offer carries beside
// it. That is also why the workspace id is access-bearing at v0.1.0 — see
// local/pairing's package comment, which is the honest statement of what handing
// one of these out means.
//
// At v0.2.0 this is superseded by DESIGN.md §3.1's Invite, which mints a
// delegated capability rather than an address.
func (w *Workspace) Ticket(ctx context.Context) (transport.Ticket, error) {
	return w.impl.repl.view.Ticket(ctx)
}

// wsRepl is one workspace's replication state: the engine and the transport view
// it reads.
//
// It is a struct rather than two fields on workspaceImpl so that the `sync` and
// `transport` imports stay in the files that are about replication.
type wsRepl struct {
	engine *sync.Engine
	view   *wsTransport

	mu      stdsync.Mutex
	started bool
	stopped bool
}

// newRepl builds the engine for one workspace. It touches neither the network nor
// the log — [sync.New] promises that, and App.Start is what changes it — so this
// is safe during Open, which DESIGN.md §3.1 requires to stay offline.
func (a *appImpl) newRepl(w *workspaceImpl) (*wsRepl, error) {
	view := newWSTransport(a, w)
	lim := a.limits

	e, err := sync.New(sync.Options{
		Log:        &syncLog{ws: w},
		Transport:  view,
		SigningKey: w.signingKey,
		Logger:     w.log.With(slog.String("component", "sync")),
		Now:        a.now,

		AntiEntropyInterval: a.cfg.Sync.AntiEntropyInterval,

		// The local, non-replicated bounds of DESIGN.md §16.1, passed through
		// from Limits so an application configures them in one place. Every one
		// of these may only delay or bound resource use: a limit that could
		// *reject* an operation has to be replicated policy, or two devices
		// configured differently would diverge while their logs agreed (§16.1a).
		MaxFrame:          lim.MaxFrame,
		MaxWantSpan:       lim.MaxWantSpan,
		MaxInflightOps:    lim.MaxInflightOps,
		MaxPeerSessions:   lim.MaxPeerSessions,
		HandshakeTimeout:  lim.HandshakeTimeout,
		SessionTimeout:    lim.SessionTimeout,
		StreamIdleTimeout: lim.StreamIdleTimeout,
		StrikeLimit:       lim.StrikeLimit,
		PeerBytesPerHour:  lim.PeerBytesPerHour,

		// MaxApplyBatch and MaxOpsPerFrame are left at the engine's own defaults
		// on purpose, and Limits.MaxOpsPerBatch is *not* wired to either. The
		// three are separate decisions that happen to be spelled with numbers:
		// a sender's frame budget is frozen wire vocabulary, a receiver's
		// transaction size is 64 because docs/gate-a.md §7.1 measured it there,
		// and Limits.MaxOpsPerBatch is what a direct ApplyBatch caller gets.
		// Collapsing them would move all three whenever one is tuned.
	})
	if err != nil {
		return nil, err
	}
	return &wsRepl{engine: e, view: view}, nil
}

// start brings one workspace's engine up. Idempotent, because a workspace opened
// before App.Start gets its engine from startReplication and one opened after
// gets it from openWorkspaceAt — exactly the shape the effect dispatcher uses.
func (a *appImpl) startEngine(w *workspaceImpl) error {
	r := w.repl
	r.mu.Lock()
	if r.started || r.stopped {
		r.mu.Unlock()
		return nil
	}
	r.started = true
	r.mu.Unlock()

	// Registered before started: the demultiplexer must know this workspace is
	// replicating before its accept loop can be handed anything, or the first
	// inbound connection would be refused as unclaimable.
	a.net.register(w.id, r.view)

	// Background, not the caller's context, for the reason the dispatcher gives:
	// Start may be handed a request-scoped or setup-scoped context, and an engine
	// that died when startup finished would leave a device that dials and never
	// converges.
	if err := r.engine.Start(context.Background()); err != nil {
		a.net.unregister(w.id)
		r.mu.Lock()
		r.started = false
		r.mu.Unlock()
		return err
	}
	return nil
}

// startReplication binds the endpoint and starts an engine per open workspace.
//
// A bind failure does **not** fail App.Start, and the asymmetry with the dev
// listener next to it in the lifecycle is deliberate. The dev port is a promise
// this process made to `allons dev` about an address, so a failure there makes the
// ready line a lie. The network is not a promise: DESIGN.md rule 1 is that the
// local database is the product and replication is a background process that can
// be removed entirely without changing what the user sees. An application that
// refused to open its window because a socket would not bind — on a plane, on a
// locked-down network, in a build with no native transport — would have inverted
// the whole design.
//
// So the failure is logged, Status reports diag.Offline by measurement, and the
// engines start anyway: the endpoint binds lazily, so a machine that finds its
// network a minute later converges without a restart.
func (a *appImpl) startReplication(ctx context.Context) {
	a.mu.RLock()
	open := make([]*workspaceImpl, 0, len(a.open))
	for _, w := range a.open {
		open = append(open, w)
	}
	a.mu.RUnlock()

	// Bound eagerly rather than on the first dial, because being *reachable* is
	// half of replication and nothing dials to become reachable: a device nobody
	// has a ticket for is found by being accepted, not by accepting.
	if _, err := a.net.endpoint(ctx); err != nil && !noTransport(err) {
		a.log.Warn("replication is starting without an endpoint; it will retry",
			slog.String("err", err.Error()))
	}

	for _, w := range open {
		if err := a.startEngine(w); err != nil {
			a.log.Error("could not start replication for a workspace",
				slog.String("workspace", w.id.Short()), slog.String("err", err.Error()))
		}
	}
}

// stop closes one workspace's engine and its transport view. Idempotent.
func (r *wsRepl) stop(ctx context.Context) error {
	r.mu.Lock()
	if r.stopped {
		r.mu.Unlock()
		return nil
	}
	r.stopped = true
	r.mu.Unlock()

	// Bounded even when the caller did not bound it. App.Close arrives here with
	// a budget; LeaveWorkspace and a direct Workspace.Close do not, and a peer
	// that stopped answering mid-session must not be able to hang either of them
	// (DESIGN.md §16.4's principle, applied one level down).
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, syncDrainBudget)
		defer cancel()
	}

	err := r.engine.Close(ctx)
	// The view after the engine: closing it first would make the engine's own
	// accept loop report a closed transport during a shutdown it has not been
	// told about yet.
	_ = r.view.Close(ctx)
	return err
}

// stopReplication stops every engine, then closes the endpoint.
//
// This is the middle of DESIGN.md §16.4's order — after "stop accepting HTTP" and
// before the effect dispatchers, the checkpoint and the database close. The two
// steps are separate and ordered for a reason the log makes visible: an engine
// still running when the endpoint closed would record a peer as unreachable and
// retry it, so a clean quit would look like a network failure on both devices.
// Closing the engines first means each session sends Bye and each peer sees a
// deliberate close rather than a timeout.
//
// The engines stop in parallel: each gets the whole drain budget, and serialising
// them would spend one device's entire quit on the first unresponsive peer.
func (a *appImpl) stopReplication(ctx context.Context, open []*workspaceImpl) error {
	drain := syncDrainBudget
	if deadline, ok := ctx.Deadline(); ok {
		if left := time.Until(deadline); left < drain {
			drain = left
		}
	}
	dctx, cancel := context.WithTimeout(ctx, max(drain, 0))
	defer cancel()

	var (
		wg   stdsync.WaitGroup
		mu   stdsync.Mutex
		errs []error
	)
	for _, w := range open {
		if w.repl == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := w.repl.stop(dctx)
			switch {
			case err == nil:
			case errors.Is(err, context.DeadlineExceeded):
				// The hard close of DESIGN.md §16.4. A peer that stopped answering
				// is not this application's failure to quit, so it is reported and
				// not returned: an App.Close that errored because somebody else's
				// laptop went to sleep would teach every caller to ignore its error.
				w.log.Warn("the sync engine did not drain within the deadline; closing anyway",
					slog.Duration("budget", drain))
			default:
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if err := a.net.close(ctx); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// committed tells the engine this replica has authored operations, so they are
// pushed without waiting for the anti-entropy timer.
//
// It is an optimisation and safe to lose: everything it would send is re-derived
// by the next anti-entropy round (DESIGN.md §8.3). That is why a failure here is
// unrepresentable — there is no error to return — and why it is called after the
// transaction commits rather than inside it: a push that raced the commit would
// offer a peer an operation this device cannot yet serve.
func (r *wsRepl) committed(ctx context.Context) {
	if r == nil || r.engine == nil {
		return
	}
	r.engine.Committed(ctx)
}

// ── status ──────────────────────────────────────────────────────────────────

// replicationStatus fills the replication half of a workspace's status from two
// independent sources, because they fail independently (DESIGN.md §14.1).
//
// The engine's peer list is the live state machine: who we are talking to and why
// we are not. `peer_heads` and `peer_acks` are the durable ledger, and they
// survive a process with no sessions at all — which is exactly when someone asks
// whether their data got out.
//
// "Synchronized" is computed from the ledger and never from the sessions, to
// §14.1's definition: for every known peer m and every replica r,
// acked[m][r] >= contiguous[r]. A green session proves bytes are flowing and
// proves nothing about durability, and collapsing the two is the specific mistake
// this package is arranged to prevent.
func (w *workspaceImpl) replicationStatus(st *diag.WorkspaceStatus) {
	if w.repl == nil || w.repl.engine == nil {
		return
	}
	peers := w.repl.engine.Peers()

	// Us, always: PartialTotal counts devices "this one included" (§14.1), and a
	// device is up to date with itself by definition.
	st.PartialTotal = 1
	st.PartialCurrent = 1
	if len(peers) == 0 {
		st.Replication = diag.Isolated
		return
	}

	// One bounded read, only when there is a peer to compare against. Bounded
	// because Status is called from an HTTP handler that must answer even when the
	// store is busy: a status page that hangs is a status page nobody trusts.
	ctx, cancel := context.WithTimeout(context.Background(), statusReadBudget)
	defer cancel()
	heads, headsErr := w.contiguousHeads(ctx)

	ours := oplog.ReplicaID(w.replicaID)
	live := false
	for _, p := range peers {
		st.Peers = append(st.Peers, diagPeer(p, ours, heads[ours]))
		switch p.State {
		case sync.PeerLive, sync.PeerCatchingUp:
			live = true
		}
		st.PartialTotal++
		if headsErr == nil && covers(p.Acked, heads) {
			st.PartialCurrent++
		}
	}

	switch {
	case headsErr != nil:
		// The ledger could not be read, so "synchronized" cannot be claimed. A
		// status that guessed would be worse than one that says less.
		st.Replication = diag.Partial
		st.StateReason = "could not read the peer ledger: " + headsErr.Error()
	case st.PartialCurrent == st.PartialTotal:
		st.Replication = diag.Synced
	case live:
		st.Replication = diag.Partial
	default:
		// Known peers, none of them exchanging operations, and ours not yet
		// acknowledged everywhere. That is Isolated: §14.1's word for "no peer is
		// currently exchanging operations", which is the fact a user can act on.
		st.Replication = diag.Isolated
	}
}

// statusReadBudget bounds the one query a status snapshot makes.
const statusReadBudget = 250 * time.Millisecond

// contiguousHeads reads what this workspace holds contiguously, per replica.
func (w *workspaceImpl) contiguousHeads(ctx context.Context) (map[oplog.ReplicaID]uint64, error) {
	rows, err := w.store.Read().QueryContext(ctx,
		`SELECT replica_id, contiguous_seq FROM peer_heads WHERE workspace_id = ?`, w.id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[oplog.ReplicaID]uint64{}
	for rows.Next() {
		var raw []byte
		var seq int64
		if err := rows.Scan(&raw, &seq); err != nil {
			return nil, err
		}
		var id oplog.ReplicaID
		copy(id[:], raw)
		out[id] = uint64(seq)
	}
	return out, rows.Err()
}

// covers reports whether one peer's acknowledgements account for everything we
// hold, which is §14.1's definition of that peer being up to date.
func covers(acked map[oplog.ReplicaID]uint64, heads map[oplog.ReplicaID]uint64) bool {
	for replica, held := range heads {
		if held == 0 {
			continue
		}
		if acked[replica] < held {
			return false
		}
	}
	return true
}

// diagPeer renders one engine peer as the diagnostic model's peer.
//
// The two enums are mapped explicitly rather than cast. They list the same nine
// states in different orders — `sync` puts Draining before Backoff and `diag`
// puts it after Incompatible — so a numeric conversion would silently report
// "draining" for a peer in backoff, which is the shape of bug that survives
// review because both sides look right on their own.
func diagPeer(p sync.PeerStatus, ours oplog.ReplicaID, ourHead uint64) diag.PeerStatus {
	out := diag.PeerStatus{
		Replica: diag.ShortID(p.Replica[:]),
		State:   diagPeerState(p.State),
		// Detail is prose and Reason is a code (§14.2). The engine's reason is
		// prose — a dial error, a refusal's explanation — so it lands in Detail.
		Detail:  p.Reason,
		Reason:  diagPeerReason(p.State),
		Path:    diagPathKind(p.Path.Kind),
		RTT:     p.Path.RTT,
		LastAck: p.LastAck,
		Strikes: p.Strikes,
	}
	// AckedSeq and Behind are about *our* operations reaching this peer, which is
	// the question a user asks ("did my work get to the other laptop"). What the
	// peer holds of every other replica is the ledger's business, and the
	// inspector renders that from peer_acks rather than from a session.
	out.AckedSeq = p.Acked[ours]
	if ourHead > out.AckedSeq {
		out.Behind = ourHead - out.AckedSeq
	}
	return out
}

// diagPeerReason fills §14.2's machine-readable cause for the one peer state
// that carries an unambiguous one, and leaves it empty everywhere else.
//
// The rule this follows is the one the field's own documentation states: the
// code must be a claim the engine actually made, in the vocabulary it made it
// in. `PeerEjected` qualifies. Every path that reaches it in local/sync goes
// through the strike ledger's admit gate — the dial gate, the accept gate, and
// session.strike — and the engine's own log line for that condition already
// carries `reason_code=quota_exceeded` (local/sync/engine.go). Repeating it on
// the status is not inventing a code, it is putting the code the engine produced
// where §14.2 says it belongs, so that a panel and a grep say the same thing.
//
// # What is deliberately still empty, and what it would take
//
// A *handshake refusal* — the peer holds no capability (`unauthorized`), or the
// schema hashes disagree (`schema_hash_mismatch`) — is the case this most wants
// to fill, and it cannot be filled from here. local/sync knows the answer: it
// maps the transport close code onto exactly those two in `refusalCode`, and
// writes it to the log. But `sync.PeerStatus` carries only prose, so by the time
// a refusal reaches this function the code has been discarded, and recovering it
// by matching on the prose would be a machine-readable claim derived from a
// sentence somebody may reword. The change that fixes it is one field on
// `sync.PeerStatus` (the close code, or the reason code refusalCode already
// computes) and one line in `peer.status`; local/sync belongs to another unit, so
// it is reported rather than made.
//
// Until then the durable half is not lost: DESIGN.md §8.4's strike ledger stores
// `last_reason` as one of §14.2's codes, and the inspector's peers panel reads it
// (local/inspector/identity.go, RefusalRow) — which is also the only form that
// survives the restart that ends the session.
func diagPeerReason(s sync.PeerState) diag.ReasonCode {
	if s == sync.PeerEjected {
		return diag.ReasonQuotaExceeded
	}
	return ""
}

func diagPeerState(s sync.PeerState) diag.PeerState {
	switch s {
	case sync.PeerDialing:
		return diag.PeerDialing
	case sync.PeerHandshaking:
		return diag.PeerHandshaking
	case sync.PeerCatchingUp:
		return diag.PeerCatchingUp
	case sync.PeerLive:
		return diag.PeerLive
	case sync.PeerDraining:
		return diag.PeerDraining
	case sync.PeerBackoff:
		return diag.PeerBackoff
	case sync.PeerIncompatible:
		return diag.PeerIncompatible
	case sync.PeerEjected:
		return diag.PeerEjected
	default:
		return diag.PeerIdle
	}
}

func diagPathKind(k transport.PathKind) diag.PathKind {
	switch k {
	case transport.PathRelay:
		return diag.PathRelay
	case transport.PathDirect:
		return diag.PathDirect
	default:
		return diag.PathNone
	}
}

// networkState is process-wide connectivity, measured rather than assumed
// (DESIGN.md §14.1).
//
// The three usable states are distinguished because they have different remedies:
// Offline is "no path exists", Reachable is "the endpoint is up but no peer has a
// path yet", and RelayOnly is "working, and every message pays a round trip
// through somebody else's infrastructure" — which §14.1 refuses to collapse into
// a green dot, because the user may be paying for it in latency they will blame on
// the database.
func (a *appImpl) networkState(open []*workspaceImpl) diag.NetworkState {
	if a.net == nil || a.net.bound() == nil {
		return diag.Offline
	}
	state := diag.Reachable
	for _, w := range open {
		if w.repl == nil || w.repl.engine == nil {
			continue
		}
		for _, p := range w.repl.engine.Peers() {
			switch p.Path.Kind {
			case transport.PathDirect:
				return diag.Direct
			case transport.PathRelay:
				state = diag.RelayOnly
			}
		}
	}
	return state
}
