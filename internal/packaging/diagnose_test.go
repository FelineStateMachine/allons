package packaging

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// The invariant, asserted over the whole checklist rather than trusted per call
// site: a failure names its cause *and* what to type next, an unavailable check
// says why it could not run, and a pass carries the evidence behind it.
//
// It is the one test that keeps `doctor` worth reading. Every check is written by
// somebody in a hurry to add a check, and a FAIL with no fix is the exact thing
// that turns a diagnostic into a dead end.
func TestEveryCheckExplainsItself(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	// The framework's own module root: the one directory on this machine that is
	// guaranteed to have a go.mod, so the module-shaped checks really run.
	checks := Diagnose(ctx, Options{Dir: repoRoot(t), Go: goPath(t)})
	if len(checks) == 0 {
		t.Fatal("Diagnose returned nothing")
	}

	seen := map[string]bool{}
	for _, c := range checks {
		if c.Name == "" {
			t.Errorf("a check with no name: %+v", c)
		}
		if seen[c.Name] {
			t.Errorf("two checks named %q — an editor keys on the name", c.Name)
		}
		seen[c.Name] = true

		switch c.State {
		case Pass:
			if c.Detail == "" {
				t.Errorf("%s passed with no evidence, which is a tick and not a report", c.Name)
			}
		case Fail:
			if c.Cause == "" {
				t.Errorf("%s failed without naming a cause", c.Name)
			}
			if c.Action == "" {
				t.Errorf("%s failed without naming what to type next: %q", c.Name, c.Cause)
			}
		case Unavailable:
			if c.Cause == "" {
				t.Errorf("%s is unavailable and does not say why", c.Name)
			}
		default:
			t.Errorf("%s has state %q, which is not one of the three", c.Name, c.State)
		}
	}

	// The checks DESIGN.md §15.2 names must all be present, whatever they say.
	for _, want := range []string{"cgo", "sdk", "frameworks", "native-module", "checksums", "loopback"} {
		if !seen[want] {
			t.Errorf("the checklist has no %q check (§15.2 lists it)", want)
		}
	}
}

// A missing Go toolchain must not make every module-shaped check shout. It is one
// failure, reported once by the caller's own `go` check, and everything that
// depends on it is unavailable rather than failed.
func TestDiagnoseWithoutAToolchain(t *testing.T) {
	t.Parallel()

	checks := Diagnose(context.Background(), Options{Dir: t.TempDir(), Go: ""})
	for _, c := range checks {
		switch c.Name {
		case "cgo", "native-module":
			if c.State != Unavailable {
				t.Errorf("%s is %v with no toolchain, want %v: %+v", c.Name, c.State, Unavailable, c)
			}
			if !strings.Contains(c.Cause, "no Go toolchain") {
				t.Errorf("%s does not blame the missing toolchain: %q", c.Name, c.Cause)
			}
		}
	}
}

// cgo off is the quiet one. Nothing fails to build — the binary links no
// transport and reports no problem — so `doctor` has to be the thing that notices
// (DESIGN.md §15.1).
//
// Not parallel: it sets an environment variable the toolchain reads.
func TestCgoDisabledFails(t *testing.T) {
	t.Setenv("CGO_ENABLED", "0")

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	c, cc := cgoCheck(ctx, Options{Dir: repoRoot(t), Go: goPath(t)})
	if c.State != Fail {
		t.Fatalf("state %v, want %v: %+v", c.State, Fail, c)
	}
	if !strings.Contains(c.Action, "CGO_ENABLED=1") {
		t.Errorf("the fix does not name the setting to change: %q", c.Action)
	}
	if cc != "" {
		t.Errorf("a failed cgo check handed a compiler (%q) to the probes that follow it", cc)
	}
}

// A platform outside the release matrix is a real failure with a real remedy: it
// has no published archive, so linking it would mean picking up whatever was in
// the cache (DESIGN.md §15.1).
func TestUnsupportedPlatformFails(t *testing.T) {
	t.Parallel()

	plat := Platform{GOOS: "plan9", GOARCH: "mips"}
	c, dir := nativeModuleCheck(context.Background(), Options{Dir: t.TempDir()}, plat)
	if c.State != Fail {
		t.Fatalf("state %v, want %v: %+v", c.State, Fail, c)
	}
	if dir != "" {
		t.Errorf("an unsupported platform reported a module directory: %q", dir)
	}
	if !strings.Contains(c.Cause, plat.String()) || c.Action == "" {
		t.Errorf("the failure does not name the platform or the fix: %+v", c)
	}
}

