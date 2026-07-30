package local

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
)

// Maintaining a projection, rebuilding one, and the horizon a rebuild can
// honestly reach.
//
// The guarantee this file exists to keep is co-transactionality. A projection
// updates inside the same transaction as the reduction that triggered it, so a
// query never observes materialized state and a projection out of step with
// each other (DESIGN.md §7.5). Everything else follows from that: the version
// check runs at open rather than at query time, and a projection that fails
// takes the operation down with it rather than being retried later against
// state that has since moved on.
//
// The other half is that rebuild is a first-class operation rather than a
// recovery hack. A projection bug ships as a version bump — drop the tables,
// replay, done — which is only affordable because nothing about a projection
// travels over the wire, so none of it is a schema negotiation.

// projectionObjectsKey records which SQLite objects a projection's Migrate
// created, so a version bump drops exactly those and nothing else.
//
// The obvious alternative is a Drop method on the interface. That is a second
// place to forget a table, and the table that gets forgotten is the one whose
// stale rows survive the rebuild that was supposed to remove them — a rebuild
// that silently does not rebuild is worse than no rebuild at all. Recording
// what Migrate actually created cannot be forgotten.
const projectionObjectsKey = "projection_objects:"

// RebuildProjections drops each named projection's tables, re-runs its
// migration, and recomputes it from scratch. With no names it rebuilds all of
// them.
//
// A StateProjection rebuilds through Refresh(tx, nil), which its contract
// defines as "recompute everything". An OpProjection rebuilds by replaying the
// operation log in HLC order, which reaches back only as far as
// ProjectionHorizon — below the epoch floor the operations are gone, and the
// truncation is surfaced rather than smoothed over (DESIGN.md §7.5).
func (w *Workspace) RebuildProjections(ctx context.Context, names ...string) error {
	return w.impl.rebuildProjections(ctx, names)
}

// ProjectionHorizon is the oldest operation a rebuild can still reach: the
// epoch floor, or the oldest operation retained above it.
//
// It exists so that a feed built on an OpProjection can say "history before X
// has been archived" rather than appear complete. An op projection's history
// has the same horizon as compaction (DESIGN.md §7.5, §12), and a UI that does
// not know where its own history stops will present a truncated feed as the
// whole story.
//
// The zero clock means the log holds nothing at all.
func (w *Workspace) ProjectionHorizon(ctx context.Context) (HLC, error) {
	return w.impl.projectionHorizon(ctx)
}

// ProjectionVersion reports the version each projection's tables were last
// built by. This is what `allons inspect` renders and what a test asserts a
// version bump moved.
func (w *Workspace) ProjectionVersion(ctx context.Context, name string) (int, bool, error) {
	v, ok, err := w.impl.store.Meta(ctx, projectionVersionKey+name)
	if err != nil || !ok {
		return 0, false, err
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		// An unreadable version is treated as absent, which makes the next open
		// rebuild. That is the safe direction: rebuilding a current projection
		// costs time, trusting a version we cannot parse costs correctness.
		return 0, false, nil
	}
	return n, true, nil
}

// ── open ────────────────────────────────────────────────────────────────────

// openProjections brings every registered projection into step with the build
// that just started. It runs once per workspace open, before anything can
// query, because a projection whose version moved is holding rows computed by
// code that is no longer here.
func (w *workspaceImpl) openProjections(ctx context.Context) error {
	for _, p := range w.app.projections {
		recorded, current, err := w.recordedVersion(ctx, p)
		if err != nil {
			return err
		}
		if !current {
			// Absent means this projection has never been built here, which is
			// the same work as a version bump: drop whatever a previous version
			// left, migrate, recompute. Registering a projection against a
			// workspace full of data is the normal way one is introduced, so it
			// cannot be a special case (DESIGN.md §7.5).
			if recorded >= 0 {
				w.log.Info("projection version changed, rebuilding",
					slog.String("projection", p.Name()),
					slog.Int("from", recorded), slog.Int("to", p.Version()))
			}
			if err := w.rebuildProjection(ctx, p); err != nil {
				return err
			}
			continue
		}
		// The version matches, so the tables are this build's. Migrate is
		// idempotent by contract and running it anyway is what lets a
		// projection add an index without a version bump.
		if err := w.store.Write(ctx, func(tx *sql.Tx) error {
			if err := w.migrateProjection(ctx, tx, p); err != nil {
				return err
			}
			return w.catchUp(ctx, tx, p)
		}); err != nil {
			return err
		}
	}
	return nil
}

