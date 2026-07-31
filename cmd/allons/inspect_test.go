package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// These drive `allons inspect` and `allons explain` through the real command,
// against a real application on a real SQLite file, reached over real HTTP.
//
// The cases that matter most are the ones where there is nothing to inspect,
// because that is the common case: the inspector lives in a running dev-build
// process (DESIGN.md §14.5), so a stopped replica, a release build, and a chain
// the ring has already dropped are all ordinary outcomes and all three must read
// as a sentence naming what to do. A test that only exercised a healthy replica
// would leave the three most likely paths uncovered.
//
// The build-tagged halves are in inspect_dev_test.go and inspect_release_test.go:
// the *same* application is a dev build under `-tags allons_dev` and a release
// build without it, so the two files assert the two behaviours the developer meets
// from one harness.

// ── a real replica ──────────────────────────────────────────────────────────

// inspectCounter is the smallest legal reducer: a kind this build can name, so
// `tx.Emit` produces an operation the log accepts. It writes nothing, because
// what is under test is the inspector's view of the log rather than any
// projection of it.
type inspectCounter struct{}

func (inspectCounter) Kind() string          { return "test.inc" }
func (inspectCounter) SchemaVersion() uint32 { return 1 }
func (inspectCounter) MinReadable() uint32   { return 1 }

// Apply writes nothing, so it reports no rows — a different statement from not
// knowing what it wrote, and the right one here (local.TouchedEverything would
// ask every state projection for a full recompute for an operation that moved
// no state at all).
func (inspectCounter) Apply(*local.Tx, local.OpHeader, []byte) (local.Touched, error) {
	return local.TouchedRows(), nil
}

// replicaFixture is a project with one running replica in it, reachable exactly
// as the CLI reaches one in the field.
type replicaFixture struct {
	// Dir is the project root, so `cli(t, f.Dir, "inspect")` needs no flags
	// (DESIGN.md §17.1).
	Dir string
	// DataDir is the replica's data directory, where the endpoint file lives.
	DataDir string
	// URL is the address the application is serving on.
	URL string

	app *local.App
}

// startReplica opens a real application, serves its handler on a loopback port,
// and records the address where §17.1's targeting will find it.
//
// It writes the endpoint file itself because no build binds a port yet — `allons
// dev` reserves one and nothing listens (cmd/allons/dev.go). That is the same
// substitution the fixture would drop the day the framework binds it: the CLI
// reads the file either way, and what is under test here is the CLI.
func startReplica(t *testing.T, routes func(*local.App) http.Handler) *replicaFixture {
	t.Helper()
	ctx := context.Background()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/notes\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, manifestDir, "dev", defaultReplica)

	app, err := local.Open(ctx, local.Config{
		AppID:   "dev.example.inspected",
		DataDir: dataDir,
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
		Schema: local.Schema{
			AppSchemaVersion:     1,
			AppSchemaMinReadable: 1,
			Reducers:             local.MustReducers(inspectCounter{}),
		},
		Routes: routes,
	})
	if err != nil {
		t.Fatalf("opening the application under inspection: %v", err)
	}
	t.Cleanup(func() { _ = app.Close(context.Background()) })

	srv := httptest.NewServer(app.Handler())
	t.Cleanup(srv.Close)

	f := &replicaFixture{Dir: dir, DataDir: dataDir, URL: srv.URL, app: app}
	f.record(t, srv.URL)
	return f
}

