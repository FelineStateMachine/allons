// Package docs holds no code. It holds the tests that keep `docs/tutorial.md`
// and `docs/daily.md` from lying.
//
// DESIGN.md §18 makes "every code block in the docs compiles in CI" part of
// phase 0's exit criterion, and the reason is not tidiness. Documentation that
// describes a flag which does not exist costs a reader their trust and an
// afternoon, and it is the single most likely thing in a repository to rot
// silently: nothing fails when prose goes stale.
//
// So the docs carry machine-checkable claims, written as HTML comments directly
// above the fenced block they describe:
//
//	<!-- verify source <repo-relative-path> -->
//	    the block must appear verbatim in that file
//
//	<!-- verify run <exit> [match] -- <allons args…> -->
//	    the command runs in the repository root and exits with that code; with
//	    `match`, every output line in the block must appear in the real output
//
//	<!-- verify step <exit> [match] -- <allons args…> -->
//	    the same, run inside the tutorial's walkthrough project, in document
//	    order (TestTutorialWalkthrough)
//
//	<!-- verify write <project-relative-path> -->
//	    the block is written to that path in the walkthrough project
//
//	<!-- verify insert <project-relative-path> <anchor> -->
//	    the block is inserted after the first line containing <anchor>
//
// Beyond the directives, three checks run over the prose itself: every `allons`
// invocation names a verb and flags that exist, every repository path mentioned
// exists, and every command the CLI advertises as unimplemented actually refuses
// with an exit code rather than pretending.
//
// TestTutorialWalkthrough is the expensive one — it scaffolds a project, points
// it at this checkout, and runs the tutorial's own commands against it. `go test
// -short` skips it; nothing else here needs more than a second.
package docs

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// documented is every file these tests hold to their word. The README is in the
// list because it is the first thing anyone reads and the easiest to forget.
var documented = []string{"tutorial.md", "daily.md", "cookbook-identity.md", "../README.md"}

// repoRoot is the parent of this directory. `go test` runs with the package
// directory as the working directory, which is the only reason this is a
// constant rather than a search.
const repoRoot = ".."

// ── the document model ──────────────────────────────────────────────────────

// block is one fenced code block and the directive attached to it, if any.
type block struct {
	// File is the document it came from, for messages.
	File string
	// Line is the fence's 1-based line number, for messages.
	Line int
	// Directive is the whitespace-split `verify …` comment, without the word
	// `verify` itself. Nil when the block carries no directive.
	Directive []string
	// Body is the block's content, newline-terminated.
	Body string
}

// directiveRe matches the verification comment. Anchored so that an ordinary
// HTML comment in prose is not mistaken for a claim.
var directiveRe = regexp.MustCompile(`^<!--\s*verify\s+(.*?)\s*-->$`)

// parseBlocks reads one markdown file into its fenced blocks.
//
// The parser is deliberately small: fences are ``` at the start of a line, and a
// directive is the immediately preceding non-blank line. Anything cleverer would
// be a markdown implementation, and the failure mode of a markdown
// implementation in a test is a test that passes for the wrong reason.
func parseBlocks(t *testing.T, path string) []block {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("cannot read %s: %v", path, err)
	}
	defer f.Close()

	var (
		out     []block
		pending []string
		cur     *block
		body    strings.Builder
		lineNo  int
		scan    = bufio.NewScanner(f)
	)
	scan.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scan.Scan() {
		lineNo++
		line := scan.Text()

		if strings.HasPrefix(line, "```") {
			if cur == nil {
				cur = &block{File: path, Line: lineNo, Directive: pending}
				pending = nil
				body.Reset()
				continue
			}
			cur.Body = body.String()
			out = append(out, *cur)
			cur = nil
			continue
		}
		if cur != nil {
			body.WriteString(line)
			body.WriteByte('\n')
			continue
		}

		if m := directiveRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
			pending = strings.Fields(m[1])
			continue
		}
		// A directive only binds to the block that follows it immediately, so an
		// intervening line of prose drops it. Blank lines do not, because a
		// blank line between a comment and a fence is normal markdown.
		if strings.TrimSpace(line) != "" {
			pending = nil
		}
	}
	if err := scan.Err(); err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if cur != nil {
		t.Errorf("%s:%d: unclosed code fence", path, cur.Line)
	}
	return out
}

