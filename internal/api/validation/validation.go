// Package validation provides request validation and custom validators.
package validation

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-playground/form/v4"
	"github.com/go-playground/validator/v10"

	"github.com/formbricks/hub/internal/models"
)

var (
	// validate and decoder are package-level singletons that are safe for concurrent
	// read-only access (validate.Struct() and decoder.Decode() are thread-safe).
	// All registrations (RegisterValidation, RegisterCustomTypeFunc, etc.) MUST happen
	// in init() only, as these methods are NOT thread-safe. Do NOT modify these
	// instances after init() completes.
	validate *validator.Validate
	decoder  *form.Decoder
)

// optionalTypes are the models.Optional instantiations validated by their value (see init). An
// instantiation missing here is validated as a plain struct, which panics on value rules such as
// min; TestEveryRequestOptionalIsRegistered fails when a request struct uses one that is missing.
var optionalTypes = []any{
	models.Optional[string]{},
	models.Optional[float64]{},
	models.Optional[bool]{},
	models.Optional[time.Time]{},
}

// emptyStringReason is the reason for "" on a string that must be non-empty when present.
const emptyStringReason = "must not be empty; omit it, or send null to clear it"

// ErrValidationFailed is returned when struct validation fails (err113).
var ErrValidationFailed = errors.New("validation failed")

// ErrQueryDecodeFailed is returned when query parameters cannot be decoded into
// the target filter struct.
var ErrQueryDecodeFailed = errors.New("query parameter decode failed")

// InvalidParam describes a request parameter that failed validation or decoding.
type InvalidParam struct {
	Name   string
	Reason string
}

// QueryDecodeError preserves the original form decoder error while exposing
// field-level invalid params for RFC 9457 responses.
type QueryDecodeError struct {
	err    error
	params []InvalidParam
}

func (e *QueryDecodeError) Error() string {
	if e == nil || e.err == nil {
		return ErrQueryDecodeFailed.Error()
	}

	return ErrQueryDecodeFailed.Error() + ": " + e.err.Error()
}

func (e *QueryDecodeError) Unwrap() error {
	if e == nil {
		return nil
	}

	return e.err
}

// Is reports whether target is ErrQueryDecodeFailed.
func (e *QueryDecodeError) Is(target error) bool {
	return target == ErrQueryDecodeFailed
}

// InvalidParams returns a copy of the query parameters that failed decoding.
func (e *QueryDecodeError) InvalidParams() []InvalidParam {
	if e == nil {
		return nil
	}

	return append([]InvalidParam(nil), e.params...)
}