// The archive path and the module path are what CI publishes to and what the main
// module depends on, so they are contract rather than convenience.
func TestPlatformNaming(t *testing.T) {
	t.Parallel()

	p := Platform{GOOS: "darwin", GOARCH: "arm64"}
	if got, want := p.Archive(), "lib/darwin_arm64/libiroh_ffi.a"; got != want {
		t.Errorf("Archive() = %q, want %q — DESIGN.md §15.1 fixes this layout", got, want)
	}
	if !strings.HasSuffix(p.Module(), "darwin-arm64") {
		t.Errorf("Module() = %q, which does not name the platform", p.Module())
	}
	if !strings.HasSuffix(p.Archive(), ".a") {
		t.Error("the artifact is not a static archive; §15.1 rejects dylibs outright")
	}
	if !p.Supported() {
		t.Error("darwin/arm64 is not in the matrix, which is the platform the framework is developed on")
	}

	for _, bad := range []string{"", "darwin", "/arm64", "darwin/"} {
		if _, err := ParsePlatform(bad); err == nil {
			t.Errorf("ParsePlatform(%q) accepted a non-platform", bad)
		}
	}
	if got, err := ParsePlatform("linux_amd64"); err != nil || got != (Platform{"linux", "amd64"}) {
		t.Errorf("ParsePlatform did not accept the directory spelling: %v %v", got, err)
	}
}

// On darwin the dev-tag link check must reach a verdict about the machine it runs
// on rather than shrugging, because the answer here is currently "no" and that is
// the whole reason it exists.
func TestWailsDevCheckReachesAVerdict(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("the dev-tag link problem is darwin-only")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	opts := Options{Dir: repoRoot(t), Go: goPath(t)}
	_, cc := cgoCheck(ctx, opts)
	if cc == "" {
		t.Skip("no C compiler on this machine")
	}
	info := findSDK(ctx, opts.Dir)

	c := wailsDevCheck(ctx, opts, Current(), cc, info)
	if c.State == Unavailable {
		t.Fatalf("the check gave up on a machine with wails, a compiler and an SDK: %+v", c)
	}
	if c.State == Fail {
		// The failure must be actionable and must name the symbol, because the
		// linker's own output does not name the framework at all.
		for _, want := range []string{utTypeSymbol, "UniformTypeIdentifiers"} {
			if !strings.Contains(c.Cause, want) && !strings.Contains(c.Action, want) {
				t.Errorf("the diagnosis never mentions %q: %+v", want, c)
			}
		}
		if !strings.Contains(c.Action, "CGO_LDFLAGS") {
			t.Errorf("the fix is not a command anyone can type: %q", c.Action)
		}
	}
}

// The link probe is the evidence behind that verdict, so it has to be able to
// tell "the symbol resolves" from "the symbol resolves only with the framework".
func TestSymbolLinkProbeDistinguishesTheTwoCases(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		t.Skip("the probe targets a macOS framework")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("no C compiler on this machine")
	}
	if res := link(ctx, cc, "", trivialProgram); !res.OK {
		t.Fatalf("this C toolchain cannot link a trivial program: %s", res.Output)
	}
	// A symbol nothing defines must not link, or the probe would report every
	// framework as present.
	if res := link(ctx, cc, "", symbolProgram("_OBJC_CLASS_$_NoSuchClassAnywhere")); res.OK {
		t.Error("a symbol no framework defines linked, so the probe proves nothing")
	}
	// And the real one must link once the framework is named, which is what makes
	// the recommended CGO_LDFLAGS a fix rather than a guess.
	res := link(ctx, cc, "", symbolProgram(utTypeSymbol), strings.Fields(uniformTypeIdentifiers)...)
	if !res.OK {
		t.Skipf("this SDK has no UniformTypeIdentifiers: %s", res.Output)
	}
}

// declaresLinkFlag decides whether wails links the framework itself, so it must
// read cgo directives and not merely search for a string.
func TestDeclaresLinkFlag(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A mention in a comment is not a link flag, and neither is one in a
	// different cgo directive.
	write("prose.go", "package x\n\n// -framework UniformTypeIdentifiers would fix this\n")
	write("cflags.go", "package x\n\n/*\n#cgo CFLAGS: -framework UniformTypeIdentifiers\n*/\nimport \"C\"\n")

	got, err := declaresLinkFlag(dir, uniformTypeIdentifiers)
	if err != nil {
		t.Fatal(err)
	}
	if got {
		t.Error("a comment and a CFLAGS line were read as a link flag")
	}

	write("ldflags.go", "package x\n\n/*\n#cgo LDFLAGS: -framework UniformTypeIdentifiers\n*/\nimport \"C\"\n")
	got, err = declaresLinkFlag(dir, uniformTypeIdentifiers)
	if err != nil {
		t.Fatal(err)
	}
	if !got {
		t.Error("a real LDFLAGS directive was missed")
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

// repoRoot is this checkout's module root: internal/packaging → up two.
func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(filepath.Dir(wd))
}

// goPath is the toolchain these tests ask questions with. A machine that can run
// `go test` has one, so its absence is a skip rather than a failure.
func goPath(t *testing.T) string {
	t.Helper()
	found, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no Go toolchain on PATH")
	}
	return found
}