// record writes the endpoint file, which is how a stopped replica and a running
// one differ from the CLI's side.
func (f *replicaFixture) record(t *testing.T, url string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.DataDir, endpointFile), []byte(url+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// commitRoutes is the application under inspection: one route that writes and
// one that does not. The second is what a partial chain is made of — a 200 with
// no operation behind it is the failure the correlation panel exists to expose.
func commitRoutes(a *local.App) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /inc", func(w http.ResponseWriter, r *http.Request) {
		ws, ok := a.Active()
		if !ok {
			http.Error(w, "no workspace", http.StatusServiceUnavailable)
			return
		}
		err := ws.Commit(r.Context(), func(tx *local.Tx) error {
			if _, err := tx.Emit("test.inc", []byte{1}); err != nil {
				return err
			}
			tx.Notify("local:test-changed",
				local.EntityRef{Model: "test", ID: local.NewID(), Fields: []string{"pos"}})
			return nil
		})
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("X-Allons-Echo", "suppress")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("POST /noop", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	return mux
}

// post sends one mutating request and returns the correlation id the framework
// issued for it, which is the identifier a developer copies out of a browser.
func (f *replicaFixture) post(t *testing.T, path string) string {
	t.Helper()
	resp, err := http.Post(f.URL+path, "application/x-www-form-urlencoded", nil)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST %s = %d", path, resp.StatusCode)
	}
	id := resp.Header.Get("X-Allons-Request")
	if id == "" {
		t.Fatal("the framework issued no correlation id, so there is nothing to explain")
	}
	f.app.Events().Flush()
	return id
}

// ── no running replica: the common case ─────────────────────────────────────

// A stopped replica must produce a sentence naming what to start. The inspector
// is served by the application itself, so "nothing is listening" is the expected
// state most of the time, and a dial error would describe what this command
// tried instead of what the developer should do (DESIGN.md §14.6).
func TestInspectorVerbsNameWhatToStartWhenNothingIsRunning(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/notes\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, args := range [][]string{{"inspect"}, {"inspect", "ops"}, {"explain", "req_9f4c"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			res := cli(t, dir, args...)
			// Exit 1, not 2: the invocation was correct and the answer is no
			// (exit.go).
			if res.Code != exitFailed {
				t.Fatalf("exit %d, want %d", res.Code, exitFailed)
			}
			for _, want := range []string{"is not running", "allons dev", endpointFile} {
				if !strings.Contains(res.Err, want) {
					t.Errorf("the failure does not mention %q:\n%s", want, res.Err)
				}
			}
			if strings.Contains(res.Err, "connect") || strings.Contains(res.Err, "dial") {
				t.Errorf("the failure reads as a connection error rather than an instruction:\n%s", res.Err)
			}
		})
	}
}

// An editor asks for JSON even from the failing path, and the action has to stay
// a separate field: an editor renders it as the fix, which it cannot do with the
// two sentences glued together.
func TestUnreachableReplicaHonoursJSON(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/notes\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res := cli(t, dir, "explain", "req_9f4c", "--json")
	obj := firstJSON(t, res.Out)
	if obj["event"] != "unreachable" {
		t.Errorf("event = %v", obj["event"])
	}
	action, _ := obj["action"].(string)
	if !strings.Contains(action, "allons dev") {
		t.Errorf("the action does not name the command to run: %v", obj)
	}
	if obj["cause"] == nil || obj["cause"] == "" {
		t.Errorf("no cause: %v", obj)
	}
	if res.Code != exitFailed {
		t.Errorf("exit %d, want %d", res.Code, exitFailed)
	}
}

