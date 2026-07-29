package main

import (
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/internal/codegen"
	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/wire"
)

// `allons protocol-check` explains each change rather than merely classifying
// it: which field, why it lands where it does, and what to do instead
// (DESIGN.md §6.4). A bare "FORBIDDEN" tells a developer they are stuck; the
// reason and the alternative tell them what to type next.

// severityColumn is the width of the classification column. It fits
// "requires-bump", the longest of the three.
const severityColumn = 13

// reasonWrap is the column the explanation wraps at.
const reasonWrap = 92

func cmdProtocolCheck(e *env, args []string) int {
	c := newFlags(e, "protocol-check")
	var vocabulary bool
	c.BoolVar(&vocabulary, "vocabulary", false, "print the frozen wire vocabulary and exit")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	// The vocabulary is a property of the framework, not of a project, so this
	// answers without needing one — it is the reference an author checks before
	// naming a table, and being unable to run it outside a project would defeat
	// that.
	if vocabulary {
		return printVocabulary(u)
	}

	proj, err := c.project(e)
	if err != nil {
		return u.failWith(err, exitCodeFor(err))
	}
	changes, err := codegen.ProtocolCheck(proj.Root)
	if err != nil {
		return u.fail(err)
	}

	forbidden := 0
	for _, ch := range changes {
		if ch.Severity == codegen.Forbidden {
			forbidden++
		}
	}

	if u.asJSON {
		code := exitOK
		if forbidden > 0 {
			code = exitFailed
		}
		u.emit("protocol_check", map[string]any{
			"changes": changeFields(changes), "forbidden": forbidden, "exit": code,
		})
		return code
	}

	if len(changes) == 0 {
		u.note("compatible", nil, "no schema changes since the last sealed migration")
		return exitOK
	}
	fmt.Fprint(u.out, renderChanges(changes))
	if forbidden == 0 {
		return exitOK
	}
	// A forbidden change is the checked condition failing, not a broken
	// project: the schema parses, and the answer is no.
	fmt.Fprintln(u.err, strings.Join([]string{
		"protocol check failed", plural(forbidden, "forbidden change"),
	}, sep))
	return exitFailed
}

// printVocabulary lists the wire strings frozen at v0.1.0, marking which ones
// this build actually reduces and which milestone brings the rest.
//
// The unimplemented ones matter more than the implemented ones, which is why
// they are not hidden. A kind that is frozen but not yet reduced is quarantined
// on arrival (DESIGN.md §10.2) — it verifies and forwards, so the mesh carries
// it, and nothing applies it. Knowing that is the difference between "the peer
// is broken" and "the peer is older than this feature".
func printVocabulary(u *ui) int {
	kinds := local.FrameworkVocabulary()

	if u.asJSON {
		rows := make([]map[string]any, 0, len(kinds))
		for _, k := range kinds {
			rows = append(rows, map[string]any{
				"kind": k.Kind, "implemented": k.Implemented, "milestone": k.Milestone,
			})
		}
		u.emit("vocabulary", map[string]any{
			"kinds":      rows,
			"features":   wire.Features,
			"verbs":      local.DomainVerbs,
			"reserved":   local.ReservedNamespaces(),
			"exit":       exitOK,
			"frozen_at":  local.VocabularyFrozenAt,
			"max_kind":   local.MaxKindLen,
			"replica":    wire.ReplicaClassFull,
			"kind_count": len(kinds),
		})
		return exitOK
	}

	width := 0
	for _, k := range kinds {
		if len(k.Kind) > width {
			width = len(k.Kind)
		}
	}
	fmt.Fprintf(u.out, "framework operation kinds  (frozen at %s)\n\n", local.VocabularyFrozenAt)
	for _, k := range kinds {
		status := "reduced"
		if !k.Implemented {
			status = "quarantined until " + k.Milestone
		}
		fmt.Fprintf(u.out, "  %-*s  %s\n", width, k.Kind, status)
	}
	fmt.Fprintf(u.out, "\napplication kinds          <table>.{%s}\n",
		strings.Join(local.DomainVerbs, ","))
	fmt.Fprintf(u.out, "reserved namespaces        %s\n",
		strings.Join(local.ReservedNamespaces(), ", "))
	fmt.Fprintf(u.out, "negotiable features        %s\n", strings.Join(wire.Features, ", "))
	fmt.Fprintf(u.out, "replica class              %s\n", wire.ReplicaClassFull)
	fmt.Fprintf(u.out, "kind length limit          %d bytes\n", local.MaxKindLen)
	return exitOK
}

// renderChanges lays out the three-column table from DESIGN.md §6.4: what
// changed, how it classifies, and why — with the suggested alternative folded
// into the explanation, because a reason without an alternative is a dead end.
func renderChanges(changes []codegen.Change) string {
	width := 0
	for _, ch := range changes {
		if n := len(ch.Target + " " + ch.Detail); n > width {
			width = n
		}
	}
	indent := 2 + width + 2 + severityColumn + 3
	var b strings.Builder
	for _, ch := range changes {
		reason := ch.Reason
		if ch.Suggest != "" {
			reason = strings.TrimRight(reason, ".") + ". " + ch.Suggest
		}
		lines := wrap(reason, max(reasonWrap-indent, 24))
		fmt.Fprintf(&b, "  %-*s  %-*s   %s\n",
			width, ch.Target+" "+ch.Detail, severityColumn, severityLabel(ch.Severity), lines[0])
		for _, cont := range lines[1:] {
			fmt.Fprintf(&b, "%s%s\n", strings.Repeat(" ", indent), cont)
		}
	}
	return b.String()
}

// severityLabel uppercases the one classification a developer must not skim
// past. Compatible and requires-bump are information; forbidden is a stop.
func severityLabel(s codegen.Severity) string {
	if s == codegen.Forbidden {
		return strings.ToUpper(string(s))
	}
	return string(s)
}
