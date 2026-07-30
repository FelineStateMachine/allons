package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/internal/packaging"
	"github.com/FelineStateMachine/allons/local/store"
)

// `allons doctor` is the command a developer runs when something is already
// wrong, which sets the whole bar for its output: every check reports pass, fail,
// or unavailable, and **every failure names the cause and what to type next**
// (DESIGN.md §15.2, §17). A bare FAIL tells a developer they are stuck; the
// reason and the fix tell them what to do. `protocol-check` sets the same
// standard for schema changes and this follows it deliberately.
//
// Three properties are worth stating because they are easy to lose:
//
//   - It runs without a project. DESIGN.md §11.1 makes the same demand of the
//     framework's own routes: `doctor` must work when nothing is open, because
//     that is exactly when it is needed. The project-shaped checks report
//     unavailable rather than refusing to run.
//
//   - Unavailable is not failure. There is no iroh archive in this build and no
//     macOS SDK on Linux; reporting either as FAIL would teach the reader to
//     ignore the report, which is the only way a diagnostic can make things
//     worse.
//
//   - The checklist goes to stdout even when a check fails. It is the command's
//     *result*, not an error message — unlike `check`, which prints one line on
//     success and its failure to stderr.

// doctorTimeout bounds the whole checklist. Each probe is a subprocess or a
// dial, and a diagnostic that can hang is a diagnostic nobody runs twice.
const doctorTimeout = 90 * time.Second

// stateColumn is the width of the verdict column. It fits "unavailable", the
// longest of the three.
const stateColumn = 11

func cmdDoctor(e *env, args []string) int {
	c := newFlags(e, "doctor")
	c.targeting()
	rebuild := c.Bool("rebuild", false, "rebuild materialized state from the op log")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	if *rebuild {
		// Accepted rather than rejected as an unknown flag: DESIGN.md §17
		// documents it, and a developer who read the design document deserves an
		// answer instead of a spelling correction. Rebuilding needs the integrity
		// and snapshot work of ROADMAP 0.6.0.
		return notImplemented(u, "doctor --rebuild", "integrity and rebuild at v0.6.0")
	}

	// A bad -C is a usage error; not being in a project is not. The checks that
	// need a module root report that for themselves.
	dir, _, err := c.workdir(e)
	if err != nil {
		return u.failWith(err, exitCodeFor(err))
	}
	if proj, err := c.project(e); err == nil {
		// `go env` and `go list -m` answer for the module they are run in, so
		// they run at the module root rather than wherever the developer stood.
		dir = proj.Root
	}

	ctx, cancel := context.WithTimeout(context.Background(), doctorTimeout)
	defer cancel()

	plat := packaging.Current()
	goPath, goVer, adv := goToolchain()
	u.detail("platform %s · native module %s", plat, plat.Module())
	if goPath != "" {
		u.detail("go %s at %s", goVer, goPath)
	}

	checks := []packaging.Check{goCheck(goPath, goVer, adv)}
	checks = append(checks, packaging.Diagnose(ctx, packaging.Options{Dir: dir, Go: goPath})...)
	checks = append(checks, databaseCheck(ctx, c, e))

	return reportChecks(u, checks, plat)
}

// goCheck turns the shared toolchain probe into a checklist row. It is first
// because every check after it asks the toolchain something.
func goCheck(path, version string, adv *advice) packaging.Check {
	const name = "go"
	if adv != nil {
		return packaging.Check{Name: name, State: packaging.Fail, Cause: adv.Cause, Action: adv.Action}
	}
	return packaging.Check{Name: name, State: packaging.Pass, Detail: "go " + version + " · " + path}
}

// databaseCheck runs the cheap corruption check DESIGN.md §16.3 puts at every
// startup, against whatever database §17.1's targeting resolves to.
//
// quick_check rather than the full integrity_check: this is the affordable one,
// and `doctor` should stay runnable in the middle of debugging something else. It
// skips the cross-page index checks, so a clean result is not a proof — which is
// why the detail line says which check ran.
func databaseCheck(ctx context.Context, c *cmdFlags, e *env) packaging.Check {
	const name = "database"

	tgt, err := resolveTarget(c, e)
	if err != nil {
		// Outside a project, or two replicas and no --replica. Both are honest
		// reasons there is no single database to check, and neither is a fault.
		return packaging.Check{Name: name, State: packaging.Unavailable, Cause: firstLine(err.Error())}
	}
	paths, err := findDevDatabases(tgt.DataDir)
	if err != nil {
		return packaging.Check{Name: name, State: packaging.Fail,
			Cause:  fmt.Sprintf("cannot list databases under %s: %s", tgt.DataDir, firstLine(err.Error())),
			Action: "Check the directory's permissions, or name another with `--data-dir`.",
		}
	}
	if len(paths) == 0 {
		return packaging.Check{Name: name, State: packaging.Unavailable,
			Cause: "no workspace database under " + tgt.DataDir + " yet — `allons dev` creates one",
		}
	}

	for _, p := range paths {
		if res := quickCheck(ctx, name, p); res.State != packaging.Pass {
			return res
		}
	}
	return packaging.Check{Name: name, State: packaging.Pass,
		Detail: plural(len(paths), "database") + " · quick_check clean · " + tgt.DataDir,
	}
}

