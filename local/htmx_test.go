package local

import (
	"net/http/httptest"
	"testing"
)

// DESIGN.md §11.2 names HX-Request-Type as the full-page/partial discriminator.
// No released htmx sends it: 2.0.x does not, and neither does the 4.0 beta.
// What arrives is HX-Request on every htmx-initiated request and HX-Boosted
// when hx-boost intercepted an ordinary navigation.
//
// This table is the contract, and it is here rather than only in local/web
// because RequireWorkspace makes the same decision — a redirect that guesses
// wrong sends a full-page 303 into an htmx swap target, which replaces a
// fragment with a whole document.
func TestIsPartialReadsTheHeadersHtmxActuallySends(t *testing.T) {
	for _, tc := range []struct {
		name    string
		headers map[string]string
		partial bool
	}{
		{"plain navigation", nil, false},
		{"htmx swap", map[string]string{"HX-Request": "true"}, true},
		{"boosted navigation", map[string]string{"HX-Request": "true", "HX-Boosted": "true"}, false},
		// Honoured first, so a future htmx that does introduce it wins.
		{"explicit partial", map[string]string{"HX-Request-Type": "partial"}, true},
		{"explicit full", map[string]string{"HX-Request-Type": "full", "HX-Request": "true"}, false},
		// htmx's boolean convention is the literal string "true".
		{"non-boolean HX-Request", map[string]string{"HX-Request": "1"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("GET", "/notes", nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			if got := isPartialRequest(r); got != tc.partial {
				t.Errorf("isPartialRequest = %v, want %v", got, tc.partial)
			}
		})
	}
}
