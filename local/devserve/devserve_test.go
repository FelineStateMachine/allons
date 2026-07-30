package devserve_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local/devserve"
)

// These tests bind real sockets and fetch over them, because everything this
// package exists to fix is invisible to a test that inspects a struct: the bug it
// closes was a port that was reserved and never bound, and a field holding the
// right number is exactly what that bug looked like.

// probeTimeout bounds every dial and request here. Loopback answers in
// microseconds, so anything slower is a hang, and a hanging test is worse than a
// failing one.
const probeTimeout = 5 * time.Second

// handler answers with a body naming which server it is, so a test with two
// servers running can tell whether it reached the one it meant.
func handler(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s %s", name, r.URL.Path)
	})
}

func start(t *testing.T, opts devserve.Options) *devserve.Server {
	t.Helper()
	if opts.Handler == nil {
		opts.Handler = handler("server")
	}
	s, err := devserve.Start(opts)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close(context.Background()) })
	return s
}

// fetch performs a real HTTP GET over TCP and returns the body.
func fetch(t *testing.T, url string) string {
	t.Helper()
	client := &http.Client{Timeout: probeTimeout}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		t.Fatalf("reading %s: %v", url, err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %s, want 200: %s", url, resp.Status, body)
	}
	return string(body)
}

// recorded reads the rendezvous file `allons inspect` reads.
func recorded(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, devserve.EndpointFile))
	if err != nil {
		t.Fatalf("reading %s: %v", devserve.EndpointFile, err)
	}
	return string(b)
}

// freePort reserves and releases a port, which is how `allons dev` chooses one
// (cmd/allons/dev.go reservePort).
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// The whole point, in one test: a request that arrives over TCP is served, and
// the address it was served on is on disk where `allons inspect` looks for it
// (DESIGN.md §14.5, §17).
func TestServesOverTCPAndRecordsTheAddress(t *testing.T) {
	dir := t.TempDir()
	port := freePort(t)
	s := start(t, devserve.Options{Handler: handler("alice"), DataDir: dir, Port: port})

	want := fmt.Sprintf("http://127.0.0.1:%d", port)
	if s.URL() != want {
		t.Errorf("URL() = %q, want %q — the requested port must be the bound port", s.URL(), want)
	}
	if got := recorded(t, dir); got != want+"\n" {
		t.Errorf("%s holds %q, want %q", devserve.EndpointFile, got, want+"\n")
	}
	if body := fetch(t, s.URL()+"/_allons/dev"); body != "alice /_allons/dev" {
		t.Errorf("body = %q, want the handler's own answer", body)
	}
}

// An unset ALLONS_DEV_PORT must still produce a reachable inspector: the address
// is discovered from the file, not guessed, so an ephemeral port costs nothing.
func TestEphemeralPortIsStillRecordedAndReachable(t *testing.T) {
	dir := t.TempDir()
	s := start(t, devserve.Options{DataDir: dir, Port: 0})

	if !strings.HasPrefix(s.URL(), "http://127.0.0.1:") {
		t.Fatalf("URL() = %q, want a loopback address", s.URL())
	}
	if got := strings.TrimSpace(recorded(t, dir)); got != s.URL() {
		t.Errorf("recorded %q, serving on %q", got, s.URL())
	}
	fetch(t, strings.TrimSpace(recorded(t, dir))+"/")
}

// Loopback only, and not by intention — by measurement. A server on 0.0.0.0
// would publish the inspector's operation identifiers, peer state and quarantine
// contents, and the application's own write routes, to every machine on the
// network.
func TestBindsLoopbackAndNotTheNetwork(t *testing.T) {
	s := start(t, devserve.Options{DataDir: t.TempDir()})

	_, port, err := net.SplitHostPort(strings.TrimPrefix(s.URL(), "http://"))
	if err != nil {
		t.Fatal(err)
	}
	ip := routableIP(t)
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(ip, port), probeTimeout)
	if err == nil {
		conn.Close()
		t.Fatalf("the inspector answered on %s:%s — it must bind 127.0.0.1 only", ip, port)
	}
}

// routableIP finds an address of this machine that is not loopback, so the test
// above has somewhere to prove the server is absent. It skips rather than fails
// when there is none: a sandboxed builder with only `lo` is a legitimate place to
// run the suite.
func routableIP(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Skipf("cannot list interfaces: %v", err)
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || n.IP.IsLoopback() || n.IP.To4() == nil {
			continue
		}
		return n.IP.String()
	}
	t.Skip("this machine has no non-loopback IPv4 address to test against")
	return ""
}

// `allons dev --replicas 3` runs three processes at once, each with its own data
// directory (DESIGN.md §17). Two must not collide, must be individually
// reachable, and must each record their own address — a shared file or a shared
// port would send every `allons inspect` to whichever replica started last.
func TestTwoReplicasGetDistinctPortsAndFiles(t *testing.T) {
	alice, bob := t.TempDir(), t.TempDir()
	a := start(t, devserve.Options{Handler: handler("alice"), DataDir: alice})
	b := start(t, devserve.Options{Handler: handler("bob"), DataDir: bob})

	if a.URL() == b.URL() {
		t.Fatalf("both replicas bound %s", a.URL())
	}
	for _, r := range []struct {
		name string
		dir  string
		srv  *devserve.Server
	}{{"alice", alice, a}, {"bob", bob, b}} {
		got := strings.TrimSpace(recorded(t, r.dir))
		if got != r.srv.URL() {
			t.Errorf("%s recorded %q, serving on %q", r.name, got, r.srv.URL())
		}
		// Fetched through the recorded address rather than through the Server, so
		// this is the path `allons inspect` actually takes.
		if body := fetch(t, got+"/_allons/dev"); body != r.name+" /_allons/dev" {
			t.Errorf("%s's recorded address answered %q", r.name, body)
		}
	}
}

