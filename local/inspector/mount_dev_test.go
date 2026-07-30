//go:build dev || allons_dev

package inspector_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
	"github.com/FelineStateMachine/allons/local/inspector"
)

// The mount, end to end (DESIGN.md §14.5).
//
// Everything else in this package tests the panels against a Source built in the
// test. This file tests the *production* Source and the *production* middleware
// position: a request through the framework's own handler chain, and panels read
// through local's dev-tagged adapter. Without it, a mistake in the adapter — a
// registry not passed, a read handle not wired, the recorder installed outside
// requestIDMW — would pass every other test in the package and ship broken.
//
// It runs under `-tags dev` (what `allons dev` passes) or `-tags allons_dev` (the
// framework's own tag, which does not also switch Wails into dev mode).

func devHarness(t *testing.T) *harness {
	t.Helper()
	return newHarness(t, func(c *local.Config) {
		c.Routes = func(a *local.App) http.Handler {
			mux := http.NewServeMux()
			mux.HandleFunc("POST /inc", func(w http.ResponseWriter, r *http.Request) {
				ws, ok := a.Active()
				if !ok {
					http.Error(w, "no workspace", http.StatusServiceUnavailable)
					return
				}
				// The request context carries the correlation id the framework's
				// own middleware installed, so the change event's origin names
				// this request without the handler doing anything special.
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
			return mux
		}
	})
}

func TestMountedInspectorServesThePanels(t *testing.T) {
	h := devHarness(t)

	rec := httptest.NewRecorder()
	h.app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_allons/dev", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /_allons/dev = %d: %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("content type = %q", ct)
	}
	// The framework's CSP forbids inline script, so a panel that needed one would
	// silently not run inside the WebView (§11.1).
	if strings.Contains(rec.Body.String(), "<script") {
		t.Error("the inspector page contains a script tag, which the framework's CSP blocks")
	}

	// A panel route and the JSON route are reachable through the same mount, and
	// the mount does not shadow the framework's own /_allons/ routes.
	for _, path := range []string{"/_allons/dev/panel/peers", "/_allons/dev/data", "/_allons/status"} {
		rec = httptest.NewRecorder()
		h.app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusOK {
			t.Errorf("GET %s = %d", path, rec.Code)
		}
	}
}

// The adapter has to hand over the registries and a real read handle, and the
// recorder has to sit where it sees the framework's correlation id. One request
// through the real chain proves all of it at once.
func TestMountedInspectorRecordsARealRequest(t *testing.T) {
	h := devHarness(t)

	rec := httptest.NewRecorder()
	h.app.Handler().ServeHTTP(rec, httptest.NewRequest("POST", "/inc", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /inc = %d: %s", rec.Code, rec.Body.String())
	}
	reqID := rec.Header().Get("X-Allons-Request")
	if reqID == "" {
		t.Fatal("the framework did not set a correlation id on the response")
	}
	h.app.Events().Flush()

	var snap inspector.Snapshot
	deadline := time.Now().Add(3 * time.Second)
	for {
		body := httptest.NewRecorder()
		h.app.Handler().ServeHTTP(body, httptest.NewRequest("GET", "/_allons/dev/data", nil))
		if body.Code != http.StatusOK {
			t.Fatalf("GET data = %d", body.Code)
		}
		snap = inspector.Snapshot{}
		if err := json.Unmarshal(body.Body.Bytes(), &snap); err != nil {
			t.Fatal(err)
		}
		if len(snap.Chains) == 1 && len(snap.Chains[0].Notices) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the mounted inspector did not record the request: %+v", snap.Chains)
		}
		time.Sleep(10 * time.Millisecond)
	}

	chain := snap.Chains[0]
	if chain.Request != reqID {
		t.Errorf("chain request = %q, want the id the framework issued (%q)", chain.Request, reqID)
	}
	if chain.Path != "/inc" || chain.Status != http.StatusOK {
		t.Errorf("chain = %s → %d", chain.Path, chain.Status)
	}
	if chain.Echo != "suppress" {
		t.Errorf("echo = %q, want suppress", chain.Echo)
	}
	if len(chain.Ops) != 1 || chain.Ops[0].Kind != "test.inc" {
		t.Fatalf("the chain does not name the operation the request emitted: %+v", chain.Ops)
	}
	if chain.Notices[0].Request != reqID {
		t.Errorf("the change event is not tied to the request: %+v", chain.Notices[0])
	}

	// The registries reached the panels through the adapter, which is the half
	// the hand-built Source in the other tests cannot prove.
	w := snap.Workspaces[0]
	if len(w.Reduce.Reducers) == 0 {
		t.Error("no reducer reached the panel — the adapter did not pass the registry")
	}
	if len(w.Reduce.Projections) != 2 {
		t.Errorf("%d projections reached the panel, want 2", len(w.Reduce.Projections))
	}
	if w.Replica == "" || w.LastCommand.Total != 1 {
		t.Errorf("the adapter did not wire a usable read handle: replica=%q log=%d",
			w.Replica, w.LastCommand.Total)
	}
	if snap.Process.DataDir == "" || snap.Process.Build == "" {
		t.Errorf("the process panel is missing build identity: %+v", snap.Process)
	}
	if len(snap.Process.Vocabulary) == 0 {
		t.Error("the frozen vocabulary did not reach the panel")
	}
}

// The inspector must not record its own traffic: its panels are not commands, and
// a page refresh must not evict the command being debugged from a bounded ring.
func TestMountedInspectorDoesNotRecordItself(t *testing.T) {
	h := devHarness(t)
	for range 3 {
		rec := httptest.NewRecorder()
		h.app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_allons/dev", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /_allons/dev = %d", rec.Code)
		}
	}

	body := httptest.NewRecorder()
	h.app.Handler().ServeHTTP(body, httptest.NewRequest("GET", "/_allons/dev/data", nil))
	var snap inspector.Snapshot
	if err := json.Unmarshal(body.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.Chains) != 0 {
		t.Errorf("the inspector recorded %d of its own requests", len(snap.Chains))
	}
}
