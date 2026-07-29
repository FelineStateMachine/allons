package web

import (
	"context"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// text is the simplest possible component: it writes a literal.
func text(s string) Component {
	return ComponentFunc(func(_ context.Context, w io.Writer) error {
		_, err := io.WriteString(w, s)
		return err
	})
}

// shell is a Layout that makes the full-page form unmistakable in assertions.
func shell(c Component) Component {
	return ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if _, err := io.WriteString(w, "<html><body>"); err != nil {
			return err
		}
		if err := c.Render(ctx, w); err != nil {
			return err
		}
		_, err := io.WriteString(w, "</body></html>")
		return err
	})
}

func partialRequest(method, target string) *http.Request {
	r := httptest.NewRequest(method, target, nil)
	r.Header.Set("HX-Request-Type", "partial")
	return r
}

func TestIsPartial(t *testing.T) {
	for _, tc := range []struct {
		header string
		want   bool
	}{
		{"", false},
		{"full", false},
		{"partial", true},
		{"fragment", true},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		if tc.header != "" {
			r.Header.Set("HX-Request-Type", tc.header)
		}
		if got := IsPartial(r); got != tc.want {
			t.Errorf("IsPartial(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

func TestRenderFullVersusFragment(t *testing.T) {
	// One handler, two requests: the property that keeps a desktop app
	// bookmarkable (DESIGN.md §11.2).
	h := Handler(func(w http.ResponseWriter, r *http.Request) error {
		return Render(w, r, shell, text("<p>notes</p>"))
	})

	full := httptest.NewRecorder()
	h.ServeHTTP(full, httptest.NewRequest("GET", "/notes", nil))
	if got, want := full.Body.String(), "<html><body><p>notes</p></body></html>"; got != want {
		t.Errorf("full page body = %q, want %q", got, want)
	}

	frag := httptest.NewRecorder()
	h.ServeHTTP(frag, partialRequest("GET", "/notes"))
	if got, want := frag.Body.String(), "<p>notes</p>"; got != want {
		t.Errorf("fragment body = %q, want %q", got, want)
	}

	for name, rec := range map[string]*httptest.ResponseRecorder{"full": full, "partial": frag} {
		// Every header IsPartial consults has to be listed, or a cache could
		// serve a fragment to a plain navigation.
		want := "HX-Request-Type, HX-Request, HX-Boosted"
		if got := rec.Header().Get("Vary"); got != want {
			t.Errorf("%s Vary = %q, want %q", name, got, want)
		}
		if got, want := rec.Header().Get("Content-Type"), contentTypeHTML; got != want {
			t.Errorf("%s Content-Type = %q, want %q", name, got, want)
		}
		if rec.Code != http.StatusOK {
			t.Errorf("%s status = %d, want 200", name, rec.Code)
		}
	}
}

func TestRenderNilLayout(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := Render(rec, httptest.NewRequest("GET", "/", nil), nil, text("bare")); err != nil {
		t.Fatalf("Render: %v", err)
	}
	if got := rec.Body.String(); got != "bare" {
		t.Errorf("body = %q, want %q", got, "bare")
	}
}

func TestEchoVerdicts(t *testing.T) {
	// The verdict table from DESIGN.md §11.3. Getting the default wrong is the
	// difference between a redundant refresh and stale data on screen.
	cases := []struct {
		name string
		call func(http.ResponseWriter, *http.Request) error
		want string
	}{
		{"Render", func(w http.ResponseWriter, r *http.Request) error {
			return Render(w, r, shell, text("x"))
		}, echoSuppress},
		{"Fragment", func(w http.ResponseWriter, r *http.Request) error {
			return Fragment(w, r, text("x"))
		}, echoSuppress},
		{"NoContent", NoContent, echoDispatch},
		{"Redirect", func(w http.ResponseWriter, r *http.Request) error {
			return Redirect(w, r, "/elsewhere")
		}, echoDispatch},
		{"error path", func(w http.ResponseWriter, r *http.Request) error {
			return errNoElement
		}, echoDispatch},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			rec := httptest.NewRecorder()
			Handler(tc.call).ServeHTTP(rec, partialRequest("POST", "/"))
			if got := rec.Header().Get("X-Allons-Echo"); got != tc.want {
				t.Errorf("X-Allons-Echo = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNoContent(t *testing.T) {
	rec := httptest.NewRecorder()
	if err := NoContent(rec, partialRequest("POST", "/")); err != nil {
		t.Fatalf("NoContent: %v", err)
	}
	if rec.Code != http.StatusNoContent {
		t.Errorf("status = %d, want 204", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("body = %q, want empty", rec.Body.String())
	}
}

func TestRedirect(t *testing.T) {
	t.Run("partial", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if err := Redirect(rec, partialRequest("POST", "/notes"), "/notes/1"); err != nil {
			t.Fatalf("Redirect: %v", err)
		}
		if rec.Code != http.StatusOK {
			t.Errorf("status = %d, want 200", rec.Code)
		}
		if got := rec.Header().Get("HX-Redirect"); got != "/notes/1" {
			t.Errorf("HX-Redirect = %q, want %q", got, "/notes/1")
		}
		if got := rec.Header().Get("Location"); got != "" {
			t.Errorf("Location = %q, want none for a partial", got)
		}
	})

	t.Run("full", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if err := Redirect(rec, httptest.NewRequest("POST", "/notes", nil), "/notes/1"); err != nil {
			t.Fatalf("Redirect: %v", err)
		}
		if rec.Code != http.StatusSeeOther {
			t.Errorf("status = %d, want 303", rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "/notes/1" {
			t.Errorf("Location = %q, want %q", got, "/notes/1")
		}
		if got := rec.Header().Get("HX-Redirect"); got != "" {
			t.Errorf("HX-Redirect = %q, want none for a full request", got)
		}
	})
}

func TestRetarget(t *testing.T) {
	rec := httptest.NewRecorder()
	Retarget(rec, "#banner")
	if got := rec.Header().Get("HX-Retarget"); got != "#banner" {
		t.Errorf("HX-Retarget = %q, want %q", got, "#banner")
	}
}

func TestHTML(t *testing.T) {
	tpl := template.Must(template.New("card").Parse(`<b>{{.}}</b>`))

	rec := httptest.NewRecorder()
	if err := Fragment(rec, partialRequest("GET", "/"), HTML(tpl, "card", "<script>")); err != nil {
		t.Fatalf("Fragment: %v", err)
	}
	if got, want := rec.Body.String(), "<b>&lt;script&gt;</b>"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}

	// An empty name executes the template itself.
	rec = httptest.NewRecorder()
	if err := Fragment(rec, partialRequest("GET", "/"), HTML(tpl, "", "hi")); err != nil {
		t.Fatalf("Fragment: %v", err)
	}
	if got, want := rec.Body.String(), "<b>hi</b>"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

func TestRenderErrorLeavesNoPartialBody(t *testing.T) {
	// Buffering is what makes this possible: a component that fails after
	// writing must not leave a 200 with truncated HTML on the wire.
	captureLogs(t)
	broken := ComponentFunc(func(_ context.Context, w io.Writer) error {
		io.WriteString(w, "<p>half")
		return io.ErrUnexpectedEOF
	})
	rec := httptest.NewRecorder()
	Handler(func(w http.ResponseWriter, r *http.Request) error {
		return Fragment(w, r, broken)
	}).ServeHTTP(rec, partialRequest("GET", "/"))

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "half") {
		t.Errorf("body leaked the truncated render: %q", rec.Body.String())
	}
}

func TestOOB(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{`<div id="badge">3</div>`, `<div id="badge" hx-swap-oob="true">3</div>`},
		{`<br id="x"/>`, `<br id="x" hx-swap-oob="true"/>`},
		{"\n  <li>a</li>", "\n  <li hx-swap-oob=\"true\">a</li>"},
		{`<!-- note --><p id="p">x</p>`, `<!-- note --><p id="p" hx-swap-oob="true">x</p>`},
		{`<a href="/?a=>b" id="q">x</a>`, `<a href="/?a=>b" id="q" hx-swap-oob="true">x</a>`},
	} {
		rec := httptest.NewRecorder()
		if err := Fragment(rec, partialRequest("GET", "/"), OOB(text(tc.in))); err != nil {
			t.Fatalf("OOB(%q): %v", tc.in, err)
		}
		if got := rec.Body.String(); got != tc.want {
			t.Errorf("OOB(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestOOBWithoutElement(t *testing.T) {
	err := OOB(text("just words")).Render(context.Background(), io.Discard)
	if err == nil {
		t.Fatal("want an error when there is no element to mark")
	}
}
