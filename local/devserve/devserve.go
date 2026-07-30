// Package devserve binds a dev build's HTTP handler to a real localhost port,
// so the developer inspector is reachable from outside the application process.
//
// DESIGN.md §14.5 and §17 both say the same sentence: "`dev` binds a real
// localhost port per replica for this; release builds compile the inspector out
// entirely." Two shipped things depend on the first half. §17.2's ready line
// prints an address — `ready · http://localhost:34117 · 3 replicas (alice bob
// carol) · inspector /_allons/dev` — and `allons inspect` finds a running
// replica by reading the address it recorded (cmd/allons/inspect.go). Without a
// listener the ready line has nothing to claim and every `inspect` reports "not
// running", including when a replica is running, which sends a developer to
// `allons dev` when that will not help.
//
// This package is the listener and nothing else. It computes no answers, holds
// no application state, and imports no allons package — which is what lets
// package local mount it from a build-tagged file without a cycle, the same way
// it mounts local/inspector (DESIGN.md §2, and local/web imports local, so
// nothing under local may import local/web).
//
// # What this port exposes, and why that is a dev-only bargain
//
// The handler is the whole framework mux (DESIGN.md §11.1), so this port serves
// the inspector's panels *and* the application's own routes, including its
// writes. The panels read operation identifiers, HLCs, sequence numbers, peer
// identities and session state, quarantine groups with their reasons, the
// resolved data directory, and the correlation chain for recent requests
// (§14.5). Loopback is not a permission boundary: any process running as any
// user on this machine can connect, and a page open in a browser on this machine
// can issue requests to it.
//
// So state the honest bound rather than dressing it up. An attacker who can
// connect to this port is an attacker who is already executing code on the
// developer's machine — and that attacker can read the workspace's SQLite files
// and the replica key directly, which is strictly more than the port offers:
// the panels are metadata (identifiers, counts, reasons), the database is the
// payloads. There is nothing here to protect that is not already lost, so a
// token in a query string would buy no security and would cost the one property
// that makes the inspector worth having, which is that `curl` and a browser tab
// both just work. That is why there is no authentication and no CSRF token in
// this package.
//
// The same bargain is unacceptable in a release binary, and the difference is
// not the strength of the guard — it is consent and blast radius. A release
// binary holds a *user's* real workspace, its owner never asked for a listening
// socket, no UI would tell them one exists, and a write route reachable from any
// local process is a way to corrupt real data. So a release build does not
// authenticate this port; it does not have this port. Nothing imports this
// package outside `dev`/`allons_dev`, so the linker drops it entirely
// (local/devserver_release.go).
package devserve

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PortEnv names the environment variable `allons dev` sets to the port it
// reserved for this replica (cmd/allons/dev.go). The constant lives here, on the
// side that binds, so that the two halves cannot drift into agreeing about a
// variable neither one reads.
const PortEnv = "ALLONS_DEV_PORT"

// EndpointFile is the name of the rendezvous file inside a replica's data
// directory, holding one line: the base address this replica's inspector answers
// on, e.g. `http://127.0.0.1:34117`.
//
// Per data directory rather than one shared registry, because `allons dev
// --replicas 3` runs three processes and one file with three writers is a race
// with no owner. It is also the only rendezvous that exists for `--app
// <AppID>`, which resolves an installed application's data directory and has no
// project manifest at all (DESIGN.md §17.1) — so the four targeting flags select
// the address, which is what makes them load-bearing in `allons inspect` rather
// than decorative.
const EndpointFile = "inspector.url"

// loopback is the address family this server binds, spelled as a literal rather
// than as "localhost".
//
// Two reasons, and both are about being unable to get it wrong. A name resolves,
// and 0.0.0.0 or a name that happens to resolve to a routable interface would
// publish the inspector — and the application's write routes — to the whole
// network. And what gets recorded in EndpointFile is the address that was
// actually bound, so a reader dials the socket that exists rather than whatever
// `localhost` resolves to in their resolver's opinion.
const loopback = "127.0.0.1"

