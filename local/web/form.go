package web

import (
	"context"
	"errors"
	"fmt"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/FelineStateMachine/allons/local"
)

// ErrNoFile means the named field carried no file. It is a distinct sentinel
// so that "the user did not attach anything" is distinguishable from "too
// large", "malformed multipart", and an I/O failure — an optional upload is a
// normal outcome, the other three are not.
var ErrNoFile = errors.New("web: no file in field")

// ── limits ──────────────────────────────────────────────────────────────────

// The bounds Form, Bind, and File enforce travel in the request context, put
// there by the App handler from Config.Limits. These two functions delegate to
// local rather than keeping their own copy, so there is one answer to "what is
// the upload ceiling" no matter who asks.

// WithLimits overrides the bounds for one request, for tests and for routes
// that legitimately accept more than the rest of the application.
func WithLimits(ctx context.Context, l local.Limits) context.Context {
	return local.WithLimits(ctx, withLimitDefaults(l))
}

// LimitsFrom returns the bounds in force for this request, or the defaults
// outside one.
func LimitsFrom(ctx context.Context) local.Limits {
	return withLimitDefaults(local.LimitsFrom(ctx))
}

// withLimitDefaults fills the two fields this package reads, so a caller that
// sets only MaxUploadBytes does not silently get a zero form ceiling — which
// would reject every request.
func withLimitDefaults(l local.Limits) local.Limits {
	d := local.DefaultLimits()
	if l.MaxFormBytes <= 0 {
		l.MaxFormBytes = d.MaxFormBytes
	}
	if l.MaxUploadBytes <= 0 {
		l.MaxUploadBytes = d.MaxUploadBytes
	}
	return l
}

// multipartMemory bounds the part of a multipart body held in RAM; larger
// parts spill to temp files that net/http removes when the request ends.
const multipartMemory = 1 << 20

// ── the binder ──────────────────────────────────────────────────────────────

// Form binds the request's form values into T. It is the unclassified
// primitive, for handlers that want to branch on the failure themselves; most
// handlers want Bind.
//
// The contract is deliberately small, because form binding is where helpful
// frameworks become unpredictable (DESIGN.md §3.4):
//
//	Types        string, bool, int, int64, float64, time.Time (RFC3339 or
//	             2006-01-02), local.ID, []T of those, and *T of the scalars.
//	Checkboxes   absent → false; any present value → true. A value that parses
//	             as a bool ("true", "0", "f") is honoured, so an explicit
//	             field=false is false rather than true-because-present.
//	Missing      value types yield the zero value; pointers distinguish.
//	Repeated     bind to a slice; a repeat bound to a scalar is a "repeated"
//	             field error.
//	Unknown      ignored — browsers and extensions add fields, and strictness
//	             here breaks real pages.
//	Files        not handled here; use File, which enforces MaxUploadBytes.
//	Body limit   Limits.MaxFormBytes, exceeded → MalformedError → 400.
//	Validation   tags required, min, max, len, oneof, plus a Validate() error
//	             method on the struct for anything richer.
//
// Only fields with a `form:` tag are bound; everything else on the struct is
// left alone, so a form struct can carry fields the request never supplies.
//
// Failures are *local.ValidationError with Field matching the `form:` tag.
func Form[T any](r *http.Request) (T, error) {
	var out T

	rv := reflect.ValueOf(&out).Elem()
	if rv.Kind() != reflect.Struct {
		return out, fmt.Errorf("web: Form: %s is not a struct", rv.Type())
	}

	values, err := parseForm(r)
	if err != nil {
		return out, err
	}

	ve := &local.ValidationError{}
	bindStruct(rv, values, ve)
	if len(ve.Fields) > 0 {
		return out, ve
	}

	// Validate runs only on a cleanly bound struct: on a partially bound one it
	// would report failures caused by fields that never made it in.
	if v, ok := any(&out).(interface{ Validate() error }); ok {
		if err := v.Validate(); err != nil {
			return out, err
		}
	}
	return out, nil
}

// Bind is the form path handlers should use. It classifies the failure so no
// handler needs an errors.As: a validation failure is wrapped with onInvalid
// into a 422 fragment, while a malformed request passes straight through as a
// 400 (DESIGN.md §3.4).
//
// onInvalid may be nil, in which case the *local.ValidationError propagates and
// Handler renders a plain 422 carrying the field codes.
func Bind[T any](r *http.Request, onInvalid func(error) Component) (T, error) {
	out, err := Form[T](r)
	if err == nil {
		return out, nil
	}
	var ve *local.ValidationError
	if onInvalid != nil && errors.As(err, &ve) {
		return out, Invalid(onInvalid(ve))
	}
	return out, err
}