// allBlocks reads every documented file.
func allBlocks(t *testing.T) []block {
	t.Helper()
	var out []block
	for _, doc := range documented {
		out = append(out, parseBlocks(t, doc)...)
	}
	return out
}

// ── the CLI under test ──────────────────────────────────────────────────────

// cli builds cmd/allons once per test binary and returns the path.
//
// It builds only that package rather than `./...`, so a subsystem someone else
// is mid-edit on does not turn a documentation failure into a compile failure
// that says nothing about the documentation.
var cli = sync.OnceValues(func() (string, error) {
	dir, err := os.MkdirTemp("", "allons-docs-cli")
	if err != nil {
		return "", err
	}
	bin := filepath.Join(dir, "allons")
	cmd := exec.Command("go", "build", "-o", bin, "./cmd/allons")
	cmd.Dir = repoRoot
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("go build ./cmd/allons: %v\n%s", err, out)
	}
	return bin, nil
})

func allons(t *testing.T) string {
	t.Helper()
	bin, err := cli()
	if err != nil {
		t.Fatalf("building the CLI: %v", err)
	}
	return bin
}

// runAllons runs the CLI in dir and returns its combined output and exit code.
func runAllons(t *testing.T, dir string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(allons(t), args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("allons %s: %v", strings.Join(args, " "), err)
	}
	return string(out), code
}

// ── 1. Go and SQL snippets are copied, not paraphrased ──────────────────────

func TestDocumentedSnippetsAreVerbatim(t *testing.T) {
	t.Parallel()
	checked := 0
	for _, b := range allBlocks(t) {
		if len(b.Directive) == 0 || b.Directive[0] != "source" {
			continue
		}
		if len(b.Directive) != 2 {
			t.Errorf("%s:%d: `verify source` takes one path, got %v", b.File, b.Line, b.Directive[1:])
			continue
		}
		path := filepath.Join(repoRoot, b.Directive[1])
		src, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s:%d: %v", b.File, b.Line, err)
			continue
		}
		if !strings.Contains(string(src), strings.TrimRight(b.Body, "\n")) {
			t.Errorf("%s:%d: the block is not verbatim in %s.\n"+
				"A snippet that has drifted from its source is worse than no snippet: it compiles in the\n"+
				"reader's head and not in their editor. Copy it again.\n---\n%s---",
				b.File, b.Line, b.Directive[1], b.Body)
			continue
		}
		checked++
	}
	if checked == 0 {
		t.Error("no `verify source` blocks found — the harness is not checking anything")
	}
	t.Logf("%d snippets verified against their source files", checked)
}

// ── 2. Every documented command and flag exists ─────────────────────────────

// envPrefixRe strips a leading `NAME=value` from a shell line, so that
// `CGO_LDFLAGS="-framework UniformTypeIdentifiers" allons dev` is still
// recognised as an invocation of `allons dev`.
var envPrefixRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=(?:"[^"]*"|'[^']*'|\S*)\s+`)

// inlineCodeRe finds single-backtick spans in prose, which is where most of the
// commands in a reference document actually live.
var inlineCodeRe = regexp.MustCompile("`([^`\n]+)`")

// invocation is one documented `allons …` call.
type invocation struct {
	File  string
	Line  int
	Verb  []string
	Flags []string
	Raw   string
}

// findInvocations collects every documented `allons …` line, from fenced blocks
// and from inline code alike.
func findInvocations(t *testing.T) []invocation {
	t.Helper()
	var out []invocation
	for _, doc := range documented {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatalf("cannot read %s: %v", doc, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			// A command as typed: optionally prompted, optionally with an
			// environment prefix. Output lines that merely mention `allons` in
			// the middle of a sentence do not begin with it, which is what keeps
			// them out.
			cmd := strings.TrimPrefix(strings.TrimSpace(line), "$ ")
			for {
				stripped := envPrefixRe.ReplaceAllString(cmd, "")
				if stripped == cmd {
					break
				}
				cmd = stripped
			}
			if inv, ok := parseInvocation(doc, i+1, cmd); ok {
				out = append(out, inv)
			}
			for _, m := range inlineCodeRe.FindAllStringSubmatch(line, -1) {
				if inv, ok := parseInvocation(doc, i+1, m[1]); ok {
					out = append(out, inv)
				}
			}
		}
	}
	return out
}

