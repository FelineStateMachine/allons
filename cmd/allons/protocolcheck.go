package main

import (
	"fmt"
	"strings"

	"github.com/FelineStateMachine/allons/internal/codegen"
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
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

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