// parseForm reads the body once, under the configured ceiling, and returns
// every non-file value. Both encodings land here so that the limit is applied
// in exactly one place and Bind followed by File parses the body once
// (DESIGN.md §3.4).
func parseForm(r *http.Request) (url.Values, error) {
	lim := LimitsFrom(r.Context())

	if isMultipart(r) {
		if r.MultipartForm == nil {
			// A multipart body legitimately carries a file as well as the text
			// fields, so the whole-body ceiling is the sum of the two limits.
			// The per-file ceiling is enforced separately, in File.
			r.Body = http.MaxBytesReader(nil, r.Body, lim.MaxFormBytes+lim.MaxUploadBytes)
			if err := r.ParseMultipartForm(multipartMemory); err != nil {
				return nil, local.Malformed("multipart form body", err)
			}
		}
		return r.Form, nil
	}

	if r.PostForm == nil {
		r.Body = http.MaxBytesReader(nil, r.Body, lim.MaxFormBytes)
		if err := r.ParseForm(); err != nil {
			return nil, local.Malformed("form body", err)
		}
	}
	return r.Form, nil
}

func isMultipart(r *http.Request) bool {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return false
	}
	mt, _, err := mime.ParseMediaType(ct)
	return err == nil && strings.HasPrefix(mt, "multipart/")
}

// File returns the first file posted under name.
//
// It enforces Limits.MaxUploadBytes, which r.FormFile does not, and it reads
// from the form Bind already parsed so the body limit is applied once. The
// caller closes the returned file.
func File(r *http.Request, name string) (multipart.File, *multipart.FileHeader, error) {
	if !isMultipart(r) {
		// No multipart envelope means no file part, which is the same outcome
		// for the caller as an unfilled input.
		return nil, nil, ErrNoFile
	}
	if r.MultipartForm == nil {
		if _, err := parseForm(r); err != nil {
			return nil, nil, err
		}
	}
	if r.MultipartForm == nil {
		return nil, nil, ErrNoFile
	}

	headers := r.MultipartForm.File[name]
	if len(headers) == 0 {
		return nil, nil, ErrNoFile
	}
	hdr := headers[0]

	lim := LimitsFrom(r.Context())
	if hdr.Size > lim.MaxUploadBytes {
		return nil, nil, local.Malformed(
			fmt.Sprintf("upload %q is %d bytes, over the %d-byte limit", name, hdr.Size, lim.MaxUploadBytes),
			nil)
	}

	f, err := hdr.Open()
	if err != nil {
		return nil, nil, local.Malformed("reading upload "+name, err)
	}
	return f, hdr, nil
}

// ── reflection ──────────────────────────────────────────────────────────────

var (
	timeType = reflect.TypeOf(time.Time{})
	idType   = reflect.TypeOf(local.ID{})
)

func bindStruct(rv reflect.Value, values url.Values, ve *local.ValidationError) {
	rt := rv.Type()
	for i := 0; i < rt.NumField(); i++ {
		ft := rt.Field(i)
		// An embedded struct is flattened, so shared field groups compose
		// without every form struct repeating them. This runs before the
		// exported check because an embedded unexported type still exposes
		// exported fields, and reflect can set those.
		if ft.Anonymous && ft.Type.Kind() == reflect.Struct && ft.Type != timeType {
			bindStruct(rv.Field(i), values, ve)
			continue
		}
		if !ft.IsExported() {
			continue
		}
		name := ft.Tag.Get("form")
		if name == "" || name == "-" {
			continue
		}
		bindField(rv.Field(i), name, ft.Tag.Get("validate"), values, ve)
	}
}

func bindField(fv reflect.Value, name, rules string, values url.Values, ve *local.ValidationError) {
	raw, present := values[name]

	var ok bool
	switch {
	case fv.Kind() == reflect.Slice:
		ok = bindSlice(fv, name, raw, ve)
	case fv.Kind() == reflect.Pointer:
		ok = bindPointer(fv, name, raw, present, ve)
	default:
		ok = bindScalar(fv, name, raw, present, ve)
	}
	if !ok {
		// A field that did not parse has no value to constrain, and reporting
		// both "not_a_number" and "too_small" for one input is noise.
		return
	}
	applyRules(fv, name, rules, raw, present, ve)
}

