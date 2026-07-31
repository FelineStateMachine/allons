package inspector

import (
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local/diag"
	"github.com/FelineStateMachine/allons/local/oplog"
)

// Collecting the panels.
//
// Two rules govern this file, and they are what make the inspector worth
// mounting rather than merely present.
//
// **Every panel degrades on its own.** A panel that fails records its error in
// its own Err field and the rest of the page still renders. The inspector is
// reached for when something is already broken — a database that will not open,
// a table a migration never created — and a page that 500s in that state is a
// page that is useless exactly when it is needed.
//
// **Nothing is smoothed over.** A count that cannot be computed is reported as
// unavailable rather than as zero, and an empty panel says why it is empty. A
// zero that means "no data" and a zero that means "the query failed" send a
// developer to two different places, so they must never render the same.

// Snapshot is everything the inspector knows at one instant.
type Snapshot struct {
	// CollectedAt is when this snapshot was taken, so a rendered page or a
	// captured JSON dump carries its own age.
	CollectedAt time.Time `json:"collected_at"`
	// Process is the application-wide panel.
	Process Process `json:"process"`
	// Workspaces holds the per-workspace panels, active first.
	Workspaces []WorkspacePanels `json:"workspaces"`
	// Chains is the correlation record, newest first.
	Chains []Chain `json:"chains,omitempty"`
	// Notes are collection-level degradations: things the inspector could not
	// see at all, as opposed to a single panel that failed.
	Notes []string `json:"notes,omitempty"`
}

// WorkspacePanels is the five per-workspace panels plus the identity needed to
// read them.
type WorkspacePanels struct {
	ID            string               `json:"id"`
	Name          string               `json:"name,omitempty"`
	Active        bool                 `json:"active"`
	Replica       string               `json:"replica"`
	Status        diag.WorkspaceStatus `json:"status"`
	SchemaVersion uint32               `json:"schema_version"`
	Degraded      string               `json:"degraded,omitempty"`
	// StateNote is raised when the reported status and the log disagree. An
	// inspector that quietly rendered both would hide the one contradiction it is
	// best placed to catch.
	StateNote   string            `json:"state_note,omitempty"`
	Meta        map[string]string `json:"meta,omitempty"`
	LastCommand LastCommandPanel  `json:"last_command"`
	Reduce      ReducePanel       `json:"reduce"`
	Queues      QueuesPanel       `json:"queues"`
	Peers       PeersPanel        `json:"peers"`
	Quarantine  QuarantinePanel   `json:"quarantine"`
	Members     MembersPanel      `json:"members"`
	Invites     InvitesPanel      `json:"invites"`
	Governance  GovernancePanel   `json:"governance"`
	// Unfed names the WorkspaceStatus fields this build still cannot compute,
	// with the reason for each. It exists so that a zero in the status is never
	// read as a measurement — the distinction the whole package is arranged
	// around — and it is empty when everything is fed.
	Unfed []string `json:"unfed,omitempty"`
	Err   string   `json:"error,omitempty"`
}

// Collect assembles the whole inspector from a Source. It returns an error only
// when the Source itself cannot be reached; anything narrower lands in a panel's
// Err or in Snapshot.Notes, because a partial answer is what a developer can
// still work from.
func Collect(ctx context.Context, src Source, opts Options) Snapshot {
	snap := Snapshot{CollectedAt: opts.now()}

	proc, err := src.Process(ctx)
	if err != nil {
		snap.Notes = append(snap.Notes, "process status unavailable: "+err.Error())
	}
	snap.Process = proc
	rec := src.Recorded()

	targets, err := src.Workspaces(ctx)
	if err != nil {
		snap.Notes = append(snap.Notes,
			"workspaces unavailable: "+err.Error()+
				" — the panels below describe the process only")
		snap.Chains = rec.Chains
		return snap
	}
	if len(targets) == 0 {
		// Distinct from "a workspace with nothing in it": the framework routes
		// deliberately work with no workspace open, and this is what that looks
		// like from here (DESIGN.md §11.1).
		snap.Notes = append(snap.Notes,
			"no workspace is open, so the per-workspace panels are empty")
	}
	for _, t := range targets {
		snap.Workspaces = append(snap.Workspaces, collectWorkspace(ctx, t, proc, rec, opts))
	}
	// Active first: it is the one the window is showing and therefore the one a
	// developer is asking about.
	sort.SliceStable(snap.Workspaces, func(i, j int) bool {
		return snap.Workspaces[i].Active && !snap.Workspaces[j].Active
	})

	// The chains are joined to the log after the panels exist, so a chain and
	// the last-command panel can never disagree about what an operation was:
	// both read the same rows.
	byWorkspace := make(map[string]*WorkspacePanels, len(snap.Workspaces))
	for i := range snap.Workspaces {
		byWorkspace[snap.Workspaces[i].ID] = &snap.Workspaces[i]
	}
	snap.Chains = enrich(rec.Chains, rec.Notices, byWorkspace)
	for i := range snap.Chains {
		w := byWorkspace[snap.Chains[i].Workspace]
		if w == nil || w.LastCommand.Chain != nil {
			continue
		}
		// Chains arrive newest first, so the first match per workspace is the
		// last command that reached it.
		w.LastCommand.Chain = &snap.Chains[i]
	}
	return snap
}

func collectWorkspace(ctx context.Context, t Workspace, proc Process, rec Recorded, opts Options) WorkspacePanels {
	w := WorkspacePanels{
		ID:            t.ID,
		Name:          t.Name,
		Active:        t.Active,
		Replica:       t.Replica,
		Status:        t.Status,
		SchemaVersion: t.SchemaVersion,
	}
	if t.Read == nil {
		// A workspace with no read handle is a workspace whose database did not
		// open. Naming that is the whole answer, so the panels stay empty rather
		// than reporting zeroes that would read as "nothing has happened".
		w.Err = "this workspace has no query handle — its database did not open"
		return w
	}

	w.Meta = readMeta(ctx, t.Read)
	w.Degraded = readDegraded(ctx, t.Read, t.ID)

	log, err := readLog(ctx, t, opts.recent())
	if err != nil {
		w.LastCommand.Err = err.Error()
	}
	w.LastCommand = lastCommand(log, w.LastCommand.Err)
	w.LastCommand.NextSeq, w.LastCommand.NextSeqKnown = readNextSeq(ctx, t)

	w.Reduce = reducePanel(ctx, t, log)
	w.Queues = queuesPanel(ctx, t, rec, opts.recent())
	w.Peers = peersPanel(ctx, t)
	w.Quarantine = quarantinePanel(ctx, t, proc)
	w.Members = membersPanel(ctx, t, log.MaxHLC)
	w.Invites = invitesPanel(ctx, t, log.MaxHLC)
	w.Governance = governancePanel(ctx, t)

	feedStatus(&w)
	return w
}