// A recorded address with nothing behind it is a different fault from an absent
// one — the process was there and has since stopped — and the two must not print
// the same sentence, because only one of them means "you started it and it died".
func TestARecordedAddressThatNoLongerAnswersSaysSo(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"),
		[]byte("module example.com/notes\n\ngo 1.25.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(dir, manifestDir, "dev", defaultReplica)
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dead := closedAddress(t)
	if err := os.WriteFile(filepath.Join(dataDir, endpointFile), []byte(dead), 0o600); err != nil {
		t.Fatal(err)
	}

	res := cli(t, dir, "inspect")
	if res.Code != exitFailed {
		t.Fatalf("exit %d, want %d", res.Code, exitFailed)
	}
	for _, want := range []string{"recorded its inspector at", dead, "has stopped", "allons dev"} {
		if !strings.Contains(res.Err, want) {
			t.Errorf("the failure does not mention %q:\n%s", want, res.Err)
		}
	}
}

// closedAddress returns a loopback address that nothing is listening on, by
// binding one and releasing it.
func closedAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := "http://" + l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// ── targeting ───────────────────────────────────────────────────────────────

// The four §17.1 overrides decide which replica's address is read, which is what
// makes them load-bearing here rather than decorative. Two replicas and no flag
// is an error carrying the list, never a coin flip.
func TestInspectResolvesTheReplicaBeforeTheAddress(t *testing.T) {
	t.Parallel()
	proj := generatedProject(t)
	writeManifestJSON(t, proj, `{"app_id":"dev.example.notes","data_dir":".allons/dev","replicas":["alice","bob"]}`)

	res := cli(t, proj, "inspect")
	if res.Code != exitUsage {
		t.Fatalf("exit %d on ambiguous targeting, want %d", res.Code, exitUsage)
	}
	for _, want := range []string{"2 replicas", "--replica", "alice", "bob"} {
		if !strings.Contains(res.Err, want) {
			t.Errorf("the ambiguity message is missing %q:\n%s", want, res.Err)
		}
	}

	// Naming one resolves the ambiguity and the failure then names that replica.
	res = cli(t, proj, "inspect", "--replica", "bob")
	if res.Code != exitFailed || !strings.Contains(res.Err, "replica bob is not running") {
		t.Errorf("--replica did not select bob (exit %d):\n%s", res.Code, res.Err)
	}
	// And --data-dir moves the whole lookup, which is what makes it usable
	// against a directory no manifest mentions.
	elsewhere := t.TempDir()
	res = cli(t, proj, "inspect", "--replica", "bob", "--data-dir", elsewhere)
	if res.Code != exitFailed || !strings.Contains(res.Err, elsewhere) {
		t.Errorf("--data-dir was not honoured (exit %d):\n%s", res.Code, res.Err)
	}
}

// Outside a project there is no manifest and no data directory to guess at, so
// the answer is the §17.1 one: an error naming `--app`, not a search.
func TestInspectorVerbsOutsideAProject(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, args := range [][]string{{"inspect"}, {"explain", "req_9f4c"}} {
		res := cli(t, dir, args...)
		if res.Code != exitUsage {
			t.Errorf("%v exited %d outside a project, want %d", args, res.Code, exitUsage)
		}
		if !strings.Contains(res.Err, "--app") {
			t.Errorf("%v does not name the fallback for running outside a project:\n%s", args, res.Err)
		}
	}
}

// ── usage ───────────────────────────────────────────────────────────────────

func TestInspectorVerbUsageErrors(t *testing.T) {
	t.Parallel()
	proj := generatedProject(t)

	cases := []struct {
		name string
		args []string
		want []string
	}{
		{"no identifier", []string{"explain"}, []string{"request id or an operation id"}},
		{"two identifiers", []string{"explain", "req_a", "req_b"}, []string{"takes one identifier"}},
		{"unknown subcommand", []string{"inspect", "nonesuch"}, []string{"unknown inspect subcommand", "ops"}},
		// A flag that applies to one subcommand must not be silently ignored by
		// another: the command would print something plausible that answers a
		// different question than the one typed.
		{"--from without ops", []string{"inspect", "--from", "7"}, []string{"--from", "inspect ops"}},
		{"--open and --replica disagree", []string{"inspect", "--open", "bob", "--replica", "carol"},
			[]string{"--open", "--replica"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := cli(t, proj, tc.args...)
			if res.Code != exitUsage {
				t.Fatalf("exit %d, want %d", res.Code, exitUsage)
			}
			for _, want := range tc.want {
				if !strings.Contains(res.Err, want) {
					t.Errorf("the message is missing %q:\n%s", want, res.Err)
				}
			}
		})
	}
}

// The subcommands DESIGN.md §17 documents and this milestone does not implement
// refuse with the milestone that brings them, exactly as the top-level stubs do.
// A silent "unknown subcommand" for something the design document describes
// sends the developer looking for a typo they did not make.
//
// `invites` left this list at v0.2.0: its stub said "roles and invitations at
// v0.2.0", which stopped being true the moment §9 landed, and a refusal naming a
// milestone that has shipped reads as a broken command rather than an
// unfinished one. It is implemented and tested by
// TestInspectInvitesNeedsARunningReplica and by the panel tests in
// local/inspector.
func TestInspectSubcommandsThatAreNotHereYet(t *testing.T) {
	t.Parallel()
	proj := generatedProject(t)
	for sub, arrives := range map[string]string{"bundle": "v0.6.0"} {
		res := cli(t, proj, "inspect", sub)
		if res.Code != exitUsage {
			t.Errorf("inspect %s exited %d, want %d", sub, res.Code, exitUsage)
		}
		if !strings.Contains(res.Err, "not implemented yet") || !strings.Contains(res.Err, arrives) {
			t.Errorf("inspect %s does not name its milestone:\n%s", sub, res.Err)
		}
	}
}

// An address that belongs to something else is the third failure a developer
// meets, and it must not be reported as a broken replica or crash on the body.
func TestAnAddressThatIsNotAnInspector(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("<html><body>somebody else's application</body></html>"))
	}))
	defer srv.Close()

	res := cli(t, t.TempDir(), "inspect", "--url", srv.URL)
	if res.Code != exitFailed {
		t.Fatalf("exit %d, want %d", res.Code, exitFailed)
	}
	if !strings.Contains(res.Err, "inspector panel") {
		t.Errorf("the failure does not say the reply was not a panel:\n%s", res.Err)
	}
}

