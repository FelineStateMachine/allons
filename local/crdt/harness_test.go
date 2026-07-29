package crdt

import (
	"database/sql"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"

	_ "modernc.org/sqlite" // registered under the driver name "sqlite"
)

// The tests below drive real statements through a real SQLite database. A fake
// would be testing the builder's string against itself; the questions worth
// asking here — does modernc.org/sqlite implement row-value comparison, does an
// upsert on a STRICT table accept a bound bool, do these five statements
// actually converge — are all questions about the engine.
//
// store is off-limits per DESIGN.md §2, so the pragmas from DESIGN.md §6 are
// applied here directly rather than by borrowing its Open.

// schemaDDL is DESIGN.md §6.2's shape, trimmed to the columns these tests
// exercise. It is copied rather than imported because the generator owns the
// real DDL and this package must not depend on it.
const schemaDDL = `
CREATE TABLE notes (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  title        TEXT    NOT NULL DEFAULT '',
  title_hlc    INTEGER NOT NULL DEFAULT 0,
  title_rep    BLOB,
  body         TEXT    NOT NULL DEFAULT '',
  body_hlc     INTEGER NOT NULL DEFAULT 0,
  body_rep     BLOB,
  deleted      INTEGER NOT NULL DEFAULT 0,
  deleted_hlc  INTEGER NOT NULL DEFAULT 0,
  deleted_rep  BLOB,
  created_hlc  INTEGER NOT NULL DEFAULT 0,
  updated_hlc  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id)
) STRICT;

CREATE TABLE notes_tags (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  element      TEXT    NOT NULL,
  tag          BLOB    NOT NULL,
  removed      INTEGER NOT NULL DEFAULT 0,
  hlc          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id, element, tag)
) STRICT;

CREATE INDEX notes_tags_live ON notes_tags(workspace_id, id, element) WHERE removed = 0;

CREATE TABLE notes_views (
  workspace_id BLOB    NOT NULL,
  id           BLOB    NOT NULL,
  replica_id   BLOB    NOT NULL,
  pos          INTEGER NOT NULL DEFAULT 0,
  neg          INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (workspace_id, id, replica_id)
) STRICT;

-- The operation log, reduced to the one column this package's tests depend on.
-- op_id is a content hash, so redelivery is absorbed here — DESIGN.md §7.4
-- step 2 returns AlreadyApplied before any reducer runs, and §7.1 calls that
-- "duplicate delivery is free".
CREATE TABLE ops (
  op_id BLOB NOT NULL PRIMARY KEY
) STRICT;
`

// modelColumns is the bind list InsertIfAbsent is built with, matching the
// skeleton row a reducer writes before merging anything into it.
var modelColumns = []string{"workspace_id", "id"}

