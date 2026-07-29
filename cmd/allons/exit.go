package main

// Exit codes are part of the CLI's contract, not an implementation detail.
// An editor or a CI job branches on them without parsing prose, which is half
// of what makes `--json` plus a stable status usable from outside a terminal
// (DESIGN.md §17.2). They live here, in one place, so that adding a command
// cannot quietly invent a fifth meaning.
//
//	0  success
//	1  the checked condition failed — stale generation, a failing test, an
//	   incompatible schema change. The command ran; the answer is no.
//	2  usage error, or a command that this milestone does not implement yet.
//	3  the project is broken — an unreadable schema directory, a corrupt
//	   lock.json, a migration that was hand-edited into nonsense.
//
// The distinction between 1 and 3 is the one that earns its keep: 1 means
// "fix your change", 3 means "fix your project", and a CI job that retries on
// the wrong one wastes a machine-hour discovering it.
const (
	// exitOK reports that the command did what it was asked to do.
	exitOK = 0
	// exitFailed reports that the condition the command checks is not met.
	exitFailed = 1
	// exitUsage reports a malformed invocation or an unimplemented command.
	exitUsage = 2
	// exitProject reports that the project itself could not be read.
	exitProject = 3
)