func init() {
	validate = validator.New()
	decoder = form.NewDecoder()

	validate.RegisterTagNameFunc(func(field reflect.StructField) string {
		if name := tagName(field, "json"); name != "" {
			return name
		}

		if name := tagName(field, "form"); name != "" {
			return name
		}

		return field.Name
	})

	// Register custom validators
	if err := validate.RegisterValidation("field_type", validateFieldType); err != nil {
		slog.Error("Failed to register field_type validator", "error", err)
	}

	if err := validate.RegisterValidation("no_null_bytes", validateNoNullBytes); err != nil {
		slog.Error("Failed to register no_null_bytes validator", "error", err)
	}

	if err := validate.RegisterValidation(noReplacementCharTag, validateNoReplacementChar); err != nil {
		slog.Error("Failed to register no_replacement_char validator", "error", err)
	}

	if err := validate.RegisterValidation(storableJSONTag, validateStorableJSON); err != nil {
		slog.Error("Failed to register storable_json validator", "error", err)
	}

	// Element validators for the repeatable enum filters, applied via `dive`. They are a second
	// gate behind registerEnumSliceTypes, not a replacement: see the comment there for why the
	// decoder alone cannot be trusted to have run.
	if err := validate.RegisterValidation("sentiment", validateSentiment); err != nil {
		slog.Error("Failed to register sentiment validator", "error", err)
	}

	if err := validate.RegisterValidation("emotion", validateEmotion); err != nil {
		slog.Error("Failed to register emotion validator", "error", err)
	}

	// Validate an RFC 7396 Optional member by its value, not as a struct: absent and explicit null
	// yield a typed nil pointer (skipped by `omitnil`), a value yields a pointer to it, so the
	// field's tags (min, max, no_null_bytes, …) apply to the value exactly as they would to a *T.
	// Each instantiation used on a request struct must be in optionalTypes.
	validate.RegisterCustomTypeFunc(optionalValidationValue, optionalTypes...)

	// Register custom type converters for form decoding
	// Handle *time.Time (pointer type used in our models)
	decoder.RegisterCustomTypeFunc(func(vals []string) (any, error) {
		if len(vals) == 0 || vals[0] == "" {
			return (*time.Time)(nil), nil
		}

		t, err := time.Parse(time.RFC3339, vals[0])
		if err != nil {
			return nil, fmt.Errorf("invalid date format, expected RFC3339 (ISO 8601): %w", err)
		}

		return &t, nil
	}, (*time.Time)(nil))

	// Handle *models.FieldType (pointer type used in filters)
	decoder.RegisterCustomTypeFunc(func(vals []string) (any, error) {
		if len(vals) == 0 || vals[0] == "" {
			return (*models.FieldType)(nil), nil
		}

		ft, err := models.ParseFieldType(vals[0])
		if err != nil {
			return nil, fmt.Errorf("invalid field type: %w", err)
		}

		return &ft, nil
	}, (*models.FieldType)(nil))

	registerEnumSliceTypes()

	// Cross-field rules. Registered here rather than checked in a service so the failure travels
	// as validator.ValidationErrors, which the response layer already renders as RFC 9457
	// invalid_params — one entry per offending pair, instead of collapsing to a single message.
	validate.RegisterStructValidation(validateListFeedbackRecordsFilters, models.ListFeedbackRecordsFilters{})
}

// rangeBoundsTag marks a min/max filter pair supplied in the wrong order. It is a struct-level
// rule rather than a field rule because the failure is a relationship between two fields, and the
// error is attributed to the lower bound so invalid_params names one concrete, correctable
// parameter.
const rangeBoundsTag = "range_bounds"

// updatedAtAscendingTag marks sort=updated_at combined with an order other than asc. Struct-level for
// the same reason as rangeBoundsTag: the rule is a relationship between two parameters, and it is
// attributed to order, the one the client must change.
const updatedAtAscendingTag = "updated_at_ascending"

// validateListFeedbackRecordsFilters rejects inverted min/max filter pairs, and sort=updated_at with
// any order but asc.
//
// An inverted range matches zero rows, so without this a swapped pair returns an empty page that
// the caller reads as "there is no such feedback" rather than "your filter is backwards".
func validateListFeedbackRecordsFilters(structLevel validator.StructLevel) {
	filters, ok := reflect.TypeAssert[models.ListFeedbackRecordsFilters](structLevel.Current())
	if !ok {
		return
	}

	for _, inverted := range filters.InvertedRanges() {
		// The snake_case form name is passed as the field name so FieldPath reports the parameter
		// the client sent, not the Go identifier.
		structLevel.ReportError(inverted.MinValue, inverted.MinParam, inverted.StructField, rangeBoundsTag, inverted.MaxParam)
	}

	// An omitted order defaults to desc, so sort=updated_at needs order=asc spelled out. An order that
	// is not asc/desc at all is already reported by its oneof tag; repeating it here would give the
	// caller two reasons for one parameter.
	if filters.Sort == models.SortFieldUpdatedAt &&
		(filters.Order == "" || filters.Order == models.SortOrderDesc) {
		structLevel.ReportError(filters.Order, "order", "Order", updatedAtAscendingTag, "")
	}
}