// recordedVersion reads the version the projection's tables were built by. The
// int is -1 when nothing is recorded, so that "never built" and "built by
// version 0" stay distinguishable.
func (w *workspaceImpl) recordedVersion(ctx context.Context, p Projection) (int, bool, error) {
	v, ok, err := w.store.Meta(ctx, projectionVersionKey+p.Name())
	if err != nil {
		return -1, false, fmt.Errorf("local: read the recorded version of projection %q: %w", p.Name(), err)
	}
	if !ok {
		return -1, false, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return -1, false, nil
	}
	return n, n == p.Version(), nil
}

// ── maintenance ─────────────────────────────────────────────────────────────

// applyProjections folds one operation into every op-derived projection, inside
// the transaction that reduced it.
//
// It runs per operation rather than per transaction because an OpProjection's
// whole subject is the operation: its header, its author, and its position in
// HLC order. A failure here fails the operation, which is the point — a feed
// that silently missed an entry is a feed nobody can trust, and rolling back is
// the only outcome that keeps state and projection in step (DESIGN.md §7.5).
func (tx *Tx) applyProjections(h OpHeader, payload []byte) error {
	tx.applied++
	for _, p := range tx.ws.app.projections {
		op, ok := p.(OpProjection)
		if !ok {
			continue
		}
		if err := op.Apply(tx.sqlTx, h, payload); err != nil {
			return fmt.Errorf("local: projection %q: apply %s: %w", p.Name(), h.Kind, err)
		}
		if err := advancePosition(tx.ctx, tx.sqlTx, p.Name(), positionOf(h)); err != nil {
			return err
		}
	}
	return nil
}

// refreshProjections recomputes every state-derived projection for the entities
// this transaction touched, once, after the caller's function has returned.
//
// Once per transaction rather than once per operation is deliberate on both
// counts. The entity set is only complete when the transaction is — a
// multi-model command emits several operations and the projection should see
// one consistent set — and refreshing per operation would repeat the same work
// for a command that edits one entity twice, which is the opposite of why a
// projection exists.
//
// What it refreshes for is what the reducers reported writing, and nothing
// else. Refresh's contract reads a nil set as "recompute everything", so the two
// cases that must not be confused are kept apart here rather than at the seam: a
// transaction whose reducers all reported, and between them wrote no row, needs
// no refresh at all — passing their empty set through would ask for a full
// recompute in exactly the situation that needs none. A transaction where some
// reducer could not enumerate what it wrote passes nil and pays for it.
func (tx *Tx) refreshProjections() error {
	if tx.applied == 0 {
		return nil
	}
	var changed []EntityRef
	if !tx.touchedAll {
		if changed = tx.changedEntities(); len(changed) == 0 {
			return nil
		}
	}
	for _, p := range tx.ws.app.projections {
		state, ok := p.(StateProjection)
		if !ok {
			continue
		}
		if err := state.Refresh(tx.sqlTx, changed); err != nil {
			return fmt.Errorf("local: projection %q: refresh: %w", p.Name(), err)
		}
	}
	return nil
}

// changedEntities is what the transaction's reducers reported writing, reduced
// to one entry per row, in a fixed order. Sorted because two projections must not
// behave differently for the order a map or a caller happened to produce, and
// deduplicated because a batch that edits one entity 256 times touched one
// entity — which is most of what makes the incremental path worth having.
//
// The result is non-nil whenever any row was reported, because nil is the
// caller's signal for "recompute everything" and this function never means that.
func (tx *Tx) changedEntities() []EntityRef {
	out := make([]EntityRef, 0, len(tx.touched))
	seen := make(map[string]int, len(tx.touched))
	for _, e := range tx.touched {
		key := e.Model + "\x00" + e.ID.String()
		if i, dup := seen[key]; dup {
			out[i].Fields = append(out[i].Fields, e.Fields...)
			continue
		}
		seen[key] = len(out)
		out = append(out, EntityRef{Model: e.Model, ID: e.ID, Fields: append([]string(nil), e.Fields...)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].ID.String() < out[j].ID.String()
	})
	for i := range out {
		sort.Strings(out[i].Fields)
		out[i].Fields = dedupeStrings(out[i].Fields)
	}
	return out
}

