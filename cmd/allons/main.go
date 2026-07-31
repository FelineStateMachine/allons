// Command allons is the framework's command line: scaffolding, code
// generation, the draft-migration workflow, and the dev loop (DESIGN.md §17).
//
// Every command resolves its target the same way (§17.1), prints one
// `·`-joined line when things work (§17.2), and exits with a code from the
// documented set in exit.go. Those three properties are what make it usable
// from an editor and from CI rather than only from a terminal.
package main

import (
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// version is this build's version, for the CLI and for the module a scaffold
// pins (see frameworkVersion).
//
// The `-dev` suffix is doing work: v0.1.0 is not released — Gate B's LAN and NAT
// checks have not run and 0.1-e is not done (ROADMAP) — and the one promise
// v0.1.0 makes is that the wire vocabulary is frozen. A binary that answered
// "0.1.0" would be claiming that promise on behalf of a release nobody has cut.
// It said "0.0.1" through all of 0.0.2 to 0.0.4, which is the opposite mistake
// and just as wrong.
//
// ROADMAP.md's compatibility ladder is the authority on what any version
// promises; this string only says which build you are holding.
const version = "0.1.0-dev"

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr, os.Stdin))
}

// command is one verb. Returning an exit code rather than an error lets a
// command distinguish "the check failed" from "the project is broken" without
// every error type having to carry that knowledge.
type command struct {
	// Name is the verb as typed.
	Name string
	// Summary is the one line `allons` with no arguments prints.
	Summary string
	// Run executes the command. args excludes the verb itself.
	Run func(env *env, args []string) int
}

// env is everything a command needs from the outside world. Threading it
// explicitly rather than reaching for os.Stdout and os.Getwd is what lets the
// tests run every command in-process, in parallel, under -race.
type env struct {
	// Dir is the working directory the command was invoked from.
	Dir string
	// Out and Err are the two streams. Machine-readable output goes to Out.
	Out io.Writer
	Err io.Writer
	// In is where a confirmation is read from. Anything that is not a
	// terminal counts as "nobody to ask", never as consent.
	In io.Reader
	// DirExplicit records that Dir came from -C rather than from the shell.
	// An explicitly named directory is the project root even when it is not a
	// module root, which is how a project nested inside a larger module is
	// reachable at all (DESIGN.md §17.1).
	DirExplicit bool
}

// commands is the dispatch table. Commands DESIGN.md documents but this
// milestone does not implement appear here as stubs that name the milestone
// bringing them: a silent "unknown command" for something the design document
// describes is worse than an honest "not yet" (see stubs.go).
func commands() []*command {
	cmds := []*command{
		{Name: "new", Summary: "scaffold the smallest credible app", Run: cmdNew},
		{Name: "generate", Summary: "run the generator", Run: cmdGenerate},
		{Name: "schema", Summary: "seal, inspect, and explain the data model", Run: cmdSchema},
		{Name: "protocol-check", Summary: "classify each schema change against released peers", Run: cmdProtocolCheck},
		{Name: "check", Summary: "generation freshness, go vet, go test", Run: cmdCheck},
		{Name: "dev", Summary: "regenerate on save and run the app", Run: cmdDev},
		{Name: "doctor", Summary: "toolchain, native libraries, loopback dial, database integrity", Run: cmdDoctor},
		{Name: "inspect", Summary: "endpoint, peers, heads, pending, conflicts", Run: cmdInspect},
		{Name: "explain", Summary: "the correlation chain for a request id or an op id", Run: cmdExplain},
		{Name: "pair", Summary: "check a pairing offer: what it grants, when it expires, whether the device answers", Run: cmdPair},
		{Name: "invite", Summary: "mint an invitation for a stopped replica and print the URL", Run: cmdInvite},
		{Name: "join", Summary: "redeem an invitation into a stopped replica that holds the workspace", Run: cmdJoin},
		{Name: "version", Summary: "print the version", Run: cmdVersion},
	}
	return append(cmds, stubs()...)
}

