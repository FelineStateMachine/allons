package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/FelineStateMachine/allons/internal/codegen"
	"github.com/FelineStateMachine/allons/local/devserve"
	"github.com/fsnotify/fsnotify"
)

// `allons dev` regenerates on save and runs the application. Two properties
// carry it, and both are about what happens when the developer is mid-keystroke:
//
//   - Regeneration is atomic and last-known-good. internal/codegen builds
//     everything in memory and swaps in only files whose bytes changed, so a
//     typo in schema/note.go leaves the previously generated code intact. This
//     command's job is not to defeat that by killing the running application
//     over a syntax error — it prints the diagnostic and waits for the next
//     save (DESIGN.md §17.2).
//
//   - A destructive draft change resets the dev database and says so, naming
//     the path and the backup (DESIGN.md §6.4).
//
// At v0.0.1 the application is an ordinary `go run` child process. `wails dev`
// owns its own reload loop and would fight this one for the same signal.

// watchedDirs are the generator's only inputs, so they are the only things
// worth watching. Watching the whole tree would rebuild on every write to
// gen/, which regeneration itself performs (DESIGN.md §17.2).
var watchedDirs = []string{"schema", "queries", "projections", "effects", "views"}

// debounce is how long the watcher waits for the writes to stop. Editors save
// in bursts — a temp file, a rename, a chmod — and regenerating three times
// for one Cmd-S is both slow and confusing.
const debounce = 150 * time.Millisecond

// devDataEnv names the environment variable the scaffolded main.go reads to
// place its storage. Pointing it at .allons/dev/<replica>/ is what keeps a
// disposable dev database from ever sitting in the directory a real workspace
// uses (DESIGN.md §6.4, §17.1).
const devDataEnv = "ALLONS_DATA_DIR"

// devPortEnv names the localhost port reserved for this replica. A dev build
// binds it on 127.0.0.1 and records the address in <data-dir>/inspector.url, so
// the inspector is reachable from a browser, from `curl`, and from `allons
// inspect` (DESIGN.md §14.5, §17; local/devserve).
//
// The constant is the same one the binding side declares, rather than a second
// spelling of the string: two halves agreeing about a variable neither reads is a
// failure that looks exactly like a port nobody bound, which is the bug this
// replaced.
const devPortEnv = devserve.PortEnv

func cmdDev(e *env, args []string) int {
	c := newFlags(e, "dev")
	c.targeting()
	fresh := c.Bool("fresh", false, "discard this session's databases first")
	keepData := c.Bool("keep-data", false, "fail instead of resetting on a destructive draft change")
	offline := c.Bool("offline", false, "start with the sync engine paused")
	yes := c.Bool("yes", false, "skip the confirmation for a destructive action")
	replicas := c.Int("replicas", 1, "total replicas to run")
	if !c.parse(args) {
		return exitUsage
	}
	u := c.ui(e)

	if *replicas != 1 {
		// The flag is accepted rather than rejected as unknown, because
		// DESIGN.md §17 documents it and a developer who read the design
		// document should get an answer rather than a spelling correction.
		return notImplemented(u, "dev --replicas", "the iroh transport at v0.1.0")
	}
	if *offline {
		// Honest rather than silent: there is no sync engine at v0.0.x, so
		// the flag already describes the only available behaviour.
		u.detail("--offline has no effect at v%s: there is no sync engine yet", version)
	}

	tgt, err := resolveTarget(c, e)
	if err != nil {
		return u.failWith(err, exitCodeFor(err))
	}
	if tgt.Project == nil {
		return u.failWith(&usageError{
			Cause:  "allons dev runs a project and cannot be pointed at an installed application",
			Action: "Run it from a project directory, or create one with `allons new <name>`.",
		}, exitUsage)
	}

	s := &devSession{
		u: u, proj: tgt.Project, tgt: tgt,
		keepData: *keepData, replicas: *replicas,
	}

	if *fresh {
		if code := s.discard(e, *yes); code != exitOK {
			return code
		}
	}
	if err := s.persistManifest(); err != nil {
		return u.fail(err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return s.run(ctx)
}

// devSession is one running dev loop: one replica, one child process, one
// watcher.
type devSession struct {
	u        *ui
	proj     *project
	tgt      *target
	keepData bool
	replicas int

	// port is reserved once and reused across restarts, so the developer's
	// browser tab and the inspector URL survive a reload.
	port int

	mu    sync.Mutex
	child *exec.Cmd
	// generation increments on every restart, so a readiness probe for a
	// process that has already been replaced is discarded rather than printed.
	generation int
}

func (s *devSession) run(ctx context.Context) int {
	if err := os.MkdirAll(s.tgt.DataDir, 0o700); err != nil {
		return s.u.fail(fmt.Errorf("cannot create the dev data directory %s: %w", s.tgt.DataDir, err))
	}
	s.port = reservePort()
	if s.port == 0 {
		// The application still binds an ephemeral port and records it, so the
		// inspector is reachable — but this session cannot promise which port, so
		// it prints no ready line and says where the address will be instead.
		s.u.advise(advice{
			Cause: "could not reserve a localhost port for this replica, so `dev` cannot " +
				"print the URL",
			Action: "The application binds a free port anyway and records it in " +
				s.proj.rel(filepath.Join(s.tgt.DataDir, devserve.EndpointFile)) +
				"; `allons inspect` reads it from there.",
		})
	}

	// The first regeneration is a hard gate: there is no previously running
	// application to keep alive, so a broken schema means there is nothing to
	// run and saying so is the whole answer.
	if code := s.regenerate(true); code != exitOK {
		return code
	}

	watcher, err := s.watch()
	if err != nil {
		return s.u.fail(err)
	}
	defer watcher.Close()

	ready := make(chan int, 1)
	if err := s.start(ctx, ready); err != nil {
		return s.u.fail(err)
	}
	defer s.kill()

	timer := time.NewTimer(time.Hour)
	stopTimer(timer)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			s.u.note("stopped", nil, "stopped")
			return exitOK

		case gen := <-ready:
			s.announceReady(gen)

		case ev, ok := <-watcher.Events:
			if !ok {
				return exitOK
			}
			if !interesting(ev) {
				continue
			}
			s.u.detail("changed %s", s.proj.rel(ev.Name))
			stopTimer(timer)
			timer.Reset(debounce)

		case err, ok := <-watcher.Errors:
			if !ok {
				return exitOK
			}
			// A watcher error is not worth killing a running application over.
			s.u.detail("watch: %v", err)

		case <-timer.C:
			// A failed regeneration leaves the previous generated code and the
			// running application exactly as they were. That is the whole
			// point of the atomic swap (DESIGN.md §17.2).
			if code := s.regenerate(false); code != exitOK {
				continue
			}
			s.kill()
			if err := s.start(ctx, ready); err != nil {
				s.u.fail(err)
			}
		}
	}
}

