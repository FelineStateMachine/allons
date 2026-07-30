// Command irohbuild produces the two artifacts internal/irohffi needs: the
// iroh-ffi static archive and the UniFFI-generated Go bindings that call into
// it (DESIGN.md §15.1).
//
// It exists because those artifacts are *derived*, and a derived artifact with
// no reproducible recipe is indistinguishable from a mystery binary. DESIGN.md
// §15.2 requires CI to publish them "from a reproducible Rust build of a pinned
// iroh-ffi tag" and to record a SHA-256 per artifact; this command is that
// build, runnable by hand, so the pin can be moved and the result compared.
//
// Nobody building an *application* ever runs this. That is the constraint
// DESIGN.md §15 opens with — authors must never install Rust, Cargo, or UniFFI
// — and it holds because the output is committed (v0.1-b) and later shipped as
// per-platform modules (v0.1-c, DESIGN.md §15.2). This command is for whoever
// moves the pin.
//
// Usage:
//
//	go run ./internal/irohbuild            # build with the pinned versions
//	go run ./internal/irohbuild -verify    # re-derive and check the checksums only
//
// It keys everything off runtime.GOOS/GOARCH and builds natively, so producing a
// platform's artifacts means running it on that platform. Nothing here
// cross-compiles: the whole value of the command is that the link line is
// *derived* from the toolchain that built the archive (see [nativeLibs]), and a
// cross build would be deriving one target's link line from another target's
// rustc invocation. darwin/arm64 and linux/amd64 have both been run
// (docs/gate-b.md §4.8); the artifacts they share are byte-identical and
// [requireSharedMatch] fails the build if that ever stops being true.
//
// Two versions are pinned and they are coupled: uniffi-bindgen-go targets one
// uniffi-rs minor version, so an iroh-ffi tag that moves to a newer uniffi than
// the generator understands cannot be bound at all. That coupling is the single
// most likely way this build breaks on an upgrade, so both pins live here, next
// to each other, rather than in two scripts.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const (
	// irohFFITag is the pinned upstream iroh-ffi release (DESIGN.md §15.2).
	irohFFITag = "v1.1.0"

	// bindgenTag is the pinned uniffi-bindgen-go release. The suffix after `+`
	// is the uniffi-rs version it targets and must match the uniffi version
	// iroh-ffi's Cargo.lock resolves, at least to the minor: uniffi's
	// scaffolding contract version changes with the minor, and a mismatch is
	// refused by the generator rather than producing subtly wrong bindings.
	bindgenTag = "v0.7.1+v0.31.0"

	// bindgenRepo is the third-party Go binding generator. Worth stating
	// plainly: it is not maintained by the uniffi or iroh projects, which is
	// why its version is pinned as tightly as iroh's own.
	bindgenRepo = "https://github.com/NordSecurity/uniffi-bindgen-go"

	irohFFIRepo = "https://github.com/n0-computer/iroh-ffi"

	// manifestPlatform is the one platform whose checksum manifest keeps the
	// plain `checksums.json` name. Every other platform's goes beside it as
	// `checksums_<platform>.json`.
	//
	// This is a transitional wart and worth naming as one. `internal/packaging`
	// reads exactly `checksums.json` and treats its `sha256` map as the complete
	// set of files that must be present — so a single manifest covering two
	// platforms has a missing artifact on every machine, because only one
	// platform's archive is ever on disk. The format is one-platform-per-manifest
	// by construction, which is right: DESIGN.md §15.2's shipping shape is one Go
	// module per platform, each carrying its own `checksums.json`.
	//
	// Until those modules exist, the vendored tree stands in for exactly one of
	// them, and this constant says which. The consequence, recorded in
	// docs/gate-b.md: `allons doctor` on any other platform reads this manifest,
	// correctly reports that it describes darwin_arm64 artifacts, and does not
	// verify the local ones. `go run ./internal/irohbuild -verify` does.
	//
	// LEFT FOR v0.1-c: per-platform modules remove this entirely.
	manifestPlatform = "darwin_arm64"
)