// quickCheck opens one database read-only-ish and runs PRAGMA quick_check.
func quickCheck(ctx context.Context, name, path string) packaging.Check {
	// The recovery path, not the repair path: §16.3 rebuilds materialized state
	// from the op log, and that arrives with ROADMAP 0.6.0. Until then the honest
	// remedies are the backup beside the file and a resync from a peer.
	const action = "Restore the backup beside it (`app.db.prev`) or re-pair this replica. " +
		"`allons doctor --rebuild` reconstructs materialized state from the op log and arrives at v0.6.0."

	db, err := store.Open(ctx, store.Options{Path: path})
	if err != nil {
		return packaging.Check{Name: name, State: packaging.Fail,
			Cause: fmt.Sprintf("cannot open %s: %s", path, firstLine(err.Error())), Action: action}
	}
	defer db.Close(context.WithoutCancel(ctx))

	if err := db.QuickCheck(ctx); err != nil {
		return packaging.Check{Name: name, State: packaging.Fail,
			Cause: firstLine(err.Error()), Action: action}
	}
	return packaging.Check{Name: name, State: packaging.Pass}
}

// ── output ──────────────────────────────────────────────────────────────────

// reportChecks prints the checklist and returns the exit code.
//
// Only a failure moves the exit code. An unavailable check must not: a Linux
// machine with a perfect toolchain would then exit non-zero for having no Xcode
// SDK, and a CI job that gates on `doctor` would be unusable on the platform it
// runs on.
func reportChecks(u *ui, checks []packaging.Check, plat packaging.Platform) int {
	passed, failed, unavailable := packaging.Tally(checks)
	code := exitOK
	if failed > 0 {
		code = exitFailed
	}

	if u.asJSON {
		u.emit("doctor", map[string]any{
			"ok": failed == 0, "exit": code, "platform": plat.String(),
			"checks": checks, "passed": passed, "failed": failed, "unavailable": unavailable,
		})
		return code
	}

	fmt.Fprint(u.out, renderChecks(checks))
	summary := []string{"doctor", plural(passed, "check") + " passed"}
	if unavailable > 0 {
		summary = append(summary, plural(unavailable, "check")+" unavailable")
	}
	if failed == 0 {
		fmt.Fprintln(u.out, strings.Join(summary, sep))
		return code
	}
	// The failing names go to stderr, so a script that captures stdout keeps the
	// full checklist and still sees the verdict where errors belong.
	fmt.Fprintln(u.err, strings.Join([]string{"doctor failed", strings.Join(failedNames(checks), " ")}, sep))
	return code
}

// renderChecks lays out one row per check: name, verdict, and the evidence or the
// diagnosis. Passing rows carry their evidence rather than a bare tick — the SDK
// version and the negotiated path are the two things a bug report always lacks.
func renderChecks(checks []packaging.Check) string {
	width := 0
	for _, c := range checks {
		if len(c.Name) > width {
			width = len(c.Name)
		}
	}
	indent := 2 + width + 2 + stateColumn + 2
	var b strings.Builder
	for _, c := range checks {
		lines := wrap(explain(c), max(reasonWrap-indent, 32))
		fmt.Fprintf(&b, "  %-*s  %-*s  %s\n", width, c.Name, stateColumn, verdict(c.State), lines[0])
		for _, cont := range lines[1:] {
			fmt.Fprintf(&b, "%s%s\n", strings.Repeat(" ", indent), cont)
		}
	}
	return b.String()
}

// explain renders a check's one sentence: the evidence when it passed, and the
// cause folded into the fix when it did not.
//
// Folded rather than stacked, matching `protocol-check`: a reason without an
// alternative is a dead end, so the two always appear together and the imperative
// verb marks where the diagnosis ends and the instruction begins.
func explain(c packaging.Check) string {
	if c.Action == "" {
		if c.Detail != "" {
			return c.Detail
		}
		return c.Cause
	}
	return strings.TrimRight(c.Cause, ".") + ". " + c.Action
}

// verdict uppercases the one state a reader must not skim past, exactly as
// `protocol-check` uppercases FORBIDDEN. Pass and unavailable are information;
// fail is a stop.
func verdict(s packaging.State) string {
	if s == packaging.Fail {
		return strings.ToUpper(string(s))
	}
	return string(s)
}

// failedNames lists the checks that failed, for the summary line.
func failedNames(checks []packaging.Check) []string {
	var out []string
	for _, c := range checks {
		if c.State == packaging.Fail {
			out = append(out, c.Name)
		}
	}
	return out
}

// firstLine keeps a multi-line error readable inside a one-sentence cause. A
// usageError carries its action on a second line, and that action is the CLI's to
// place rather than to inline.
func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}
