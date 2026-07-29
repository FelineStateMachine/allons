package main

import (
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/local"
)

// `allons schema explain <field>` answers the one question that is expensive
// to get wrong: which CRDT kind fits, and what the alternatives cost
// (DESIGN.md §17). Changing a field's kind after release is a versioned
// migration of everyone's data and the generator refuses it, so the cost of
// the wrong choice is paid months later by someone else.
//
// The `instead` clause names the concrete data loss rather than a generality.
// "lww is not appropriate for sets" teaches nothing; "the later write wins and
// the other device's additions are lost" is a thing a developer can picture
// happening to a user.

// kindAdvice is the four-line answer.
type kindAdvice struct {
	// Suggested is the kind the field's Go type calls for.
	Suggested local.Kind
	// Why is one clause, opening with the Go type that drove the suggestion.
	Why string
	// Instead names what the most tempting alternative would actually lose.
	Instead string
	// Also lists the other kinds worth knowing about for this shape of field.
	Also string
}

// adviseKind derives the suggestion from the field's Go type. Where a type
// admits more than one kind — bool is both a flag and a tombstone, int64 is
// both a value and a counter — the declared tag disambiguates and the other
// reading moves into Instead.
func adviseKind(f local.Field) kindAdvice {
	switch suggestKind(f) {
	case local.KindID:
		return kindAdvice{
			Suggested: local.KindID,
			Why:       f.GoType + " — the primary key, assigned once by the operation that creates the entity",
			Instead: "lww makes the key itself mergeable; two devices editing the same entity would " +
				"race to rename it, and every reference to the old value would resolve to nothing",
			Also: "nothing — a model has exactly one id field",
		}
	case local.KindORSet:
		return kindAdvice{
			Suggested: local.KindORSet,
			Why:       f.GoType + " — concurrent additions from two devices both survive",
			Instead: "lww replaces the whole slice; the later write wins and the " +
				"other device's additions are lost",
			Also: "counter (numeric totals), tombstone (soft delete)",
		}
	case local.KindCounter:
		return kindAdvice{
			Suggested: local.KindCounter,
			Why:       f.GoType + " — increments commute, so two devices adding to the same total both count",
			Instead: "lww stores the total itself; two devices each recording +1 while offline " +
				"converge on +1, and one of the increments is gone",
			Also: "lww (a number you set rather than accumulate)",
		}
	case local.KindTombstone:
		return kindAdvice{
			Suggested: local.KindTombstone,
			Why:       f.GoType + " — a soft delete, merged as last-writer-wins with delete taking an exact tie",
			Instead: "removing the row outright discards the merge; a peer that edited it while " +
				"offline re-creates the entity carrying only its own changes, and every other " +
				"device's edits to it are gone",
			Also: "lww (an ordinary flag), orset (membership rather than a flag)",
		}
	case local.KindBlob:
		return kindAdvice{
			Suggested: local.KindBlob,
			Why:       f.GoType + " — the attachment is addressed by content hash, and only the hash replicates",
			Instead: "lww on the bytes puts the whole file in every operation; a 3 MB image becomes " +
				"a 3 MB op that every peer must accept before anything else syncs",
			Also: "lww (a path or URL your application resolves itself)",
		}
	case local.KindCreated:
		return kindAdvice{
			Suggested: local.KindCreated,
			Why:       f.GoType + " — set once, from the clock of the operation that created the entity",
			Instead: "lww lets a later write move the creation time, so an \"oldest first\" list " +
				"silently reorders itself after an unrelated edit",
			Also: "updated (the newest operation's clock)",
		}
	case local.KindUpdated:
		return kindAdvice{
			Suggested: local.KindUpdated,
			Why:       f.GoType + " — the maximum clock of every operation applied to the entity",
			Instead: "lww stores whatever the caller passes, so two devices disagree about which " +
				"edit was last and the same list sorts differently on each of them",
			Also: "created (the creating operation's clock)",
		}
	case local.KindCustom:
		return kindAdvice{
			Suggested: local.KindCustom,
			Why:       f.GoType + " — merged by a hand-written reducer declared with +allons:op",
			Instead: "lww takes the later write whole, so whatever structure the value encodes is " +
				"replaced rather than merged and one device's contribution is dropped",
			Also: "orset (set semantics), counter (numeric totals)",
		}
	default:
		return lwwAdvice(f)
	}
}

