//go:build dev || allons_dev

package local

import (
	"context"
	"encoding/json"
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
	"github.com/FelineStateMachine/allons/local/inspector"
)

// The dev build binds a real localhost port, and these tests reach it the way
// `allons inspect` does: read the address the replica recorded, then fetch a
// panel over TCP (DESIGN.md §14.5, §17).
//
// Nothing here asserts a struct field. The bug this closes was a port that was
// reserved, passed in an environment variable, and never bound by anybody — a
// state in which every field held the right number and no socket existed.

const probeTimeout = 5 * time.Second

// devApp opens and starts an application with its own data directory, and
// returns it with the address it recorded.
func devApp(t *testing.T) (*App, string) {
	t.Helper()
	cfg := testConfig(t)
	app := openTestApp(t, cfg)
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return app, readRecorded(t, cfg.DataDir)
}

// readRecorded reads <data-dir>/inspector.url, which is the only rendezvous
// `allons inspect` has (cmd/allons/inspect.go).
func readRecorded(t *testing.T, dataDir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dataDir, devserve.EndpointFile))
	if err != nil {
		t.Fatalf("a started dev build must record its inspector address: %v", err)
	}
	base := strings.TrimSpace(string(b))
	if !strings.HasPrefix(base, "http://127.0.0.1:") {
		t.Fatalf("recorded address %q is not a loopback address — the inspector serves "+
			"operation identifiers, peer state and quarantine contents, and must never be "+
			"reachable from the network", base)
	}
	return base
}

// panelJSON fetches one panel as `allons inspect` fetches it, over TCP, and
// decodes it into the inspector's own types so a renamed field fails here rather
// than rendering an empty column.
func panelJSON(t *testing.T, base string) inspector.Snapshot {
	t.Helper()
	client := &http.Client{Timeout: probeTimeout}
	resp, err := client.Get(base + "/_allons/dev?format=json")
	if err != nil {
		t.Fatalf("GET %s/_allons/dev: %v", base, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		t.Fatalf("reading the panel: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s/_allons/dev = %s: %s", base, resp.Status, body)
	}
	var snap inspector.Snapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		t.Fatalf("the panel did not answer with a snapshot: %v\n%s", err, body)
	}
	return snap
}

// ephemeral makes ALLONS_DEV_PORT unset for the duration of a test, whatever the
// developer's shell has in it, and restores it afterwards.
func ephemeral(t *testing.T) {
	t.Helper()
	t.Setenv(devserve.PortEnv, "")
	os.Unsetenv(devserve.PortEnv)
}

// The claim of §14.5, end to end: a dev build's inspector is reachable from
// outside the process, and it is the *real* inspector — it reports this
// application's own data directory rather than a stub.
func TestDevBuildServesTheInspectorOverTCP(t *testing.T) {
	ephemeral(t)
	app, base := devApp(t)

	snap := panelJSON(t, base)
	if snap.Process.DataDir != app.DataDir() {
		t.Errorf("the panel reports data dir %q, want %q", snap.Process.DataDir, app.DataDir())
	}
	if snap.Process.AppID != app.Config().AppID {
		t.Errorf("the panel reports app %q, want %q", snap.Process.AppID, app.Config().AppID)
	}

	// The same listener carries the framework's own routes, because it serves the
	// whole handler: §17.2's ready line is the application's URL and the inspector
	// is a path on it.
	client := &http.Client{Timeout: probeTimeout}
	resp, err := client.Get(base + "/_allons/status")
	if err != nil {
		t.Fatalf("GET %s/_allons/status: %v", base, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /_allons/status over the dev port = %s", resp.Status)
	}
}

// `allons dev` reserves a port per replica and passes it in ALLONS_DEV_PORT. The
// framework must bind *that* port: the ready line and the manifest both name it,
// and binding a different one would make both of them wrong.
func TestDevBuildBindsThePortAllonsDevReserved(t *testing.T) {
	port := freeLoopbackPort(t)
	t.Setenv(devserve.PortEnv, fmt.Sprint(port))

	_, base := devApp(t)
	if want := fmt.Sprintf("http://127.0.0.1:%d", port); base != want {
		t.Fatalf("recorded %q, want %q", base, want)
	}
	panelJSON(t, base)
}

// A port already in use fails Start with a cause and an action, and does not
// panic (DESIGN.md §14.6). Starting anyway would let `allons dev` advertise an
// address this process does not own, and `allons inspect` would then report on
// whatever does.
func TestDevBuildRefusesAPortInUse(t *testing.T) {
	held, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	port := held.Addr().(*net.TCPAddr).Port
	t.Setenv(devserve.PortEnv, fmt.Sprint(port))

	cfg := testConfig(t)
	app := openTestApp(t, cfg)
	err = app.Start(context.Background())
	if err == nil {
		t.Fatal("Start succeeded while another listener held the port")
	}
	for _, want := range []string{fmt.Sprintf("127.0.0.1:%d", port), "Another process holds that port"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not mention %q:\n%v", want, err)
		}
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, devserve.EndpointFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a refused Start recorded an address anyway (err = %v)", err)
	}
}

// Two replicas at once, which is the case `allons dev --replicas 3` runs: their
// own port and their own inspector.url under their own data dir (DESIGN.md §17).
// A shared port or a shared file would point every `allons inspect` at whichever
// replica started last.
func TestTwoReplicasAreBothReachableAndDistinct(t *testing.T) {
	ephemeral(t)
	alice, aliceBase := devApp(t)
	bob, bobBase := devApp(t)

	if aliceBase == bobBase {
		t.Fatalf("both replicas recorded %s", aliceBase)
	}
	if alice.DataDir() == bob.DataDir() {
		t.Fatal("the two replicas share a data directory, so this proves nothing")
	}

	// Each address must answer for its *own* replica. Comparing the data
	// directory the panel reports is what catches the failure that matters: two
	// addresses that both reach one process.
	for _, r := range []struct {
		name string
		app  *App
		base string
	}{{"alice", alice, aliceBase}, {"bob", bob, bobBase}} {
		snap := panelJSON(t, r.base)
		if snap.Process.DataDir != r.app.DataDir() {
			t.Errorf("%s's address %s reports data dir %q, want %q",
				r.name, r.base, snap.Process.DataDir, r.app.DataDir())
		}
	}
}

// Close stops accepting and removes the address (DESIGN.md §16.4's first step).
// A recorded address that outlives its process is what `allons inspect` reports
// as a crash — so an orderly quit must leave none, or the crash signature becomes
// the normal case and stops being read.
func TestCloseStopsListeningAndUnrecordsTheAddress(t *testing.T) {
	ephemeral(t)
	cfg := testConfig(t)
	app, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := app.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	base := readRecorded(t, cfg.DataDir)
	panelJSON(t, base)

	if err := app.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, devserve.EndpointFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("%s survived a clean shutdown (err = %v)", devserve.EndpointFile, err)
	}
	if conn, err := net.DialTimeout("tcp", strings.TrimPrefix(base, "http://"), probeTimeout); err == nil {
		conn.Close()
		t.Errorf("%s still accepts connections after Close", base)
	}
}

// freeLoopbackPort reserves and releases a port, exactly as cmd/allons/dev.go
// does before passing it to the child process.
func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserving a port: %v", err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}
