package packaging

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// The probes: the small, boring subprocess calls the checks are built from.
//
// They are here rather than inline so that each check reads as the decision it
// makes, and so that "how do we ask the toolchain" is answered once. Every one of
// them returns what it found plus the raw output, never a formatted message —
// wording belongs to the check, because the check knows what the answer means.

// probeEnv is the environment every `go` invocation here runs with.
//
// GOPROXY=off is deliberate. `doctor` asks questions about the machine it is on,
// and a question that silently turns into a module download can hang for thirty
// seconds behind a captive portal — on the one command a developer runs *because*
// something is already wrong. Everything these probes ask about must already be
// in the module cache to be relevant.
//
// The mode is left at the default readonly: a diagnostic must never rewrite the
// project's go.mod as a side effect of being run.
func probeEnv() []string {
	return append(os.Environ(), "GOPROXY=off", "GOWORK=off")
}

// run executes a command and returns its combined output, trimmed.
func run(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = probeEnv()
	out, err := cmd.CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

// goEnv reads `go env` values in the order asked for. One call rather than one
// per key, because each is a process start and `doctor` runs enough of them
// already.
func goEnv(ctx context.Context, goPath, dir string, keys ...string) ([]string, error) {
	out, err := run(ctx, dir, goPath, append([]string{"env"}, keys...)...)
	if err != nil {
		return nil, err
	}
	values := strings.Split(out, "\n")
	for i := range values {
		values[i] = strings.TrimSpace(values[i])
	}
	// A short answer means the toolchain did not recognise a key, which would
	// silently shift every later value by one.
	for len(values) < len(keys) {
		values = append(values, "")
	}
	return values, nil
}

// module is what `go list -m` says about one dependency.
type module struct {
	// Path is the module path asked about.
	Path string
	// Version is empty when the module is not in the build list at all.
	Version string
	// Dir is empty when the module is not extracted in the local cache.
	Dir string
	// Err is the toolchain's own complaint, empty when there was none.
	Err string
}

// lookupModule asks the toolchain about one module without touching the network.
//
// `-e` rather than a failing exit status: "not required by this build" and
// "required and not downloaded" are different answers with different remedies,
// and both arrive as a non-zero exit from `go list` without it.
func lookupModule(ctx context.Context, goPath, dir, path string) module {
	m := module{Path: path}
	if goPath == "" {
		m.Err = "no Go toolchain on PATH"
		return m
	}
	const format = `{{.Version}}|{{.Dir}}|{{if .Error}}{{.Error.Err}}{{end}}`
	out, err := run(ctx, dir, goPath, "list", "-m", "-e", "-f", format, path)
	fields := strings.SplitN(oneLine(out), "|", 3)
	if len(fields) != 3 {
		// The template did not render at all, so `go list` failed before it got
		// to the module — no go.mod, a broken toolchain, a syntax error in
		// go.mod. Whatever it printed is the most useful thing available.
		m.Err = oneLine(out)
		if m.Err == "" && err != nil {
			m.Err = err.Error()
		}
		return m
	}
	m.Version, m.Dir, m.Err = fields[0], fields[1], fields[2]
	return m
}

// sdkInfo is the macOS SDK `xcrun` resolves to.
type sdkInfo struct {
	// Path is the SDK root, empty when there is none.
	Path string
	// Version is the SDK's version, e.g. "26.2".
	Version string
	// Problem is the raw output when the SDK could not be resolved.
	Problem string
}

// findSDK resolves the active macOS SDK. Both values come from `xcrun` rather
// than from a hardcoded path, because a machine may have command line tools, a
// full Xcode, or several Xcodes with `xcode-select` pointing at one of them.
func findSDK(ctx context.Context, dir string) sdkInfo {
	if _, err := exec.LookPath("xcrun"); err != nil {
		return sdkInfo{Problem: "xcrun is not on PATH"}
	}
	path, err := run(ctx, dir, "xcrun", "--show-sdk-path")
	if err != nil {
		return sdkInfo{Problem: oneLine(path)}
	}
	if info, statErr := os.Stat(path); statErr != nil || !info.IsDir() {
		return sdkInfo{Problem: "xcrun names " + path + ", which is not a directory"}
	}
	version, err := run(ctx, dir, "xcrun", "--show-sdk-version")
	if err != nil {
		version = ""
	}
	return sdkInfo{Path: path, Version: version}
}

// hasFramework reports whether the SDK carries a framework by name.
func (s sdkInfo) hasFramework(name string) bool {
	if s.Path == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(s.Path, "System", "Library", "Frameworks", name+".framework"))
	return err == nil && info.IsDir()
}

// linkResult is one invocation of the C toolchain.
type linkResult struct {
	// OK reports that the program compiled and linked.
	OK bool
	// Output is the compiler and linker output, whatever the outcome.
	Output string
	// Ran reports whether the toolchain was invoked at all. False means the
	// probe itself could not be set up, which is not evidence about the machine.
	Ran bool
}

// link compiles and links a C program with the given extra arguments.
//
// A link rather than a compile: DESIGN.md §15.3 says a `go install` user needs a
// C *linker*, and every failure mode this package cares about — a missing
// framework, an SDK without a symbol, an archive built for another architecture —
// happens at the link step and not before it.
func link(ctx context.Context, cc, dir, source string, args ...string) linkResult {
	tmp, err := os.MkdirTemp("", "allons-doctor-")
	if err != nil {
		return linkResult{Output: err.Error()}
	}
	defer os.RemoveAll(tmp)

	src := filepath.Join(tmp, "probe.c")
	if err := os.WriteFile(src, []byte(source), 0o600); err != nil {
		return linkResult{Output: err.Error()}
	}
	argv := append([]string{src, "-o", filepath.Join(tmp, "probe.out")}, args...)
	out, err := run(ctx, dir, cc, argv...)
	return linkResult{OK: err == nil, Output: out, Ran: true}
}

// trivialProgram is the smallest thing that proves a C toolchain can link.
const trivialProgram = "int main(void) { return 0; }\n"

// symbolProgram is a program whose only content is a reference to one linker
// symbol, so that whether it links answers exactly one question: does anything
// on the default link line define that symbol?
//
// The `__asm__` label is how a C identifier reaches a symbol like
// `_OBJC_CLASS_$_UTType`, whose `$` cannot appear in one.
func symbolProgram(symbol string) string {
	return "extern char probe __asm__(\"" + symbol + "\");\n" +
		"int main(void) { return (int)(long)&probe; }\n"
}

// declaresLinkFlag reports whether any Go file under dir carries a `#cgo LDFLAGS`
// line containing flag.
//
// Reading a dependency's source to answer a question about how it links is
// unpleasant, and it is still the right call for the one case that needs it: cgo
// resolves LDFLAGS at build time from directives spread across build-tagged
// files, so there is no way to ask the toolchain "will this link" short of
// linking the whole program — which costs a minute and needs a main package that
// may not exist yet.
func declaresLinkFlag(dir, flag string) (bool, error) {
	found := false
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return false, err
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "#cgo") || !strings.Contains(line, "LDFLAGS") {
				continue
			}
			if strings.Contains(line, flag) {
				found = true
			}
		}
	}
	return found, nil
}