// feedStatus fills the parts of diag.WorkspaceStatus the Source does not, from
// the log this collection already read.
//
// # Why the inspector does this at all
//
// It should not have to. `Workspace.Status()` is what an application, the HTTP
// status route, and a diagnostics bundle all call, and the right place for these
// numbers is there — local/workspace_impl.go's status(), which fills the
// replication half and leaves State, QuarantinedOps, Conflicts, Epoch and
// Local.PendingOps at their zero values. Deriving them here means every *other*
// caller of Status still sees zeroes.
//
// It is done here anyway, and it is not a workaround for its own sake: the
// inspector is the surface where a zero that means "nobody computed this" is
// most damaging, because it is the surface people reach for when they already
// distrust their state. [diag.DeriveState] is a pure function precisely so that
// the eventual one-line change in workspace_impl.go reaches the same verdict
// from the same facts rather than becoming a second implementation.
//
// # What it refuses to fill
//
// `Conflicts` and `Epoch` are left alone and named in Unfed. There is no
// conflict table in the schema at all (0001_framework.sql), so a zero there is
// the absence of a mechanism and not the absence of conflicts; and `Epoch` is a
// uint64 while `epochs.epoch_id` is a 32-byte blob, so there is no number to put
// in it without inventing one. Guessing either would be exactly the failure this
// package exists to prevent.
func feedStatus(w *WorkspacePanels) {
	reported := w.Status.State

	w.Status.QuarantinedOps = w.Quarantine.Total
	w.Status.Local.PendingOps = w.Peers.PendingOps

	facts := diag.StateFacts{
		QuarantinedOps:   w.Quarantine.Total,
		Degraded:         w.Degraded,
		GovernanceForked: w.Governance.Forked,
		ForkClaimants:    w.Governance.Claimants,
	}
	state, reason := diag.DeriveState(facts)
	w.Status.State = state
	if reason != "" {
		w.Status.StateReason = reason
	}

	// The contradiction this panel is best placed to catch, kept rather than
	// removed: the Source reported one state and the log says another. It is not
	// a bug report about the Source — the Source cannot currently compute this —
	// it is the note that says which of the two numbers on the page is derived.
	if reported != state {
		w.StateNote = "the workspace reported state=" + reported.String() +
			" and the log says " + state.String() +
			" — Workspace.Status does not derive this yet, so the state above is the " +
			"inspector's own reading of the log (diag.DeriveState)"
	}
	w.Unfed = []string{
		"Conflicts: the schema has no conflict-record table, so this is the absence " +
			"of a mechanism rather than a count of zero (DESIGN.md §7)",
		"Epoch: WorkspaceStatus.Epoch is a uint64 and epochs.epoch_id is a 32-byte " +
			"blob, so there is no number to report; the epoch floor is on the reduce panel",
	}
}

// ── the operation log, which three panels read ──────────────────────────────

// Op is one row of the log as the panels show it. The payload is deliberately
// absent: redaction is structural, not a flag (DESIGN.md §14.4), and a panel
// that showed note bodies would make a screenshot of the inspector unsafe to
// paste into an issue.
type Op struct {
	OpID       string    `json:"op_id"`
	Short      string    `json:"short"`
	Replica    string    `json:"replica"`
	Ours       bool      `json:"ours"`
	Seq        uint64    `json:"seq"`
	HLC        uint64    `json:"hlc"`
	Wall       time.Time `json:"wall"`
	Counter    uint16    `json:"counter"`
	SchemaVer  uint32    `json:"schema_ver"`
	Kind       string    `json:"kind"`
	Bytes      int       `json:"payload_bytes"`
	Applied    bool      `json:"applied"`
	ReceivedAt time.Time `json:"received_at"`
}

// logView is the shared read the last-command, reduce, and quarantine panels
// all need, taken once so three panels cannot disagree about the log.
type logView struct {
	Recent []Op

	Total       int
	Ours        int
	Quarantined int
	MaxHLC      uint64
	ByKind      map[kindVer]kindStats
}

type kindVer struct {
	Kind      string
	SchemaVer uint32
}

type kindStats struct {
	Applied     int
	Quarantined int
	MaxHLC      uint64
}

func readLog(ctx context.Context, t Workspace, limit int) (logView, error) {
	var v logView
	v.ByKind = map[kindVer]kindStats{}

	// Ordered by the log's own total order (HLC, then replica, then seq) rather
	// than by received_at: two operations that arrived in one batch share a
	// millisecond, and a "last command" list whose order flickers between
	// refreshes is worse than no list.
	rows, err := t.Read.QueryContext(ctx,
		`SELECT op_id, replica_id, seq, hlc, schema_ver, kind, length(payload),
		        applied, received_at
		   FROM ops
		  WHERE workspace_id = ?
		  ORDER BY hlc DESC, replica_id DESC, seq DESC
		  LIMIT ?`, hexArg(t.ID), limit)
	if err != nil {
		return v, fmt.Errorf("read the operation log: %w", err)
	}
	for rows.Next() {
		var (
			op                                     Op
			opID, replica                          []byte
			seq, hlc, schemaVer, applied, received int64
			size                                   int
		)
		if err := rows.Scan(&opID, &replica, &seq, &hlc, &schemaVer,
			&op.Kind, &size, &applied, &received); err != nil {
			rows.Close()
			return v, fmt.Errorf("read the operation log: %w", err)
		}
		op.OpID = hex.EncodeToString(opID)
		op.Short = shortHex(op.OpID)
		op.Replica = hex.EncodeToString(replica)
		op.Ours = op.Replica == t.Replica
		op.Seq = uint64(seq)
		op.HLC = uint64(hlc)
		op.Wall = hlcWall(uint64(hlc))
		op.Counter = oplog.HLC(hlc).Counter()
		op.SchemaVer = uint32(schemaVer)
		op.Bytes = size
		op.Applied = applied == 1
		op.ReceivedAt = time.UnixMilli(received)
		v.Recent = append(v.Recent, op)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return v, fmt.Errorf("read the operation log: %w", err)
	}

	// The aggregate is a separate query rather than a fold over Recent: Recent
	// is capped, and a total derived from a capped list would silently be wrong
	// on any log worth inspecting.
	agg, err := t.Read.QueryContext(ctx,
		`SELECT kind, schema_ver, applied, COUNT(*), MAX(hlc),
		        SUM(CASE WHEN replica_id = ? THEN 1 ELSE 0 END)
		   FROM ops WHERE workspace_id = ?
		  GROUP BY kind, schema_ver, applied`, hexArg(t.Replica), hexArg(t.ID))
	if err != nil {
		return v, fmt.Errorf("summarise the operation log: %w", err)
	}
	defer agg.Close()
	for agg.Next() {
		var (
			kind                          string
			schemaVer, applied, n, maxHLC int64
			ours                          int64
		)
		if err := agg.Scan(&kind, &schemaVer, &applied, &n, &maxHLC, &ours); err != nil {
			return v, fmt.Errorf("summarise the operation log: %w", err)
		}
		k := kindVer{Kind: kind, SchemaVer: uint32(schemaVer)}
		st := v.ByKind[k]
		if applied == 1 {
			st.Applied += int(n)
		} else {
			st.Quarantined += int(n)
			v.Quarantined += int(n)
		}
		if uint64(maxHLC) > st.MaxHLC {
			st.MaxHLC = uint64(maxHLC)
		}
		v.ByKind[k] = st
		v.Total += int(n)
		v.Ours += int(ours)
		if uint64(maxHLC) > v.MaxHLC {
			v.MaxHLC = uint64(maxHLC)
		}
	}
	return v, agg.Err()
}

