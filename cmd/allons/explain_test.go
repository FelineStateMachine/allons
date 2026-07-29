package main

import (
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// DESIGN.md §17 shows this output verbatim, so the test compares against the
// design document rather than against whatever the code happens to print. If
// the two ever disagree, one of them is wrong and this is where it surfaces.
const designExplainOutput = `  suggested  orset
  why        []string — concurrent additions from two devices both survive
  instead    lww replaces the whole slice; the later write wins and the
             other device's additions are lost
  also       counter (numeric totals), tombstone (soft delete)
`

func TestExplainMatchesTheDesignDocument(t *testing.T) {
	t.Parallel()
	a := adviseKind(local.Field{Name: "Tags", Kind: local.KindORSet, GoType: "[]string", Elem: "string"})
	got := renderKV([]kv{
		{"suggested", string(a.Suggested)},
		{"why", a.Why},
		{"instead", a.Instead},
		{"also", a.Also},
	})
	if got != designExplainOutput {
		t.Errorf("output drifted from DESIGN.md §17\n got:\n%s\nwant:\n%s", got, designExplainOutput)
	}
}

// Every kind a field can carry gets a suggestion, a reason, and an alternative
// whose cost is named concretely.
func TestExplainCoversEveryKind(t *testing.T) {
	t.Parallel()
	cases := []struct {
		field local.Field
		want  local.Kind
	}{
		{local.Field{Name: "ID", Kind: local.KindID, GoType: "local.ID"}, local.KindID},
		{local.Field{Name: "Title", Kind: local.KindLWW, GoType: "string"}, local.KindLWW},
		{local.Field{Name: "Tags", Kind: local.KindORSet, GoType: "[]string"}, local.KindORSet},
		{local.Field{Name: "Views", Kind: local.KindCounter, GoType: "int64"}, local.KindCounter},
		{local.Field{Name: "Deleted", Kind: local.KindTombstone, GoType: "bool"}, local.KindTombstone},
		{local.Field{Name: "Cover", Kind: local.KindBlob, GoType: "local.Blob"}, local.KindBlob},
		{local.Field{Name: "Shape", Kind: local.KindCustom, GoType: "string"}, local.KindCustom},
		{local.Field{Name: "CreatedAt", Kind: local.KindCreated, GoType: "local.HLC"}, local.KindCreated},
		{local.Field{Name: "UpdatedAt", Kind: local.KindUpdated, GoType: "local.HLC"}, local.KindUpdated},
	}
	for _, tc := range cases {
		t.Run(string(tc.want), func(t *testing.T) {
			a := adviseKind(tc.field)
			if a.Suggested != tc.want {
				t.Errorf("suggested %s, want %s", a.Suggested, tc.want)
			}
			if !strings.HasPrefix(a.Why, tc.field.GoType) {
				t.Errorf("why does not open with the Go type: %q", a.Why)
			}
			if a.Instead == "" || a.Also == "" {
				t.Errorf("incomplete advice: %+v", a)
			}
			// The alternative must name a loss, not a rule. Every one of these
			// words describes something happening to a user's data.
			if !containsAny(a.Instead, "lost", "gone", "dropped", "replaced", "resolve to nothing",
				"discards", "reorders", "disagree", "syncs", "report", "renders") {
				t.Errorf("`instead` names no concrete loss: %q", a.Instead)
			}
		})
	}
}

// The suggestion comes from the Go type: a bool declared as an ordinary flag
// is not silently promoted to a tombstone, and a slice is a set whatever the
// author tagged it.
func TestSuggestionFollowsTheGoType(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		field local.Field
		want  local.Kind
	}{
		{"a slice is a set even when tagged lww", local.Field{Kind: local.KindLWW, GoType: "[]string"}, local.KindORSet},
		{"an id is an id", local.Field{Kind: local.KindLWW, GoType: "local.ID"}, local.KindID},
		{"a blob is a blob", local.Field{Kind: local.KindLWW, GoType: "local.Blob"}, local.KindBlob},
		{"a plain bool is a register", local.Field{Kind: local.KindLWW, GoType: "bool"}, local.KindLWW},
		{"a plain number is a register", local.Field{Kind: local.KindLWW, GoType: "int64"}, local.KindLWW},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := suggestKind(tc.field); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestWrapCountsRunesNotBytes(t *testing.T) {
	t.Parallel()
	// The em dash is three bytes and one column. Wrapping on byte length would
	// break these lines two characters early, which is invisible until the
	// output is diffed against DESIGN.md.
	lines := wrap("aaa — bbb ccc", 11)
	if len(lines) != 2 || lines[0] != "aaa — bbb" {
		t.Errorf("wrapped as %q", lines)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