// `--url` is the escape hatch §14.5's "available in CI, over SSH" depends on, so
// it must not require a project, a manifest, or a data directory.
func TestURLNeedsNoProject(t *testing.T) {
	t.Parallel()
	res := cli(t, t.TempDir(), "inspect", "--url", closedAddress(t))
	if res.Code != exitFailed {
		t.Fatalf("exit %d, want %d", res.Code, exitFailed)
	}
	if strings.Contains(res.Err, "go.mod") || strings.Contains(res.Err, "--app") {
		t.Errorf("--url resolved a project it does not need:\n%s", res.Err)
	}
	if !strings.Contains(res.Err, "nothing is listening") {
		t.Errorf("the failure does not name what it found:\n%s", res.Err)
	}
}

func TestNormalizeBaseIsForgiving(t *testing.T) {
	t.Parallel()
	// A bare host:port typed under pressure, a full panel URL pasted out of a
	// browser, and a trailing slash all name the same replica.
	for _, in := range []string{
		"http://127.0.0.1:8080",
		"127.0.0.1:8080",
		"http://127.0.0.1:8080/",
		"http://127.0.0.1:8080/_allons/dev",
		"  http://127.0.0.1:8080/_allons/dev/  \n",
	} {
		if got := normalizeBase(in); got != "http://127.0.0.1:8080" {
			t.Errorf("normalizeBase(%q) = %q", in, got)
		}
	}
	if got := normalizeBase("  \n"); got != "" {
		t.Errorf("an empty recording must not become an address: %q", got)
	}
}

// A framework refusal is already written as one sentence of cause and one of
// action (DESIGN.md §14.6), so relaying it is a re-indent rather than a rewrite.
func TestRelayedRefusalKeepsCauseAndAction(t *testing.T) {
	t.Parallel()
	err := relayed("the developer inspector is not in this build\n" +
		"  Rebuild with `-tags dev` to mount it\n  at /_allons/dev.")
	re, ok := err.(*replicaError)
	if !ok {
		t.Fatalf("relayed returned %T", err)
	}
	if re.Cause != "the developer inspector is not in this build" {
		t.Errorf("cause = %q", re.Cause)
	}
	if re.Action != "Rebuild with `-tags dev` to mount it at /_allons/dev." {
		t.Errorf("action = %q", re.Action)
	}
}