// run is main without the process exit.
func run(args []string, out, errOut io.Writer, in io.Reader) int {
	dir, err := os.Getwd()
	if err != nil {
		fmt.Fprintf(errOut, "error: cannot determine the working directory: %v\n", err)
		return exitProject
	}
	return runIn(dir, args, out, errOut, in)
}

// runIn dispatches one invocation against an explicit working directory. Tests
// call this rather than chdir'ing the process, so they run in parallel and
// under -race without a shared mutable directory between them.
func runIn(dir string, args []string, out, errOut io.Writer, in io.Reader) int {
	dir, explicit, args, err := applyGlobalDir(dir, args)
	if err != nil {
		fmt.Fprintf(errOut, "error: %s\n", err)
		return exitUsage
	}
	e := &env{Dir: dir, Out: out, Err: errOut, In: in, DirExplicit: explicit}

	if len(args) == 0 {
		usage(out)
		return exitUsage
	}
	switch args[0] {
	case "-h", "--help", "help":
		usage(out)
		return exitOK
	}

	for _, c := range commands() {
		if c.Name == args[0] {
			return c.Run(e, args[1:])
		}
	}
	fmt.Fprintf(errOut, "error: unknown command %q\n", args[0])
	fmt.Fprintln(errOut, "  Run `allons help` for the command list.")
	return exitUsage
}

// usage prints the command list. It goes to stdout because asking for help is
// not an error, and a pager should receive it.
func usage(out io.Writer) {
	fmt.Fprintln(out, "allons — a local-first desktop application framework for Go")
	fmt.Fprintln(out)
	fmt.Fprintln(out, "usage: allons <command> [flags]")
	fmt.Fprintln(out)
	cmds := commands()
	sort.Slice(cmds, func(i, j int) bool { return cmds[i].Name < cmds[j].Name })
	width := 0
	for _, c := range cmds {
		if len(c.Name) > width {
			width = len(c.Name)
		}
	}
	for _, c := range cmds {
		fmt.Fprintf(out, "  %-*s  %s\n", width, c.Name, c.Summary)
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Targeting flags, spelled the same on every command:")
	fmt.Fprintln(out, "  -C <dir> --data-dir --workspace --replica --session --app")
}

// ── -C ──────────────────────────────────────────────────────────────────────

// applyGlobalDir consumes a leading `-C <dir>`, matching `go -C`'s convention:
// change directory first, then resolve everything else normally.
//
// It exists because a project need not be a module root of its own. The
// framework's own examples/notes has schema/, migrations/, gen/, and main.go
// inside a larger module, and without -C there is no way to point a command at
// it. Preferring a schema/ directory over go.mod would be the other fix and is
// worse: `allons generate` run three directories deep would silently target
// whichever schema/ it found first, and DESIGN.md §17.1 forbids exactly that.
func applyGlobalDir(dir string, args []string) (string, bool, []string, error) {
	explicit := false
	for len(args) > 0 {
		name, value, hasValue := strings.Cut(args[0], "=")
		if name != "-C" && name != "--C" {
			break
		}
		if !hasValue {
			if len(args) < 2 {
				return dir, false, nil, usagef("-C needs a directory")
			}
			value, args = args[1], args[1:]
		}
		next, err := resolveDir(dir, value)
		if err != nil {
			return dir, false, nil, err
		}
		dir, explicit, args = next, true, args[1:]
	}
	return dir, explicit, args, nil
}

// resolveDir interprets a -C value relative to the current directory and
// checks that it exists, so a typo fails at the flag rather than three layers
// down as a missing schema/ directory.
func resolveDir(base, dir string) (string, error) {
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(base, dir)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return "", usagef("cannot change to %s: %v", dir, err)
	}
	if !info.IsDir() {
		return "", usagef("%s is not a directory", dir)
	}
	return dir, nil
}

// ── flag plumbing ───────────────────────────────────────────────────────────

