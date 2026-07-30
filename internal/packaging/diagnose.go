package packaging

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// The checklist `allons doctor` runs, in the order DESIGN.md §15.2 lists it:
// checksums, CGO availability, the toolchain, the macOS SDK, and the live
// loopback connection test.
//
// The order below is dependency order rather than §15.2's reading order, because
// each answer narrows the next: without cgo nothing links, without an SDK there
// are no frameworks to find, without a native module there is nothing to
// checksum, and without a native transport there is nothing to dial. A checklist
// that reported eight independent failures for one missing linker would be
// technically complete and useless.

// wailsModulePath is the desktop shell. It is named here rather than imported
// because this package must not depend on it — `doctor` reports on the build, and
// a diagnostic that pulls in a GUI toolkit to do it is a diagnostic that cannot
// run headless.
const wailsModulePath = "github.com/wailsapp/wails/v2"

// wailsDarwinFrontend is the directory whose cgo directives decide whether a
// `-tags dev` build links.
const wailsDarwinFrontend = "internal/frontend/desktop/darwin"

// utTypeSymbol is the Objective-C class wails' darwin frontend references when
// the SDK has `<UniformTypeIdentifiers/UTType.h>`, which every current macOS SDK
// does.
const utTypeSymbol = "_OBJC_CLASS_$_UTType"

// uniformTypeIdentifiers is the framework that defines it, and the flag that has
// to reach the linker for `allons dev` to produce a binary.
const uniformTypeIdentifiers = "-framework UniformTypeIdentifiers"

// DefaultLoopbackTimeout bounds the live dial. Ten seconds is long enough for a
// relay handshake on a slow link and short enough that a hang is reported as a
// hang rather than waited out.
const DefaultLoopbackTimeout = 10 * time.Second

// Options configures [Diagnose].
type Options struct {
	// Dir is where `go` is invoked, normally the project root. Outside a project
	// the module-shaped checks report unavailable rather than failing.
	Dir string
	// Go is the path to the go binary, empty when PATH has none. The caller
	// resolves it, because it is also the subject of its own check.
	Go string
	// Platform is the platform to diagnose. The zero value means [Current].
	Platform Platform
	// Timeout bounds the loopback dial. Zero means DefaultLoopbackTimeout.
	Timeout time.Duration
}

func (o Options) platform() Platform {
	if o.Platform == (Platform{}) {
		return Current()
	}
	return o.Platform
}

func (o Options) timeout() time.Duration {
	if o.Timeout <= 0 {
		return DefaultLoopbackTimeout
	}
	return o.Timeout
}

// Diagnose runs every check this package owns and returns them in report order.
//
// It never returns an error: a probe that cannot run is a [Check] in the
// Unavailable state, and there is no failure mode of `doctor` where printing
// nothing is better than printing what was learned.
func Diagnose(ctx context.Context, opts Options) []Check {
	plat := opts.platform()

	cgo, cc := cgoCheck(ctx, opts)
	sdk, info := sdkCheck(ctx, opts, plat)
	native, archives := nativeModuleCheck(ctx, opts, plat)
	sums, pinned := checksumCheck(archives, plat)

	return []Check{
		cgo,
		sdk,
		frameworkCheck(plat, info),
		native,
		sums,
		wailsDevCheck(ctx, opts, plat, cc, info),
		// The pinned tag comes from the manifest rather than from the transport,
		// because a running endpoint cannot say which archive it was linked from
		// and that is the first thing a transport bug report needs.
		loopbackCheck(ctx, opts, pinned, archives),
	}
}

// ── cgo ─────────────────────────────────────────────────────────────────────

