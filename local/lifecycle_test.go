package local

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// testConfig is the smallest configuration that opens: an application id, a
// data directory the test owns, and nothing else. Everything it omits is a
// default that the ten-minute path also relies on, so exercising it here is
// exercising the scaffolded application.
func testConfig(t *testing.T) Config {
	t.Helper()
	return Config{
		AppID:   "dev.example.test",
		DataDir: t.TempDir(),
		// Quiet by default: a test that fails should be readable, and the
		// framework logs one line per migration and per workspace open.
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		// Offline by default, so that a test about effects or the dev listener does
		// not bind a UDP socket on the way past. Under `-tags iroh` the default
		// (autostart on) is a real endpoint, and thirty tests that do not mention
		// sync should not each open one. replication_test.go leaves it at the
		// default on purpose — the default is part of what it asserts.
		Sync: SyncConfig{Autostart: AutostartOff},
	}
}

func openTestApp(t *testing.T, cfg Config) *App {
	t.Helper()
	app, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() {
		if err := app.Close(context.Background()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})
	return app
}

func TestOpenCreatesLayoutAndBootstrapsAWorkspace(t *testing.T) {
	cfg := testConfig(t)
	app := openTestApp(t, cfg)

	for _, sub := range []string{"keys/user.key", "workspaces/index.json"} {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, sub)); err != nil {
			t.Errorf("expected %s to exist: %v", sub, err)
		}
	}

	ws, ok := app.Active()
	if !ok {
		t.Fatal("AutoWorkspace is the default bootstrap, so a workspace must be active")
	}
	if ws.Name() != "Personal" {
		t.Errorf("workspace name = %q, want %q", ws.Name(), "Personal")
	}
	if got := app.Workspaces(); len(got) != 1 || !got[0].Active {
		t.Errorf("Workspaces() = %+v, want exactly one active entry", got)
	}
}