// registerEnumSliceTypes registers decoders for the repeatable enum query filters.
//
// The decoder resolves a custom type func from the *field's* type before it reaches its
// reflect.Slice branch, and a top-level struct field is decoded at index 0 — so each of these
// receives every repetition of the parameter at once and can parse the whole set.
//
// Parsing here rather than relying on `validate:"dive,..."` alone buys two things for the input
// shape clients actually send: the 400 is attributed to the plain parameter name rather than to
// "sentiment[2]" (which a client cannot address), and an empty value stays a no-op filter, which
// is what ?field_type= has always been.
//
// The struct also carries dive tags as a second gate. The decoder consults customTypeFuncs only
// when the plain query key is present; go-playground/form's indexed form (?field_type[0]=x) takes a
// different branch, skips these funcs entirely, and assigns the raw string. DecodeQueryParams now
// refuses the indexed form before decoding (see unknownQueryParams), but the dive tags run on the
// decoded struct however it was populated, so they still hold if that check ever loosens.
func registerEnumSliceTypes() {
	decoder.RegisterCustomTypeFunc(func(vals []string) (any, error) {
		return models.ParseFieldTypes(vals)
	}, []models.FieldType(nil))

	decoder.RegisterCustomTypeFunc(func(vals []string) (any, error) {
		return models.ParseSentimentValues(vals)
	}, []models.SentimentValue(nil))

	decoder.RegisterCustomTypeFunc(func(vals []string) (any, error) {
		return models.ParseEmotionValues(vals)
	}, []models.EmotionValue(nil))
}

// ValidateStruct validates a struct using go-playground/validator
// Returns validation errors formatted for RFC 9457 Problem Details.
func ValidateStruct(s any) error {
	if err := validate.Struct(s); err != nil {
		return formatValidationErrors(err)
	}

	return nil
}

// formatValidationErrors wraps validator errors so they carry both a readable
// joined message (for logs) and the underlying validator.ValidationErrors, which
// the response layer extracts to build RFC 9457 invalid_params.
func formatValidationErrors(err error) error {
	if validationErrors, ok := errors.AsType[validator.ValidationErrors](err); ok {
		messages := make([]string, 0, len(validationErrors))
		for _, fieldError := range validationErrors {
			messages = append(messages, fieldError.Field()+" "+FormatFieldError(fieldError))
		}

		return requestValidationError{
			message:          fmt.Sprintf("%s: %s", ErrValidationFailed, strings.Join(messages, "; ")),
			validationErrors: validationErrors,
		}
	}

	return err
}

type requestValidationError struct {
	message          string
	validationErrors validator.ValidationErrors
}

func (e requestValidationError) Error() string {
	return e.message
}

func (e requestValidationError) Is(target error) bool {
	return target == ErrValidationFailed
}

func (e requestValidationError) As(target any) bool {
	validationErrors, ok := target.(*validator.ValidationErrors)
	if !ok {
		return false
	}

	*validationErrors = e.validationErrors

	return true
}

// ReasonUnknownQueryParam is the invalid_params reason for a query parameter the operation does
// not declare.
const ReasonUnknownQueryParam = "is not a recognized query parameter for this operation"

// reasonRepeatedQueryParam is the invalid_params reason for a single-valued parameter given more
// than once. The decoder would keep the first value and drop the rest without saying so.
const reasonRepeatedQueryParam = "is given more than once; it takes a single value"

// reasonMalformedQuery is the invalid_params reason, under the name "query", for a query string
// url.ParseQuery cannot fully read. It drops the pair it cannot parse (a ";" separator, a bad
// percent escape), so reading the rest would silently lose a filter: DELETE
// ?user_id=u&tenant_id=A; would lose the tenant and delete across tenants.
const reasonMalformedQuery = "is malformed: separate parameters with & and percent-encode reserved characters"

// reasonIndexedQueryParam is the invalid_params reason for a declared parameter sent in the indexed
// form (source_type[0]=x); %[1]s is the parameter name.
const reasonIndexedQueryParam = "the indexed form is not accepted: send %[1]s=value, " +
	"repeating %[1]s once per value where it takes several"

// maxReportedQueryParams and maxReportedQueryParamRunes bound how much of a caller-chosen query
// string an unknown-parameter error echoes back, as response bounds body member names: a request
// may carry thousands of keys, each up to the header size limit.
const (
	maxReportedQueryParams     = 20
	maxReportedQueryParamRunes = 64
)

// QueryOption adjusts which query parameters DecodeQueryParams accepts.
type QueryOption func(allowed map[string]queryParamKind)