// manifestName is where this platform's checksum manifest lives, relative to the
// destination package. See [manifestPlatform].
func manifestName(platform string) string {
	if platform == manifestPlatform {
		return "checksums.json"
	}
	return "checksums_" + platform + ".json"
}

func main() {
	var (
		out    = flag.String("out", "internal/irohffi", "destination package directory")
		work   = flag.String("work", "", "scratch directory to build in (default: a temp dir, kept)")
		verify = flag.Bool("verify", false, "re-derive and compare checksums instead of writing")
	)
	flag.Parse()

	if err := run(*out, *work, *verify); err != nil {
		fmt.Fprintf(os.Stderr, "irohbuild: %v\n", err)
		os.Exit(1)
	}
}

func run(out, work string, verify bool) error {
	platform := runtime.GOOS + "_" + runtime.GOARCH
	if err := requireCargo(); err != nil {
		return err
	}

	if work == "" {
		dir, err := os.MkdirTemp("", "irohbuild-")
		if err != nil {
			return err
		}
		work = dir
		fmt.Fprintf(os.Stderr, "irohbuild: working in %s (not removed; pass -work to reuse)\n", work)
	}
	if err := os.MkdirAll(work, 0o755); err != nil {
		return err
	}

	src := filepath.Join(work, "iroh-ffi")
	if err := ensureCheckout(src); err != nil {
		return err
	}
	if err := buildArchive(src); err != nil {
		return err
	}
	bindgen, err := ensureBindgen(work)
	if err != nil {
		return err
	}
	genDir := filepath.Join(work, "bindings")
	if err := generate(bindgen, src, genDir); err != nil {
		return err
	}

	libs, err := nativeLibs(src)
	if err != nil {
		return err
	}
	archive := filepath.Join(src, "target", "release", "libiroh_ffi.a")
	files, err := collect(genDir, archive, platform, libs)
	if err != nil {
		return err
	}
	if verify {
		return compare(out, files)
	}
	return install(out, platform, files)
}

func requireCargo() error {
	if _, err := exec.LookPath("cargo"); err != nil {
		return fmt.Errorf("cargo is not on PATH, so the iroh-ffi archive cannot be built. " +
			"Install a Rust toolchain (https://rustup.rs) or take the prebuilt archive from a " +
			"release; application authors need neither (DESIGN.md §15)")
	}
	return nil
}

// ensureCheckout clones the pinned tag, or leaves an existing checkout alone.
// The clone is shallow and tag-pinned: a floating branch would make this build
// unreproducible, which is the one property DESIGN.md §15.2 asks it to have.
func ensureCheckout(src string) error {
	if _, err := os.Stat(filepath.Join(src, "Cargo.toml")); err == nil {
		fmt.Fprintf(os.Stderr, "irohbuild: reusing checkout at %s\n", src)
		return nil
	}
	return step(filepath.Dir(src), "git", "clone", "--depth", "1",
		"--branch", irohFFITag, irohFFIRepo, src)
}

// buildArchive compiles the staticlib and the cdylib. Both are needed: the
// archive is what links into the Go binary (DESIGN.md §15.1), and the shared
// library is what the binding generator reads the UniFFI metadata out of.
//
// Fat LTO is left on, which is upstream's release profile. It roughly halves the
// archive at a real cost in build time, and archive size is what ships.
func buildArchive(src string) error {
	return step(src, "cargo", "build", "--release", "--lib")
}

// ensureBindgen installs the pinned generator into the work directory rather
// than into the user's ~/.cargo/bin. Two checkouts on one machine can then pin
// different generator versions without fighting over a global binary.
func ensureBindgen(work string) (string, error) {
	root := filepath.Join(work, "tools")
	bin := filepath.Join(root, "bin", "uniffi-bindgen-go")
	if _, err := os.Stat(bin); err == nil {
		return bin, nil
	}
	cmd := exec.Command("cargo", "install", "uniffi-bindgen-go",
		"--git", bindgenRepo, "--tag", bindgenTag)
	cmd.Dir = work
	cmd.Env = append(os.Environ(), "CARGO_INSTALL_ROOT="+root)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	fmt.Fprintf(os.Stderr, "irohbuild: cargo install uniffi-bindgen-go %s\n", bindgenTag)
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("installing uniffi-bindgen-go %s: %w", bindgenTag, err)
	}
	return bin, nil
}