// ── panel: last command ─────────────────────────────────────────────────────

// LastCommandPanel answers "I clicked save — did it commit, and what did it
// emit?" (DESIGN.md §14.5).
//
// It is two halves that have to be read together. Chain is what the HTTP layer
// saw, and Ops is what actually reached the log; a request that returned 200
// with no operation behind it is the failure this panel exists to make obvious.
type LastCommandPanel struct {
	// Chain is the most recent recorded request, if any.
	Chain *Chain `json:"chain,omitempty"`
	// Ops is the tail of the log, newest first, ours and inbound alike.
	Ops []Op `json:"ops,omitempty"`
	// Total, Ours, and Quarantined count the whole log, not the tail.
	Total       int `json:"total"`
	Ours        int `json:"ours"`
	Quarantined int `json:"quarantined"`
	// NextSeq is the sequence number our next operation will take. Gapless and
	// monotonic per (workspace, replica), which is what lets a peer express what
	// it is missing as a range (DESIGN.md §8.3).
	NextSeq      uint64 `json:"next_seq,omitempty"`
	NextSeqKnown bool   `json:"next_seq_known"`
	Err          string `json:"error,omitempty"`
}

func lastCommand(log logView, errText string) LastCommandPanel {
	return LastCommandPanel{
		Ops:         log.Recent,
		Total:       log.Total,
		Ours:        log.Ours,
		Quarantined: log.Quarantined,
		Err:         errText,
	}
}

func readNextSeq(ctx context.Context, t Workspace) (uint64, bool) {
	var next int64
	err := t.Read.QueryRowContext(ctx,
		`SELECT next_seq FROM replica_seq WHERE workspace_id = ?`, hexArg(t.ID)).Scan(&next)
	if err != nil {
		// No row means this replica has authored nothing yet, which is a fact
		// rather than a failure — but it is not the same fact as "seq 0".
		return 0, false
	}
	return uint64(next), true
}

// ── panel: reduce / project ─────────────────────────────────────────────────

// ReducePanel answers two questions. Which reducers and projections does this
// build have, in what order do they run — and, the one that matters when a query
// returns the wrong answer, is any projection out of step with the log?
//
// A projection lagging the log is invisible: every query that reads it returns
// stale data with no error anywhere, and the only symptom is a number that
// disagrees with the write model. Naming the lag is the whole point.
type ReducePanel struct {
	// Reducers is the registry with what each one has actually reduced.
	Reducers []ReducerRow `json:"reducers"`
	// Projections is the registry with each one's recorded version and cursor.
	Projections []ProjectionRow `json:"projections"`
	// Order says what decides run order, because "in what order did they run"
	// is one of the six questions and the answer is a property of the schema
	// rather than of link order.
	Order string `json:"order"`
	// LogCount and LogMaxHLC are what a cursor is compared against.
	LogCount  int    `json:"log_count"`
	LogMaxHLC uint64 `json:"log_max_hlc"`
	// Floor is the epoch floor: below it operations are gone, so a rebuild
	// cannot reach further back and an op projection's history has the same
	// horizon as compaction (DESIGN.md §7.5, §12).
	Floor      uint64 `json:"floor_hlc,omitempty"`
	FloorKnown bool   `json:"floor_known"`
	Err        string `json:"error,omitempty"`
}

// ReducerRow is one registered reducer and the work it has done.
type ReducerRow struct {
	Kind        string `json:"kind"`
	Introduced  uint32 `json:"introduced"`
	MinReadable uint32 `json:"min_readable"`
	Applied     int    `json:"applied"`
	Quarantined int    `json:"quarantined"`
	LastHLC     uint64 `json:"last_hlc,omitempty"`
}

// ProjectionRow is one registered projection measured against the log.
type ProjectionRow struct {
	Name     string `json:"name"`
	Flavour  string `json:"flavour"`
	Declared int    `json:"declared_version"`
	Recorded int    `json:"recorded_version"`
	// Built reports whether the tables were ever built here. A projection
	// registered against an existing workspace is built at open, so false after
	// a successful open means something refused to run.
	Built bool `json:"built"`
	// Current reports whether the recorded version matches this build's. False
	// means the tables hold rows computed by code that is no longer here, which
	// open is supposed to have rebuilt.
	Current bool `json:"current"`
	// Cursor is the encoded position an op projection has been fed to, and
	// Behind counts applied operations logged after it. Non-zero Behind on a
	// live workspace means a projection that is not keeping up with the log —
	// the disagreement no query reports.
	Cursor    string `json:"cursor,omitempty"`
	CursorHLC uint64 `json:"cursor_hlc,omitempty"`
	Behind    int    `json:"behind"`
	Note      string `json:"note,omitempty"`
}