// WithoutQueryParams rejects parameters the destination struct declares but the operation does not
// take, for an operation that shares another one's filter struct (count reuses the list filters
// without their ordering and paging).
func WithoutQueryParams(names ...string) QueryOption {
	return func(allowed map[string]queryParamKind) {
		for _, name := range names {
			delete(allowed, name)
		}
	}
}

// DecodeQueryParams decodes URL query parameters into a struct. Every way the decoder would
// silently drop part of the request is refused instead, because each answers a different question
// than the caller asked with a 200 that looks right (see checkQuery). An empty value of a
// repeatable filter is no constraint: ?source_type= is the same request as leaving source_type out.
func DecodeQueryParams(r *http.Request, dst any, opts ...QueryOption) error {
	allowed := maps.Clone(declaredQueryParams(reflect.TypeOf(dst)))
	for _, opt := range opts {
		opt(allowed)
	}

	query, err := checkQuery(r, allowed)
	if err != nil {
		return err
	}

	if err := decoder.Decode(dst, withoutEmptyRepeatableValues(query, allowed)); err != nil {
		return newQueryDecodeError(err)
	}

	return nil
}

// ValidateAndDecodeQueryParams decodes and validates query parameters in one step.
func ValidateAndDecodeQueryParams(r *http.Request, dst any, opts ...QueryOption) error {
	if err := DecodeQueryParams(r, dst, opts...); err != nil {
		return err
	}

	return ValidateStruct(dst)
}

// RejectUnknownQueryParams is DecodeQueryParams' unknown-parameter check for a handler that reads
// its query parameters by hand: it fails with the same QueryDecodeError when the request carries a
// parameter outside allowed.
func RejectUnknownQueryParams(r *http.Request, allowed ...string) error {
	allowedSet := make(map[string]queryParamKind, len(allowed))
	for _, name := range allowed {
		allowedSet[name] = queryParamSingle
	}

	_, err := checkQuery(r, allowedSet)

	return err
}

var errUnknownQueryParams = errors.New("unknown query parameters")

// checkQuery parses the request's query string and refuses, as a QueryDecodeError, everything the
// decoder (or a handler's Query().Get) would otherwise silently drop or reinterpret:
//
//   - a query string url.ParseQuery cannot fully read (reasonMalformedQuery);
//   - a key that is not exactly a declared parameter, including the indexed form of one (see
//     unknownQueryParams);
//   - a single-valued parameter given more than once (reasonRepeatedQueryParam).
func checkQuery(r *http.Request, allowed map[string]queryParamKind) (url.Values, error) {
	query, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return nil, &QueryDecodeError{
			err:    errUnknownQueryParams,
			params: []InvalidParam{{Name: "query", Reason: reasonMalformedQuery}},
		}
	}

	if params := unknownQueryParams(query, allowed); len(params) > 0 {
		return nil, &QueryDecodeError{err: errUnknownQueryParams, params: params}
	}

	var repeated []string

	for key, values := range query {
		if allowed[key] == queryParamSingle && len(values) > 1 {
			repeated = append(repeated, key)
		}
	}

	if len(repeated) > 0 {
		sort.Strings(repeated)

		params := make([]InvalidParam, 0, len(repeated))
		for _, key := range repeated {
			params = append(params, InvalidParam{Name: key, Reason: reasonRepeatedQueryParam})
		}

		return nil, &QueryDecodeError{err: errUnknownQueryParams, params: params}
	}

	return query, nil
}

// withoutEmptyRepeatableValues drops the empty values of repeatable parameters, and such a key left
// with none. The decoder would otherwise read ?source_name= as a filter on the empty string,
// matching records with a blank source name, where the documented meaning is no constraint.
//
// Single-valued parameters keep their empty value on purpose: their own decoding and validation
// already decide what it means, and dropping it can widen a request. ?tenant_id= on
// DELETE /v1/feedback-records is a 400 today; dropped, it would be the documented no-tenant form
// and delete the user's records in every tenant.
func withoutEmptyRepeatableValues(query url.Values, allowed map[string]queryParamKind) url.Values {
	cleaned := make(url.Values, len(query))

	for key, values := range query {
		if allowed[key] != queryParamRepeatable {
			cleaned[key] = values

			continue
		}

		kept := slices.DeleteFunc(slices.Clone(values), func(value string) bool { return value == "" })
		if len(kept) > 0 {
			cleaned[key] = kept
		}
	}

	return cleaned
}