// generate runs the binding generator in library mode, reading the UniFFI
// metadata out of the compiled shared library. iroh-ffi has no .udl file — it is
// proc-macro-only — so library mode is the only mode that works.
func generate(bindgen, src, outDir string) error {
	lib := filepath.Join(src, "target", "release", "libiroh_ffi"+dylibExt())
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	return step(src, bindgen, "--library", lib, "--out-dir", outDir)
}

func dylibExt() string {
	switch runtime.GOOS {
	case "darwin":
		return ".dylib"
	case "windows":
		return ".dll"
	default:
		return ".so"
	}
}

// artifact is one file on its way into the destination package.
type artifact struct {
	// rel is where it lands, relative to the package directory.
	rel string
	// data is its final content, post-processing included.
	data []byte
}

// collect gathers everything the destination package needs and applies the two
// mechanical edits the generated Go requires.
//
// The edits are done here, by a program, precisely because DESIGN.md §15.1 says
// bindings.go is "never hand-edited": a rewrite that a build command performs
// every time is reproducible, and a rewrite a person performs once is a fork
// nobody remembers making.
func collect(genDir, archive, platform string, libs []string) ([]artifact, error) {
	var files []artifact

	// The generator emits uniffi/<namespace>/<namespace>.{go,h,c}. The namespace
	// is iroh-ffi's crate name, so the Go package it declares is `iroh` — but
	// this package is `irohffi`, and it is behind a build tag. Both are rewrites
	// of one line each.
	pkgDir := filepath.Join(genDir, "iroh_ffi")
	if _, err := os.Stat(pkgDir); err != nil {
		found, ferr := filepath.Glob(filepath.Join(genDir, "*"))
		if ferr == nil {
			return nil, fmt.Errorf("expected generated package at %s; the generator wrote %v",
				pkgDir, found)
		}
		return nil, err
	}

	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(pkgDir, e.Name()))
		if err != nil {
			return nil, err
		}
		switch filepath.Ext(e.Name()) {
		case ".go":
			data, err = rewriteGo(data)
			if err != nil {
				return nil, err
			}
			files = append(files, artifact{rel: "bindings.go", data: data})
		case ".h", ".c":
			// The C half keeps its generated name: bindings.go's cgo preamble
			// includes the header by that name.
			files = append(files, artifact{rel: e.Name(), data: data})
		}
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("the generator produced no files in %s", pkgDir)
	}

	data, err := os.ReadFile(archive)
	if err != nil {
		return nil, fmt.Errorf("reading the static archive: %w", err)
	}
	files = append(files, artifact{
		rel:  filepath.Join("lib", platform, "libiroh_ffi.a"),
		data: data,
	})
	files = append(files, artifact{
		rel:  "cgo_" + platform + ".go",
		data: cgoFile(platform, libs),
	})
	return files, nil
}

// nativeLibs asks rustc which system libraries the archive needs, rather than
// anybody deciding.
//
// This is the single most valuable thing this command does. A static archive
// carries no record of its own dependencies, so a missing framework is an
// undefined-symbol wall at link time — or, worse, a link that succeeds and then
// panics at runtime when an Objective-C class lookup fails, because the framework
// that defines the class was never loaded. That second failure is not
// hypothetical: it is what iroh-ffi v1.1.0 does without CoreWLAN, and it is what
// docs/gate-b.md records as Gate B's first real finding.
//
// DESIGN.md §15 requires that authors "never hand-edit linker flags". Deriving
// them is how that promise survives an upgrade: a new iroh release that reaches
// for another framework updates this line by being rebuilt.
func nativeLibs(src string) ([]string, error) {
	cmd := exec.Command("cargo", "rustc", "--release", "--lib",
		"--crate-type", "staticlib", "--", "--print", "native-static-libs")
	cmd.Dir = src
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("asking rustc for the native link line: %w\n%s", err, out)
	}

	const marker = "native-static-libs:"
	i := strings.Index(string(out), marker)
	if i < 0 {
		return nil, fmt.Errorf("rustc printed no %s line; the link line cannot be derived "+
			"and must not be guessed", marker)
	}
	line := string(out[i+len(marker):])
	if j := strings.IndexByte(line, '\n'); j >= 0 {
		line = line[:j]
	}

	// rustc repeats entries as it walks the crate graph. Dedup keeping first
	// occurrence: order is significant to a linker, and the first mention is the
	// one the earliest dependency asked for.
	var libs []string
	seen := map[string]bool{}
	fields := strings.Fields(line)
	for k := 0; k < len(fields); k++ {
		entry := fields[k]
		if entry == "-framework" && k+1 < len(fields) {
			k++
			entry += " " + fields[k]
		}
		if seen[entry] {
			continue
		}
		seen[entry] = true
		libs = append(libs, entry)
	}
	if len(libs) == 0 {
		return nil, fmt.Errorf("rustc's %s line was empty", marker)
	}
	return libs, nil
}

