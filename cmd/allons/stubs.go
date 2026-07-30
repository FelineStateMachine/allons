package main

import "fmt"

// DESIGN.md §17 documents a larger command surface than milestone 0.0.1
// implements. Every documented verb is present here and exits 2 naming the
// milestone that brings it, because a silent "unknown command" for something
// the design document describes reads as "you typed it wrong" — and a
// developer who believes that goes looking in the wrong place.
//
// The attribution is the roadmap's, not a guess: each entry names the
// milestone whose work the command depends on.

// pending is one documented-but-unimplemented command.
type pending struct {
	// Name is the verb as DESIGN.md §17 spells it.
	Name string
	// Summary is the one-line description in the command list.
	Summary string
	// Arrives is the clause completing "it arrives with …".
	Arrives string
}

// pendingCommands is the whole set, in DESIGN.md §17's order.
func pendingCommands() []pending {
	return []pending{
		{
			Name:    "inspect",
			Summary: "endpoint, peers, heads, pending, conflicts",
			// The panels inspect replication state, and there is no
			// replication until the transport lands (ROADMAP 0.1-f).
			Arrives: "the inspector at v0.1.0",
		},
		{
			Name:    "test",
			Summary: "go test plus a generated convergence smoke test",
			// The smoke test is a convergence check, which needs the
			// simulated network and the deterministic scheduler (ROADMAP 0.0.4).
			Arrives: "the simulation harness at v0.0.4",
		},
		{
			Name:    "build",
			Summary: "generate-check, then a local binary",
			// Not 0.1-c, which is now done. ROADMAP's 0.1-c is "per-platform Go
			// modules, checksums, `doctor` loopback dial" and names neither verb;
			// what it delivered is the packaging *machinery* these two will use
			// (`internal/packaging`, and `allons doctor` to verify it).
			//
			// Both verbs need the per-platform modules actually published to be
			// worth anything — `build` links the native archive and `package`
			// cross-compiles a matrix of them — and publishing is `release`, at
			// v1.0.0. A stub that promised them at v0.1.0 was going to come due
			// with nothing behind it.
			Arrives: "published per-platform modules at v1.0.0",
		},
		{
			Name:    "package",
			Summary: "cross-compile the matrix into tarballs and SHA256SUMS",
			Arrives: "published per-platform modules at v1.0.0",
		},
		{
			Name:    "release",
			Summary: "package, publish artifacts, and PR the Homebrew tap",
			// Distribution is explicitly out of scope for 0.1.0 and lands
			// with the tap at first launch (ROADMAP v1.0.0).
			Arrives: "the Homebrew tap at v1.0.0",
		},
		{
			Name:    "explain",
			Summary: "the correlation chain for a request id or an op id",
			// The chain runs from repository call to acking peers, so it needs
			// both the op log and the inspector (DESIGN.md §14.5).
			Arrives: "the inspector correlation chain at v0.1.0",
		},
		{
			Name:    "compact",
			Summary: "epoch floor, blockers, reclaimable bytes, retirement",
			// Snapshots, epochs, and compaction are one milestone because
			// partial compaction can lose data (ROADMAP 0.5.0).
			Arrives: "snapshots and epochs at v0.5.0",
		},
	}
}

// stubs turns the pending set into dispatchable commands.
func stubs() []*command {
	var out []*command
	for _, p := range pendingCommands() {
		out = append(out, &command{
			Name:    p.Name,
			Summary: p.Summary + " (not yet — " + p.Arrives + ")",
			Run: func(e *env, args []string) int {
				// The flags are scanned rather than parsed. A command that does
				// not exist has no flag set to validate against, and rejecting
				// `--rebuild` as unknown would answer the wrong question — but
				// an editor still needs the refusal in the form it can read.
				u := &ui{out: e.Out, err: e.Err, asJSON: hasFlag(args, "json")}
				return notImplemented(u, p.Name, p.Arrives)
			},
		})
	}
	return out
}

// notImplemented prints the honest refusal and returns the usage code. It is
// exported to the rest of the package because subcommands — `schema rebase`,
// `new --templ` — need the same sentence without being top-level verbs.
func notImplemented(u *ui, what, arrives string) int {
	msg := fmt.Sprintf("allons %s is not implemented yet — it arrives with %s", what, arrives)
	if u.asJSON {
		u.emit("not_implemented", map[string]any{
			"command": what, "arrives": arrives, "message": msg, "exit": exitUsage,
		})
		return exitUsage
	}
	fmt.Fprintln(u.err, msg)
	return exitUsage
}

// hasFlag reports whether args carries a boolean flag by name, in either the
// one-dash or two-dash spelling.
func hasFlag(args []string, name string) bool {
	for _, a := range args {
		switch a {
		case "-" + name, "--" + name, "-" + name + "=true", "--" + name + "=true":
			return true
		}
	}
	return false
}