// queryParamKind records whether a declared parameter takes several values (a slice field, sent
// as a repeated key) or one.
type queryParamKind uint8

const (
	queryParamSingle queryParamKind = iota + 1
	queryParamRepeatable
)

// declaredQueryParamsCache holds, per destination struct type, the parameter names its form tags
// declare. Filter structs are a fixed set, so it never grows past them. Its maps are read-only;
// DecodeQueryParams clones one before applying options.
var declaredQueryParamsCache sync.Map

func declaredQueryParams(typ reflect.Type) map[string]queryParamKind {
	for typ.Kind() == reflect.Pointer {
		typ = typ.Elem()
	}

	if cached, ok := declaredQueryParamsCache.Load(typ); ok {
		names, _ := cached.(map[string]queryParamKind)

		return names
	}

	names := map[string]queryParamKind{}
	collectDeclaredQueryParams(typ, names)
	declaredQueryParamsCache.Store(typ, names)

	return names
}

// collectDeclaredQueryParams mirrors how go-playground/form names a field: its form tag, else its Go
// name, with "-" skipped and an untagged embedded struct's fields promoted. A slice field is
// repeatable; any other field takes a single value.
func collectDeclaredQueryParams(typ reflect.Type, names map[string]queryParamKind) {
	if typ.Kind() != reflect.Struct {
		return
	}

	for field := range typ.Fields() {
		tag := field.Tag.Get("form")
		if tag == "-" {
			continue
		}

		name, _, _ := strings.Cut(tag, ",")

		if field.Anonymous && name == "" {
			embedded := field.Type
			for embedded.Kind() == reflect.Pointer {
				embedded = embedded.Elem()
			}

			collectDeclaredQueryParams(embedded, names)

			continue
		}

		if !field.IsExported() {
			continue
		}

		if name == "" {
			name = field.Name
		}

		kind := queryParamSingle
		if field.Type.Kind() == reflect.Slice {
			kind = queryParamRepeatable
		}

		names[name] = kind
	}
}

// unknownQueryParams returns one invalid param per query key that is not exactly a name in allowed,
// sorted by key and bounded (see maxReportedQueryParams).
//
// Only the encoding the spec declares for a repeatable parameter (style: form, explode: true, so
// source_type=a&source_type=b) is accepted. go-playground/form also decodes an indexed form
// (source_type[0]=a) into a slice field, but it fills a gap in the indexes with "" (source_type[1]=a
// filters on ["", "a"], matching records with an empty source type), keeps only one value of a
// repeated index, and lets an indexed key overwrite the plain one (source_type=a&source_type[0]=b
// filters on ["b"]). Each of those answers a different question than the caller asked, so the
// indexed form is refused with a reason that names the encoding to use instead.
func unknownQueryParams(query url.Values, allowed map[string]queryParamKind) []InvalidParam {
	var unknown []string

	for key := range query {
		if _, ok := allowed[key]; !ok {
			unknown = append(unknown, key)
		}
	}

	if len(unknown) == 0 {
		return nil
	}

	sort.Strings(unknown)

	reported := unknown[:min(len(unknown), maxReportedQueryParams)]
	params := make([]InvalidParam, 0, len(reported)+1)

	for _, key := range reported {
		reason := ReasonUnknownQueryParam

		if name, _, indexed := strings.Cut(key, "["); indexed {
			if _, declared := allowed[name]; declared {
				reason = fmt.Sprintf(reasonIndexedQueryParam, name)
			}
		}

		params = append(params, InvalidParam{Name: truncateRunes(key, maxReportedQueryParamRunes), Reason: reason})
	}

	if omitted := len(unknown) - len(reported); omitted > 0 {
		params = append(params, InvalidParam{
			Name:   "query",
			Reason: fmt.Sprintf("has %d more unrecognized parameters, not listed", omitted),
		})
	}

	return params
}