// cgoFile writes the one file that turns the archive into something Go can link.
func cgoFile(platform string, libs []string) []byte {
	var b strings.Builder
	goos, goarch, _ := strings.Cut(platform, "_")

	fmt.Fprintf(&b, "//go:build iroh && %s && %s\n\n", goos, goarch)
	b.WriteString("// Code generated by internal/irohbuild. DO NOT EDIT.\n" +
		"//\n" +
		"// The link line below is what `cargo rustc -- --print native-static-libs`\n" +
		"// reported for the pinned iroh-ffi release. It is derived rather than written\n" +
		"// because a static archive carries no record of its own dependencies, and a\n" +
		"// missing framework does not always fail at link time: an Objective-C class\n" +
		"// lookup against a framework that was never loaded fails at *runtime*, inside\n" +
		"// the first call that needs it. See docs/gate-b.md.\n" +
		"//\n" +
		"// ${SRCDIR} rather than a relative path: cgo resolves these flags against the\n" +
		"// working directory otherwise, so `go test ./...` from the repository root and\n" +
		"// from this directory would disagree about where the archive is.\n\n")
	fmt.Fprintf(&b, "package irohffi\n\n/*\n")
	b.WriteString("#cgo CFLAGS: -I${SRCDIR}\n")
	fmt.Fprintf(&b, "#cgo LDFLAGS: ${SRCDIR}/lib/%s/libiroh_ffi.a\n", platform)
	fmt.Fprintf(&b, "#cgo LDFLAGS: %s\n", strings.Join(libs, " "))
	b.WriteString("*/\nimport \"C\"\n")
	return []byte(b.String())
}

// patch is one mechanical substitution applied to the generated Go, with the
// number of occurrences it must match.
//
// The count is the important field. A substitution that silently matches zero
// times leaves invalid Go behind; one that silently matches five times has
// edited code nobody looked at. Requiring an exact count turns "upstream changed
// shape" into a build failure at the point of the change rather than into a
// compile error in a 10,000-line generated file.
type patch struct {
	old, new string
	// want is the required occurrence count, or -1 for "at least one".
	want int
	// why names the failure the substitution prevents.
	why string
}