// The key file is a device identity. A mode that lets another account on the
// machine read it makes every future signature meaningless, so opening must
// refuse rather than warn.
func TestOpenRefusesAWorldReadableKey(t *testing.T) {
	cfg := testConfig(t)
	app := openTestApp(t, cfg)
	_ = app

	keyPath := filepath.Join(cfg.DataDir, "keys", "user.key")
	if err := os.Chmod(keyPath, 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := Open(context.Background(), Config{AppID: cfg.AppID, DataDir: cfg.DataDir})
	if err == nil {
		t.Fatal("expected Open to refuse a world-readable key")
	}
	if !strings.Contains(err.Error(), "chmod 600") {
		t.Errorf("error should tell the user how to fix it, got: %v", err)
	}
}

// A restart must reopen the same workspace rather than minting a second
// "Personal", and the replica identity must survive — a new replica id on every
// launch would break sequence monotonicity, which DESIGN.md §16.2 calls the one
// thing that genuinely corrupts a workspace.
func TestReopenKeepsWorkspaceAndIdentity(t *testing.T) {
	cfg := testConfig(t)

	first, err := Open(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ws, _ := first.Active()
	firstID := ws.ID()
	firstReplica := ws.impl.replicaID
	if err := first.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	second := openTestApp(t, cfg)
	ws2, ok := second.Active()
	if !ok {
		t.Fatal("the previously active workspace must be active again")
	}
	if ws2.ID() != firstID {
		t.Errorf("workspace id changed across restart: %s -> %s", firstID.Short(), ws2.ID().Short())
	}
	if ws2.impl.replicaID != firstReplica {
		t.Error("replica identity changed across restart")
	}
	if got := len(second.Workspaces()); got != 1 {
		t.Errorf("restart created %d workspaces, want 1", got)
	}
}

func TestCreateAndSwitchWorkspaces(t *testing.T) {
	ctx := context.Background()
	app := openTestApp(t, testConfig(t))

	other, err := app.CreateWorkspace(ctx, "Work")
	if err != nil {
		t.Fatal(err)
	}
	// Creating must not steal the window the user is looking at.
	if active, _ := app.Active(); active.ID() == other.ID() {
		t.Error("CreateWorkspace should not activate the new workspace")
	}
	if err := app.SetActive(ctx, other.ID()); err != nil {
		t.Fatal(err)
	}
	active, _ := app.Active()
	if active.ID() != other.ID() {
		t.Error("SetActive did not switch")
	}

	var unknown WorkspaceID
	unknown[0] = 0xff
	if err := app.SetActive(ctx, unknown); !errors.Is(err, ErrNotFound) {
		t.Errorf("SetActive on an unknown workspace = %v, want ErrNotFound", err)
	}
}

func TestLeaveWorkspaceRemovesTheDatabase(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	app := openTestApp(t, cfg)

	ws, err := app.CreateWorkspace(ctx, "Temporary")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(cfg.DataDir, "workspaces", ws.ID().String())
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
	if err := app.LeaveWorkspace(ctx, ws.ID()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Errorf("workspace directory still present after LeaveWorkspace: %v", err)
	}
	if _, err := app.OpenWorkspace(ctx, ws.ID()); !errors.Is(err, ErrNotFound) {
		t.Errorf("OpenWorkspace after leaving = %v, want ErrNotFound", err)
	}
}

// The index is a cache of state that lives in the workspace databases. Losing
// it must be survivable, because the alternative is a user whose workspaces
// vanish over a JSON parse error.
func TestCorruptIndexIsRebuilt(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)

	app := openTestApp(t, cfg)
	if _, err := app.CreateWorkspace(ctx, "Work"); err != nil {
		t.Fatal(err)
	}
	if err := app.Close(ctx); err != nil {
		t.Fatal(err)
	}

	indexPath := filepath.Join(cfg.DataDir, "workspaces", "index.json")
	if err := os.WriteFile(indexPath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	recovered, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open with a corrupt index must recover, got: %v", err)
	}
	defer recovered.Close(ctx)
	if got := len(recovered.Workspaces()); got != 2 {
		t.Errorf("rebuilt index has %d workspaces, want 2", got)
	}
}

// ── the transaction contract ────────────────────────────────────────────────

func TestCommitIsAtomicAndPublishesAfterCommit(t *testing.T) {
	ctx := context.Background()
	app := openTestApp(t, testConfig(t))
	ws, _ := app.Active()

	ch, unsubscribe := app.Events().Subscribe("local:things-changed")
	defer unsubscribe()

	err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE things (workspace_id BLOB, id BLOB, v TEXT) STRICT`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	id := NewID()
	err = ws.Commit(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO things VALUES (?, ?, ?)`, tx.WorkspaceID(), id, "kept"); err != nil {
			return err
		}
		tx.Notify("local:things-changed", EntityRef{Model: "things", ID: id, Fields: []string{"v"}})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	// A returning Commit means the row is durable, so the event that follows
	// can only ever describe committed state.
	app.Events().Flush()
	select {
	case ev := <-ch:
		if len(ev.Detail.Entities) != 1 || ev.Detail.Entities[0] != id.String() {
			t.Errorf("event entities = %v, want [%s]", ev.Detail.Entities, id)
		}
		if ev.Detail.Origin == nil || ev.Detail.Origin.Replica == "" {
			t.Error("a local commit's event must carry its origin, or the window that caused it cannot suppress its own echo")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no change event published after commit")
	}

	sentinel := errors.New("abort")
	err = ws.Commit(ctx, func(tx *Tx) error {
		if _, err := tx.Exec(`INSERT INTO things VALUES (?, ?, ?)`, tx.WorkspaceID(), NewID(), "rolled back"); err != nil {
			return err
		}
		tx.Notify("local:things-changed")
		return sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("Commit = %v, want the handler's own error", err)
	}

	var n int
	if err := ws.Read().QueryRowContext(ctx, `SELECT COUNT(*) FROM things`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("things has %d rows, want 1 — the aborted commit was not rolled back", n)
	}
}

// The read handle is the last line of defence in DESIGN.md §3.2a: even if
// generated code hands a query-only handle a write, the driver must refuse it.
func TestReadHandleRejectsWrites(t *testing.T) {
	ctx := context.Background()
	app := openTestApp(t, testConfig(t))
	ws, _ := app.Active()

	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE t (x INTEGER) STRICT`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	db, ok := ws.Read().(*sql.DB)
	if !ok {
		t.Skip("Read() is not a *sql.DB; the driver-level guard is covered in local/store")
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO t VALUES (1)`); err == nil {
		t.Fatal("the read pool accepted a write")
	}
}

func TestConcurrentCommitsSerialize(t *testing.T) {
	ctx := context.Background()
	app := openTestApp(t, testConfig(t))
	ws, _ := app.Active()

	if err := ws.Commit(ctx, func(tx *Tx) error {
		_, err := tx.Exec(`CREATE TABLE counter (n INTEGER NOT NULL) STRICT`)
		if err != nil {
			return err
		}
		_, err = tx.Exec(`INSERT INTO counter VALUES (0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	const goroutines, each = 8, 20
	var wg sync.WaitGroup
	errs := make(chan error, goroutines*each)
	for range goroutines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				err := ws.Commit(ctx, func(tx *Tx) error {
					_, err := tx.Exec(`UPDATE counter SET n = n + 1`)
					return err
				})
				if err != nil {
					errs <- err
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent commit failed: %v", err)
	}

	var n int
	if err := ws.Read().QueryRowContext(ctx, `SELECT n FROM counter`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if want := goroutines * each; n != want {
		t.Errorf("counter = %d, want %d — a commit was lost", n, want)
	}
}

// Every commit takes one clock reading, and the reading is persisted, so a
// clock that jumps backwards across a restart cannot regress (DESIGN.md §7.2).
func TestClockIsMonotonicAcrossRestart(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)

	frozen := time.Now()
	cfg.Clock = func() time.Time { return frozen }

	first, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ws, _ := first.Active()
	if err := ws.Commit(ctx, func(tx *Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	before := ws.impl.clock.Last()
	if err := first.Close(ctx); err != nil {
		t.Fatal(err)
	}

	// The machine's clock has gone backwards an hour.
	cfg.Clock = func() time.Time { return frozen.Add(-time.Hour) }
	second, err := Open(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close(ctx)

	ws2, _ := second.Active()
	if err := ws2.Commit(ctx, func(tx *Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if after := ws2.impl.clock.Last(); after <= before {
		t.Errorf("clock regressed across restart: %d -> %d", before, after)
	}
}

// ── HTTP surface ────────────────────────────────────────────────────────────

func TestHandlerResolvesTheActiveWorkspace(t *testing.T) {
	cfg := testConfig(t)
	var seen WorkspaceID
	cfg.Routes = func(app *App) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /notes", func(w http.ResponseWriter, r *http.Request) {
			seen = WorkspaceFrom(r.Context()).ID()
			w.WriteHeader(http.StatusOK)
		})
		return mux
	}
	app := openTestApp(t, cfg)
	active, _ := app.Active()

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/notes", nil))

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if seen != active.ID() {
		t.Error("handler did not receive the active workspace")
	}
	if rec.Header().Get(requestHeader) == "" {
		t.Error("every response needs a request id — the event bridge keys echo suppression on it")
	}
	if rec.Header().Get("Content-Security-Policy") == "" {
		t.Error("missing CSP: the WebView must not be able to reach a remote origin")
	}
}

func TestExplicitWorkspaceRoute(t *testing.T) {
	ctx := context.Background()
	cfg := testConfig(t)
	var seen WorkspaceID
	cfg.Routes = func(app *App) http.Handler {
		mux := http.NewServeMux()
		mux.HandleFunc("GET /notes", func(w http.ResponseWriter, r *http.Request) {
			seen = WorkspaceFrom(r.Context()).ID()
		})
		return mux
	}
	app := openTestApp(t, cfg)
	other, err := app.CreateWorkspace(ctx, "Work")
	if err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/w/"+other.ID().String()+"/notes", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if seen != other.ID() {
		t.Error("the /w/{workspace}/ form must resolve the segment, not the active workspace")
	}

	rec = httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/w/not-an-id/notes", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("malformed workspace segment = %d, want 400", rec.Code)
	}
}

// A routing bug must fail loudly on the first request rather than returning a
// nil that segfaults three frames later (DESIGN.md §11.1).
func TestWorkspaceFromPanicsWithAnActionableMessage(t *testing.T) {
	defer func() {
		v := recover()
		if v == nil {
			t.Fatal("WorkspaceFrom must panic when no workspace is in context")
		}
		if msg, _ := v.(string); !strings.Contains(msg, "middleware") {
			t.Errorf("panic message should name the missing middleware, got: %v", v)
		}
	}()
	WorkspaceFrom(context.Background())
}

func TestRequireWorkspaceRedirects(t *testing.T) {
	cfg := testConfig(t)
	cfg.Bootstrap = BuiltinWelcome()
	cfg.Routes = func(app *App) http.Handler {
		mux := http.NewServeMux()
		mux.Handle("GET /notes", RequireWorkspace(http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })))
		return mux
	}
	app := openTestApp(t, cfg)

	if _, ok := app.Active(); ok {
		t.Fatal("BuiltinWelcome must not create a workspace")
	}

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/notes", nil))
	if rec.Code != http.StatusSeeOther {
		t.Errorf("full request status = %d, want 303", rec.Code)
	}
	if got := rec.Header().Get("Location"); got != "/_allons/welcome" {
		t.Errorf("Location = %q, want the configured welcome path", got)
	}

	// A partial request cannot follow a 303 the way a browser navigation does,
	// so htmx is told to redirect instead.
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/notes", nil)
	req.Header.Set("HX-Request-Type", "partial")
	app.Handler().ServeHTTP(rec, req)
	if got := rec.Header().Get("HX-Redirect"); got != "/_allons/welcome" {
		t.Errorf("HX-Redirect = %q, want the welcome path", got)
	}
}

func TestBuiltinWelcomeCreatesAWorkspace(t *testing.T) {
	cfg := testConfig(t)
	cfg.Bootstrap = BuiltinWelcome()
	app := openTestApp(t, cfg)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/_allons/welcome", strings.NewReader("name=Acme"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	app.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303: %s", rec.Code, rec.Body.String())
	}
	ws, ok := app.Active()
	if !ok || ws.Name() != "Acme" {
		t.Errorf("welcome screen did not create and activate the workspace (ok=%v)", ok)
	}
}

func TestBridgeJSCarriesTheSchemaTopics(t *testing.T) {
	cfg := testConfig(t)
	cfg.Schema = Schema{Models: []Model{{Name: "Note", Table: "notes", Topic: "local:notes-changed"}}}
	app := openTestApp(t, cfg)

	rec := httptest.NewRecorder()
	app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_allons/bridge.js", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"local:notes-changed", TopicWorkspaceChanged, "X-Allons-Echo", "suppress"} {
		if !strings.Contains(body, want) {
			t.Errorf("bridge.js is missing %q", want)
		}
	}
	// The bridge embeds the active workspace, so caching it across a switch
	// would filter events against the wrong one.
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestAppIDValidation(t *testing.T) {
	for _, tc := range []struct{ id, why string }{
		{"", "empty"},
		{"notes", "no dot"},
		{"dev..notes", "empty label"},
		{"dev/example", "path separator"},
		{"../escape", "traversal"},
	} {
		if _, err := Open(context.Background(), Config{AppID: tc.id, DataDir: t.TempDir()}); err == nil {
			t.Errorf("AppID %q (%s) was accepted", tc.id, tc.why)
		}
	}
}
