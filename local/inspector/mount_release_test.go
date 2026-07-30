//go:build !dev && !allons_dev

package inspector_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The release build's half of the same contract (DESIGN.md §14.5): the inspector
// is compiled out, and the route says so instead of returning a bare 404 that
// reads as a broken framework.
//
// The stronger claim — that no inspector code is linked into a release binary —
// is structural rather than testable from here: inspector_release.go names
// local/inspector nowhere, so there is no import for the linker to keep. What
// this test can hold is the behaviour a developer meets.
func TestInspectorIsCompiledOutOfReleaseBuilds(t *testing.T) {
	h := newHarness(t)

	rec := httptest.NewRecorder()
	h.app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_allons/dev", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /_allons/dev = %d in a release build, want 404", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "-tags dev") {
		t.Errorf("the refusal does not name the fix (§14.6): %q", body)
	}

	// And the framework's own routes are unaffected by the mount being a stub.
	rec = httptest.NewRecorder()
	h.app.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/_allons/status", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("GET /_allons/status = %d", rec.Code)
	}
}