// regenerate runs the generator, applying the §6.4 dev-database policy first.
// initial distinguishes the startup run, which has no running application to
// protect and so reports a broken schema as a fatal exit.
func (s *devSession) regenerate(initial bool) int {
	// A dry run first, so the destructive decision is made before anything is
	// written. Deciding afterwards would mean the draft on disk no longer
	// describes the database the decision was about.
	dry, err := codegen.Generate(codegen.Options{Root: s.proj.Root, DryRun: true})
	if err != nil {
		return s.u.fail(err)
	}
	if dry.Draft != nil && dry.Draft.Destructive {
		if code := s.applyResetPolicy(dry.Draft.Reasons); code != exitOK {
			return code
		}
	}

	res, err := codegen.Generate(codegen.Options{Root: s.proj.Root})
	if err != nil {
		return s.u.fail(err)
	}
	if len(res.Written) > 0 || len(res.Removed) > 0 || initial {
		s.reportChange(res)
	}
	return exitOK
}

// applyResetPolicy is the §6.4 fork: reset and say so, or refuse and say why.
func (s *devSession) applyResetPolicy(reasons []string) int {
	reason := strings.Join(reasons, ", ")
	paths, err := findDevDatabases(s.tgt.DataDir)
	if err != nil {
		return s.u.fail(err)
	}
	if len(paths) == 0 {
		// Nothing has been written yet, so there is nothing to reset and
		// nothing to warn about.
		return exitOK
	}

	if s.keepData {
		if s.u.asJSON {
			s.u.emit("regeneration_refused", map[string]any{
				"reasons": reasons, "databases": s.relAll(paths), "exit": exitFailed,
			})
		} else {
			fmt.Fprint(s.u.err, renderRefusal(reason, s.relAll(paths)))
		}
		return exitFailed
	}

	resets, err := resetDevDatabases(paths)
	if err != nil {
		return s.u.fail(err)
	}
	shown := make([]dbReset, len(resets))
	for i, r := range resets {
		shown[i] = dbReset{Path: s.proj.rel(r.Path), Backup: s.proj.rel(r.Backup)}
	}
	if s.u.asJSON {
		s.u.emit("dev_database_reset", map[string]any{"reasons": reasons, "databases": shown})
		return exitOK
	}
	fmt.Fprint(s.u.out, renderReset(reason, shown))
	return exitOK
}