func bindScalar(fv reflect.Value, name string, raw []string, present bool, ve *local.ValidationError) bool {
	if len(raw) > 1 {
		ve.Add(name, "repeated")
		return false
	}
	s := ""
	if len(raw) == 1 {
		s = raw[0]
	}
	return setScalar(fv, name, s, present, ve)
}

// bindPointer implements the pointer rule: an empty input means *absent* for
// every pointer type except *string, where it means *present and empty* — the
// user cleared the field.
//
// Browsers post empty inputs unconditionally, so any other rule would make
// every optional numeric or date field a validation error (DESIGN.md §3.4).
func bindPointer(fv reflect.Value, name string, raw []string, present bool, ve *local.ValidationError) bool {
	if len(raw) > 1 {
		ve.Add(name, "repeated")
		return false
	}
	if !present {
		return true // nil: the field was not sent at all
	}
	elem := fv.Type().Elem()
	if raw[0] == "" && elem.Kind() != reflect.String {
		return true // nil: empty means absent for everything but *string
	}
	nv := reflect.New(elem)
	if !setScalar(nv.Elem(), name, raw[0], true, ve) {
		return false
	}
	fv.Set(nv)
	return true
}

func bindSlice(fv reflect.Value, name string, raw []string, ve *local.ValidationError) bool {
	if len(raw) == 0 {
		return true
	}
	elem := fv.Type().Elem()
	out := reflect.MakeSlice(fv.Type(), 0, len(raw))
	for _, s := range raw {
		// A blank row in a repeated input is an absent value, not a malformed
		// one — the same reasoning as the pointer rule.
		if s == "" && elem.Kind() != reflect.String {
			continue
		}
		nv := reflect.New(elem).Elem()
		if !setScalar(nv, name, s, true, ve) {
			return false
		}
		out = reflect.Append(out, nv)
	}
	fv.Set(out)
	return true
}

func setScalar(fv reflect.Value, name, s string, present bool, ve *local.ValidationError) bool {
	switch fv.Type() {
	case timeType:
		if s == "" {
			return true
		}
		t, err := parseTime(s)
		if err != nil {
			ve.Add(name, "not_a_time")
			return false
		}
		fv.Set(reflect.ValueOf(t))
		return true
	case idType:
		if s == "" {
			return true
		}
		id, err := local.ParseID(s)
		if err != nil {
			ve.Add(name, "not_an_id")
			return false
		}
		fv.Set(reflect.ValueOf(id))
		return true
	}

	switch fv.Kind() {
	case reflect.String:
		fv.SetString(s)
		return true

	case reflect.Bool:
		fv.SetBool(parseCheckbox(s, present))
		return true

	case reflect.Int, reflect.Int64:
		if s == "" {
			return true
		}
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil || fv.OverflowInt(n) {
			ve.Add(name, "not_a_number")
			return false
		}
		fv.SetInt(n)
		return true

	case reflect.Float64:
		if s == "" {
			return true
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			ve.Add(name, "not_a_number")
			return false
		}
		fv.SetFloat(f)
		return true
	}

	// An unsupported field type is a programming error, not user input. It
	// panics so it surfaces on the first request in dev, where Handler's
	// recover turns it into a 500 with the explanation in the log — the same
	// treatment local.WorkspaceFrom gets for a routing bug.
	panic(fmt.Sprintf("web: Form: unsupported field type %s for form field %q", fv.Type(), name))
}

// parseCheckbox implements the checkbox rule. An unchecked box posts nothing,
// so absent is false; a checked one posts "on", so any present value is true.
// An empty value is treated as absent, which keeps `bool` and `*bool`
// consistent: both read `flag=` as no value at all.
//
// A value that parses as a bool is honoured, so a hidden field carrying
// "false" means false rather than true-because-present.
func parseCheckbox(s string, present bool) bool {
	if !present || s == "" {
		return false
	}
	if b, err := strconv.ParseBool(s); err == nil {
		return b
	}
	return true
}

// parseTime accepts what an HTML form actually posts: a full RFC3339 timestamp
// from a scripted control, or a bare date from <input type="date">.
func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Parse("2006-01-02", s)
}

// ── validation tags ─────────────────────────────────────────────────────────