// readHeaderTimeout bounds a request that connects and then says nothing. It is
// not a security control on loopback; it stops a stray telnet or a dead browser
// tab from pinning a goroutine for the life of a dev session.
const readHeaderTimeout = 10 * time.Second

// Options configures Start.
type Options struct {
	// Handler is served on the port. Package local passes the whole framework
	// mux, because §17.2's ready line is the *application's* URL and the
	// inspector is a path on it.
	Handler http.Handler

	// DataDir is the replica's data directory: where EndpointFile is written, so
	// that `allons inspect` resolving the same directory finds the same address.
	// Empty means "serve, but record nothing", which is only useful in a test.
	DataDir string

	// Port is the localhost port to bind. Zero asks the kernel for a free one,
	// which is the fallback when PortEnv is unset — an inspector on an
	// unpredictable port is still reachable, because the address is recorded in
	// EndpointFile either way.
	Port int

	// Log receives the address on start and the reason on a failure that is not
	// worth failing a shutdown over. Nil means slog.Default.
	Log *slog.Logger
}

// Server is one bound listener and the rendezvous file it wrote.
type Server struct {
	url  string
	file string
	// recorded is exactly what was written to file, so Close can tell "our file"
	// from a file a later process wrote after this one crashed.
	recorded string

	srv *http.Server
	log *slog.Logger

	// closed makes Close idempotent: App.Close is bounded and may be reached
	// twice by a shutdown path that also handles a signal (DESIGN.md §16.4).
	closed sync.Once
}

// PortFromEnv reads PortEnv. It returns 0 when the variable is unset, which
// Start reads as "ask the kernel".
//
// An unparseable value is an error rather than a silent fallback: it means
// something set the variable deliberately and got it wrong, and quietly binding
// a different port would make the ready line and `allons inspect` describe a
// port nobody chose.
func PortFromEnv() (int, error) {
	raw, ok := os.LookupEnv(PortEnv)
	if !ok || strings.TrimSpace(raw) == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || port < 0 || port > 65535 {
		return 0, fmt.Errorf("local/devserve: %s=%q is not a port number.\n"+
			"  Set it to 0–65535, or unset it to let the framework bind a free port. "+
			"`allons dev` sets it to the port it reserved for this replica.", PortEnv, raw)
	}
	return port, nil
}

// Start binds the port, records the address, and serves opts.Handler.
//
// It returns an error rather than degrading, because every alternative is worse
// than not starting. A port already held by another process is the case that
// actually happens — two dev sessions in the same project, or a replica that
// crashed while a `go run` child still held its port — and if this returned nil
// after failing to bind, `allons dev` would print a ready line for a port it
// does not own and `allons inspect` would then report on whatever *does* own it.
// A cause and an action beat both (DESIGN.md §14.6).
func Start(opts Options) (*Server, error) {
	log := opts.Log
	if log == nil {
		log = slog.Default()
	}
	if opts.Handler == nil {
		return nil, errors.New("local/devserve: Options.Handler is nil, so there would be " +
			"nothing on the port.\n  Pass the framework handler from App.Handler().")
	}

	addr := net.JoinHostPort(loopback, strconv.Itoa(opts.Port))
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, bindError(opts.Port, err)
	}

	s := &Server{
		url: "http://" + ln.Addr().String(),
		log: log,
		srv: &http.Server{
			Handler:           opts.Handler,
			ReadHeaderTimeout: readHeaderTimeout,
			ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
		},
	}
	if opts.DataDir != "" {
		s.file = filepath.Join(opts.DataDir, EndpointFile)
		s.recorded = s.url + "\n"
		if err := record(s.file, s.recorded); err != nil {
			ln.Close()
			return nil, err
		}
	}

	go func() {
		// http.ErrServerClosed is the expected end of every dev session.
		if err := s.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("developer inspector stopped serving",
				slog.String("url", s.url), slog.String("err", err.Error()))
		}
	}()
	return s, nil
}