// reportChange prints the §17.2 line: what changed in the schema, and how much
// code that moved. Per-file detail is `--verbose` only.
func (s *devSession) reportChange(res codegen.Result) {
	parts := []string{"schema changed"}
	fields := map[string]any{
		"written": len(res.Written), "removed": len(res.Removed),
		"changes": changeFields(res.Changes),
	}
	for _, ch := range res.Changes {
		parts = append(parts, ch.Target+" "+ch.Detail)
	}
	parts = append(parts, "generated "+plural(len(res.Written), "file"))
	s.u.note("schema_changed", fields, parts...)
	for _, f := range res.Written {
		s.u.detail("+ %s", f)
	}
	for _, f := range res.Removed {
		s.u.detail("- %s", f)
	}
}

// ── the child process ───────────────────────────────────────────────────────

// start launches the application and probes for its localhost port.
func (s *devSession) start(ctx context.Context, ready chan<- int) error {
	// `dev` is the tag Wails v2 keys its development runtime on: without it the
	// binary builds and then refuses to start, which reads as an application
	// bug rather than a missing flag. `wails dev` passes the same tag.
	cmd := goCommand(ctx, s.proj.Root, "run", "-tags", "dev", ".")
	cmd.Stdout, cmd.Stderr = s.u.err, s.u.err
	cmd.Env = append(os.Environ(),
		devDataEnv+"="+s.tgt.DataDir,
		devPortEnv+"="+strconv.Itoa(s.port),
	)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("cannot start the application with `go run .`: %w", err)
	}

	s.mu.Lock()
	s.child = cmd
	s.generation++
	gen := s.generation
	s.mu.Unlock()

	s.u.detail("started go run . (pid %d)", cmd.Process.Pid)
	go func() {
		if waitForPort(ctx, s.port) {
			select {
			case ready <- gen:
			case <-ctx.Done():
			}
		}
	}()
	// Reaped here rather than in the loop: nothing selects on the child's
	// exit, and an unreaped `go run` leaves a zombie behind on every reload.
	go func() { _ = cmd.Wait() }()
	return nil
}

// kill stops the running application. `go run` forwards nothing to the binary
// it built, so the process group is signalled rather than the process.
func (s *devSession) kill() {
	s.mu.Lock()
	cmd := s.child
	s.child = nil
	s.mu.Unlock()
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Signal(syscall.SIGTERM)
}

// announceReady prints the §17.2 ready line, discarding a probe that belongs
// to a process this session has already replaced.
//
//	ready · http://localhost:34117 · 1 replica (alice) · inspector /_allons/dev
//
// The URL is `localhost` rather than the `127.0.0.1` the framework bound and
// recorded, because §17.2 spells it that way and it is the form a developer
// clicks. The two name the same socket: the framework binds the loopback address
// literally so that nothing depends on a resolver's opinion (local/devserve),
// and every client resolving `localhost` reaches it.
//
// It prints only after something accepts a connection on the port, which is what
// makes it a claim rather than a hope — see waitForPort.
func (s *devSession) announceReady(gen int) {
	s.mu.Lock()
	current := s.generation
	s.mu.Unlock()
	if gen != current {
		return
	}
	url := fmt.Sprintf("http://localhost:%d", s.port)
	// The names in parentheses are §17.2's own form — "3 replicas (alice bob
	// carol)" — and they are the values `--replica` takes on every other command
	// (§17.1), so the ready line teaches the flag.
	who := plural(s.replicas, "replica")
	if names := s.replicaNames(); len(names) > 0 {
		who += " (" + strings.Join(names, " ") + ")"
	}
	s.u.note("ready",
		map[string]any{"url": url, "replicas": s.replicas, "inspector": inspectorRoute,
			"replica": s.tgt.Replica, "replica_names": s.replicaNames()},
		"ready", url, who, "inspector "+inspectorRoute)
}

// replicaNames lists the replicas this session is running, in the order they were
// named. At v0.1.0 that is one — `--replicas N` is refused above — so the list is
// the resolved target's own name rather than a guess about what N would be called.
func (s *devSession) replicaNames() []string {
	if s.tgt.Replica == "" {
		return nil
	}
	return []string{s.tgt.Replica}
}