// lwwAdvice is the register case, whose most tempting alternative depends on
// what the scalar is: a set for a string, a counter for a number, a hard
// delete for a flag.
func lwwAdvice(f local.Field) kindAdvice {
	a := kindAdvice{
		Suggested: local.KindLWW,
		Why:       f.GoType + " — a scalar holds one value, and the later of two writes should win",
		Instead: "orset keeps every concurrent value, so a field edited on two devices renders " +
			"as two values rather than as the newer one",
		Also: "custom (a hand-written merge), tombstone (soft delete)",
	}
	switch {
	case isNumeric(f.GoType):
		a.Instead = "counter accumulates increments instead of storing a value, so a number you " +
			"assign would report how many times it was assigned"
		a.Also = "counter (running totals), custom (a hand-written merge)"
	case f.GoType == "bool":
		a.Why = f.GoType + " — a flag holds one value, and the later of two writes should win"
		a.Instead = "a hard delete in place of a flag discards the merge; a device that edited " +
			"the entity while offline brings it back carrying only its own changes"
		a.Also = "tombstone (soft delete, where delete wins a tie)"
	}
	return a
}

// suggestKind maps a Go type to the kind it calls for. The declared tag only
// breaks ties the type genuinely leaves open — a bool that is a tombstone, an
// int64 that is a counter, an HLC that is created rather than updated — so the
// suggestion still comes from the type rather than echoing the author back.
func suggestKind(f local.Field) local.Kind {
	switch {
	case f.GoType == "local.ID":
		return local.KindID
	case f.GoType == "local.Blob":
		return local.KindBlob
	case strings.HasPrefix(f.GoType, "[]"):
		return local.KindORSet
	case f.GoType == "local.HLC":
		if f.Kind == local.KindCreated {
			return local.KindCreated
		}
		return local.KindUpdated
	case f.Kind == local.KindCustom:
		return local.KindCustom
	case f.GoType == "bool" && f.Kind == local.KindTombstone:
		return local.KindTombstone
	case isNumeric(f.GoType) && f.Kind == local.KindCounter:
		return local.KindCounter
	default:
		return local.KindLWW
	}
}

// isNumeric reports whether a Go type is one a counter could accumulate.
func isNumeric(goType string) bool {
	switch goType {
	case "int", "int8", "int16", "int32", "int64",
		"uint", "uint8", "uint16", "uint32", "uint64",
		"float32", "float64":
		return true
	}
	return false
}

// ── rendering ───────────────────────────────────────────────────────────────

// kvWidth is the width of a key column in an aligned block. It is the length
// of "suggested", the longest label in DESIGN.md §17's rendering of
// `schema explain`, and every other block in the CLI matches it so that two
// commands' output stack without re-aligning.
const kvWidth = 9

// kvWrap is the column an aligned block wraps at.
const kvWrap = 76

// kv is one label and its value.
type kv struct {
	Key   string
	Value string
}

// renderKV lays out an aligned block: two spaces, the label padded to the
// widest key, two spaces, then the value wrapped with its continuation lines
// under the value column.
func renderKV(rows []kv) string {
	width := kvWidth
	for _, r := range rows {
		if len(r.Key) > width {
			width = len(r.Key)
		}
	}
	indent := 2 + width + 2
	var b strings.Builder
	for _, r := range rows {
		lines := wrap(r.Value, kvWrap-indent)
		fmt.Fprintf(&b, "  %-*s  %s\n", width, r.Key, lines[0])
		for _, cont := range lines[1:] {
			fmt.Fprintf(&b, "%s%s\n", strings.Repeat(" ", indent), cont)
		}
	}
	return b.String()
}

// wrap greedily breaks s at spaces to at most width columns. It always
// returns at least one line, so callers never index into an empty slice.
func wrap(s string, width int) []string {
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{""}
	}
	lines := []string{words[0]}
	for _, w := range words[1:] {
		last := len(lines) - 1
		// Measured in runes: an em dash is one column and three bytes, and
		// wrapping on byte length would break these lines early.
		if len([]rune(lines[last]))+1+len([]rune(w)) <= width {
			lines[last] += " " + w
			continue
		}
		lines = append(lines, w)
	}
	return lines
}