// truncateRunes shortens s to at most limit runes, marking a cut with an ellipsis.
func truncateRunes(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}

	runes := []rune(s)

	return string(runes[:limit]) + "…"
}

func newQueryDecodeError(err error) *QueryDecodeError {
	return &QueryDecodeError{
		err:    err,
		params: invalidParamsFromQueryDecodeError(err),
	}
}

func invalidParamsFromQueryDecodeError(err error) []InvalidParam {
	var decodeErrors form.DecodeErrors
	if !errors.As(err, &decodeErrors) {
		return []InvalidParam{{Name: "query", Reason: "contains invalid query parameters"}}
	}

	fields := make([]string, 0, len(decodeErrors))
	for field := range decodeErrors {
		fields = append(fields, field)
	}

	sort.Strings(fields)

	params := make([]InvalidParam, 0, len(fields))
	for _, field := range fields {
		params = append(params, InvalidParam{
			Name:   strings.TrimPrefix(field, "."),
			Reason: queryDecodeReason(decodeErrors[field]),
		})
	}

	return params
}

// queryDecodeReason classifies a form decoder error into an agent-readable
// reason. The custom-converter branch above uses errors.As on our own typed
// error and is robust; the cases below string-match against go-playground/form's
// stdlib-type error wording. If that library changes its messages, these
// branches silently fall back to the generic reason — the tests in
// TestValidateAndDecodeQueryParamsReturnsInvalidParams cover each branch and
// will catch a regression on upgrade.
func queryDecodeReason(err error) string {
	if _, ok := errors.AsType[*models.InvalidFieldTypeError](err); ok {
		return "must be one of: " + models.ValidFieldTypeValuesString()
	}

	if _, ok := errors.AsType[*models.InvalidSentimentValueError](err); ok {
		return "must be one of: " + models.ValidSentimentValuesString()
	}

	if _, ok := errors.AsType[*models.InvalidEmotionValueError](err); ok {
		return "must be one of: " + models.ValidEmotionValuesString()
	}

	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "invalid date format"):
		return "must be in RFC3339 (ISO 8601) format"
	case strings.Contains(text, "invalid boolean value"):
		return "must be a valid boolean"
	case strings.Contains(text, "invalid integer value"), strings.Contains(text, "invalid unsigned integer value"):
		return "must be a valid integer"
	case strings.Contains(text, "invalid float value"):
		return "must be a valid number"
	default:
		return "must be a valid query parameter value"
	}
}

// FieldPath returns the dotted path to the offending field using API (JSON/form)
// names, e.g. "field_type" or "items[0].field_type", so a client can map the
// error straight back to the input it sent.
func FieldPath(fieldErr validator.FieldError) string {
	if _, after, found := strings.Cut(fieldErr.Namespace(), "."); found {
		return after
	}

	return fieldErr.Field()
}

// FormatFieldError returns a self-correcting reason fragment for a single field
// validation failure, naming allowed values or constraints where applicable.
// The field name is carried separately in InvalidParam.Name, so the fragment
// does not repeat it.
func FormatFieldError(fieldErr validator.FieldError) string {
	switch fieldErr.Tag() {
	case "required":
		return "is required"
	case "min":
		// An empty string under min=1 is a caller sending "" for "no value"; say what to send
		// instead (ENG-8151: null is the one way to clear an optional id).
		if fieldErr.Kind() == reflect.String && fieldErr.Param() == "1" {
			return emptyStringReason
		}

		return "must be at least " + fieldErr.Param()
	case "max":
		return "must be at most " + fieldErr.Param()
	case "unique":
		return "must not contain duplicate values"
	case "gte":
		return "must be greater than or equal to " + fieldErr.Param()
	case "lte":
		return "must be less than or equal to " + fieldErr.Param()
	case "oneof":
		return "must be one of: " + fieldErr.Param()
	case "field_type":
		return "must be one of: " + models.ValidFieldTypeValuesString()
	case "sentiment":
		return "must be one of: " + models.ValidSentimentValuesString()
	case "emotion":
		return "must be one of: " + models.ValidEmotionValuesString()
	case rangeBoundsTag:
		// Param carries the upper bound's parameter name, set by the struct-level validator.
		return "must be less than or equal to " + fieldErr.Param()
	case updatedAtAscendingTag:
		return models.UpdatedAtAscendingOnlyReason
	case "uuid":
		return "must be a valid UUID"
	case "rfc3339":
		return "must be in RFC3339 (ISO 8601) format"
	case "no_null_bytes":
		return "must not contain NULL bytes"
	case noReplacementCharTag:
		return "must be valid UTF-8, with no unpaired UTF-16 surrogates or U+FFFD characters"
	case storableJSONTag:
		return "must contain valid UTF-8 and no NULL bytes or unpaired UTF-16 surrogates"
	case "http_url":
		return "must be a valid HTTP or HTTPS URL"
	case "url":
		return "must be a valid URL"
	default:
		return "is invalid"
	}
}