// A clean shutdown removes the address. `allons inspect` reads a recorded
// address that nothing answers as "the process it belonged to has stopped", so
// leaving the file behind would make that sentence the normal case instead of a
// crash signature.
func TestCloseStopsServingAndRemovesTheAddress(t *testing.T) {
	dir := t.TempDir()
	s := start(t, devserve.Options{DataDir: dir})
	url := s.URL()
	fetch(t, url+"/")

	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, devserve.EndpointFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s survived a clean shutdown (err = %v)", devserve.EndpointFile, err)
	}
	if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(url, "http://"), probeTimeout); err == nil {
		conn.Close()
		t.Errorf("%s still accepts connections after Close", url)
	}
	// App.Close is bounded and may be reached twice by a shutdown that also
	// handles a signal (DESIGN.md §16.4), so a second Close must be quiet.
	if err := s.Close(context.Background()); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// A restarted replica has already claimed the rendezvous by the time a stale
// Server closes. Unlinking then would hide a *running* replica, which is the same
// symptom this package exists to remove.
func TestCloseLeavesAnAddressAnotherProcessRecorded(t *testing.T) {
	dir := t.TempDir()
	s := start(t, devserve.Options{DataDir: dir})

	path := filepath.Join(dir, devserve.EndpointFile)
	const theirs = "http://127.0.0.1:65000\n"
	if err := os.WriteFile(path, []byte(theirs), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := recorded(t, dir); got != theirs {
		t.Errorf("%s = %q, want the other process's address left intact", devserve.EndpointFile, got)
	}
}

// A port that is already held must fail with a cause and an action (DESIGN.md
// §14.6), and must not panic. Returning nil would be worse than failing: the
// ready line would advertise a port this process does not own, and `allons
// inspect` would report on whatever does.
func TestAPortInUseFailsWithACauseAndAnAction(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := held.Addr().(*net.TCPAddr).Port

	dir := t.TempDir()
	s, err := devserve.Start(devserve.Options{Handler: handler("x"), DataDir: dir, Port: port})
	if err == nil {
		s.Close(context.Background())
		t.Fatal("Start bound a port another listener holds")
	}
	msg := err.Error()
	for _, want := range []string{
		fmt.Sprintf("127.0.0.1:%d", port), // the cause names the port
		"Another process holds that port", // and the action names the fix
		devserve.PortEnv,
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("the refusal does not mention %q:\n%s", want, msg)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, devserve.EndpointFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a failed Start recorded an address anyway (err = %v)", err)
	}
}

// A failed Start must leave nothing half-open: the listener it did bind has to be
// closed before the error is returned, or a retry on the next save hits its own
// leftover socket.
func TestAFailedStartReleasesThePort(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-a-directory")
	port := freePort(t)

	if s, err := devserve.Start(devserve.Options{Handler: handler("x"), DataDir: dir, Port: port}); err == nil {
		s.Close(context.Background())
		t.Fatal("Start recorded an address in a directory that does not exist")
	}
	l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatalf("the port is still held after a failed Start: %v", err)
	}
	l.Close()
}

func TestStartRefusesANilHandler(t *testing.T) {
	if _, err := devserve.Start(devserve.Options{DataDir: t.TempDir()}); err == nil {
		t.Fatal("Start accepted a nil handler, which would serve an empty port")
	}
}

// PortFromEnv is the bridge between `allons dev`'s reservation and this package.
// A value nobody can parse is an error rather than a silent ephemeral port,
// because the ready line and `allons inspect` would otherwise name a port nobody
// chose.
func TestPortFromEnv(t *testing.T) {
	for _, tc := range []struct {
		set   bool
		value string
		want  int
		fails bool
	}{
		{set: false, want: 0},
		{set: true, value: "", want: 0},
		{set: true, value: "34117", want: 34117},
		{set: true, value: " 34117 ", want: 34117},
		{set: true, value: "0", want: 0},
		{set: true, value: "http://localhost:34117", fails: true},
		{set: true, value: "70000", fails: true},
		{set: true, value: "-1", fails: true},
	} {
		name := "unset"
		// t.Setenv registers the restoration of whatever the environment held
		// before, which is why the unset case sets it first and then unsets it:
		// os.Unsetenv alone would leak into the rest of the suite.
		t.Setenv(devserve.PortEnv, tc.value)
		if tc.set {
			name = fmt.Sprintf("%q", tc.value)
		} else {
			os.Unsetenv(devserve.PortEnv)
		}
		got, err := devserve.PortFromEnv()
		switch {
		case tc.fails && err == nil:
			t.Errorf("%s: PortFromEnv accepted it as %d", name, got)
		case tc.fails:
			if !strings.Contains(err.Error(), devserve.PortEnv) {
				t.Errorf("%s: the refusal does not name the variable: %v", name, err)
			}
		case err != nil:
			t.Errorf("%s: PortFromEnv: %v", name, err)
		case got != tc.want:
			t.Errorf("%s: PortFromEnv = %d, want %d", name, got, tc.want)
		}
	}
}
