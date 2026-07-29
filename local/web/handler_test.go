package web

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/FelineStateMachine/allons/local"
)

// logSink collects the framework's slog output so a test can assert both what
// was logged and what was not. It is mutex-guarded because the race detector
// is part of the contract here.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *logSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *logSink) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

// captureLogs redirects the default logger for the duration of one test, so
// the 500 path can be asserted instead of splattering stderr.
func captureLogs(t *testing.T) *logSink {
	t.Helper()
	sink := &logSink{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(sink, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return sink
}

func TestHandlerErrorMapping(t *testing.T) {
	cases := []struct {
		name       string
		err        error
		wantStatus int
		wantBody   string
	}{
		{"not found", local.ErrNotFound, http.StatusNotFound, "no longer exists"},
		{"forbidden", local.ErrForbidden, http.StatusForbidden, "does not permit"},
		{"read only", local.ErrReadOnly, http.StatusServiceUnavailable, "recovering"},
		{"malformed", local.Malformed("body", nil), http.StatusBadRequest, "could not be read"},
		{"malformed id", local.ErrMalformedID, http.StatusBadRequest, "could not be read"},
		{"validation", local.Invalid("title", "required"), http.StatusUnprocessableEntity, `data-field="title"`},
		{"invalid component", Invalid(text("<em>pick a title</em>")), http.StatusUnprocessableEntity, "pick a title"},
		{"unmapped", errors.New("disk on fire"), http.StatusInternalServerError, "Something went wrong"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			rec := httptest.NewRecorder()
			Handler(func(http.ResponseWriter, *http.Request) error {
				return tc.err
			}).ServeHTTP(rec, partialRequest("POST", "/notes"))

			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body %q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), tc.wantBody) {
				t.Errorf("body = %q, want it to contain %q", rec.Body.String(), tc.wantBody)
			}
			if got := rec.Header().Get("X-Allons-Echo"); got != echoDispatch {
				t.Errorf("X-Allons-Echo = %q, want %q on an error path", got, echoDispatch)
			}
			if got, want := rec.Header().Get("Content-Type"), contentTypeHTML; got != want {
				t.Errorf("Content-Type = %q, want %q", got, want)
			}
		})
	}
}

func TestHandlerMappingSeesThroughWrapping(t *testing.T) {
	// Domain code wraps for context; the mapping still has to land, because
	// errors.Is/As is what makes `return err` from three layers down correct.
	wrap := func(err error) error {
		return fmt.Errorf("repo: load note: %w", fmt.Errorf("store: %w", err))
	}
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"not found", wrap(local.ErrNotFound), http.StatusNotFound},
		{"forbidden", wrap(local.ErrForbidden), http.StatusForbidden},
		{"read only", wrap(local.ErrReadOnly), http.StatusServiceUnavailable},
		{"malformed", wrap(local.Malformed("multipart", errors.New("eof"))), http.StatusBadRequest},
		{"malformed id", wrap(local.ErrMalformedID), http.StatusBadRequest},
		{"validation", wrap(local.Invalid("title", "required")), http.StatusUnprocessableEntity},
		{"invalid component", wrap(Invalid(text("nope"))), http.StatusUnprocessableEntity},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			captureLogs(t)
			rec := httptest.NewRecorder()
			Handler(func(http.ResponseWriter, *http.Request) error { return tc.err }).
				ServeHTTP(rec, partialRequest("POST", "/notes"))
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestHandlerUnmappedErrorLogsAndSaysNothing(t *testing.T) {
	sink := captureLogs(t)

	r := partialRequest("POST", "/notes")
	r = r.WithContext(local.WithRequestID(r.Context(), "req-4242"))

	rec := httptest.NewRecorder()
	Handler(func(http.ResponseWriter, *http.Request) error {
		return errors.New("connection to the mothership refused")
	}).ServeHTTP(rec, r)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "mothership") {
		t.Errorf("500 body leaked the cause: %q", rec.Body.String())
	}
	logged := sink.String()
	for _, want := range []string{"req-4242", "mothership", "/notes"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log = %q, want it to contain %q", logged, want)
		}
	}
}

func TestHandlerRecoversPanic(t *testing.T) {
	// local.WorkspaceFrom panics on a routing bug. That must become a 500 with
	// the explanation in the log, never a dead process (DESIGN.md §11.1).
	sink := captureLogs(t)

	r := partialRequest("GET", "/notes")
	r = r.WithContext(local.WithRequestID(r.Context(), "req-panic"))

	rec := httptest.NewRecorder()
	Handler(func(http.ResponseWriter, *http.Request) error {
		_ = local.WorkspaceFrom(r.Context())
		return nil
	}).ServeHTTP(rec, r)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}
	if got := rec.Header().Get("X-Allons-Echo"); got != echoDispatch {
		t.Errorf("X-Allons-Echo = %q, want %q", got, echoDispatch)
	}
	logged := sink.String()
	for _, want := range []string{"panicked", "req-panic", "workspace middleware"} {
		if !strings.Contains(logged, want) {
			t.Errorf("log = %q, want it to contain %q", logged, want)
		}
	}
	if !strings.Contains(logged, "stack") {
		t.Errorf("log = %q, want a stack trace", logged)
	}
	if strings.Contains(rec.Body.String(), "middleware") {
		t.Errorf("500 body leaked the panic message: %q", rec.Body.String())
	}
}

func TestHandlerPassesThroughErrAbortHandler(t *testing.T) {
	// The server raises this to drop a connection deliberately; swallowing it
	// would leave a half-written response open.
	captureLogs(t)
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Errorf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	Handler(func(http.ResponseWriter, *http.Request) error {
		panic(http.ErrAbortHandler)
	}).ServeHTTP(httptest.NewRecorder(), partialRequest("GET", "/"))
}

func TestHandlerNilErrorWritesNothingExtra(t *testing.T) {
	rec := httptest.NewRecorder()
	Handler(func(w http.ResponseWriter, r *http.Request) error {
		return Fragment(w, r, text("ok"))
	}).ServeHTTP(rec, partialRequest("GET", "/"))
	if got := rec.Body.String(); got != "ok" {
		t.Errorf("body = %q, want %q", got, "ok")
	}
}

func TestParamID(t *testing.T) {
	id := local.NewID()

	t.Run("parses", func(t *testing.T) {
		r := httptest.NewRequest("GET", "/notes/"+id.String(), nil)
		r.SetPathValue("id", id.String())
		got, err := ParamID(r, "id")
		if err != nil {
			t.Fatalf("ParamID: %v", err)
		}
		if got != id {
			t.Errorf("ParamID = %v, want %v", got, id)
		}
	})

	t.Run("malformed is a 400, not a mystery 404", func(t *testing.T) {
		captureLogs(t)
		r := partialRequest("GET", "/notes/nope")
		r.SetPathValue("id", "nope")
		_, err := ParamID(r, "id")
		if !errors.Is(err, local.ErrMalformedID) {
			t.Fatalf("err = %v, want ErrMalformedID", err)
		}
		rec := httptest.NewRecorder()
		Handler(func(http.ResponseWriter, *http.Request) error { return err }).ServeHTTP(rec, r)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("status = %d, want 400", rec.Code)
		}
	})

	t.Run("absent", func(t *testing.T) {
		_, err := ParamID(httptest.NewRequest("GET", "/notes", nil), "id")
		var me *local.MalformedError
		if !errors.As(err, &me) {
			t.Fatalf("err = %v, want *local.MalformedError", err)
		}
	})
}