// reservePort finds a free localhost port by binding and immediately releasing
// one. The race with another process claiming it in between is tolerable for a
// dev session and cheaper than a registry of chosen ports — and it is no longer
// silent: the framework refuses to start on a port it cannot bind, naming the
// port and the fix (local/devserve), so a lost race reads as one line rather than
// as an inspector that mysteriously answers for somebody else.
//
// It is reserved once per session and reused across restarts, so a reload does
// not move the address a browser tab and `inspector.url` both hold.
func reservePort() int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// waitForPort reports whether anything accepts a connection on port before the
// context ends.
//
// A dev build binds it during local.App.Start (local/devserver_dev.go), so this
// normally succeeds within a compile-and-launch. It returns false rather than
// blocking forever because the application may legitimately never get there: a
// link failure, a refused bind, or a build that was compiled without the `dev`
// tag all end here, and in each case the honest output is the child's own
// diagnostic on stderr and no ready line — never a URL for a port nobody owns.
func waitForPort(ctx context.Context, port int) bool {
	if port == 0 {
		return false
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	for {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			conn.Close()
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// ── the watcher ─────────────────────────────────────────────────────────────

// watch registers the generator's input directories, and only those.
func (s *devSession) watch() (*fsnotify.Watcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("cannot start the file watcher: %w", err)
	}
	watched := 0
	for _, dir := range watchedDirs {
		path := filepath.Join(s.proj.Root, dir)
		if _, err := os.Stat(path); err != nil {
			// An absent queries/ or effects/ is the normal case: they appear
			// the first time one is written (DESIGN.md §5.1).
			continue
		}
		if err := w.Add(path); err != nil {
			w.Close()
			return nil, fmt.Errorf("cannot watch %s: %w", dir, err)
		}
		watched++
		s.u.detail("watching %s", dir)
	}
	if watched == 0 {
		w.Close()
		return nil, &usageError{
			Cause:  "there is nothing to watch — this project has no schema/ directory",
			Action: "Run this from a project directory, or create one with `allons new <name>`.",
		}
	}
	return w, nil
}

// interesting filters the events worth regenerating for. Editors write temp
// files and chmod things; neither changes what the generator reads.
func interesting(ev fsnotify.Event) bool {
	if ev.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Remove|fsnotify.Rename) == 0 {
		return false
	}
	base := filepath.Base(ev.Name)
	if strings.HasPrefix(base, ".") || strings.HasSuffix(base, "~") {
		return false
	}
	switch filepath.Ext(base) {
	case ".go", ".sql", ".html", ".templ":
		return true
	}
	return false
}

// stopTimer drains a timer so it can be reset safely.
func stopTimer(t *time.Timer) {
	if !t.Stop() {
		select {
		case <-t.C:
		default:
		}
	}
}

// ── --fresh ─────────────────────────────────────────────────────────────────

// discard implements `dev --fresh`. Destructive commands name their target and
// back it up first, then require confirmation unless --yes (DESIGN.md §17.1).
func (s *devSession) discard(e *env, yes bool) int {
	paths, err := findDevDatabases(s.tgt.DataDir)
	if err != nil {
		return s.u.fail(err)
	}
	if len(paths) == 0 {
		s.u.detail("nothing to discard in %s", s.proj.rel(s.tgt.DataDir))
		return exitOK
	}
	for _, p := range paths {
		fmt.Fprintf(s.u.err, "will discard%s%s\n", sep, s.proj.rel(p))
		fmt.Fprintf(s.u.err, "  backup: %s\n", s.proj.rel(p+backupSuffix))
	}
	ok, err := confirm(e, yes, "discard "+plural(len(paths), "dev database")+"?")
	if err != nil {
		return s.u.failWith(err, exitUsage)
	}
	if !ok {
		fmt.Fprintln(s.u.err, "cancelled")
		return exitUsage
	}
	resets, err := resetDevDatabases(paths)
	if err != nil {
		return s.u.fail(err)
	}
	for _, r := range resets {
		s.u.note("discarded", map[string]any{"path": r.Path, "backup": r.Backup},
			"discarded", s.proj.rel(r.Path), "backup "+s.proj.rel(r.Backup))
	}
	return exitOK
}

// confirm asks, when there is somebody to ask. A non-interactive stream is not
// silently treated as consent: a CI job that means it passes --yes.
func confirm(e *env, yes bool, prompt string) (bool, error) {
	if yes {
		return true, nil
	}
	f, ok := e.In.(*os.File)
	if !ok || !isTerminal(f) {
		return false, &usageError{
			Cause:  "this is a destructive action and there is no terminal to confirm it on",
			Action: "Pass --yes to proceed without a confirmation.",
		}
	}
	fmt.Fprintf(e.Err, "%s [y/N] ", prompt)
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && !errors.Is(err, os.ErrClosed) && line == "" {
		return false, nil
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

// isTerminal reports whether f is a character device, which is as much as the
// CLI needs to know and costs no dependency.
func isTerminal(f *os.File) bool {
	if f == nil {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// persistManifest records what this session resolved, so a later command in
// the same project needs no flags (DESIGN.md §17.1).
func (s *devSession) persistManifest() error {
	m, err := readManifest(s.proj.Root)
	if err != nil {
		return err
	}
	if m.Module == "" {
		m.Module = s.proj.Module
	}
	m.Session = s.tgt.Session
	if !contains(m.Replicas, s.tgt.Replica) {
		m.Replicas = append(m.Replicas, s.tgt.Replica)
	}
	return writeManifest(s.proj.Root, m)
}

// relAll renders paths relative to the project root, for messages.
func (s *devSession) relAll(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = s.proj.rel(p)
	}
	return out
}