// openDB returns an empty database carrying DESIGN.md §6's pragmas.
func openDB(t testing.TB) *sql.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "app.db")
	db, err := sql.Open("sqlite", "file:"+path+
		"?_pragma=busy_timeout(5000)"+
		"&_pragma=journal_mode(WAL)"+
		"&_pragma=foreign_keys(ON)"+
		"&_pragma=synchronous(NORMAL)")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	// One writer, as DESIGN.md §6 specifies; it also keeps the test's own
	// statement order deterministic under -race.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schemaDDL); err != nil {
		db.Close()
		t.Fatalf("schema: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// ── the operation set these tests replicate ─────────────────────────────────
//
// This is a hand-written stand-in for what the generator emits from a reducer:
// a small op union, and one apply function per variant that runs exactly the
// statement the corresponding builder returns.

type opKind int

const (
	opCreate opKind = iota
	opSetTitle
	opSetBody
	opTombstone
	opCount
	opSetAdd
	opSetRemove
)

type op struct {
	Kind   opKind
	Entity local.ID
	Stamp  Stamp

	Text    string // opSetTitle, opSetBody
	Deleted bool   // opTombstone
	Delta   int64  // opCount
	Element string // opSetAdd, opSetRemove

	// Tag is the add-tag this add creates. Removes carry the tags they
	// observed instead — decided when the operation is *authored*, never when
	// it is applied, which is exactly what makes an observed-remove set
	// observed (DESIGN.md §7.3).
	Tag  local.ID
	Tags []local.ID
}

// workspace is the single workspace every test writes into. Its value is
// arbitrary; what matters is that it is the same on every replica, since the
// merge statements all key on it.
var workspace = func() local.WorkspaceID {
	var w [32]byte
	for i := range w {
		w[i] = 0x7a
	}
	return local.WorkspaceID(w)
}()

// execer is what apply needs: a *sql.DB for the one-operation-per-transaction
// case, or a *sql.Tx for the batched case DESIGN.md §19.1 uses during a sync
// burst. Both groupings have to reach the same state, which is what
// TestAssociativity checks.
type execer interface {
	Exec(query string, args ...any) (sql.Result, error)
}

// deliver is the reducer path of DESIGN.md §7.4, cut down to the two steps that
// matter here: the op-log gate, then the merge. A replica reached by a peer
// forwarding an operation it already holds runs this, and the gate is where the
// duplicate stops.
//
// The split between deliver and apply is deliberate and is the whole reason
// [CounterAdd] can accumulate unconditionally. Idempotence of the *system* is
// the gate's job; idempotence of the *statement* is only required of the three
// types that can be reached without one. Tests asserting the latter call apply
// directly and bypass the gate.
func deliver(t testing.TB, db execer, o op) {
	t.Helper()
	res, err := db.Exec("INSERT INTO ops (op_id) VALUES (?) ON CONFLICT DO NOTHING", o.Stamp.OpID)
	if err != nil {
		t.Fatalf("op log: %v", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		t.Fatalf("op log rows: %v", err)
	}
	if n == 0 {
		return // AlreadyApplied
	}
	apply(t, db, o)
}

// apply runs one operation's merge against one database, using the statements
// this package builds and nothing else. It does not consult the op log.
func apply(t testing.TB, db execer, o op) {
	t.Helper()
	// Every reducer path starts by materializing the row, because an update can
	// arrive before the create (DESIGN.md §7.4).
	exec(t, db, InsertIfAbsent("notes", modelColumns), workspace, o.Entity)

	switch o.Kind {
	case opCreate:
		// The skeleton row is the whole of it: zero clocks everywhere, so every
		// later operation wins against it.
	case opSetTitle:
		exec(t, db, RegisterUpdate("notes", "title"),
			o.Text, int64(o.Stamp.HLC), o.Stamp.Replica,
			workspace, o.Entity,
			int64(o.Stamp.HLC), o.Stamp.Replica)
	case opSetBody:
		exec(t, db, RegisterUpdate("notes", "body"),
			o.Text, int64(o.Stamp.HLC), o.Stamp.Replica,
			workspace, o.Entity,
			int64(o.Stamp.HLC), o.Stamp.Replica)
	case opTombstone:
		exec(t, db, TombstoneUpdate("notes", "deleted"),
			o.Deleted, int64(o.Stamp.HLC), o.Stamp.Replica,
			workspace, o.Entity,
			int64(o.Stamp.HLC), o.Deleted, o.Stamp.Replica)
	case opCount:
		pos, neg := o.Delta, int64(0)
		if pos < 0 {
			pos, neg = 0, -o.Delta
		}
		exec(t, db, CounterAdd("notes_views"),
			workspace, o.Entity, o.Stamp.Replica, pos, neg)
	case opSetAdd:
		exec(t, db, SetAdd("notes_tags"),
			workspace, o.Entity, o.Element, o.Tag, int64(o.Stamp.HLC))
	case opSetRemove:
		for _, tag := range o.Tags {
			exec(t, db, SetRemove("notes_tags"),
				workspace, o.Entity, o.Element, tag, int64(o.Stamp.HLC))
		}
	default:
		t.Fatalf("unknown op kind %d", o.Kind)
	}
}

func exec(t testing.TB, db execer, stmt string, args ...any) {
	t.Helper()
	if _, err := db.Exec(stmt, args...); err != nil {
		t.Fatalf("exec %s: %v", stmt, err)
	}
}

// ── state capture ───────────────────────────────────────────────────────────

// dump renders every replicated table in a fixed order. Two replicas agree if
// and only if their dumps are identical strings, which is the fingerprint
// DESIGN.md §13.3's convergence assertion compares — write model only, no
// projections.
func dump(t testing.TB, db *sql.DB) string {
	t.Helper()
	var b strings.Builder
	dumpQuery(t, &b, db, "SELECT hex(id), title, title_hlc, hex(COALESCE(title_rep,X'')), body, body_hlc, hex(COALESCE(body_rep,X'')), deleted, deleted_hlc, hex(COALESCE(deleted_rep,X'')) FROM notes ORDER BY id")
	dumpQuery(t, &b, db, "SELECT hex(id), element, hex(tag), removed, hlc FROM notes_tags ORDER BY id, element, tag")
	dumpQuery(t, &b, db, "SELECT hex(id), hex(replica_id), pos, neg FROM notes_views ORDER BY id, replica_id")
	return b.String()
}

func dumpQuery(t testing.TB, b *strings.Builder, db *sql.DB, q string) {
	t.Helper()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("query %s: %v", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatalf("columns: %v", err)
	}
	for rows.Next() {
		cells := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range cells {
			ptrs[i] = &cells[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatalf("scan: %v", err)
		}
		parts := make([]string, len(cells))
		for i, c := range cells {
			parts[i] = fmt.Sprintf("%v", c)
		}
		fmt.Fprintf(b, "%s\n", strings.Join(parts, "|"))
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	b.WriteString("--\n")
}

// liveTags returns the elements currently in the set for one entity: an element
// is present if any of its add-tags is unremoved (DESIGN.md §6.2's partial
// index is over exactly this predicate).
func liveTags(t testing.TB, db *sql.DB, id local.ID) []string {
	t.Helper()
	rows, err := db.Query(
		"SELECT DISTINCT element FROM notes_tags WHERE workspace_id = ? AND id = ? AND removed = 0 ORDER BY element",
		workspace, id)
	if err != nil {
		t.Fatalf("liveTags: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var e string
		if err := rows.Scan(&e); err != nil {
			t.Fatalf("liveTags scan: %v", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("liveTags rows: %v", err)
	}
	sort.Strings(out)
	return out
}

// counterValue reads a PN-counter the way DESIGN.md §6.2's generated view does.
func counterValue(t testing.TB, db *sql.DB, id local.ID) int64 {
	t.Helper()
	var v int64
	err := db.QueryRow(
		"SELECT COALESCE(SUM(pos)-SUM(neg),0) FROM notes_views WHERE workspace_id = ? AND id = ?",
		workspace, id).Scan(&v)
	if err != nil {
		t.Fatalf("counterValue: %v", err)
	}
	return v
}

func readTitle(t testing.TB, db *sql.DB, id local.ID) (string, int64) {
	t.Helper()
	var s string
	var h int64
	err := db.QueryRow("SELECT title, title_hlc FROM notes WHERE workspace_id = ? AND id = ?",
		workspace, id).Scan(&s, &h)
	if err != nil {
		t.Fatalf("readTitle: %v", err)
	}
	return s, h
}

func readDeleted(t testing.TB, db *sql.DB, id local.ID) bool {
	t.Helper()
	var d bool
	err := db.QueryRow("SELECT deleted FROM notes WHERE workspace_id = ? AND id = ?",
		workspace, id).Scan(&d)
	if err != nil {
		t.Fatalf("readDeleted: %v", err)
	}
	return d
}

// ── deterministic test values ───────────────────────────────────────────────

// rep builds a replica id whose byte order is its argument's order, so a test
// asserting "the greater replica id wins" can name the winner by number.
func rep(n byte) local.ReplicaID {
	var r [32]byte
	for i := range r {
		r[i] = n
	}
	return local.ReplicaID(r)
}

// opID builds an op id the same way.
func opID(n byte) local.OpID {
	var o [32]byte
	for i := range o {
		o[i] = n
	}
	return local.OpID(o)
}

// uniqueOpID builds a distinct op id per index, standing in for the content
// hash a real operation carries (DESIGN.md §7.1).
func uniqueOpID(n int) local.OpID {
	var o [32]byte
	binary.BigEndian.PutUint64(o[24:], uint64(n)+1)
	return local.OpID(o)
}

// entity builds a stable entity id from a small integer.
func entity(n byte) local.ID {
	var id local.ID
	id[15] = n
	id[0] = 1
	return id
}

// tag builds a stable add-tag.
func tag(n uint16) local.ID {
	var id local.ID
	id[14] = byte(n >> 8)
	id[15] = byte(n)
	id[0] = 2
	return id
}