func dedupeStrings(in []string) []string {
	out := in[:0]
	var last string
	for i, s := range in {
		if i > 0 && s == last {
			continue
		}
		last = s
		out = append(out, s)
	}
	return out
}

// ── rebuild ─────────────────────────────────────────────────────────────────

func (w *workspaceImpl) rebuildProjections(ctx context.Context, names []string) error {
	w.mu.RLock()
	closed := w.closed
	w.mu.RUnlock()
	if closed {
		return ErrClosed
	}

	selected, err := w.selectProjections(names)
	if err != nil {
		return err
	}
	for _, p := range selected {
		if err := w.rebuildProjection(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// selectProjections resolves the caller's names. An unknown name is an error
// naming the ones that exist, because the alternative is a rebuild that
// silently rebuilds nothing and reports success.
func (w *workspaceImpl) selectProjections(names []string) (Projections, error) {
	if len(names) == 0 {
		return w.app.projections, nil
	}
	byName := make(map[string]Projection, len(w.app.projections))
	for _, p := range w.app.projections {
		byName[p.Name()] = p
	}
	out := make(Projections, 0, len(names))
	for _, n := range names {
		p, ok := byName[n]
		if !ok {
			known := make([]string, 0, len(byName))
			for k := range byName {
				known = append(known, k)
			}
			sort.Strings(known)
			if len(known) == 0 {
				return nil, fmt.Errorf("local: no projection is named %q — this application registers none", n)
			}
			return nil, fmt.Errorf("local: no projection is named %q — the registered ones are %s",
				n, strings.Join(known, ", "))
		}
		out = append(out, p)
	}
	return out, nil
}

// rebuildProjection drops, migrates, and recomputes one projection in a single
// transaction.
//
// One transaction because a half-rebuilt projection is exactly the state
// co-transactionality exists to make unreachable: a query landing in the middle
// would read a table that has been emptied and not yet refilled, which looks
// like data loss rather than like maintenance.
func (w *workspaceImpl) rebuildProjection(ctx context.Context, p Projection) error {
	return w.store.Write(ctx, func(tx *sql.Tx) error {
		owned, err := readObjects(ctx, tx, p.Name())
		if err != nil {
			return err
		}
		if err := dropObjects(ctx, tx, p.Name(), owned); err != nil {
			return err
		}
		if err := setMeta(ctx, tx, projectionObjectsKey+p.Name(), ""); err != nil {
			return err
		}
		if err := setMeta(ctx, tx, projectionPositionKey+p.Name(), ""); err != nil {
			return err
		}
		if err := w.migrateProjection(ctx, tx, p); err != nil {
			return err
		}

		// A projection may be both flavours — a denormalized table maintained
		// from state that also records who last touched each row — so this is
		// two ifs rather than a type switch.
		if state, ok := p.(StateProjection); ok {
			if err := state.Refresh(tx, nil); err != nil {
				return fmt.Errorf("local: projection %q: rebuild: %w", p.Name(), err)
			}
		}
		if _, ok := p.(OpProjection); ok {
			if err := w.replay(ctx, tx, p); err != nil {
				return err
			}
		}
		return setMeta(ctx, tx, projectionVersionKey+p.Name(), strconv.Itoa(p.Version()))
	})
}

// migrateProjection runs the projection's own DDL and records the objects it
// created, so a later rebuild knows what to drop.
func (w *workspaceImpl) migrateProjection(ctx context.Context, tx *sql.Tx, p Projection) error {
	before, err := schemaObjects(ctx, tx)
	if err != nil {
		return err
	}
	if err := p.Migrate(tx); err != nil {
		return fmt.Errorf("local: projection %q: migrate: %w", p.Name(), err)
	}
	after, err := schemaObjects(ctx, tx)
	if err != nil {
		return err
	}

	owned, err := readObjects(ctx, tx, p.Name())
	if err != nil {
		return err
	}
	added := false
	for name, kind := range after {
		if _, existed := before[name]; existed {
			continue
		}
		if _, known := owned[name]; !known {
			added = true
		}
		owned[name] = kind
	}
	// An idempotent Migrate creates nothing on a normal open, and rewriting the
	// record with an unchanged value would churn schema_meta on every launch.
	if !added {
		return nil
	}
	return setMeta(ctx, tx, projectionObjectsKey+p.Name(), encodeObjects(owned))
}

// replay feeds an OpProjection the whole log in HLC order, which is the same
// machinery as DESIGN.md §16.3's rebuild-from-log generalized to the read side.
//
// The ordering is (hlc, replica_id, seq) — the ordering the quarantine drain
// already uses, and the only total one available: two replicas can read the same
// HLC, and one replica can emit several operations under a single reading.
func (w *workspaceImpl) replay(ctx context.Context, tx *sql.Tx, p Projection) error {
	op := p.(OpProjection)

	floor, err := w.epochFloor(ctx, tx)
	if err != nil {
		return err
	}
	// Below the floor the operations are gone, so a replay that pretended
	// otherwise would produce a feed claiming a completeness it does not have.
	// There is no compaction yet and the floor is therefore zero, but the clamp
	// is here rather than in the milestone that cuts the first epoch, because
	// that is the milestone in which its absence would be a data-loss bug
	// nobody was looking for (DESIGN.md §7.5, §12.1).
	return w.replayFrom(ctx, tx, op, p.Name(), position{}, floor)
}

// replayFrom feeds operations strictly after `from`, in pages.
//
// Paging rather than one slurp because a rebuild is the operation that runs
// against the largest log anyone has, and reading a million envelopes into a
// slice to hand them out one at a time is the shape that turns a rebuild into
// an out-of-memory report.
func (w *workspaceImpl) replayFrom(ctx context.Context, tx *sql.Tx, op OpProjection, name string, from position, floor HLC) error {
	const page = 512
	last := from
	for {
		batch, err := w.readOps(ctx, tx, last, floor, page)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, rec := range batch {
			if err := op.Apply(tx, rec.header, rec.payload); err != nil {
				return fmt.Errorf("local: projection %q: replay %s: %w", name, rec.header.Kind, err)
			}
			last = positionOf(rec.header)
		}
		if len(batch) < page {
			break
		}
	}
	if last == from {
		return nil
	}
	return advancePosition(ctx, tx, name, last)
}

// catchUp feeds an op projection whatever the log gained since its recorded
// position. On a normal restart that is nothing — every applied operation went
// through the same transaction that fed the projection — so this is the cheap
// path that proves the bookkeeping rather than the path that does the work.
//
// Without it, a restart would either replay from zero, which duplicates every
// entry in a feed, or trust that nothing could have been missed, which is the
// assumption a rebuild exists to stop making.
func (w *workspaceImpl) catchUp(ctx context.Context, tx *sql.Tx, p Projection) error {
	op, ok := p.(OpProjection)
	if !ok {
		return nil
	}
	pos, err := readPosition(ctx, tx, p.Name())
	if err != nil {
		return err
	}
	floor, err := w.epochFloor(ctx, tx)
	if err != nil {
		return err
	}
	return w.replayFrom(ctx, tx, op, p.Name(), pos, floor)
}

// opRecord is one row of the log as a projection sees it: the header a reducer
// gets, and the payload. The signature is deliberately absent — it was verified
// before the operation was stored, and a projection re-checking it would be
// re-deciding a question the pipeline already settled.
type opRecord struct {
	header  OpHeader
	payload []byte
}

// readOps is one page of the log above `after` and at or above the epoch floor,
// in the order the quarantine drain already uses — the only total one available,
// since two replicas can read the same HLC and one replica can emit several
// operations under a single reading.
func (w *workspaceImpl) readOps(ctx context.Context, tx *sql.Tx, after position, floor HLC, limit int) ([]opRecord, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT op_id, replica_id, seq, hlc, schema_ver, epoch_id, kind, payload
		   FROM ops
		  WHERE workspace_id = ? AND applied = 1
		    AND hlc >= ?
		    AND (hlc, replica_id, seq) > (?, ?, ?)
		  ORDER BY hlc, replica_id, seq
		  LIMIT ?`,
		w.id, int64(floor), int64(after.HLC), after.Replica, int64(after.Seq), limit)
	if err != nil {
		return nil, fmt.Errorf("local: read the operation log for replay: %w", err)
	}
	defer rows.Close()

	var out []opRecord
	for rows.Next() {
		var (
			rec                  opRecord
			opID, replica, epoch []byte
			seq, hlc, schemaVer  int64
		)
		if err := rows.Scan(&opID, &replica, &seq, &hlc, &schemaVer,
			&epoch, &rec.header.Kind, &rec.payload); err != nil {
			return nil, fmt.Errorf("local: read an operation for replay: %w", err)
		}
		copy(rec.header.OpID[:], opID)
		copy(rec.header.ReplicaID[:], replica)
		copy(rec.header.EpochID[:], epoch)
		rec.header.WorkspaceID = w.id
		rec.header.Seq = uint64(seq)
		rec.header.HLC = HLC(hlc)
		rec.header.SchemaVer = uint32(schemaVer)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (w *workspaceImpl) projectionHorizon(ctx context.Context) (HLC, error) {
	var floor HLC
	var oldest sql.NullInt64
	err := w.store.Read().QueryRowContext(ctx,
		`SELECT COALESCE((SELECT MAX(floor_hlc) FROM epochs WHERE workspace_id = ?), 0),
		        (SELECT MIN(hlc) FROM ops WHERE workspace_id = ? AND applied = 1)`,
		w.id, w.id).Scan(&floor, &oldest)
	if err != nil {
		return 0, fmt.Errorf("local: read the projection horizon: %w", err)
	}
	if !oldest.Valid {
		return floor, nil
	}
	if h := HLC(oldest.Int64); h > floor {
		return h, nil
	}
	return floor, nil
}

func (w *workspaceImpl) epochFloor(ctx context.Context, tx *sql.Tx) (HLC, error) {
	var floor HLC
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(floor_hlc), 0) FROM epochs WHERE workspace_id = ?`, w.id).Scan(&floor)
	if err != nil {
		return 0, fmt.Errorf("local: read the epoch floor: %w", err)
	}
	return floor, nil
}

// ── bookkeeping ─────────────────────────────────────────────────────────────

// position is where an op projection has been fed up to, in the log's own total
// order. It is a cursor rather than a count because operations arrive out of
// order and a count would name a different operation on every replica.
type position struct {
	HLC     HLC
	Replica ReplicaID
	Seq     uint64
}

func positionOf(h OpHeader) position {
	return position{HLC: h.HLC, Replica: h.ReplicaID, Seq: h.Seq}
}

func (p position) after(q position) bool {
	if p.HLC != q.HLC {
		return p.HLC > q.HLC
	}
	if p.Replica != q.Replica {
		return p.Replica.String() > q.Replica.String()
	}
	return p.Seq > q.Seq
}

func (p position) encode() string {
	return strconv.FormatUint(uint64(p.HLC), 10) + " " + p.Replica.String() + " " + strconv.FormatUint(p.Seq, 10)
}

func decodePosition(s string) (position, bool) {
	fields := strings.Fields(s)
	if len(fields) != 3 {
		return position{}, false
	}
	hlc, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return position{}, false
	}
	var rep ReplicaID
	if err := rep.UnmarshalText([]byte(fields[1])); err != nil {
		return position{}, false
	}
	seq, err := strconv.ParseUint(fields[2], 10, 64)
	if err != nil {
		return position{}, false
	}
	return position{HLC: HLC(hlc), Replica: rep, Seq: seq}, true
}

func readPosition(ctx context.Context, tx *sql.Tx, name string) (position, error) {
	v, ok, err := getMeta(ctx, tx, projectionPositionKey+name)
	if err != nil {
		return position{}, err
	}
	if !ok || v == "" {
		return position{}, nil
	}
	p, valid := decodePosition(v)
	if !valid {
		// An unreadable cursor replays from the beginning. A feed with
		// duplicate entries is visible and fixable; one silently missing its
		// first week is neither.
		return position{}, nil
	}
	return p, nil
}

// advancePosition records the newest operation a projection has been fed. It
// only ever moves forward: a retroactively-arriving operation lands in the
// middle of the feed, not at the end (DESIGN.md §7.5), and letting it drag the
// cursor backwards would re-feed everything above it on the next catch-up.
func advancePosition(ctx context.Context, tx *sql.Tx, name string, p position) error {
	current, err := readPosition(ctx, tx, name)
	if err != nil {
		return err
	}
	if !p.after(current) {
		return nil
	}
	return setMeta(ctx, tx, projectionPositionKey+name, p.encode())
}

// ── owned objects ───────────────────────────────────────────────────────────

func schemaObjects(ctx context.Context, tx *sql.Tx) (map[string]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT name, type FROM sqlite_master WHERE name NOT LIKE 'sqlite_%'`)
	if err != nil {
		return nil, fmt.Errorf("local: list the database's objects: %w", err)
	}
	defer rows.Close()

	out := map[string]string{}
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return nil, err
		}
		out[name] = kind
	}
	return out, rows.Err()
}

func encodeObjects(objects map[string]string) string {
	out := make([]string, 0, len(objects))
	for name, kind := range objects {
		out = append(out, kind+":"+name)
	}
	// Sorted so the recorded value is a function of the objects rather than of
	// map iteration order, which keeps a no-op open from rewriting the row.
	sort.Strings(out)
	return strings.Join(out, " ")
}

func readObjects(ctx context.Context, tx *sql.Tx, name string) (map[string]string, error) {
	v, ok, err := getMeta(ctx, tx, projectionObjectsKey+name)
	if err != nil || !ok {
		return map[string]string{}, err
	}
	out := map[string]string{}
	for _, entry := range strings.Fields(v) {
		kind, object, found := strings.Cut(entry, ":")
		if !found {
			continue
		}
		out[object] = kind
	}
	return out, nil
}

// dropObjects removes what a projection's previous version created. Triggers
// and views go first, then indexes, then tables: dropping a table takes its
// indexes with it, but a view over a table that is already gone is a statement
// SQLite will still refuse to prepare later.
func dropObjects(ctx context.Context, tx *sql.Tx, projection string, objects map[string]string) error {
	order := map[string]int{"trigger": 0, "view": 1, "index": 2, "table": 3}
	names := make([]string, 0, len(objects))
	for name := range objects {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := order[objects[names[i]]], order[objects[names[j]]]
		if a != b {
			return a < b
		}
		return names[i] < names[j]
	})

	for _, name := range names {
		kind := strings.ToUpper(objects[name])
		if _, ok := order[objects[name]]; !ok {
			continue
		}
		if err := validIdentifier(name); err != nil {
			return fmt.Errorf("local: projection %q: %w", projection, err)
		}
		if _, err := tx.ExecContext(ctx, "DROP "+kind+" IF EXISTS "+name); err != nil {
			return fmt.Errorf("local: projection %q: drop %s %s: %w", projection, strings.ToLower(kind), name, err)
		}
	}
	return nil
}

// validIdentifier guards the one place a projection's own naming reaches a
// statement as text rather than as a parameter. The names come from
// sqlite_master, so this cannot fire in practice — which is exactly why it is
// cheap to keep and expensive to omit.
func validIdentifier(name string) error {
	if name == "" {
		return fmt.Errorf("an object with an empty name cannot be dropped")
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return fmt.Errorf("the object %q is not a plain identifier, so it cannot be dropped safely", name)
		}
	}
	return nil
}

// ── schema_meta helpers ─────────────────────────────────────────────────────
//
// store.DB has Meta and SetMeta, but both open their own transaction. Everything
// here already holds one, and a projection's bookkeeping has to commit or roll
// back with the rebuild it describes.

func getMeta(ctx context.Context, tx *sql.Tx, key string) (string, bool, error) {
	var value string
	err := tx.QueryRowContext(ctx, `SELECT value FROM schema_meta WHERE key = ?`, key).Scan(&value)
	switch {
	case err == sql.ErrNoRows:
		return "", false, nil
	case err != nil:
		return "", false, fmt.Errorf("local: read schema_meta[%s]: %w", key, err)
	}
	return value, true, nil
}

func setMeta(ctx context.Context, tx *sql.Tx, key, value string) error {
	_, err := tx.ExecContext(ctx,
		`INSERT INTO schema_meta (key, value) VALUES (?, ?)
		 ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("local: write schema_meta[%s]: %w", key, err)
	}
	return nil
}