// URL is the base address the server is answering on, with no trailing slash —
// the same string that was written to EndpointFile.
func (s *Server) URL() string { return s.url }

// Close stops serving and removes the rendezvous file.
//
// Removing it is half the point of writing it. `allons inspect` treats a
// recorded address that nothing answers as a crash signature — "the process it
// belonged to has stopped" — so a file left behind by an orderly quit would make
// the normal case read as a crash, and a developer would learn to ignore the one
// message that is worth reading.
func (s *Server) Close(ctx context.Context) error {
	var err error
	s.closed.Do(func() {
		// Shutdown before unlinking, so that a request in flight is finished
		// against a file that still describes where it was served.
		err = s.srv.Shutdown(ctx)
		if err != nil {
			// Bounded shutdown is the framework's rule, not a failure to report
			// upwards past the unlink: a dev listener that outlives its deadline
			// must not keep the process alive (DESIGN.md §16.4).
			s.log.Warn("developer inspector did not shut down in time",
				slog.String("url", s.url), slog.String("err", err.Error()))
			_ = s.srv.Close()
		}
		s.unrecord()
	})
	return err
}

// unrecord removes the rendezvous file, and only if it still holds this server's
// own address.
//
// A replica that crashed and was restarted leaves the *new* process's address in
// the file; unlinking it because this Server happens to be closing would make
// the running replica undiscoverable and would look exactly like the bug this
// whole file fixes.
func (s *Server) unrecord() {
	if s.file == "" {
		return
	}
	switch b, err := os.ReadFile(s.file); {
	case errors.Is(err, fs.ErrNotExist):
		return
	case err == nil && string(b) != s.recorded:
		s.log.Warn("leaving an inspector address that another process recorded",
			slog.String("path", s.file), slog.String("ours", strings.TrimSpace(s.recorded)))
		return
	}
	if err := os.Remove(s.file); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// Worth a line and not worth failing shutdown: the consequence is a
		// stale address, which `allons inspect` already reports as a stopped
		// process with the action to restart it.
		s.log.Warn("could not remove the inspector address file",
			slog.String("path", s.file), slog.String("err", err.Error()))
	}
}

// record writes the address atomically, because `allons inspect` may read it at
// any instant. A plain truncating write has a window in which the file exists
// and is empty, and an empty file is a different sentence from a missing one —
// the reader would report "recorded no address" for a replica that is starting
// normally.
func record(path, content string) error {
	tmp := path + ".tmp-" + strconv.Itoa(os.Getpid())
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return fmt.Errorf("local/devserve: cannot record the inspector address in %s: %w.\n"+
			"  The inspector is listening, but `allons inspect` finds a replica by reading "+
			"that file — check the directory's permissions.", filepath.Dir(path), err)
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("local/devserve: cannot record the inspector address at %s: %w.\n"+
			"  The inspector is listening, but `allons inspect` finds a replica by reading "+
			"that file — check the directory's permissions.", path, err)
	}
	return nil
}

// bindError says which port failed and what to do about it, and the two cases
// differ because the fix does: a port that was *asked for* is held by something
// else, and a port the kernel was asked to choose failing at all means loopback
// itself is unavailable.
func bindError(port int, err error) error {
	if port == 0 {
		return fmt.Errorf("local/devserve: cannot bind the developer inspector to %s: %w.\n"+
			"  The framework asked the kernel for any free loopback port and got none, which "+
			"means %[1]s is unavailable to this process — check a sandbox or firewall policy "+
			"that blocks loopback listeners.", loopback, err)
	}
	return fmt.Errorf("local/devserve: cannot bind the developer inspector to %s:%d: %w.\n"+
		"  Another process holds that port — most often a previous `allons dev` for this "+
		"replica that has not exited. Stop it, or unset %s to let the framework bind a free "+
		"port instead.", loopback, port, err, PortEnv)
}