// goPatches is the full list of edits applied to uniffi-bindgen-go's output.
//
// It is short on purpose, and every entry here is a defect in the *generator*,
// not a preference of ours — see docs/gate-b.md, which records the upstream
// issue this list corresponds to. If it ever grows past "the generator emits
// code that does not compile", the honest move is to stop patching and take
// ROADMAP.md's Gate B fallback instead.
var goPatches = []patch{
	// uniffi-bindgen-go renders a Rust `HashMap<Vec<u8>, T>` as Go
	// `map[[]byte]T`, and a slice cannot be a Go map key — the generated file
	// does not compile at all. The key in question is
	// EndpointOptions.protocols, keyed by ALPN.
	//
	// A string key is the correct rendering: Go strings hold arbitrary bytes,
	// compare by value, and are hashable. The three conversions below are the
	// only places the key crosses between the map and the FFI buffer.
	{
		old:  "map[[]byte]ProtocolCreator",
		new:  "map[string]ProtocolCreator",
		want: -1,
		why:  "a Go map key cannot be a slice, so the generated file does not compile",
	},
	{
		old:  "\t\tkey := FfiConverterBytesINSTANCE.Read(reader)\n",
		new:  "\t\tkey := string(FfiConverterBytesINSTANCE.Read(reader))\n",
		want: 1,
		why:  "the map key is read as bytes and must land in a string-keyed map",
	},
	{
		old:  "\t\tFfiConverterBytesINSTANCE.Write(writer, key)\n",
		new:  "\t\tFfiConverterBytesINSTANCE.Write(writer, []byte(key))\n",
		want: 1,
		why:  "the map key is written as bytes and now comes from a string",
	},
	{
		old:  "\t\tFfiDestroyerBytes{}.Destroy(key)\n",
		new:  "\t\tFfiDestroyerBytes{}.Destroy([]byte(key))\n",
		want: 1,
		why:  "the destroyer takes bytes and the key is now a string",
	},
	// The generator gives IrohError.Error a value receiver, which copies an
	// FfiObject and therefore an atomic call counter — `go vet`'s copylocks
	// check rejects it, so `go vet -tags iroh ./...` cannot pass without this.
	//
	// A pointer receiver is also the only correct one: the counter is what stops
	// a handle being freed while a call is in flight, and a copy of it protects
	// nothing. Nothing loses a method, because the only value of this type that
	// crosses the boundary is the *IrohError the converter lifts.
	{
		old:  "func (_self IrohError) Error() string {",
		new:  "func (_self *IrohError) Error() string {",
		want: 1,
		why:  "a value receiver over an atomic counter fails go vet's copylocks check",
	},
}

// rewriteGo applies the build tag, the package clause, and [goPatches].
//
// The rewrites happen here, in a program, precisely because DESIGN.md §15.1 says
// bindings.go is "never hand-edited": a rewrite a build command performs every
// time is reproducible and reviewable, and a rewrite a person performs once is a
// fork nobody remembers making.
//
// LEFT FOR v0.1-c: the tag goes away when each platform's archive ships in its
// own Go module (DESIGN.md §15.2) and Go's own build constraints select it. Until
// then the tag is what keeps `go build ./...` green on a machine that has never
// seen cargo, and a green default build is what stops a native-build failure
// from being mistaken for a correctness failure.
func rewriteGo(data []byte) ([]byte, error) {
	const header = "//go:build iroh\n\n" +
		"// Code generated by uniffi-bindgen-go from a pinned iroh-ffi release, then\n" +
		"// post-processed by internal/irohbuild. DO NOT EDIT.\n" +
		"// Regenerate with: go run ./internal/irohbuild\n\n"

	s := string(data)
	pkg := strings.Count(s, "package iroh_ffi\n")
	if pkg != 1 {
		return nil, fmt.Errorf("expected exactly one `package iroh_ffi` clause, found %d; "+
			"the generator's namespace changed", pkg)
	}
	s = strings.Replace(s, "package iroh_ffi\n", "package irohffi\n", 1)

	for _, p := range goPatches {
		n := strings.Count(s, p.old)
		switch {
		case p.want >= 0 && n != p.want:
			return nil, fmt.Errorf("patch %q expected %d occurrences, found %d (%s); "+
				"uniffi-bindgen-go's output changed shape and the patch list needs review",
				p.old, p.want, n, p.why)
		case p.want < 0 && n == 0:
			return nil, fmt.Errorf("patch %q matched nothing (%s); either the generator "+
				"fixed this or its output changed shape", p.old, p.why)
		}
		s = strings.ReplaceAll(s, p.old, p.new)
	}
	return []byte(header + s), nil
}

// shared reports whether an artifact is one the destination package keeps a
// single copy of across platforms: the generated Go and the C header. The archive
// lives under lib/<platform>/ and the cgo file is named for its platform, so
// those two are the per-platform ones and everything else is shared.
func shared(rel string) bool {
	rel = filepath.ToSlash(rel)
	return !strings.HasPrefix(rel, "lib/") && !strings.HasPrefix(rel, "cgo_")
}