// parseInvocation splits one command into its verb path and its flags.
func parseInvocation(file string, line int, cmd string) (invocation, bool) {
	cmd = strings.TrimSpace(cmd)
	if cmd != "allons" && !strings.HasPrefix(cmd, "allons ") {
		return invocation{}, false
	}
	tokens := strings.Fields(cmd)[1:]

	inv := invocation{File: file, Line: line, Raw: cmd}
	verbDone := false
	for i := 0; i < len(tokens); i++ {
		tok := tokens[i]
		switch {
		case tok == "-C" || tok == "--C":
			// The global directory flag may precede the verb, and its value is
			// a separate token.
			i++
		case strings.HasPrefix(tok, "-C="):
		case strings.HasPrefix(tok, "-"):
			verbDone = true
			inv.Flags = append(inv.Flags, strings.TrimLeft(tok, "-"))
		case !verbDone && isVerbToken(tok):
			inv.Verb = append(inv.Verb, tok)
		default:
			// A positional argument: a project name, a field reference, a
			// migration name. It ends the verb path.
			verbDone = true
		}
	}
	if len(inv.Verb) == 0 {
		return invocation{}, false
	}
	return inv, true
}

// isVerbToken rejects the shapes a verb never has, so that `allons generate
// ./...` and `allons schema explain schema.Note.Tags` do not read their
// arguments as subcommands.
func isVerbToken(tok string) bool {
	return !strings.ContainsAny(tok, "./_")
}

func TestDocumentedCommandsExist(t *testing.T) {
	t.Parallel()
	invs := findInvocations(t)
	if len(invs) == 0 {
		t.Fatal("no documented `allons` invocations found — the harness is not checking anything")
	}

	// One `-h` per distinct verb path, cached: the flag list is the same however
	// many times the docs mention the command.
	usage := map[string]string{}
	for _, inv := range invs {
		key := strings.Join(inv.Verb, " ")
		if _, ok := usage[key]; !ok {
			out, _ := runAllons(t, repoRoot, append(append([]string{}, inv.Verb...), "-h")...)
			usage[key] = out
		}
		help := usage[key]

		switch {
		case strings.Contains(help, "unknown command"):
			t.Errorf("%s:%d: `%s` names a command that does not exist", inv.File, inv.Line, inv.Raw)
			continue
		case strings.Contains(help, "unknown schema subcommand"):
			t.Errorf("%s:%d: `%s` names a schema subcommand that does not exist", inv.File, inv.Line, inv.Raw)
			continue
		case !strings.Contains(help, "Usage of"):
			// An unimplemented command has no flag set to validate against.
			// TestUnimplementedCommandsRefuseHonestly covers those instead.
			continue
		}
		for _, flag := range inv.Flags {
			if name, _, ok := strings.Cut(flag, "="); ok {
				flag = name
			}
			if !strings.Contains(help, "\n  -"+flag+" ") && !strings.Contains(help, "\n  -"+flag+"\n") {
				t.Errorf("%s:%d: `%s` passes -%s, which `allons %s` does not accept.\n"+
					"Documenting a flag that does not exist is worse than documenting nothing.\n%s",
					inv.File, inv.Line, inv.Raw, flag, key, help)
			}
		}
	}
	t.Logf("%d documented invocations across %d distinct commands", len(invs), len(usage))
}

// ── 3. Every documented repository path exists ──────────────────────────────

// repoPathRe matches a path rooted at one of this repository's top-level
// directories, plus the two markdown files at the root. Project-relative paths
// like `schema/note.go` are deliberately not matched: they name a file in the
// reader's project, which does not exist here.
var repoPathRe = regexp.MustCompile(
	`^(?:(?:docs|local|cmd|internal|examples|localtest|webtest|wailsapp)/[\w./-]+|(?:DESIGN|ROADMAP|README)\.md)$`)