func reducePanel(ctx context.Context, t Workspace, log logView) ReducePanel {
	p := ReducePanel{
		LogCount:  log.Total,
		LogMaxHLC: log.MaxHLC,
		Order: "reducers are keyed by kind, so exactly one runs per operation; " +
			"projections run in name order, which makes run order a property of " +
			"the schema rather than of link order",
	}

	kinds := append([]Reducer(nil), t.Reducers...)
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].Kind < kinds[j].Kind })
	for _, r := range kinds {
		row := ReducerRow{Kind: r.Kind, Introduced: r.Introduced, MinReadable: r.MinReadable}
		for kv, st := range log.ByKind {
			if kv.Kind != r.Kind {
				continue
			}
			row.Applied += st.Applied
			row.Quarantined += st.Quarantined
			if st.MaxHLC > row.LastHLC {
				row.LastHLC = st.MaxHLC
			}
		}
		p.Reducers = append(p.Reducers, row)
	}

	if floor, ok := readFloor(ctx, t); ok {
		p.Floor, p.FloorKnown = floor, true
	}

	meta := readMeta(ctx, t.Read)
	projections := append([]Projection(nil), t.Projections...)
	sort.Slice(projections, func(i, j int) bool { return projections[i].Name < projections[j].Name })
	for _, pr := range projections {
		row := ProjectionRow{
			Name:     pr.Name,
			Flavour:  pr.Flavour(),
			Declared: pr.Version,
		}
		if v, ok := meta["projection_version:"+pr.Name]; ok {
			if n, err := strconv.Atoi(v); err == nil {
				row.Recorded, row.Built = n, true
			} else {
				// An unreadable version is treated as absent by open, which
				// rebuilds. Saying so beats rendering a zero that looks like v0.
				row.Note = "recorded version is unreadable (" + v + "), so the next open rebuilds"
			}
		}
		row.Current = row.Built && row.Recorded == pr.Version
		if !row.Built {
			row.Note = "never built in this workspace — open is supposed to build it, " +
				"so this means its migration did not run"
		} else if !row.Current {
			row.Note = "tables were built by version " + strconv.Itoa(row.Recorded) +
				" and this build declares " + strconv.Itoa(pr.Version) +
				" — the rows were computed by code that is no longer here"
		}

		if pr.Op {
			row.Cursor = meta["projection_position:"+pr.Name]
			row.CursorHLC = cursorHLC(row.Cursor)
			if n, err := countAfter(ctx, t, row.CursorHLC); err == nil {
				row.Behind = n
				if n > 0 && row.Note == "" {
					row.Note = "its cursor is behind the log: " + strconv.Itoa(n) +
						" applied operations were logged after it, and every query " +
						"over this projection is reading state that does not include them"
				}
			} else if row.Note == "" {
				row.Note = "cursor lag unavailable: " + err.Error()
			}
		}
		p.Projections = append(p.Projections, row)
	}

	if len(p.Reducers) == 0 {
		p.Err = "this build registered no reducers, so every operation that " +
			"arrives will be stored unapplied (DESIGN.md §10.2)"
	}
	return p
}

