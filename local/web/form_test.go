package web

import (
	"bytes"
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/FelineStateMachine/allons/local"
)

// postForm builds an urlencoded request from a query-style string, so a test
// row reads like the request a browser actually sends.
func postForm(body string) *http.Request {
	r := httptest.NewRequest("POST", "/notes", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func fieldCode(t *testing.T, err error, field string) string {
	t.Helper()
	var ve *local.ValidationError
	if !errors.As(err, &ve) {
		t.Fatalf("err = %v, want *local.ValidationError", err)
	}
	if !ve.Has(field) {
		t.Fatalf("err = %v, want a failure on %q", err, field)
	}
	return ve.Code(field)
}

// ── the type table (DESIGN.md §3.4) ─────────────────────────────────────────

type allTypes struct {
	Str   string      `form:"str"`
	Flag  bool        `form:"flag"`
	Num   int         `form:"num"`
	Big   int64       `form:"big"`
	Ratio float64     `form:"ratio"`
	When  time.Time   `form:"when"`
	Ref   local.ID    `form:"ref"`
	Tags  []string    `form:"tags"`
	Nums  []int       `form:"nums"`
	Dates []time.Time `form:"dates"`
	Refs  []local.ID  `form:"refs"`
}

func TestFormTypeTable(t *testing.T) {
	id := local.NewID()
	other := local.NewID()

	body := url.Values{
		"str":   {"hello"},
		"flag":  {"on"},
		"num":   {"42"},
		"big":   {"9007199254740993"},
		"ratio": {"1.5"},
		"when":  {"2024-03-01T10:00:00Z"},
		"ref":   {id.String()},
		"tags":  {"a", "b"},
		"nums":  {"1", "2", "3"},
		"dates": {"2024-03-01", "2024-03-02"},
		"refs":  {id.String(), other.String()},
	}.Encode()

	got, err := Form[allTypes](postForm(body))
	if err != nil {
		t.Fatalf("Form: %v", err)
	}

	if got.Str != "hello" {
		t.Errorf("Str = %q", got.Str)
	}
	if !got.Flag {
		t.Errorf("Flag = false, want true for a checked box")
	}
	if got.Num != 42 {
		t.Errorf("Num = %d", got.Num)
	}
	if got.Big != 9007199254740993 {
		t.Errorf("Big = %d", got.Big)
	}
	if got.Ratio != 1.5 {
		t.Errorf("Ratio = %v", got.Ratio)
	}
	if want := time.Date(2024, 3, 1, 10, 0, 0, 0, time.UTC); !got.When.Equal(want) {
		t.Errorf("When = %v, want %v", got.When, want)
	}
	if got.Ref != id {
		t.Errorf("Ref = %v, want %v", got.Ref, id)
	}
	if len(got.Tags) != 2 || got.Tags[0] != "a" || got.Tags[1] != "b" {
		t.Errorf("Tags = %v", got.Tags)
	}
	if len(got.Nums) != 3 || got.Nums[2] != 3 {
		t.Errorf("Nums = %v", got.Nums)
	}
	if len(got.Dates) != 2 || got.Dates[1].Day() != 2 {
		t.Errorf("Dates = %v", got.Dates)
	}
	if len(got.Refs) != 2 || got.Refs[1] != other {
		t.Errorf("Refs = %v", got.Refs)
	}
}

func TestFormValueTypesZeroWhenAbsent(t *testing.T) {
	// "Value types always yield the zero value" — an absent date is not a
	// malformed one, and an absent number is not a validation failure.
	got, err := Form[allTypes](postForm(""))
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if got.Str != "" || got.Flag || got.Num != 0 || got.Ratio != 0 ||
		!got.When.IsZero() || !got.Ref.IsZero() || got.Tags != nil || got.Nums != nil {
		t.Errorf("want the zero struct, got %+v", got)
	}
}

func TestFormValueTypesZeroWhenEmpty(t *testing.T) {
	// The same fields posted empty, which is what a browser does for every
	// untouched input.
	got, err := Form[allTypes](postForm("str=&flag=&num=&big=&ratio=&when=&ref=&nums=&dates="))
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if got.Str != "" || got.Flag || got.Num != 0 || got.Big != 0 || got.Ratio != 0 ||
		!got.When.IsZero() || !got.Ref.IsZero() {
		t.Errorf("want the zero struct, got %+v", got)
	}
	if len(got.Nums) != 0 || len(got.Dates) != 0 {
		t.Errorf("empty repeated entries should be dropped, got %v / %v", got.Nums, got.Dates)
	}
}

func TestFormParseFailureCodes(t *testing.T) {
	type form struct {
		Num   int       `form:"num"`
		Ratio float64   `form:"ratio"`
		When  time.Time `form:"when"`
		Ref   local.ID  `form:"ref"`
	}
	for _, tc := range []struct{ body, field, code string }{
		{"num=abc", "num", "not_a_number"},
		{"num=9999999999999999999999", "num", "not_a_number"},
		{"ratio=1.2.3", "ratio", "not_a_number"},
		{"when=yesterday", "when", "not_a_time"},
		{"when=2024-13-45", "when", "not_a_time"},
		{"ref=deadbeef", "ref", "not_an_id"},
	} {
		_, err := Form[form](postForm(tc.body))
		if got := fieldCode(t, err, tc.field); got != tc.code {
			t.Errorf("%s: code = %q, want %q", tc.body, got, tc.code)
		}
	}
}

func TestFormCheckboxes(t *testing.T) {
	type form struct {
		Flag bool `form:"flag"`
	}
	for _, tc := range []struct {
		body string
		want bool
	}{
		{"", false},           // unchecked: the browser posts nothing
		{"flag=", false},      // present but empty is no value at all
		{"flag=on", true},     // a checked box with no value attribute
		{"flag=yes", true},    // any present value
		{"flag=true", true},   // an explicit true
		{"flag=1", true},      // an explicit true
		{"flag=false", false}, // an explicit false is honoured, not inverted
		{"flag=0", false},
	} {
		got, err := Form[form](postForm(tc.body))
		if err != nil {
			t.Fatalf("%q: %v", tc.body, err)
		}
		if got.Flag != tc.want {
			t.Errorf("%q: Flag = %v, want %v", tc.body, got.Flag, tc.want)
		}
	}
}

// ── the pointer-semantics table (DESIGN.md §3.4) ────────────────────────────

type pointers struct {
	Note  *string    `form:"note"`
	Due   *time.Time `form:"due"`
	Count *int       `form:"count"`
	Big   *int64     `form:"big"`
	Ratio *float64   `form:"ratio"`
	Flag  *bool      `form:"flag"`
	Ref   *local.ID  `form:"ref"`
}

func TestFormPointerSemantics(t *testing.T) {
	id := local.NewID()

	t.Run("absent is nil for every pointer type", func(t *testing.T) {
		got, err := Form[pointers](postForm(""))
		if err != nil {
			t.Fatalf("Form: %v", err)
		}
		if got.Note != nil || got.Due != nil || got.Count != nil || got.Big != nil ||
			got.Ratio != nil || got.Flag != nil || got.Ref != nil {
			t.Errorf("want all nil, got %+v", got)
		}
	})

	t.Run("empty is absent for everything but *string", func(t *testing.T) {
		got, err := Form[pointers](postForm("note=&due=&count=&big=&ratio=&flag=&ref="))
		if err != nil {
			t.Fatalf("Form: %v", err)
		}
		if got.Note == nil || *got.Note != "" {
			t.Errorf("Note = %v, want a pointer to \"\" — the user cleared it", got.Note)
		}
		if got.Due != nil {
			t.Errorf("Due = %v, want nil", *got.Due)
		}
		if got.Count != nil {
			t.Errorf("Count = %v, want nil", *got.Count)
		}
		if got.Big != nil {
			t.Errorf("Big = %v, want nil", *got.Big)
		}
		if got.Ratio != nil {
			t.Errorf("Ratio = %v, want nil", *got.Ratio)
		}
		if got.Flag != nil {
			t.Errorf("Flag = %v, want nil", *got.Flag)
		}
		if got.Ref != nil {
			t.Errorf("Ref = %v, want nil", *got.Ref)
		}
	})

	t.Run("present and parseable", func(t *testing.T) {
		body := url.Values{
			"note":  {"hi"},
			"due":   {"2024-03-01"},
			"count": {"7"},
			"big":   {"8"},
			"ratio": {"0.25"},
			"flag":  {"on"},
			"ref":   {id.String()},
		}.Encode()
		got, err := Form[pointers](postForm(body))
		if err != nil {
			t.Fatalf("Form: %v", err)
		}
		if got.Note == nil || *got.Note != "hi" {
			t.Errorf("Note = %v", got.Note)
		}
		if got.Due == nil || got.Due.Format("2006-01-02") != "2024-03-01" {
			t.Errorf("Due = %v", got.Due)
		}
		if got.Count == nil || *got.Count != 7 {
			t.Errorf("Count = %v", got.Count)
		}
		if got.Big == nil || *got.Big != 8 {
			t.Errorf("Big = %v", got.Big)
		}
		if got.Ratio == nil || *got.Ratio != 0.25 {
			t.Errorf("Ratio = %v", got.Ratio)
		}
		if got.Flag == nil || !*got.Flag {
			t.Errorf("Flag = %v", got.Flag)
		}
		if got.Ref == nil || *got.Ref != id {
			t.Errorf("Ref = %v", got.Ref)
		}
	})

	t.Run("present and unparseable is a field error", func(t *testing.T) {
		for _, tc := range []struct{ body, field, code string }{
			{"count=abc", "count", "not_a_number"},
			{"big=abc", "big", "not_a_number"},
			{"ratio=abc", "ratio", "not_a_number"},
			{"due=abc", "due", "not_a_time"},
			{"ref=abc", "ref", "not_an_id"},
		} {
			_, err := Form[pointers](postForm(tc.body))
			if got := fieldCode(t, err, tc.field); got != tc.code {
				t.Errorf("%s: code = %q, want %q", tc.body, got, tc.code)
			}
		}
	})
}

// ── repeats, unknowns, limits ───────────────────────────────────────────────

func TestFormRepeatedValueBoundToScalar(t *testing.T) {
	type form struct {
		Title string   `form:"title"`
		Note  *string  `form:"note"`
		Tags  []string `form:"tags"`
	}
	for _, tc := range []struct{ body, field string }{
		{"title=a&title=b", "title"},
		{"note=a&note=b", "note"},
	} {
		_, err := Form[form](postForm(tc.body))
		if got := fieldCode(t, err, tc.field); got != "repeated" {
			t.Errorf("%s: code = %q, want %q", tc.body, got, "repeated")
		}
	}

	// The same repeat bound to a slice is the normal case.
	got, err := Form[form](postForm("tags=a&tags=b"))
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if len(got.Tags) != 2 {
		t.Errorf("Tags = %v", got.Tags)
	}
}

func TestFormIgnoresUnknownFields(t *testing.T) {
	// Browsers and extensions add fields; strictness here breaks real pages.
	type form struct {
		Title string `form:"title"`
		notes string
		Skip  string `form:"-"`
		Bare  string
	}
	got, err := Form[form](postForm("title=t&_csrf=x&grammarly=1&utm_source=y&Skip=z&Bare=w"))
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if got.Title != "t" {
		t.Errorf("Title = %q", got.Title)
	}
	if got.Skip != "" || got.Bare != "" {
		t.Errorf("only `form:`-tagged fields should bind, got %+v", got)
	}
	_ = got.notes
}

func TestFormBodyLimit(t *testing.T) {
	type form struct {
		Title string `form:"title"`
	}
	r := postForm("title=" + strings.Repeat("x", 512))
	r = r.WithContext(WithLimits(r.Context(), local.Limits{MaxFormBytes: 32}))

	_, err := Form[form](r)
	var me *local.MalformedError
	if !errors.As(err, &me) {
		t.Fatalf("err = %v, want *local.MalformedError", err)
	}

	captureLogs(t)
	rec := httptest.NewRecorder()
	Handler(func(http.ResponseWriter, *http.Request) error { return err }).ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestFormEmbeddedStruct(t *testing.T) {
	type common struct {
		Title string `form:"title"`
	}
	type form struct {
		common
		Body string `form:"body"`
	}
	got, err := Form[form](postForm("title=t&body=b"))
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if got.Title != "t" || got.Body != "b" {
		t.Errorf("got %+v", got)
	}
}

func TestFormUnsupportedFieldTypePanics(t *testing.T) {
	// A programming error, so it fails loudly on the first request in dev and
	// Handler's recover turns it into a 500 with the reason in the log.
	type form struct {
		Weird complex128 `form:"weird"`
	}
	defer func() {
		v := recover()
		if v == nil {
			t.Fatal("want a panic for an unsupported field type")
		}
		if !strings.Contains(v.(string), "unsupported field type") {
			t.Errorf("panic = %v", v)
		}
	}()
	_, _ = Form[form](postForm("weird=1"))
}

func TestFormNonStruct(t *testing.T) {
	if _, err := Form[int](postForm("")); err == nil {
		t.Fatal("want an error for a non-struct T")
	}
}

// ── validation tags ─────────────────────────────────────────────────────────

func TestFormValidationTags(t *testing.T) {
	type form struct {
		Title string   `form:"title" validate:"required,min=3,max=8"`
		Kind  string   `form:"kind" validate:"oneof=note task"`
		Code  string   `form:"code" validate:"len=4"`
		Count int      `form:"count" validate:"min=1,max=10"`
		Tags  []string `form:"tags" validate:"min=1,max=2"`
		Opt   *string  `form:"opt" validate:"min=2"`
	}
	for _, tc := range []struct{ name, body, field, code string }{
		{"required absent", "", "title", "required"},
		{"required empty", "title=", "title", "required"},
		{"required blank", "title=%20%20", "title", "required"},
		{"string too short", "title=ab", "title", "too_short"},
		{"string too long", "title=abcdefghij", "title", "too_long"},
		{"oneof", "title=abc&kind=recipe", "kind", "not_allowed"},
		{"len", "title=abc&code=abc", "code", "wrong_length"},
		{"number too small", "title=abc&count=0", "count", "too_short"},
		{"number too large", "title=abc&count=11", "count", "too_long"},
		{"slice too long", "title=abc&tags=a&tags=b&tags=c", "tags", "too_long"},
		{"pointer constrained when present", "title=abc&opt=a", "opt", "too_short"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Form[form](postForm(tc.body))
			if got := fieldCode(t, err, tc.field); got != tc.code {
				t.Errorf("code = %q, want %q", got, tc.code)
			}
		})
	}

	t.Run("constraints skip absent optional fields", func(t *testing.T) {
		// `min` on an optional field must not quietly make it mandatory, and a
		// *string the user cleared has nothing to measure.
		got, err := Form[form](postForm("title=abc&kind=note&code=abcd&opt="))
		if err != nil {
			t.Fatalf("Form: %v", err)
		}
		if got.Opt == nil || *got.Opt != "" {
			t.Errorf("Opt = %v, want a pointer to \"\"", got.Opt)
		}

		// The same fields simply not sent.
		if _, err := Form[form](postForm("title=abc&kind=note&code=abcd")); err != nil {
			t.Fatalf("Form: %v", err)
		}
	})

	t.Run("required rejects a cleared pointer", func(t *testing.T) {
		type req struct {
			Note *string `form:"note" validate:"required"`
		}
		for _, body := range []string{"", "note="} {
			_, err := Form[req](postForm(body))
			if got := fieldCode(t, err, "note"); got != "required" {
				t.Errorf("%q: code = %q, want %q", body, got, "required")
			}
		}
	})

	t.Run("params carry the bound", func(t *testing.T) {
		_, err := Form[form](postForm("title=ab"))
		var ve *local.ValidationError
		if !errors.As(err, &ve) {
			t.Fatalf("err = %v", err)
		}
		if got := ve.Fields[0].Params["min"]; got != "3" {
			t.Errorf("Params[min] = %q, want %q", got, "3")
		}
	})
}

type validatedForm struct {
	Start string `form:"start"`
	End   string `form:"end"`
}

// Validate is the escape hatch for anything the tags cannot express.
func (f *validatedForm) Validate() error {
	if f.Start != "" && f.End != "" && f.End < f.Start {
		return local.Invalid("end", "not_allowed")
	}
	return nil
}

func TestFormValidateMethod(t *testing.T) {
	if _, err := Form[validatedForm](postForm("start=a&end=b")); err != nil {
		t.Fatalf("Form: %v", err)
	}
	_, err := Form[validatedForm](postForm("start=b&end=a"))
	if got := fieldCode(t, err, "end"); got != "not_allowed" {
		t.Errorf("code = %q, want %q", got, "not_allowed")
	}
}

// ── Bind's classification ───────────────────────────────────────────────────

func TestBindClassifies(t *testing.T) {
	type form struct {
		Title string `form:"title" validate:"required"`
	}

	t.Run("validation becomes a 422 fragment", func(t *testing.T) {
		captureLogs(t)
		rec := httptest.NewRecorder()
		Handler(func(w http.ResponseWriter, r *http.Request) error {
			_, err := Bind[form](r, func(err error) Component {
				var ve *local.ValidationError
				if !errors.As(err, &ve) {
					t.Errorf("onInvalid got %T, want *local.ValidationError", err)
				}
				return text("<p>title is required</p>")
			})
			return err
		}).ServeHTTP(rec, postForm(""))

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), "title is required") {
			t.Errorf("body = %q", rec.Body.String())
		}
	})

	t.Run("nil onInvalid renders the plain 422", func(t *testing.T) {
		captureLogs(t)
		rec := httptest.NewRecorder()
		Handler(func(w http.ResponseWriter, r *http.Request) error {
			_, err := Bind[form](r, nil)
			return err
		}).ServeHTTP(rec, postForm(""))

		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("status = %d, want 422", rec.Code)
		}
		if !strings.Contains(rec.Body.String(), `data-field="title" data-code="required"`) {
			t.Errorf("body = %q", rec.Body.String())
		}
	})

	t.Run("malformed passes through as a 400", func(t *testing.T) {
		captureLogs(t)
		called := false
		r := postForm("title=" + strings.Repeat("x", 512))
		r = r.WithContext(WithLimits(r.Context(), local.Limits{MaxFormBytes: 32}))

		rec := httptest.NewRecorder()
		Handler(func(w http.ResponseWriter, r *http.Request) error {
			_, err := Bind[form](r, func(error) Component { called = true; return text("nope") })
			return err
		}).ServeHTTP(rec, r)

		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if called {
			t.Error("onInvalid was called for a malformed request")
		}
	})
}

