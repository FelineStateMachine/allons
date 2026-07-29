package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/FelineStateMachine/allons/internal/codegen"
)

// `allons new` writes files first and reports toolchain readiness as advice
// (DESIGN.md §17). Blocking checks belong to `dev` and `doctor`. Someone
// running this on a machine with no Go installed should end up with a project
// and a sentence naming what to install — not an empty directory and a
// refusal, which teaches them nothing and loses the work of typing the command.

func cmdNew(e *env, args []string) int {
	c := newFlags(e, "new")
	minimal := c.Bool("minimal", false, "omit the example domain model")
	templ := c.Bool("templ", false, "use templ instead of html/template")
	module := c.String("module", "", "Go module path (default: the project name)")
	appID := c.String("app-id", "", "reverse-DNS application id (default: dev.example.<name>)")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	if *templ {
		// Documented in DESIGN.md §17 and worth naming honestly rather than
		// ignoring: the templ variant needs its own scaffold and its own
		// compile-checked fixture.
		return notImplemented(u, "new --templ", "the authoring guide at v0.1.0")
	}
	if c.NArg() != 1 {
		return u.failWith(&usageError{
			Cause:  "allons new takes exactly one argument, the project name",
			Action: "Try `allons new notes`.",
		}, exitUsage)
	}

	dest := c.Arg(0)
	name := filepath.Base(dest)
	if err := validateName(name); err != nil {
		return u.failWith(err, exitUsage)
	}
	// Resolved against the command's working directory rather than the
	// process's, so that -C selects where the project lands and the tests need
	// no chdir — which is process-global and races with everything.
	from, _, err := c.workdir(e)
	if err != nil {
		return u.failWith(err, exitUsage)
	}
	root := dest
	if !filepath.IsAbs(root) {
		root = filepath.Join(from, root)
	}
	if err := checkEmpty(root); err != nil {
		return u.failWith(err, exitUsage)
	}

	data := scaffoldData{
		Name:             name,
		Title:            title(name),
		Module:           orDefault(*module, name),
		AppID:            orDefault(*appID, "dev.example."+appIDLabel(name)),
		GoVersion:        minGo,
		FrameworkVersion: frameworkVersion,
	}
	v := variantFull
	if *minimal {
		v = variantMinimal
	}

	files, err := renderScaffold(v, data)
	if err != nil {
		return u.fail(err)
	}
	if err := writeScaffold(root, files); err != nil {
		return u.fail(err)
	}
	if err := writeManifest(root, manifest{
		AppID:    data.AppID,
		Module:   data.Module,
		DataDir:  filepath.Join(manifestDir, "dev"),
		Replicas: []string{defaultReplica},
	}); err != nil {
		return u.fail(err)
	}
	u.note("created",
		map[string]any{"path": root, "name": name, "module": data.Module, "files": len(files), "minimal": *minimal},
		"created", name, plural(len(files), "file"))
	for _, f := range files {
		u.detail("%s", f.Path)
	}

	// Generation before dependency resolution, because main.go imports the
	// gen/ package that does not exist until the generator has run.
	res, err := codegen.Generate(codegen.Options{Root: root})
	if err != nil {
		return u.fail(err)
	}
	u.note("generated",
		map[string]any{"written": len(res.Written), "unchanged": len(res.Unchanged), "removed": len(res.Removed)},
		"generated", plural(len(res.Written)+len(res.Unchanged), "file"))
	for _, f := range res.Written {
		u.detail("+ %s", f)
	}

	// Everything past this point is advice. The project exists on disk; the
	// exit code stays 0 whatever a subprocess reports.
	if out, err := runGo(context.Background(), root, "mod", "tidy"); err != nil {
		u.advise(advice{
			Cause:  "the module's dependencies are not resolved yet",
			Action: "Run `go mod tidy` in " + name + " once a Go toolchain can reach the module proxy.",
		})
		u.detail("go mod tidy: %v\n%s", err, strings.TrimSpace(out))
	}
	for _, a := range toolchainAdvice() {
		u.advise(a)
	}

	u.note("next", map[string]any{"command": "allons dev", "dir": dest},
		"next", "cd "+dest+" && allons dev")
	return exitOK
}

// validateName rejects a project name that cannot become both a directory and
// a Go module path element.
func validateName(name string) error {
	switch {
	case name == "" || name == "." || name == "..":
		return &usageError{
			Cause:  fmt.Sprintf("%q is not a usable project name", name),
			Action: "Give a directory name, for example `allons new notes`.",
		}
	case strings.HasPrefix(name, "-"):
		return &usageError{
			Cause:  fmt.Sprintf("the project name %q starts with a dash and would be read as a flag", name),
			Action: "Choose a name starting with a letter, for example `allons new notes`.",
		}
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			continue
		}
		return &usageError{
			Cause:  fmt.Sprintf("the project name %q contains %q, which cannot appear in a directory or module path", name, r),
			Action: "Use letters, digits, dashes, and underscores.",
		}
	}
	return nil
}

// checkEmpty refuses to scaffold over existing work. Overwriting a directory
// someone already has files in is the one mistake `new` cannot apologise for.
func checkEmpty(root string) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return &usageError{
			Cause:  fmt.Sprintf("cannot read %s: %v", root, err),
			Action: "Choose a directory that does not exist yet.",
		}
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			// A pre-created directory holding only .git or .DS_Store is a
			// normal way to start, and refusing it would be pedantry.
			continue
		}
		return &usageError{
			Cause:  fmt.Sprintf("%s already contains %s", root, entry.Name()),
			Action: "Choose an empty directory, or a name that does not exist yet.",
		}
	}
	return nil
}

// appIDLabel makes a name usable as the last label of a reverse-DNS id.
func appIDLabel(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(name) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "app"
	}
	return b.String()
}

// title capitalizes the first rune, for a window title.
func title(name string) string {
	r := []rune(name)
	if len(r) == 0 {
		return name
	}
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// orDefault returns v when it is set, and fallback otherwise.
func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// plural renders "1 file" and "8 files" without a call site having to.
func plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