func applyRules(fv reflect.Value, name, rules string, raw []string, present bool, ve *local.ValidationError) {
	if rules == "" {
		return
	}
	has := hasValue(fv, raw, present)

	for _, rule := range strings.Split(rules, ",") {
		key, arg, _ := strings.Cut(strings.TrimSpace(rule), "=")
		if key == "" {
			continue
		}
		if key == "required" {
			if !has {
				ve.Add(name, "required")
			}
			continue
		}
		// Constraints apply to values, not to absences: `min` on an optional
		// field must not quietly make it mandatory. `required` is how a field
		// becomes mandatory.
		if !has {
			continue
		}
		switch key {
		case "min", "max", "len":
			applySize(fv, name, key, arg, ve)
		case "oneof":
			applyOneOf(fv, name, arg, ve)
		}
	}
}

// hasValue reports whether the field carries something to constrain. For
// scalars it asks the request rather than the bound value, so `required` on an
// int rejects an empty input instead of accepting a meaningful zero.
func hasValue(fv reflect.Value, raw []string, present bool) bool {
	switch fv.Kind() {
	case reflect.Pointer:
		if fv.IsNil() {
			return false
		}
		// A *string the user cleared is present — that is the whole point of
		// the pointer rule — but it has nothing for `min` to measure. Treating
		// it as a value would make clearing an optional field an error.
		return !(fv.Elem().Kind() == reflect.String && fv.Elem().Len() == 0)
	case reflect.Slice:
		return fv.Len() > 0
	}
	return present && len(raw) > 0 && strings.TrimSpace(raw[0]) != ""
}

func applySize(fv reflect.Value, name, key, arg string, ve *local.ValidationError) {
	want, err := strconv.ParseFloat(arg, 64)
	if err != nil {
		panic(fmt.Sprintf("web: Form: field %q has %s=%q, which is not a number", name, key, arg))
	}
	got, ok := measure(fv)
	if !ok {
		return // nothing meaningful to measure, e.g. a time or an ID
	}
	switch key {
	case "min":
		if got < want {
			ve.Add(name, "too_short", "min", arg)
		}
	case "max":
		if got > want {
			ve.Add(name, "too_long", "max", arg)
		}
	case "len":
		if got != want {
			ve.Add(name, "wrong_length", "len", arg)
		}
	}
}

// measure returns the quantity min/max/len constrain: the character count of a
// string, the element count of a slice, or the value of a number.
func measure(fv reflect.Value) (float64, bool) {
	if fv.Kind() == reflect.Pointer {
		if fv.IsNil() {
			return 0, false
		}
		fv = fv.Elem()
	}
	switch fv.Type() {
	case timeType, idType:
		return 0, false
	}
	switch fv.Kind() {
	case reflect.String:
		// Runes, not bytes: a length limit the user can see is a limit on
		// characters, and a multi-byte name is not twice as long.
		return float64(len([]rune(fv.String()))), true
	case reflect.Slice:
		return float64(fv.Len()), true
	case reflect.Int, reflect.Int64:
		return float64(fv.Int()), true
	case reflect.Float64:
		return fv.Float(), true
	}
	return 0, false
}

func applyOneOf(fv reflect.Value, name, arg string, ve *local.ValidationError) {
	allowed := strings.Fields(arg)
	if len(allowed) == 0 {
		return
	}
	if fv.Kind() == reflect.Pointer {
		if fv.IsNil() {
			return
		}
		fv = fv.Elem()
	}
	if fv.Kind() == reflect.Slice {
		for i := 0; i < fv.Len(); i++ {
			if !oneOf(fv.Index(i), allowed) {
				ve.Add(name, "not_allowed", "oneof", arg)
				return
			}
		}
		return
	}
	if !oneOf(fv, allowed) {
		ve.Add(name, "not_allowed", "oneof", arg)
	}
}

func oneOf(fv reflect.Value, allowed []string) bool {
	var got string
	switch fv.Kind() {
	case reflect.String:
		got = fv.String()
	case reflect.Int, reflect.Int64:
		got = strconv.FormatInt(fv.Int(), 10)
	case reflect.Float64:
		got = strconv.FormatFloat(fv.Float(), 'g', -1, 64)
	default:
		return true // not a value oneof can express; leave it alone
	}
	for _, a := range allowed {
		if got == a {
			return true
		}
	}
	return false
}