// cmdFlags is a per-command FlagSet plus the flags every command shares. The
// stdlib package is enough here: a CLI framework would buy sub-command routing
// this file already does in nine lines, at the cost of a dependency in the
// tool that scaffolds other people's dependency lists.
type cmdFlags struct {
	*flag.FlagSet
	target  targetFlags
	verbose bool
	asJSON  bool
	// chdir is `-C`, accepted after the verb as well as before it so that
	// `allons -C examples/notes generate` and `allons generate -C examples/notes`
	// are the same command.
	chdir string
	// positional collects the non-flag arguments, wherever they appeared.
	positional []string
}

// newFlags builds a FlagSet that writes into the command's own streams and
// never calls os.Exit, so a usage error is an exit code like any other.
func newFlags(e *env, name string) *cmdFlags {
	fs := flag.NewFlagSet("allons "+name, flag.ContinueOnError)
	fs.SetOutput(e.Err)
	c := &cmdFlags{FlagSet: fs}
	fs.StringVar(&c.chdir, "C", "", "change to this directory before running")
	fs.BoolVar(&c.verbose, "verbose", false, "print per-file generation and process detail")
	fs.BoolVar(&c.asJSON, "json", false, "emit newline-delimited JSON events")
	return c
}

// workdir applies this command's own -C, on top of any global one runIn
// already consumed. It is resolved before `.allons/dev.json` is read, so a dev
// session file in the target directory is the one that applies (DESIGN.md §17.1).
func (c *cmdFlags) workdir(e *env) (dir string, explicit bool, err error) {
	if c.chdir == "" {
		return e.Dir, e.DirExplicit, nil
	}
	dir, err = resolveDir(e.Dir, c.chdir)
	return dir, true, err
}

// project resolves the project every command but `new` operates on. An
// explicitly named directory is the root; otherwise the module root is.
func (c *cmdFlags) project(e *env) (*project, error) {
	dir, explicit, err := c.workdir(e)
	if err != nil {
		return nil, err
	}
	if explicit {
		return projectAt(dir)
	}
	return findProject(dir)
}

// targeting adds the four §17.1 overrides. Commands that address a running or
// stored replica call this; `new` and `generate`, which address a directory,
// do not.
func (c *cmdFlags) targeting() {
	c.StringVar(&c.target.dataDir, "data-dir", "", "override the data directory")
	c.StringVar(&c.target.workspace, "workspace", "", "name the workspace")
	c.StringVar(&c.target.replica, "replica", "", "name the dev replica")
	c.StringVar(&c.target.session, "session", "", "name a persistent dev session")
	c.StringVar(&c.target.app, "app", "", "resolve an installed application by AppID")
}

// ui builds the printer from the parsed flags.
func (c *cmdFlags) ui(e *env) *ui {
	return &ui{out: e.Out, err: e.Err, verbose: c.verbose, asJSON: c.asJSON}
}

// parse consumes args, returning false when the invocation was malformed. The
// FlagSet has already explained itself to stderr by then.
//
// It loops so that flags may follow positional arguments: stdlib flag stops at
// the first non-flag, which would make `allons new notes --minimal` silently
// scaffold the full example. Silently doing the opposite of what was typed is
// the worst available outcome, so the order is made not to matter.
func (c *cmdFlags) parse(args []string) bool {
	c.positional = nil
	for {
		if err := c.Parse(args); err != nil {
			return false
		}
		rest := c.FlagSet.Args()
		if len(rest) == 0 {
			return true
		}
		c.positional = append(c.positional, rest[0])
		args = rest[1:]
	}
}

// NArg shadows the embedded FlagSet's count so that callers see every
// positional argument, not only those before the first flag.
func (c *cmdFlags) NArg() int { return len(c.positional) }

// Arg shadows the embedded FlagSet's accessor for the same reason. Out-of-range
// indexes return "", matching flag.FlagSet.
func (c *cmdFlags) Arg(i int) string {
	if i < 0 || i >= len(c.positional) {
		return ""
	}
	return c.positional[i]
}

// cmdVersion prints the version. It is deliberately one token, so
// `allons version` is usable in a shell substitution.
func cmdVersion(e *env, args []string) int {
	c := newFlags(e, "version")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)
	u.note("version", map[string]any{"version": version}, version)
	return exitOK
}