func TestDocumentedPathsExist(t *testing.T) {
	t.Parallel()
	seen := map[string]bool{}
	for _, doc := range documented {
		data, err := os.ReadFile(doc)
		if err != nil {
			t.Fatalf("cannot read %s: %v", doc, err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			for _, m := range inlineCodeRe.FindAllStringSubmatch(line, -1) {
				token := strings.TrimSuffix(m[1], "/")
				if !repoPathRe.MatchString(m[1]) || seen[token] {
					continue
				}
				seen[token] = true
				if _, err := os.Stat(filepath.Join(repoRoot, token)); err != nil {
					t.Errorf("%s:%d: `%s` does not exist", doc, i+1, m[1])
				}
			}
		}
	}
	if len(seen) == 0 {
		t.Error("no repository paths found in the docs — the harness is not checking anything")
	}
	t.Logf("%d repository paths verified", len(seen))
}

// ── 4. The documented output is the real output ─────────────────────────────

func TestDocumentedCommandOutput(t *testing.T) {
	t.Parallel()
	ran := 0
	for _, b := range allBlocks(t) {
		if len(b.Directive) == 0 || b.Directive[0] != "run" {
			continue
		}
		args, wantExit, wantMatch, err := parseRun(b.Directive)
		if err != nil {
			t.Errorf("%s:%d: %v", b.File, b.Line, err)
			continue
		}
		out, code := runAllons(t, repoRoot, args...)
		if code != wantExit {
			t.Errorf("%s:%d: `allons %s` exited %d, documented as %d\n%s",
				b.File, b.Line, strings.Join(args, " "), code, wantExit, out)
			continue
		}
		if wantMatch {
			assertLinesPresent(t, b, out)
		}
		ran++
	}
	if ran == 0 {
		t.Error("no `verify run` blocks found — the harness is not checking anything")
	}
	t.Logf("%d documented commands run", ran)
}

// parseRun reads `run|step <exit> [match] -- <args…>`. Omitting `match` means
// only the exit code is a claim, which is the right default for output that
// legitimately varies — a file count, a path containing a workspace id.
func parseRun(d []string) (args []string, exit int, match bool, err error) {
	if len(d) < 3 {
		return nil, 0, false, fmt.Errorf("`verify %s` needs <exit> [match] -- <args…>, got %v", d[0], d[1:])
	}
	exit, err = strconv.Atoi(d[1])
	if err != nil {
		return nil, 0, false, fmt.Errorf("%q is not an exit code", d[1])
	}
	rest := d[2:]
	if rest[0] == "match" {
		match, rest = true, rest[1:]
	}
	if len(rest) < 2 || rest[0] != "--" {
		return nil, 0, false, fmt.Errorf("expected `-- <args…>` after the exit code, got %v", d[2:])
	}
	return rest[1:], exit, match, nil
}

// assertLinesPresent checks that every output line the document shows really
// appears. Containment rather than equality, so that a *new* line — one more
// frozen kind, one more check — does not fail a document that is still correct,
// while a line that has disappeared or changed wording still does.
func assertLinesPresent(t *testing.T, b block, got string) {
	t.Helper()
	actual := map[string]bool{}
	for _, line := range strings.Split(got, "\n") {
		actual[strings.TrimRight(line, " \t\r")] = true
	}
	for _, want := range strings.Split(b.Body, "\n") {
		want = strings.TrimRight(want, " \t\r")
		if want == "" || strings.HasPrefix(strings.TrimSpace(want), "$ ") {
			continue
		}
		if !actual[want] {
			t.Errorf("%s:%d: documented output line is not in the real output:\n  want: %q\n--- got ---\n%s---",
				b.File, b.Line, want, got)
		}
	}
}

// ── 5. An unimplemented command refuses, and says which milestone ───────────

func TestUnimplementedCommandsRefuseHonestly(t *testing.T) {
	t.Parallel()
	help, code := runAllons(t, repoRoot, "help")
	if code != 0 {
		t.Fatalf("allons help exited %d:\n%s", code, help)
	}

	found := 0
	for _, line := range strings.Split(help, "\n") {
		if !strings.Contains(line, "(not yet — ") {
			continue
		}
		verb := strings.Fields(strings.TrimSpace(line))[0]
		found++

		out, code := runAllons(t, repoRoot, verb)
		if code != 2 {
			t.Errorf("`allons %s` is advertised as unimplemented but exited %d, not 2:\n%s", verb, code, out)
		}
		if !strings.Contains(out, "not implemented yet") {
			t.Errorf("`allons %s` refuses without saying it is unimplemented:\n%s", verb, out)
		}
		// The claim docs/tutorial.md §11 makes on the CLI's behalf: the refusal
		// names the milestone that brings the command, so it reads as "not yet"
		// rather than as "you typed it wrong".
		if !strings.Contains(out, "it arrives with") {
			t.Errorf("`allons %s` refuses without naming the milestone that brings it:\n%s", verb, out)
		}
	}
	if found == 0 {
		t.Skip("this build implements every command DESIGN.md §17 describes")
	}
	t.Logf("%d unimplemented commands refuse with a milestone", found)
}

// ── 6. The tutorial actually works ──────────────────────────────────────────

// TestTutorialWalkthrough performs docs/tutorial.md against a real scaffolded
// project: `allons new`, the replace directive, `go mod tidy`, then every
// `verify step` command and every `verify write` / `verify insert` edit in
// document order.
//
// This is the test that makes the tutorial a contract rather than a story. It is
// also the slow one — it compiles a project and runs its tests several times —
// so `-short` skips it.
func TestTutorialWalkthrough(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: the walkthrough scaffolds a project and runs its tests")
	}

	root, err := filepath.Abs(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	work := t.TempDir()

	// Step 2 of the tutorial, verbatim.
	if out, code := runAllons(t, work, "new", "notes"); code != 0 {
		t.Fatalf("allons new notes exited %d:\n%s", code, out)
	}
	proj := filepath.Join(work, "notes")

	// Step 3. The tutorial writes `../allons` because it tells the reader to
	// scaffold beside their checkout; here the absolute path is the same claim
	// without depending on where the temporary directory landed.
	mustRun(t, proj, "go", "mod", "edit", "-replace", "github.com/FelineStateMachine/allons="+root)
	mustRun(t, proj, "go", "mod", "tidy")

	// The scaffold passes `allons check` before anything is added to it. If this
	// fails, the tutorial's very first instruction is wrong.
	if out, code := runAllons(t, proj, "check"); code != 0 {
		t.Fatalf("a freshly scaffolded project fails `allons check` (%d):\n%s", code, out)
	}

	steps := 0
	for _, b := range parseBlocks(t, "tutorial.md") {
		if len(b.Directive) == 0 {
			continue
		}
		switch b.Directive[0] {
		case "write":
			if len(b.Directive) != 2 {
				t.Fatalf("tutorial.md:%d: `verify write` takes one path", b.Line)
			}
			dest := filepath.Join(proj, filepath.FromSlash(b.Directive[1]))
			if err := os.WriteFile(dest, []byte(b.Body), 0o644); err != nil {
				t.Fatal(err)
			}
			steps++

		case "insert":
			if len(b.Directive) != 3 {
				t.Fatalf("tutorial.md:%d: `verify insert` takes a path and an anchor", b.Line)
			}
			insertAfter(t, filepath.Join(proj, filepath.FromSlash(b.Directive[1])), b.Directive[2], b.Body)
			steps++

		case "step":
			args, wantExit, wantMatch, err := parseRun(b.Directive)
			if err != nil {
				t.Fatalf("tutorial.md:%d: %v", b.Line, err)
			}
			out, code := runAllons(t, proj, args...)
			if code != wantExit {
				t.Fatalf("tutorial.md:%d: `allons %s` exited %d, documented as %d\n%s",
					b.Line, strings.Join(args, " "), code, wantExit, out)
			}
			if wantMatch {
				assertLinesPresent(t, b, out)
			}
			steps++
		}
	}
	if steps == 0 {
		t.Fatal("the tutorial carries no walkthrough directives — nothing was verified")
	}
	t.Logf("%d tutorial steps performed against a real project", steps)
}

// insertAfter puts body after the first line of path containing anchor. It
// fails rather than appending when the anchor is missing: a tutorial that tells
// the reader to add a field "after Title" is wrong the moment Title moves, and
// silently appending would hide that.
func insertAfter(t *testing.T, path, anchor, body string) {
	t.Helper()
	src, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(src), "\n")
	for i, line := range lines {
		if !strings.Contains(line, anchor) {
			continue
		}
		out := append([]string{}, lines[:i+1]...)
		out = append(out, strings.Split(strings.TrimRight(body, "\n"), "\n")...)
		out = append(out, lines[i+1:]...)
		if err := os.WriteFile(path, []byte(strings.Join(out, "\n")), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("%s contains no line matching %q, so the tutorial's insertion point is wrong", path, anchor)
}

// mustRun runs a plain subprocess and fails the test with its output.
func mustRun(t *testing.T, dir string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
	}
}