// validateFieldType is a custom validator for field_type enum
// It validates both string and FieldType types.
func validateFieldType(fl validator.FieldLevel) bool {
	field := fl.Field()

	// Handle FieldType enum type directly
	if field.Type() == reflect.TypeFor[models.FieldType]() {
		ft := models.FieldType(field.String())

		return (&ft).IsValid()
	}

	// Handle string type (from JSON/query params)
	if field.Kind() == reflect.String {
		_, err := models.ParseFieldType(field.String())

		return err == nil
	}

	return false
}

// validateSentiment is a custom validator for the sentiment enum, applied per element of the
// repeatable sentiment filter via `dive`.
func validateSentiment(fl validator.FieldLevel) bool {
	field := fl.Field()
	if field.Kind() != reflect.String {
		return false
	}

	_, err := models.ParseSentimentValue(field.String())

	return err == nil
}

// validateEmotion is a custom validator for the emotion enum, applied per element of the
// repeatable emotions filter via `dive`.
func validateEmotion(fl validator.FieldLevel) bool {
	field := fl.Field()
	if field.Kind() != reflect.String {
		return false
	}

	_, err := models.ParseEmotionValue(field.String())

	return err == nil
}

// validateNoNullBytes checks that a string field does not contain NULL bytes
// Handles both string and *string types.
func validateNoNullBytes(fl validator.FieldLevel) bool {
	value, ok := stringField(fl)

	return !ok || !strings.Contains(value, "\x00")
}

// noReplacementCharTag refuses U+FFFD in identifiers that authorize a request (`tenant_id`). The
// request decoder replaces invalid UTF-8 and unpaired surrogates with U+FFFD, where another JSON
// reader of the same bytes (a JavaScript gateway) keeps the surrogate or replaces a broken sequence
// with a single U+FFFD — so the two could read different tenants (ENG-3658). Any identifier they
// could disagree on holds U+FFFD on this side; refusing it leaves only values both read alike.
const noReplacementCharTag = "no_replacement_char"

// validateNoReplacementChar checks that a string field holds no U+FFFD. Handles string and *string.
func validateNoReplacementChar(fl validator.FieldLevel) bool {
	value, ok := stringField(fl)

	return !ok || !strings.ContainsRune(value, utf8.RuneError)
}

// stringField returns the string a string or non-nil *string field holds, and false for anything
// else — a nil pointer is left to omitempty or required, another kind to the tag's misuse.
func stringField(fl validator.FieldLevel) (string, bool) {
	field := fl.Field()

	if field.Kind() == reflect.Pointer {
		if field.IsNil() {
			return "", false
		}

		field = field.Elem()
	}

	if field.Kind() != reflect.String {
		return "", false
	}

	return field.String(), true
}

func tagName(field reflect.StructField, key string) string {
	name, _, _ := strings.Cut(field.Tag.Get(key), ",")
	if name == "-" {
		return ""
	}

	return name
}

// optionalValidationValue unwraps a models.Optional for struct-tag validation (see init).
func optionalValidationValue(field reflect.Value) any {
	if o, ok := reflect.TypeAssert[interface{ ValidationValue() any }](field); ok {
		return o.ValidationValue()
	}

	return nil
}