// cgoCheck verifies that C code can be linked at all, and returns the C
// compiler for the probes that follow.
//
// It is first because it is the one failure that makes every later native answer
// meaningless: iroh-ffi is the only C dependency in the whole build
// (DESIGN.md §15.1), and with cgo off it is not linked, not loaded, and not
// reported as missing — the build simply succeeds without a transport.
func cgoCheck(ctx context.Context, o Options) (Check, string) {
	const name = "cgo"
	if o.Go == "" {
		return unavailable(name, "no Go toolchain on PATH to ask"), ""
	}
	values, err := goEnv(ctx, o.Go, o.Dir, "CGO_ENABLED", "CC")
	if err != nil {
		return fail(name,
			"`go env CGO_ENABLED CC` failed: "+oneLine(err.Error()),
			"Check that `go env` runs in this directory, then re-run `allons doctor`."), ""
	}
	enabled, cc := values[0], values[1]

	if enabled != "1" {
		return fail(name,
			fmt.Sprintf("CGO_ENABLED=%s, and iroh-ffi is the only C dependency in the build "+
				"(DESIGN.md §15.1) — with cgo off the binary links no transport at all", enabled),
			"Run `go env -w CGO_ENABLED=1`, or set CGO_ENABLED=1 in this shell, then re-run `allons doctor`."), ""
	}
	if cc == "" {
		return fail(name,
			"`go env CC` names no C compiler",
			"Run `go env -w CC=cc` after installing a C toolchain ("+installCompiler(Current())+")."), ""
	}
	path, err := exec.LookPath(cc)
	if err != nil {
		return fail(name,
			fmt.Sprintf("the C compiler `go env CC` names (%s) is not on PATH", cc),
			"Install a C toolchain ("+installCompiler(Current())+"), then re-run `allons doctor`."), ""
	}

	// Existing is not linking. A command line tools install interrupted halfway
	// leaves a `cc` that compiles and cannot find a linker, and the resulting
	// error surfaces much later as a hundred-line failure from `go build`.
	if res := link(ctx, path, o.Dir, trivialProgram); !res.OK {
		return fail(name,
			fmt.Sprintf("%s cannot link a trivial C program: %s", path, oneLine(res.Output)),
			"Reinstall the C toolchain ("+installCompiler(Current())+"), then re-run `allons doctor`."), ""
	}
	return pass(name, fmt.Sprintf("CGO_ENABLED=1 · %s links", path)), path
}

// installCompiler names the command that installs a C toolchain on this host. It
// is a sentence fragment because it appears inside an action, and it is about the
// host rather than about Options.Platform: a cross-compile still needs a linker
// on the machine doing the compiling.
func installCompiler(p Platform) string {
	switch p.GOOS {
	case "darwin":
		return "`xcode-select --install`"
	case "linux":
		return "`apt install build-essential` or your distribution's equivalent"
	case "windows":
		return "the MinGW-w64 toolchain"
	default:
		return "a C compiler and linker for " + p.String()
	}
}

// ── the macOS SDK and its frameworks ────────────────────────────────────────

// sdkCheck resolves the active macOS SDK, and returns it for the framework and
// symbol probes that need to look inside it.
func sdkCheck(ctx context.Context, o Options, plat Platform) (Check, sdkInfo) {
	const name = "sdk"
	if plat.GOOS != "darwin" {
		return unavailable(name, "no macOS SDK is involved in a "+plat.String()+" build"), sdkInfo{}
	}
	info := findSDK(ctx, o.Dir)
	if info.Path == "" {
		return fail(name,
			"no macOS SDK: "+info.Problem,
			"Install the Xcode command line tools with `xcode-select --install`, or point at a full "+
				"Xcode with `sudo xcode-select --switch /Applications/Xcode.app`."), info
	}
	detail := filepath.Base(info.Path)
	if info.Version != "" {
		detail += " " + info.Version
	}
	return pass(name, detail+" · "+info.Path), info
}