// countAfter counts applied operations logged above an op projection's cursor.
//
// The comparison is on HLC alone, while the cursor's own order is (HLC, replica,
// seq). Operations sharing the cursor's exact reading are therefore not counted,
// which can understate the lag by at most the number of operations at one clock
// reading — and never overstates it, so a non-zero answer is always a real lag.
func countAfter(ctx context.Context, t Workspace, cursorHLC uint64) (int, error) {
	var n int
	err := t.Read.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM ops
		  WHERE workspace_id = ? AND applied = 1 AND hlc > ?`,
		hexArg(t.ID), int64(cursorHLC)).Scan(&n)
	if err != nil {
		return 0, err
	}
	return n, nil
}

func cursorHLC(encoded string) uint64 {
	// The stored form is "<hlc> <replica-hex> <seq>" (local/projection_run.go).
	// Only the clock reading is needed here, and a value this cannot parse is
	// reported as zero rather than guessed at — zero means "replays from the
	// beginning", which is what an unparseable cursor actually does.
	f := strings.Fields(encoded)
	if len(f) == 0 {
		return 0
	}
	n, err := strconv.ParseUint(f[0], 10, 64)
	if err != nil {
		return 0
	}
	return n
}

func readFloor(ctx context.Context, t Workspace) (uint64, bool) {
	var floor int64
	err := t.Read.QueryRowContext(ctx,
		`SELECT MAX(floor_hlc) FROM epochs WHERE workspace_id = ?`, hexArg(t.ID)).Scan(&floor)
	if err != nil {
		return 0, false
	}
	return uint64(floor), true
}

// ── panel: queues ───────────────────────────────────────────────────────────

// QueuesPanel answers "the UI did not refresh" and "the effect never fired"
// (DESIGN.md §14.5).
//
// The two halves fail differently. A change event that never arrived is a UI
// problem and the data is safe; an effect that exhausted its retries is work
// that never happened and that nothing else will retry, which for an
// OnLocalCommit effect is usually consequential and silent (§7.6).
type QueuesPanel struct {
	// Events is what the change bus actually delivered, newest first. It is
	// post-coalescing: several publishes for one topic and workspace merge into
	// one delivery (§11.3), and Merged marks a delivery whose origin was
	// dropped because two requests disagreed about it.
	Events []Notice `json:"events,omitempty"`
	// Dropped counts deliveries abandoned because a subscriber's buffer was
	// full. Non-zero means some consumer is not keeping up; the durable state is
	// still in SQLite, so it is a UI-freshness symptom rather than data loss.
	Dropped uint64 `json:"dropped"`
	// Reads counts requests not recorded because they emit nothing, so this
	// panel does not look like the whole traffic picture.
	Reads uint64 `json:"reads"`
	// PreCoalescing notes what this panel cannot yet show.
	PreCoalescing string `json:"pre_coalescing"`

	// Outbox is the durable half: depth by state and the rows themselves with
	// attempt counts.
	Outbox OutboxPanel `json:"outbox"`
	Err    string      `json:"error,omitempty"`
}

// OutboxPanel is the effect outbox at a glance and in detail.
type OutboxPanel struct {
	Pending int `json:"pending"`
	Running int `json:"running"`
	Done    int `json:"done"`
	Dead    int `json:"dead"`
	// Rows are the outbox's own rows, dead letters first, then whatever is
	// waiting. Payloads are never included (§14.4).
	Rows []OutboxRow `json:"rows,omitempty"`
	Err  string      `json:"error,omitempty"`
}

// OutboxRow is one queued or exhausted piece of effect work.
type OutboxRow struct {
	ID          int64     `json:"id"`
	Effect      string    `json:"effect"`
	State       string    `json:"state"`
	Attempts    int       `json:"attempts"`
	NextAttempt time.Time `json:"next_attempt"`
	Due         bool      `json:"due"`
	LastError   string    `json:"last_error,omitempty"`
	// Op is the operation this was queued for, recovered from the idem key
	// (op_id ‖ effect name). Empty for a hand-written Queue, which names no
	// operation — inventing one would put a wrong op_id on the panel.
	Op string `json:"op,omitempty"`
	// Scope and UserVisible come from the registry, and Registered reports
	// whether this build still has the effect at all. An unregistered dead
	// letter cannot offer a retry and cannot state its own classification.
	Scope       string `json:"scope,omitempty"`
	UserVisible bool   `json:"user_visible"`
	Registered  bool   `json:"registered"`
}

func queuesPanel(ctx context.Context, t Workspace, rec Recorded, limit int) QueuesPanel {
	p := QueuesPanel{
		Dropped: rec.Dropped,
		Reads:   rec.Reads,
		PreCoalescing: "deliveries below are post-coalescing; the pre-coalescing " +
			"window is inside the bus and is not yet readable from here",
	}
	// A change event carrying no workspace is scoped to the process (a workspace
	// switch, for instance), so it belongs on every workspace's panel rather
	// than on none.
	for _, n := range rec.Notices {
		if n.Workspace == "" || n.Workspace == t.ID {
			p.Events = append(p.Events, n)
			if len(p.Events) == limit {
				break
			}
		}
	}
	p.Outbox = outboxPanel(ctx, t, limit)
	return p
}

func outboxPanel(ctx context.Context, t Workspace, limit int) OutboxPanel {
	var p OutboxPanel

	byName := make(map[string]Effect, len(t.Effects))
	for _, e := range t.Effects {
		byName[e.Name] = e
	}

	counts, err := t.Read.QueryContext(ctx,
		`SELECT state, COUNT(*) FROM effect_outbox GROUP BY state`)
	if err != nil {
		p.Err = "read the effect outbox: " + err.Error()
		return p
	}
	for counts.Next() {
		var state, n int
		if err := counts.Scan(&state, &n); err != nil {
			counts.Close()
			p.Err = "read the effect outbox: " + err.Error()
			return p
		}
		switch state {
		case 0:
			p.Pending = n
		case 1:
			p.Running = n
		case 2:
			p.Done = n
		case 3:
			p.Dead = n
		}
	}
	counts.Close()
	if err := counts.Err(); err != nil {
		p.Err = "read the effect outbox: " + err.Error()
		return p
	}

	// Dead first, then running, then pending, then done: the order a developer
	// reads them in is the order of how much they should worry.
	rows, err := t.Read.QueryContext(ctx,
		`SELECT id, effect, idem_key, attempts, next_attempt, state,
		        COALESCE(last_error, '')
		   FROM effect_outbox
		  ORDER BY CASE state WHEN 3 THEN 0 WHEN 1 THEN 1 WHEN 0 THEN 2 ELSE 3 END,
		           next_attempt, id
		  LIMIT ?`, limit)
	if err != nil {
		p.Err = "read the effect outbox rows: " + err.Error()
		return p
	}
	defer rows.Close()

	now := time.Now()
	for rows.Next() {
		var (
			r       OutboxRow
			idem    []byte
			next    int64
			state   int
			lastErr string
		)
		if err := rows.Scan(&r.ID, &r.Effect, &idem, &r.Attempts, &next, &state, &lastErr); err != nil {
			p.Err = "read the effect outbox rows: " + err.Error()
			return p
		}
		r.State = effectStateName(state)
		r.NextAttempt = time.UnixMilli(next)
		r.Due = !r.NextAttempt.After(now)
		r.LastError = lastErr
		r.Op = opFromIdemKey(idem, r.Effect)
		if e, ok := byName[r.Effect]; ok {
			r.Registered, r.Scope, r.UserVisible = true, e.Scope, e.UserVisible
		}
		p.Rows = append(p.Rows, r)
	}
	if err := rows.Err(); err != nil {
		p.Err = "read the effect outbox rows: " + err.Error()
	}
	return p
}

// opFromIdemKey recovers the operation an outbox row was queued for. The check
// is exact rather than a prefix guess, matching local's own derivation: a key
// that is not op_id ‖ effect name came from a hand-written Queue and names no
// operation.
func opFromIdemKey(idem []byte, effect string) string {
	const opIDLen = 32
	if len(idem) != opIDLen+len(effect) {
		return ""
	}
	if string(idem[opIDLen:]) != effect {
		return ""
	}
	return hex.EncodeToString(idem[:opIDLen])
}

func effectStateName(state int) string {
	switch state {
	case 0:
		return "pending"
	case 1:
		return "running"
	case 2:
		return "done"
	case 3:
		return "dead"
	default:
		return "state(" + strconv.Itoa(state) + ")"
	}
}

// ── panel: peers ────────────────────────────────────────────────────────────

// PeersPanel answers "which peer is stuck, and why" (DESIGN.md §14.5).
//
// It is deliberately two independent views, because a session state machine and
// the durable ledger fail in different ways and either can be the answer:
//
// Sessions is the live state machine with its cause — "backoff 12s after
// handshake rejected: schema_hash_mismatch" rather than "backoff".
//
// Held and Acks are the ledger, and they survive a process that has no sessions
// at all. Held is what we hold from each replica, including a gap: a peer whose
// frontier is ahead of the contiguous run we hold is a peer we cannot fully
// catch up from, and that state is invisible in any per-session view. Acks is
// what each peer told us it durably has of ours, which is the only evidence
// behind "fully synchronized" (§14.1).
type PeersPanel struct {
	Sessions []Session `json:"sessions,omitempty"`
	Held     []HeldRow `json:"held,omitempty"`
	Acks     []AckRow  `json:"acks,omitempty"`
	// OurHead is the contiguous sequence we hold of our own operations, which
	// is what a peer's ack is compared against.
	OurHead uint64 `json:"our_head"`
	// Synced evaluates §14.1's definition exactly: for every member m and every
	// replica r, peer_acks[m][r].acked_seq >= peer_heads[r].contiguous_seq. It
	// is a claim about known peer heads and Note says so.
	Synced bool   `json:"synced"`
	Note   string `json:"note,omitempty"`
	// PendingOps is how many of *our* operations the least advanced known peer
	// has not acknowledged — diag.LocalState.PendingOps, computed here because
	// this is where both halves of the comparison already are.
	//
	// The least advanced, not the average and not the best: §14.1's synchronized
	// is a claim about every known peer, so "waiting to send" has to be too.
	// With no peer acks at all it is zero and PendingNote says why, because a
	// device with nobody to send to has nothing pending in any useful sense and
	// a number invented for that case would read as a backlog.
	PendingOps int `json:"pending_ops"`
	// PendingNote qualifies PendingOps when the number is not a measurement.
	PendingNote string `json:"pending_note,omitempty"`
	// Refusals is DESIGN.md §8.4's durable strike ledger: the machine-readable
	// reason a peer was refused, which is the one place it survives a restart.
	// It is keyed by endpoint rather than by replica — see RefusalRow — so it is
	// its own list beside the sessions instead of a column on them.
	Refusals []RefusalRow `json:"refusals,omitempty"`
	// RefusalNote explains why a session's reason_code can be empty while a
	// refusal is sitting in the ledger below it.
	RefusalNote string `json:"refusal_note,omitempty"`
	Err         string `json:"error,omitempty"`
}

// Session is one peer session with its cause already rendered, so a template
// cannot show the state without it.
type Session struct {
	diag.PeerStatus
	// Why is state and cause as one line. A state without its cause sends the
	// developer to the logs, which is what diagnostics are meant to prevent.
	Why string `json:"why"`
}

// HeldRow is what we hold from one replica.
type HeldRow struct {
	Replica    string `json:"replica"`
	Ours       bool   `json:"ours"`
	Held       int    `json:"held"`
	Contiguous uint64 `json:"contiguous_seq"`
	Max        uint64 `json:"max_seq"`
	// Missing is how many of this replica's operations we do not hold below its
	// frontier. Non-zero means a gap: we hold operations above a hole, so
	// contiguous_seq cannot advance and this replica cannot be caught up from
	// without them (DESIGN.md §8.3).
	Missing int64 `json:"missing"`
}

// AckRow is what one peer told us it durably holds of one replica's operations.
// ACK means fsynced, not received (DESIGN.md §8.2), so these timestamps are
// durability claims and the panel may say so.
type AckRow struct {
	Peer     string    `json:"peer"`
	Replica  string    `json:"replica"`
	OfOurs   bool      `json:"of_ours"`
	AckedSeq uint64    `json:"acked_seq"`
	AckedAt  time.Time `json:"acked_at"`
	// Behind is how many of that replica's operations this peer has not
	// acknowledged: the "2 of 3 devices up to date" in §14.1, per replica.
	Behind int64 `json:"behind"`
}

func peersPanel(ctx context.Context, t Workspace) PeersPanel {
	p := PeersPanel{}
	for _, s := range t.Status.Peers {
		p.Sessions = append(p.Sessions, Session{PeerStatus: s, Why: s.Why()})
	}

	held, err := readHeld(ctx, t)
	if err != nil {
		p.Err = err.Error()
		return p
	}
	p.Held = held
	for _, h := range held {
		if h.Ours {
			p.OurHead = h.Contiguous
		}
	}

	acks, err := readAcks(ctx, t, held)
	if err != nil {
		p.Err = err.Error()
		return p
	}
	p.Acks = acks

	p.Synced, p.Note = evaluateSynced(held, acks, len(p.Sessions))
	p.PendingOps, p.PendingNote = evaluatePending(p.OurHead, acks)

	if refusals, err := refusalRows(ctx, t); err != nil {
		// The ledger is a separate read and a separate failure: a strike table
		// that cannot be read must not blank the session list above it.
		p.RefusalNote = "the peer strike ledger could not be read: " + err.Error()
	} else {
		p.Refusals = refusals
	}
	if len(p.Refusals) > 0 {
		p.RefusalNote = "a session's reason_code is filled only where the engine " +
			"produced one — an ejection under §8.4 does. A handshake refusal carries a " +
			"transport close code that sync.PeerStatus does not expose, so for those the " +
			"machine-readable reason is here in the ledger and the session shows the prose"
	}
	return p
}

// evaluatePending answers "how many of my operations have not got out".
//
// Against the *least* advanced known peer, for the reason §14.1 gives: "fully
// synchronized" is a claim about every known peer, so its complement has to be
// as well. With no acks the answer is not zero-meaning-none, it is unknown, and
// the note says so rather than the number pretending.
func evaluatePending(ourHead uint64, acks []AckRow) (int, string) {
	worst := uint64(0)
	seen := false
	for _, a := range acks {
		if !a.OfOurs {
			continue
		}
		if !seen || a.AckedSeq < worst {
			worst, seen = a.AckedSeq, true
		}
	}
	if !seen {
		if ourHead == 0 {
			return 0, ""
		}
		return 0, "no peer has acknowledged any of this replica's " +
			strconv.FormatUint(ourHead, 10) + " operations, so \"pending\" cannot be " +
			"measured — this is not a claim that nothing is waiting"
	}
	if ourHead <= worst {
		return 0, ""
	}
	return int(ourHead - worst), ""
}

func readHeld(ctx context.Context, t Workspace) ([]HeldRow, error) {
	// peer_heads carries the frontier; the log carries how much we actually
	// hold. Both are needed: max_seq − contiguous_seq alone counts the
	// operations held above a gap as if they were missing, which would report a
	// peer as further behind than it is, and a diagnostic that exaggerates gets
	// ignored (DESIGN.md §8.3, §14.1).
	rows, err := t.Read.QueryContext(ctx,
		`SELECT h.replica_id, h.contiguous_seq, h.max_seq,
		        (SELECT COUNT(*) FROM ops o
		          WHERE o.workspace_id = h.workspace_id AND o.replica_id = h.replica_id)
		   FROM peer_heads h
		  WHERE h.workspace_id = ?
		  ORDER BY h.replica_id`, hexArg(t.ID))
	if err != nil {
		return nil, fmt.Errorf("read peer heads: %w", err)
	}
	defer rows.Close()

	var out []HeldRow
	for rows.Next() {
		var (
			replica          []byte
			contiguous, max_ int64
			held             int
		)
		if err := rows.Scan(&replica, &contiguous, &max_, &held); err != nil {
			return nil, fmt.Errorf("read peer heads: %w", err)
		}
		r := HeldRow{
			Replica:    hex.EncodeToString(replica),
			Held:       held,
			Contiguous: uint64(contiguous),
			Max:        uint64(max_),
		}
		r.Ours = r.Replica == t.Replica
		// Sequences are gapless and 1-based, so everything at or below the
		// contiguous head is held; the rest of what we hold sits above the gap.
		above := int64(held) - contiguous
		if above < 0 {
			above = 0
		}
		r.Missing = max_ - contiguous - above
		if r.Missing < 0 {
			r.Missing = 0
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func readAcks(ctx context.Context, t Workspace, held []HeldRow) ([]AckRow, error) {
	contiguous := map[string]uint64{}
	for _, h := range held {
		contiguous[h.Replica] = h.Contiguous
	}

	rows, err := t.Read.QueryContext(ctx,
		`SELECT peer_replica, replica_id, acked_seq, acked_at
		   FROM peer_acks WHERE workspace_id = ?
		  ORDER BY peer_replica, replica_id`, hexArg(t.ID))
	if err != nil {
		return nil, fmt.Errorf("read peer acks: %w", err)
	}
	defer rows.Close()

	var out []AckRow
	for rows.Next() {
		var (
			peer, replica []byte
			acked, at     int64
		)
		if err := rows.Scan(&peer, &replica, &acked, &at); err != nil {
			return nil, fmt.Errorf("read peer acks: %w", err)
		}
		r := AckRow{
			Peer:     hex.EncodeToString(peer),
			Replica:  hex.EncodeToString(replica),
			AckedSeq: uint64(acked),
			AckedAt:  time.UnixMilli(at),
		}
		r.OfOurs = r.Replica == t.Replica
		if h, ok := contiguous[r.Replica]; ok {
			r.Behind = int64(h) - acked
			if r.Behind < 0 {
				r.Behind = 0
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// evaluateSynced applies §14.1's definition rather than summarising it, and says
// which evidence it had. "Fully synchronized" is a claim about *known* peer
// heads, so the absence of acks is never rendered as agreement.
func evaluateSynced(held []HeldRow, acks []AckRow, sessions int) (bool, string) {
	peers := map[string]map[string]uint64{}
	for _, a := range acks {
		if peers[a.Peer] == nil {
			peers[a.Peer] = map[string]uint64{}
		}
		peers[a.Peer][a.Replica] = a.AckedSeq
	}
	if len(peers) == 0 {
		note := "no peer has acknowledged anything, so nothing here is known to " +
			"be replicated — which is a different statement from \"not saved\": " +
			"the local half is in the status panel above"
		if sessions == 0 {
			note += ". There are no sync sessions either; the transport and the " +
				"session state machine arrive at 0.1-b/0.1-d (ROADMAP)"
		}
		return false, note
	}
	for peer, byReplica := range peers {
		for _, h := range held {
			if h.Contiguous == 0 {
				continue
			}
			if byReplica[h.Replica] < h.Contiguous {
				return false, "peer " + shortHex(peer) + " has acknowledged " +
					strconv.FormatUint(byReplica[h.Replica], 10) + " of replica " +
					shortHex(h.Replica) + "'s " + strconv.FormatUint(h.Contiguous, 10) +
					" contiguous operations"
			}
		}
	}
	return true, "every known peer has acknowledged every replica's contiguous head"
}

// ── panel: quarantine ───────────────────────────────────────────────────────

// QuarantinePanel answers "the data arrived and I cannot see it" (DESIGN.md
// §14.5, §10.2).
//
// Grouping is by what could not be interpreted — (kind, schema_ver) — never by
// who sent it, and the reason is the panel's real content: an operation is
// waiting on an upgrade, on a drain, or on a milestone that has not shipped, and
// those are three different actions. Counts and identifiers only; a quarantined
// payload is by definition one this build cannot interpret, and printing it
// would be both useless and a redaction hole (§14.4).
type QuarantinePanel struct {
	Groups []QuarantineGroup `json:"groups,omitempty"`
	Total  int               `json:"total"`
	// Note explains an empty panel, which is the common case and must not read
	// as a broken one.
	Note string `json:"note,omitempty"`
	Err  string `json:"error,omitempty"`
}

// QuarantineGroup is one (kind, schema_ver) with the reason it is stuck.
type QuarantineGroup struct {
	Kind          string `json:"kind"`
	SchemaVersion uint32 `json:"schema_ver"`
	Count         int    `json:"count"`
	// Reason is the machine-readable cause, and the same value the log's
	// reason_code attribute carries (DESIGN.md §14.2), so a panel and a grep
	// agree.
	Reason string `json:"reason_code"`
	// Explain is one sentence of cause and one of action (DESIGN.md §14.6).
	Explain string `json:"explain"`
	// Milestone names where the mechanism arrives, for frozen framework
	// vocabulary this build does not implement yet.
	Milestone string `json:"milestone,omitempty"`
	// Known reports whether this build can even name the kind, which is the
	// difference between "unknown to this build" and "unknown".
	Known     bool      `json:"known"`
	Framework bool      `json:"framework"`
	First     time.Time `json:"first_seen"`
	Last      time.Time `json:"last_seen"`
	// Samples are a few of the operations, for cross-referencing with a peer's
	// log. Identifiers only.
	Samples []Op `json:"samples,omitempty"`
}

const (
	// reasonUnknownKind and reasonSchemaTooNew are §14.2's reason codes for the
	// two quarantine paths in local's apply pipeline.
	reasonUnknownKind  = "unknown_kind"
	reasonSchemaTooNew = "schema_too_new"
	// reasonDrainPending is not a rejection reason: it is the state after an
	// upgrade taught this build the kind but before the drain re-applied what
	// the old build retained. Distinguishing it is the difference between
	// "upgrade" and "run the drain".
	reasonDrainPending = "drain_pending"
)

func quarantinePanel(ctx context.Context, t Workspace, proc Process) QuarantinePanel {
	var p QuarantinePanel

	reducers := make(map[string]Reducer, len(t.Reducers))
	for _, r := range t.Reducers {
		reducers[r.Kind] = r
	}

	rows, err := t.Read.QueryContext(ctx,
		`SELECT kind, schema_ver, COUNT(*), MIN(received_at), MAX(received_at)
		   FROM ops
		  WHERE workspace_id = ? AND applied = 0
		  GROUP BY kind, schema_ver
		  ORDER BY COUNT(*) DESC, kind, schema_ver`, hexArg(t.ID))
	if err != nil {
		p.Err = "group quarantined operations: " + err.Error()
		return p
	}
	for rows.Next() {
		var (
			g                    QuarantineGroup
			schemaVer, n, lo, hi int64
		)
		if err := rows.Scan(&g.Kind, &schemaVer, &n, &lo, &hi); err != nil {
			rows.Close()
			p.Err = "group quarantined operations: " + err.Error()
			return p
		}
		g.SchemaVersion = uint32(schemaVer)
		g.Count = int(n)
		g.First = time.UnixMilli(lo)
		g.Last = time.UnixMilli(hi)
		p.Groups = append(p.Groups, g)
		p.Total += g.Count
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		p.Err = "group quarantined operations: " + err.Error()
		return p
	}

	for i := range p.Groups {
		classify(&p.Groups[i], reducers, proc)
		if s, err := readSamples(ctx, t, p.Groups[i]); err == nil {
			p.Groups[i].Samples = s
		}
	}

	if len(p.Groups) == 0 {
		p.Note = "nothing is stored unapplied: every operation in the log reduced"
	}
	return p
}

// classify decides which of the three actions a group needs. It is the panel's
// whole value: the counts are easy and the verdict is what saves an afternoon.
func classify(g *QuarantineGroup, reducers map[string]Reducer, proc Process) {
	g.Framework = frameworkKind(g.Kind)
	for _, k := range proc.KnownKinds {
		if k == g.Kind {
			g.Known = true
			break
		}
	}
	for _, v := range proc.Vocabulary {
		if v.Kind == g.Kind {
			g.Milestone = v.Milestone
			break
		}
	}

	r, hasReducer := reducers[g.Kind]
	switch {
	case !hasReducer && g.Framework:
		g.Reason = reasonUnknownKind
		g.Explain = g.Kind + " is frozen wire vocabulary that this build does not " +
			"implement, so the operations are verified, stored, and forwarded but not " +
			"reduced. Nothing to do here: the mechanism arrives at " + milestoneOr(g.Milestone) +
			", and the drain on that upgrade applies what is waiting."
	case !hasReducer:
		g.Reason = reasonUnknownKind
		g.Explain = "No reducer in this build claims " + g.Kind +
			", so the operations are retained and forwarded rather than guessed at. " +
			"Either the peer that sent them runs a schema this build does not have, or " +
			"a model was removed from this one — upgrade this replica, and the drain " +
			"after its migration applies them."
	case g.SchemaVersion > r.Introduced:
		g.Reason = reasonSchemaTooNew
		g.Explain = "These operations carry schema_ver " + strconv.FormatUint(uint64(g.SchemaVersion), 10) +
			" and this build's reducer for " + g.Kind + " was introduced at " +
			strconv.FormatUint(uint64(r.Introduced), 10) +
			", so interpreting them would be a guess. Upgrade this replica; the " +
			"quarantine drain after the migration re-applies them in HLC order."
	default:
		g.Reason = reasonDrainPending
		g.Explain = "This build has a reducer for " + g.Kind +
			" and can read this schema version, so these operations are only waiting " +
			"for a quarantine drain. Call Workspace.DrainQuarantine — it also runs " +
			"after an upgrade's migration."
	}
}

func milestoneOr(m string) string {
	if m == "" {
		return "a later milestone"
	}
	return m
}

// frameworkKind reports whether a kind sits in a namespace the framework owns.
// The namespaces are the ones local.ReservedNamespaces returns; they are
// repeated here rather than imported because this package cannot import local
// (see the package comment), and a wrong answer costs one line of wording on a
// panel rather than anything a peer can observe.
func frameworkKind(kind string) bool {
	ns := kind
	if i := strings.IndexByte(kind, '.'); i > 0 {
		ns = kind[:i]
	}
	switch ns {
	case "auth", "epoch", "data", "policy", "sync", "blob":
		return true
	}
	return false
}

func readSamples(ctx context.Context, t Workspace, g QuarantineGroup) ([]Op, error) {
	const samples = 3
	rows, err := t.Read.QueryContext(ctx,
		`SELECT op_id, replica_id, seq, hlc, schema_ver, kind, length(payload), received_at
		   FROM ops
		  WHERE workspace_id = ? AND applied = 0 AND kind = ? AND schema_ver = ?
		  ORDER BY hlc
		  LIMIT ?`, hexArg(t.ID), g.Kind, int64(g.SchemaVersion), samples)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []Op
	for rows.Next() {
		var (
			op                            Op
			opID, replica                 []byte
			seq, hlc, schemaVer, received int64
			size                          int
		)
		if err := rows.Scan(&opID, &replica, &seq, &hlc, &schemaVer, &op.Kind, &size, &received); err != nil {
			return nil, err
		}
		op.OpID = hex.EncodeToString(opID)
		op.Short = shortHex(op.OpID)
		op.Replica = hex.EncodeToString(replica)
		op.Ours = op.Replica == t.Replica
		op.Seq = uint64(seq)
		op.HLC = uint64(hlc)
		op.Wall = hlcWall(uint64(hlc))
		op.Counter = oplog.HLC(hlc).Counter()
		op.SchemaVer = uint32(schemaVer)
		op.Bytes = size
		op.ReceivedAt = time.UnixMilli(received)
		out = append(out, op)
	}
	return out, rows.Err()
}

// ── shared reads ────────────────────────────────────────────────────────────

func readMeta(ctx context.Context, q Query) map[string]string {
	out := map[string]string{}
	rows, err := q.QueryContext(ctx, `SELECT key, value FROM schema_meta`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return out
		}
		out[k] = v
	}
	return out
}

// readDegraded reads the workspace row's own degradation flag, which §10.2 sets
// to 'upgrade-required' when a peer's operations cannot be reduced here. It is
// separate from the quarantine count on purpose: the backlog outlives the
// upgrade that caused it.
func readDegraded(ctx context.Context, q Query, id string) string {
	var v string
	err := q.QueryRowContext(ctx,
		`SELECT COALESCE(degraded, '') FROM workspaces WHERE workspace_id = ?`,
		hexArg(id)).Scan(&v)
	if err != nil {
		return ""
	}
	return v
}

// hexArg turns a hex identifier back into the BLOB the schema stores. Every
// framework table keys on 32-byte BLOBs (§6.1 is STRICT for exactly this
// reason), so passing the hex string would match no row and the panel would
// quietly report an empty workspace.
func hexArg(id string) []byte {
	b, err := hex.DecodeString(id)
	if err != nil {
		return nil
	}
	return b
}

// shortHex is §14.2's identifier convention: the first 8 hex characters, which
// is what makes a panel readable and a log line greppable.
func shortHex(s string) string {
	if len(s) <= 8 {
		return s
	}
	return s[:8]
}

func hlcWall(hlc uint64) time.Time {
	return time.UnixMilli(int64(oplog.HLC(hlc).Wall()))
}