// ── multipart ───────────────────────────────────────────────────────────────

// multipartRequest builds one multipart body with text fields and optional
// files, so a test row mirrors a real form post.
func multipartRequest(t *testing.T, fields map[string]string, files map[string][]byte) *http.Request {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range files {
		p, err := mw.CreateFormFile(name, name+".bin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/notes", &body)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	return r
}

func TestMultipartBindsTextFieldsAndFile(t *testing.T) {
	type form struct {
		Title string   `form:"title" validate:"required"`
		Tags  []string `form:"tags"`
	}
	r := multipartRequest(t,
		map[string]string{"title": "cover story"},
		map[string][]byte{"cover": []byte("PNGDATA")})

	got, err := Form[form](r)
	if err != nil {
		t.Fatalf("Form: %v", err)
	}
	if got.Title != "cover story" {
		t.Errorf("Title = %q", got.Title)
	}

	// File reads from the form Bind already parsed, so the body limit applied
	// once (DESIGN.md §3.4).
	f, hdr, err := File(r, "cover")
	if err != nil {
		t.Fatalf("File: %v", err)
	}
	defer f.Close()
	if hdr.Filename != "cover.bin" {
		t.Errorf("Filename = %q", hdr.Filename)
	}
	content, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "PNGDATA" {
		t.Errorf("content = %q", content)
	}
}

func TestFileAbsent(t *testing.T) {
	t.Run("multipart without the field", func(t *testing.T) {
		r := multipartRequest(t, map[string]string{"title": "t"}, nil)
		if _, _, err := File(r, "cover"); !errors.Is(err, ErrNoFile) {
			t.Errorf("err = %v, want ErrNoFile", err)
		}
	})
	t.Run("not multipart at all", func(t *testing.T) {
		if _, _, err := File(postForm("title=t"), "cover"); !errors.Is(err, ErrNoFile) {
			t.Errorf("err = %v, want ErrNoFile", err)
		}
	})
}

func TestFileEnforcesUploadLimit(t *testing.T) {
	r := multipartRequest(t, nil, map[string][]byte{"cover": bytes.Repeat([]byte("x"), 4096)})
	r = r.WithContext(WithLimits(r.Context(), local.Limits{MaxUploadBytes: 64}))

	_, _, err := File(r, "cover")
	var me *local.MalformedError
	if !errors.As(err, &me) {
		t.Fatalf("err = %v, want *local.MalformedError", err)
	}
	if errors.Is(err, ErrNoFile) {
		t.Error("too-large must be distinguishable from absent")
	}

	captureLogs(t)
	rec := httptest.NewRecorder()
	Handler(func(http.ResponseWriter, *http.Request) error { return err }).ServeHTTP(rec, r)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

func TestMultipartMalformedBody(t *testing.T) {
	type form struct {
		Title string `form:"title"`
	}
	r := httptest.NewRequest("POST", "/notes", strings.NewReader("not a multipart body at all"))
	r.Header.Set("Content-Type", "multipart/form-data; boundary=abc123")

	_, err := Form[form](r)
	var me *local.MalformedError
	if !errors.As(err, &me) {
		t.Fatalf("err = %v, want *local.MalformedError", err)
	}
}

func TestMultipartBodyLimit(t *testing.T) {
	type form struct {
		Title string `form:"title"`
	}
	r := multipartRequest(t, nil, map[string][]byte{"cover": bytes.Repeat([]byte("x"), 8192)})
	r = r.WithContext(WithLimits(r.Context(), local.Limits{MaxFormBytes: 64, MaxUploadBytes: 64}))

	_, err := Form[form](r)
	var me *local.MalformedError
	if !errors.As(err, &me) {
		t.Fatalf("err = %v, want *local.MalformedError", err)
	}
}

// ── limits plumbing ─────────────────────────────────────────────────────────

func TestLimitsDefaultsAndOverride(t *testing.T) {
	d := local.DefaultLimits()
	if got := LimitsFrom(context.Background()); got.MaxFormBytes != d.MaxFormBytes {
		t.Errorf("MaxFormBytes = %d, want the default %d", got.MaxFormBytes, d.MaxFormBytes)
	}
	// A caller that sets one field must not silently get a zero ceiling for the
	// other, which would reject every request.
	ctx := WithLimits(context.Background(), local.Limits{MaxUploadBytes: 99})
	got := LimitsFrom(ctx)
	if got.MaxUploadBytes != 99 {
		t.Errorf("MaxUploadBytes = %d, want 99", got.MaxUploadBytes)
	}
	if got.MaxFormBytes != d.MaxFormBytes {
		t.Errorf("MaxFormBytes = %d, want the default %d", got.MaxFormBytes, d.MaxFormBytes)
	}
}
