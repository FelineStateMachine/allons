package codegen_test

import (
	"context"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// The incremental refresh must seek rather than scan.
//
// This is the one claim in `tag_facets`'s comments that timing alone cannot make:
// `docs/deferred.md`'s entry on a refresh having no workspace identifier records
// that an index led by `workspace_id` buys nothing measurable, that the first
// attempt to index this path reported "indexes do not help", and that the error was
// found by reading the query plan rather than by trusting the clock. So the plan is
// what this test reads.
//
// The assertion is that no statement on the incremental path scans notes_tags,
// which is weaker than naming the index on purpose: SQLite is free to choose
// differently between versions, and the property that matters is that the cost
// follows the changed set rather than the table.
func TestTheIncrementalRefreshSeeksTheElementTable(t *testing.T) {
	t.Parallel()
	ws, _ := workspace(t)

	tagWorkload(t, ws)

	for _, q := range []struct {
		name  string
		query string
		args  []any
	}{{
		"the changed notes' current memberships",
		`SELECT DISTINCT t.workspace_id, t.id, t.element
		   FROM notes_tags t
		   JOIN notes n ON n.workspace_id = t.workspace_id AND n.id = t.id
		  WHERE t.removed = 0 AND n.deleted = 0 AND t.id IN (?, ?)`,
		[]any{local.ID{1}, local.ID{2}},
	}, {
		"the changed notes' recorded memberships",
		`SELECT workspace_id, id, tag FROM tag_facets_members WHERE id IN (?, ?)`,
		[]any{local.ID{1}, local.ID{2}},
	}} {
		plan := queryPlan(t, ws, q.query, q.args...)
		if strings.Contains(plan, "SCAN notes_tags") || strings.Contains(plan, "SCAN tag_facets_members") {
			t.Errorf("%s scans a table that grows one row per operation:\n%s\n"+
				"A covering-index scan is cheaper than a table scan and it is still O(table), "+
				"which is the whole defect this projection's shape exists to remove.", q.name, plan)
		}
		t.Logf("%s:\n%s", q.name, plan)
	}
}

func queryPlan(t *testing.T, ws *local.Workspace, query string, args ...any) string {
	t.Helper()
	rows, err := ws.Read().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain: %v", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, "\n")
}