// requireSharedMatch fails if another platform's manifest records a different
// digest for an artifact this package keeps one copy of.
//
// It is here because "the generated bindings are platform-independent" was an
// assumption worth checking rather than believing. It happens to be true for
// iroh-ffi v1.1.0 — a linux/amd64 run produces `bindings.go` and `iroh_ffi.h`
// byte-for-byte identical to the darwin/arm64 ones (docs/gate-b.md §4.8) — and if
// an upgrade ever makes it false, one vendored copy cannot serve both platforms
// and the tree needs per-platform bindings. That is a change worth failing a
// build over, not one to discover from a link error.
func requireSharedMatch(out, platform string, files []artifact) error {
	manifests, err := filepath.Glob(filepath.Join(out, "checksums*.json"))
	if err != nil {
		return err
	}
	mine := manifestName(platform)
	for _, path := range manifests {
		if filepath.Base(path) == mine {
			continue
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var m struct {
			Platform string            `json:"platform"`
			SHA256   map[string]string `json:"sha256"`
		}
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("reading %s: %w", filepath.Base(path), err)
		}
		for _, f := range files {
			rel := filepath.ToSlash(f.rel)
			if !shared(rel) {
				continue
			}
			was, ok := m.SHA256[rel]
			if !ok || was == digest(f.data) {
				continue
			}
			return fmt.Errorf("%s differs between platforms: %s records %s for %s and a "+
				"%s build produces %s. The destination package keeps one copy of it, so it "+
				"cannot serve both — this needs per-platform bindings, not a rebuild",
				rel, filepath.Base(path), was[:16], rel, platform, digest(f.data)[:16])
		}
	}
	return nil
}

// install writes the artifacts, the checksum manifest DESIGN.md §15.1 asks for,
// and the upstream tag.
func install(out, platform string, files []artifact) error {
	if err := requireSharedMatch(out, platform, files); err != nil {
		return err
	}

	sums := map[string]string{}
	for _, f := range files {
		dst := filepath.Join(out, f.rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(dst, f.data, 0o644); err != nil {
			return err
		}
		sums[filepath.ToSlash(f.rel)] = digest(f.data)
	}

	manifest, err := json.MarshalIndent(struct {
		IrohFFITag string            `json:"iroh_ffi_tag"`
		BindgenTag string            `json:"uniffi_bindgen_go_tag"`
		Platform   string            `json:"platform"`
		SHA256     map[string]string `json:"sha256"`
	}{irohFFITag, bindgenTag, platform, sums}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, manifestName(platform)), append(manifest, '\n'), 0o644); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(out, "version.txt"), []byte(irohFFITag+"\n"), 0o644); err != nil {
		return err
	}

	keys := make([]string, 0, len(sums))
	for k := range sums {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(os.Stderr, "irohbuild: %s  %s\n", sums[k][:16], k)
	}
	fmt.Fprintf(os.Stderr, "irohbuild: recorded in %s\n", manifestName(platform))
	return nil
}

// compare re-derives the artifacts and reports every difference, so moving a pin
// is reviewable as a list of what changed rather than as a 90 MB binary diff.
func compare(out string, files []artifact) error {
	var bad []string
	for _, f := range files {
		have, err := os.ReadFile(filepath.Join(out, f.rel))
		if err != nil {
			bad = append(bad, fmt.Sprintf("%s: missing (%v)", f.rel, err))
			continue
		}
		if digest(have) != digest(f.data) {
			bad = append(bad, fmt.Sprintf("%s: committed %s, rebuilt %s",
				f.rel, digest(have)[:16], digest(f.data)[:16]))
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the committed artifacts do not match a rebuild of %s:\n  %s",
			irohFFITag, strings.Join(bad, "\n  "))
	}
	fmt.Fprintf(os.Stderr, "irohbuild: %d artifacts match a rebuild of %s\n", len(files), irohFFITag)
	return nil
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func step(dir, name string, args ...string) error {
	fmt.Fprintf(os.Stderr, "irohbuild: %s %s\n", name, strings.Join(args, " "))
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %s: %w", name, strings.Join(args, " "), err)
	}
	return nil
}