// frameworkCheck verifies that every framework DESIGN.md §15.1's cgo directives
// name is present in the SDK.
//
// It is a separate check from the SDK because the failure is different: an SDK
// that exists but lacks Security.framework produces a link error whose first line
// names an object file, not the framework, and a developer reading it has no
// reason to suspect their SDK at all.
func frameworkCheck(plat Platform, info sdkInfo) Check {
	const name = "frameworks"
	want := plat.Frameworks()
	if len(want) == 0 {
		return unavailable(name, "a "+plat.String()+" build links no system frameworks")
	}
	if info.Path == "" {
		return unavailable(name, "no SDK to look in — the sdk check above says why")
	}
	var missing []string
	for _, f := range want {
		if !info.hasFramework(f) {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		return fail(name,
			fmt.Sprintf("the SDK at %s has no %s, which the native transport links (DESIGN.md §15.1)",
				info.Path, strings.Join(missing, ", ")),
			"Point at a full Xcode with `sudo xcode-select --switch /Applications/Xcode.app`, or "+
				"reinstall the command line tools with `xcode-select --install`.")
	}
	return pass(name, strings.Join(want, " ")+" present")
}

// ── the per-platform module and its checksums ───────────────────────────────

// nativeModuleCheck locates the artifacts this platform links, and returns the
// directory holding them so the checksum check can verify them.
//
// It looks in two places, in the order they will exist. DESIGN.md §15.2's shape
// is one module per platform: the main module depends on all of them, only the
// platform whose build tags match is compiled, and the module cache handles
// download and integrity through `go.sum`. Until CI publishes those modules the
// archive is vendored in the framework's own `internal/irohffi` behind the `iroh`
// build tag, which is 0.1-b's interim measure and is named as such rather than
// reported as the finished thing.
//
// The question either way is not "is iroh installed" but "are the bytes this
// platform links present and identified", which is the difference between a link
// error and a download.
func nativeModuleCheck(ctx context.Context, o Options, plat Platform) (Check, string) {
	const name = "native-module"
	if !plat.Supported() {
		return fail(name,
			fmt.Sprintf("%s has no published native module — the release matrix is %s "+
				"(DESIGN.md §15.1)", plat, matrix()),
			"Build on a platform in the matrix, or publish "+plat.Module()+
				" from a reproducible iroh-ffi build and add it to the matrix."), ""
	}
	if o.Go == "" {
		return unavailable(name, "no Go toolchain on PATH to ask"), ""
	}

	m := lookupModule(ctx, o.Go, o.Dir, plat.Module())
	switch {
	case m.Version != "" && m.Dir == "":
		return fail(name,
			fmt.Sprintf("%s@%s is required and is not extracted in the module cache", m.Path, m.Version),
			"Run `go mod download "+m.Path+"`, then re-run `allons doctor`."), ""
	case m.Version != "":
		return pass(name, m.Path+"@"+m.Version), m.Dir
	}

	// No published module, so look for the vendored archive.
	if dir, ok := vendoredArchives(ctx, o); ok {
		return pass(name, "vendored "+vendoredPackage+" · per-platform modules arrive with "+
			"the published release (DESIGN.md §15.2)"), dir
	}
	// Not a failure: at v0.0.x the only implementation of `local/transport` is
	// the simulator, and the archives arrive with the iroh transport
	// (ROADMAP 0.1-b/c).
	return unavailable(name, "no native archive in this build — neither "+plat.Module()+
		" nor a vendored "+vendoredPackage), ""
}

// frameworkModule is this framework's own module path. `doctor` runs inside the
// *application's* module, so the framework's source is wherever the module cache
// or a replace directive put it, and only the toolchain knows where that is.
const frameworkModule = "github.com/FelineStateMachine/allons"

// vendoredPackage is where 0.1-b keeps the archive until the per-platform modules
// exist.
const vendoredPackage = "internal/irohffi"

// vendoredArchives returns the framework's vendored archive directory, if this
// build has one.
func vendoredArchives(ctx context.Context, o Options) (string, bool) {
	m := lookupModule(ctx, o.Go, o.Dir, frameworkModule)
	if m.Dir == "" {
		return "", false
	}
	dir := filepath.Join(m.Dir, filepath.FromSlash(vendoredPackage))
	if _, err := os.Stat(filepath.Join(dir, ManifestName)); err != nil {
		return "", false
	}
	return dir, true
}

// matrix renders the release matrix for a diagnostic.
func matrix() string {
	out := make([]string, 0, len(Platforms))
	for _, p := range Platforms {
		out = append(out, p.String())
	}
	return strings.Join(out, ", ")
}

// checksumCheck verifies the artifacts against the digests the build recorded
// (DESIGN.md §15.1, §15.2), and returns the pinned iroh-ffi tag it found.
func checksumCheck(archives string, plat Platform) (Check, string) {
	const name = "checksums"
	if archives == "" {
		return unavailable(name, "no native archive in this build to verify"), ""
	}
	fsys := os.DirFS(archives)

	m, err := LoadManifest(fsys)
	if errors.Is(err, fs.ErrNotExist) {
		return fail(name,
			"the archives at "+archives+" carry no "+ManifestName,
			"Those bytes were not published by our CI. Clear them and fetch the published ones: "+
				"`go clean -modcache && go mod download`."), ""
	}
	if err != nil {
		return fail(name,
			oneLine(err.Error()),
			"Clear the module cache and fetch the published module again: "+
				"`go clean -modcache && go mod download`."), ""
	}

	// An archive built for another platform is the quiet one: the layout is
	// right, every digest matches, and the link fails with an architecture
	// mismatch that names an object file rather than a platform.
	if m.Platform != "" && m.Platform != plat.Slug() {
		return fail(name,
			fmt.Sprintf("%s records artifacts for %s, and this is a %s build",
				ManifestName, m.Platform, plat),
			"Fetch the archive for this platform: `go mod download "+plat.Module()+
				"`, or rebuild the vendored one with `go run ./internal/irohbuild`."), m.IrohFFI
	}

	// version.txt is redundant with the manifest by design (§15.1). Redundant
	// data that disagrees is worse than no data, so a disagreement is reported
	// rather than resolved.
	if b, err := fs.ReadFile(fsys, VersionName); err == nil {
		if tag := strings.TrimSpace(string(b)); tag != "" && tag != m.IrohFFI {
			return fail(name,
				fmt.Sprintf("%s says iroh-ffi %s and %s says %s — the module disagrees with itself",
					VersionName, tag, ManifestName, m.IrohFFI),
				"Clear the module cache and fetch the published module again: "+
					"`go clean -modcache && go mod download`."), m.IrohFFI
		}
	}

	results, err := m.Verify(fsys)
	if err != nil {
		return fail(name,
			oneLine(err.Error()),
			"Clear the module cache and fetch the published module again: "+
				"`go clean -modcache && go mod download`."), m.IrohFFI
	}
	for _, r := range results {
		if r.OK {
			continue
		}
		return fail(name,
			fmt.Sprintf("%s %s", r.Path, r.Problem),
			// go.sum already covers a module's download, so a mismatch here is
			// not a bad download: it is bytes that changed after Go verified
			// them, or a vendored build that was never regenerated.
			"Rebuild the archives from the pin — `go run ./internal/irohbuild` for the vendored "+
				"ones, `go clean -modcache && go mod download` for a published module — and if it "+
				"recurs, treat the machine as suspect."), m.IrohFFI
	}
	detail := fmt.Sprintf("iroh-ffi %s · %s verified", m.IrohFFI, plural(len(results), "artifact"))
	if m.Bindgen != "" {
		detail += " · uniffi-bindgen-go " + m.Bindgen
	}
	return pass(name, detail), m.IrohFFI
}

// plural renders a count with its noun, pluralised the boring way.
func plural(n int, noun string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, noun)
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// ── the dev-tag link ────────────────────────────────────────────────────────

// wailsDevCheck answers one question: would `allons dev` link on this machine?
//
// It exists because the answer here is currently *no*, for a reason no error
// message explains. Wails 2.13's darwin frontend imports
// `<UniformTypeIdentifiers/UTType.h>` whenever the SDK has it and never declares
// `-framework UniformTypeIdentifiers` in its own cgo LDFLAGS; `wails build`
// injects the flag itself, and `go run -tags dev`, which is what `allons dev`
// uses, does not. The result is an undefined `_OBJC_CLASS_$_UTType` at link time,
// on a line of output that mentions neither wails nor the framework — so the
// developer sees a hundred object-file paths and concludes the framework is
// broken.
//
// This is exactly the class of thing `doctor` is for, so it gets a real
// diagnosis and a fix that has been verified to work, rather than a generic
// failure.
func wailsDevCheck(ctx context.Context, o Options, plat Platform, cc string, info sdkInfo) Check {
	const name = "wails-dev"
	if plat.GOOS != "darwin" {
		// Not silently skipped: the linux equivalent is webkit2gtk-dev
		// (DESIGN.md §15.3's channel table), and it is unchecked until a clean
		// machine verifies it at Gate D.
		return unavailable(name, "the dev-tag link problem is darwin-only; the "+plat.GOOS+
			" prerequisite is webkit2gtk-dev and is unchecked until ROADMAP Gate D")
	}

	m := lookupModule(ctx, o.Go, o.Dir, wailsModulePath)
	switch {
	case m.Version == "":
		return unavailable(name, "this project does not depend on wails, so `allons dev` opens no window here")
	case m.Dir == "":
		return fail(name,
			fmt.Sprintf("wails %s is required and is not extracted in the module cache", m.Version),
			"Run `go mod download "+wailsModulePath+"`, then re-run `allons doctor`.")
	}

	declared, err := declaresLinkFlag(filepath.Join(m.Dir, wailsDarwinFrontend), uniformTypeIdentifiers)
	if err != nil {
		return unavailable(name, "cannot read wails' darwin frontend: "+oneLine(err.Error()))
	}
	if declared {
		return pass(name, "wails "+m.Version+" declares "+uniformTypeIdentifiers+" itself")
	}
	if strings.Contains(os.Getenv("CGO_LDFLAGS"), "UniformTypeIdentifiers") {
		return pass(name, "wails "+m.Version+" omits "+uniformTypeIdentifiers+
			", and CGO_LDFLAGS in this environment supplies it")
	}

	// The omission only matters if this SDK actually needs the flag, so the
	// evidence is a link rather than a version comparison: a hardcoded list of
	// affected SDK versions would be wrong the week after it was written.
	if cc == "" {
		return unavailable(name, "no C compiler to probe the SDK with — the cgo check above says why")
	}
	without := link(ctx, cc, o.Dir, symbolProgram(utTypeSymbol))
	if !without.Ran {
		return unavailable(name, "cannot run the link probe: "+oneLine(without.Output))
	}
	if without.OK {
		return pass(name, "this SDK resolves "+utTypeSymbol+" without the framework")
	}
	with := link(ctx, cc, o.Dir, symbolProgram(utTypeSymbol), strings.Fields(uniformTypeIdentifiers)...)
	if !with.OK {
		return unavailable(name, "this SDK cannot link "+uniformTypeIdentifiers+" either, so the probe "+
			"cannot tell whether a dev build would: "+oneLine(with.Output))
	}

	sdkName := "this SDK"
	if info.Version != "" {
		sdkName = "the macOS " + info.Version + " SDK"
	}
	return fail(name,
		fmt.Sprintf("wails %s omits %s under `-tags dev`, and %s defines %s only there — "+
			"`allons dev` fails at the link step, so no window opens",
			m.Version, uniformTypeIdentifiers, sdkName, utTypeSymbol),
		"Run dev with the flag supplied: `CGO_LDFLAGS=\"-framework UniformTypeIdentifiers\" allons dev`. "+
			"`wails build` injects it itself, so only the dev tag is affected.")
}

// ── the live loopback dial ──────────────────────────────────────────────────

// loopbackCheck is DESIGN.md §15.2's live connection test: two endpoints in
// process, one dialing the other, a HELLO exchanged, the negotiated path
// reported. §15.2 credits it with catching ~90% of "it builds but nothing
// connects" reports.
func loopbackCheck(ctx context.Context, o Options, pinned, archives string) Check {
	const name = "loopback"
	p, ok := Native()
	if !ok {
		// Unavailable in both cases below, never failed: a build with no
		// transport linked into it is not a broken machine. The two causes are
		// kept apart because only one of them has something to type.
		if archives != "" {
			c := unavailable(name, "this binary links no native transport, though the archive is "+
				"present in "+archives)
			c.Action = "Build the CLI with the transport linked in — `go build -tags iroh ./cmd/allons` — " +
				"to run the live dial. The tag disappears when the per-platform modules land (DESIGN.md §15.2)."
			return c
		}
		return unavailable(name, "no native transport in this build — the only implementation of "+
			"local/transport at v0.0.x is the simulator, and iroh arrives with ROADMAP 0.1-b")
	}

	ctx, cancel := context.WithTimeout(ctx, o.timeout())
	defer cancel()

	dialer, err := p.Endpoint(ctx)
	if err != nil {
		return fail(name,
			fmt.Sprintf("%s could not open an endpoint: %s", p.Name(), oneLine(err.Error())),
			"An endpoint that will not open is a local resource problem: check that UDP sockets are "+
				"not blocked, then re-run `allons doctor --verbose`.")
	}
	defer dialer.Close(context.WithoutCancel(ctx))

	accepter, err := p.Endpoint(ctx)
	if err != nil {
		return fail(name,
			fmt.Sprintf("%s opened one endpoint and not a second: %s", p.Name(), oneLine(err.Error())),
			"Two endpoints in one process is what `dev --replicas` needs, so this must work: re-run "+
				"`allons doctor --verbose` and file the output as a transport bug.")
	}
	defer accepter.Close(context.WithoutCancel(ctx))

	addr, err := p.Addr(ctx, accepter)
	if err != nil {
		return fail(name,
			fmt.Sprintf("%s could not report its own address: %s", p.Name(), oneLine(err.Error())),
			"An endpoint that cannot describe itself cannot be paired with either. Re-run "+
				"`allons doctor --verbose`; if it persists, this is a transport bug.")
	}

	res, err := Loopback(ctx, dialer, accepter, addr)
	if err != nil {
		return fail(name,
			fmt.Sprintf("the loopback dial failed at the %s stage: %s", StageOf(err), oneLine(err.Error())),
			loopbackAction(StageOf(err), p))
	}

	// The provider's own version wins when it has one; otherwise the manifest's
	// pin is the answer, and "unpinned" is worth saying out loud rather than
	// leaving a gap where a version should be.
	version := p.Version()
	if version == "" {
		version = pinned
	}
	if version == "" {
		version = "unpinned"
	}
	detail := fmt.Sprintf("%s %s · path %s · protocol %d · %s",
		p.Name(), version, res.Path, res.ProtocolVersion, res.Elapsed.Round(time.Millisecond))
	if res.RTT > 0 {
		detail += fmt.Sprintf(" · rtt %s", res.RTT.Round(time.Microsecond))
	}
	return pass(name, detail)
}

// loopbackAction names what to type next, which depends on where the dial died:
// before the connection came up it is this machine's network, and after it is
// the native build.
func loopbackAction(stage string, p Provider) string {
	switch stage {
	case StageDial, StageAccept:
		return "Nothing outside this machine takes part in a loopback dial, so a local firewall is the " +
			"first suspect: allow UDP for this binary, then re-run `allons doctor --verbose`."
	case StageTimeout:
		return "The dial hung rather than refused, which is the shape of a native library waiting on " +
			"something that never arrives. Re-run `allons doctor --verbose`; if it hangs again, " +
			"pin the previous " + p.Name() + " release — ROADMAP Gate B names the fallbacks in order."
	default:
		return "The connection came up and the handshake did not, so the transport and the framing " +
			"disagree. Confirm the checksums check above passed, then file this with the " +
			p.Name() + " version from that line — ROADMAP Gate B treats it as a blocking regression."
	}
}
