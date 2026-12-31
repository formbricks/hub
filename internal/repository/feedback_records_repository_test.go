package repository

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

// DeleteByUser and DeleteByIDs are tested by integration tests in tests/integration_test.go:
//   - TestFeedbackRecordsRepository_DeleteByUser exercises the repository directly and asserts
//     the optional tenant filter and tenant-grouped return values.
//   - TestDeleteFeedbackRecordsByUser exercises the full stack (handler, service, repo) including
//     tenant-scoped deletion, GDPR user_id erasure across tenants, and response shape.
//   - TestBatchDeleteFeedbackRecords exercises DeleteByIDs end to end: tenant scoping, idempotency,
//     not-deleted reporting, and validation.
func TestFeedbackRecordsRepository_Package(_ *testing.T) {
	// No DB in unit tests; DeleteByUser and DeleteByIDs coverage is in tests/.
}

func TestFeedbackRecordsRepository_DeleteByIDs_FailsClosedWithoutTenant(t *testing.T) {
	// The nil pool proves the guard returns before touching the database: a blank tenant must never
	// widen into an unscoped delete even if a caller bypasses the service layer.
	repo := NewFeedbackRecordsRepository(nil)

	_, err := repo.DeleteByIDs(context.Background(), "   ", []uuid.UUID{uuid.New()})
	if !errors.Is(err, huberrors.ErrValidation) {
		t.Fatalf("DeleteByIDs() error = %v, want validation error", err)
	}

	deleted, err := repo.DeleteByIDs(context.Background(), "org-123", nil)
	if err != nil {
		t.Fatalf("DeleteByIDs() with no ids error = %v, want nil", err)
	}

	if len(deleted) != 0 {
		t.Fatalf("DeleteByIDs() deleted = %v, want empty", deleted)
	}
}

// TestBuildUpdateQuery_ClearsStaleEnrichmentOnContentChange locks the eager-clear trigger scope in
// buildUpdateQuery, which must MIRROR each enrichment provider's `triggers` (internal/service):
// sentiment/emotions are invalidated by a value_text change alone, translation by value_text OR
// language. A non-content update (metadata, user_id) must clear nothing. Asserting on the emitted
// SQL keeps this a fast, DB-free guard against the two sides drifting apart.
func TestBuildUpdateQuery_ClearsStaleEnrichmentOnContentChange(t *testing.T) {
	text := "updated text"
	lang := "de-DE"
	user := "user-1"
	valueID := "opt_a"
	meta := json.RawMessage(`{"k":"v"}`)

	// Enrichment output columns, grouped by what invalidates them.
	translationCols := []string{"value_text_translated", "translation_lang_key"}
	// emotions_classified_at must clear with emotions: it is the completion marker, so leaving it
	// behind would keep an edited record counting as classified. It must equally NOT clear on a
	// language-only edit, which the negative cases below cover.
	textOnlyCols := []string{"sentiment", "sentiment_score", "emotions", "emotions_classified_at"}
	allCols := append(append([]string{}, translationCols...), textOnlyCols...)

	cases := []struct {
		name  string
		req   *models.UpdateFeedbackRecordRequest
		clear []string // columns whose stale-clear CASE must be emitted
	}{
		{
			"value_text change clears translation and sentiment/emotions",
			&models.UpdateFeedbackRecordRequest{ValueText: &text},
			allCols,
		},
		{
			"language change clears only translation",
			&models.UpdateFeedbackRecordRequest{Language: &lang},
			translationCols,
		},
		{
			"value_text and language change clears everything",
			&models.UpdateFeedbackRecordRequest{ValueText: &text, Language: &lang},
			allCols,
		},
		{"metadata-only change clears nothing", &models.UpdateFeedbackRecordRequest{Metadata: meta}, nil},
		{"user_id-only change clears nothing", &models.UpdateFeedbackRecordRequest{UserID: models.OptionalOf(user)}, nil},
		{
			"value_id-only change clears nothing",
			&models.UpdateFeedbackRecordRequest{ValueID: models.OptionalOf(valueID)},
			nil,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			query, _, hasUpdates := buildUpdateQuery(testCase.req, uuid.New())
			if !hasUpdates {
				t.Fatal("buildUpdateQuery hasUpdates = false, want true")
			}

			wantClear := make(map[string]bool, len(testCase.clear))
			for _, col := range testCase.clear {
				wantClear[col] = true
			}

			for _, col := range allCols {
				if got := clearsColumn(query, col); got != wantClear[col] {
					t.Fatalf("clears %s = %v, want %v\nquery: %s", col, got, wantClear[col], query)
				}
			}
		})
	}
}

// clearsColumn reports whether the query nulls col via the eager-clear CASE emitted by
// clearColumnWhen. The " = CASE WHEN" suffix makes "sentiment" not match "sentiment_score".
func clearsColumn(query, col string) bool {
	return strings.Contains(query, col+" = CASE WHEN")
}

// buildCountQuery constructs `SELECT COUNT(*) FROM feedback_records` with an optional WHERE clause
// derived from the same filter predicates used by List. Test the query string construction and arg
// count to lock the SQL generation without a database.
func TestBuildCountQuery(t *testing.T) {
	now := time.Date(2026, 1, 15, 12, 0, 0, 0, time.UTC)

	// A listing with no tenant would span every tenant. The HTTP layer marks tenant_id required,
	// but this builder is also reachable from workers and tests that construct filters directly in
	// Go, so it fails closed rather than emitting a tenant-free WHERE.
	t.Run("no filters is rejected", func(t *testing.T) {
		if _, _, err := buildCountQuery(&models.ListFeedbackRecordsFilters{}); err == nil {
			t.Fatal("buildCountQuery() error = nil, want a missing-tenant error")
		}
	})

	t.Run("blank tenant_id is rejected", func(t *testing.T) {
		blank := "   "
		if _, _, err := buildCountQuery(&models.ListFeedbackRecordsFilters{TenantID: &blank}); err == nil {
			t.Fatal("buildCountQuery() error = nil, want a missing-tenant error")
		}
	})

	t.Run("tenant_id only", func(t *testing.T) {
		tenantID := "org-123"

		query, args, err := buildCountQuery(&models.ListFeedbackRecordsFilters{TenantID: &tenantID})
		if err != nil {
			t.Fatalf("buildCountQuery() error = %v, want nil", err)
		}

		if !strings.Contains(query, "WHERE tenant_id = $1") {
			t.Fatalf("query = %q, want WHERE tenant_id = $1", query)
		}

		if len(args) != 1 || args[0] != "org-123" {
			t.Fatalf("args = %v, want [org-123]", args)
		}
	})

	// The pre-existing filters keep their placeholder positions when each carries a single value.
	// That is the backward-compatibility contract of converting them to multi-value: same rows,
	// same bind layout, just `= ANY` over a one-element array instead of `=`.
	t.Run("legacy single-value filters keep their placeholder layout", func(t *testing.T) {
		tenantID := "org-123"

		query, args, err := buildCountQuery(&models.ListFeedbackRecordsFilters{
			TenantID:     &tenantID,
			SourceType:   []string{"formbricks"},
			FieldID:      []string{"field-1"},
			UserID:       []string{"user-1"},
			SubmissionID: []string{"sub-1"},
			SourceID:     []string{"src-1"},
			FieldGroupID: []string{"fg-1"},
			FieldType:    []models.FieldType{models.FieldTypeText},
			Since:        &now,
			Until:        &now,
		})
		if err != nil {
			t.Fatalf("buildCountQuery() error = %v, want nil", err)
		}

		// Must start with base SELECT.
		if !strings.HasPrefix(query, "SELECT COUNT(*) FROM feedback_records WHERE ") {
			t.Fatalf("query = %q, want SELECT COUNT(*) prefix with WHERE", query)
		}

		// Must contain every expected condition (order doesn't matter within AND).
		wantConditions := []string{
			"tenant_id = $1",
			"submission_id = ANY($2)",
			"source_type = ANY($3)",
			"source_id = ANY($4)",
			"field_id = ANY($5)",
			"field_group_id = ANY($6)",
			"field_type = ANY($7::text[]::field_type_enum[])",
			"user_id = ANY($8)",
			"collected_at >= $9",
			"collected_at <= $10",
		}

		for _, cond := range wantConditions {
			if !strings.Contains(query, cond) {
				t.Fatalf("query missing condition %q\nquery: %s", cond, query)
			}
		}

		if len(args) != 10 {
			t.Fatalf("args count = %d, want 10; args = %v", len(args), args)
		}

		if args[0] != "org-123" {
			t.Fatalf("args[0] = %v, want org-123", args[0])
		}
	})
}

// TestBuildUpdateQuery_MergePatchMembers pins the RFC 7396 members of the update (ENG-8151): each is
// a plain assignable column — a direct "col = $1" SET clause, never an eager-clear CASE, since it is
// caller-supplied data rather than a derived enrichment — whose bound argument is the value when one
// is sent and a nil pointer (written as SQL NULL) when the member is an explicit null. An absent
// member must not appear in the SET list at all.
func TestBuildUpdateQuery_MergePatchMembers(t *testing.T) {
	date := time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)

	cases := []struct {
		column  string
		set     models.UpdateFeedbackRecordRequest
		null    models.UpdateFeedbackRecordRequest
		wantSet any
	}{
		{
			"value_id",
			models.UpdateFeedbackRecordRequest{ValueID: models.OptionalOf("opt_very_satisfied")},
			models.UpdateFeedbackRecordRequest{ValueID: models.OptionalNull[string]()},
			"opt_very_satisfied",
		},
		{
			"value_number",
			models.UpdateFeedbackRecordRequest{ValueNumber: models.OptionalOf(4.5)},
			models.UpdateFeedbackRecordRequest{ValueNumber: models.OptionalNull[float64]()},
			4.5,
		},
		{
			"value_boolean",
			models.UpdateFeedbackRecordRequest{ValueBoolean: models.OptionalOf(false)},
			models.UpdateFeedbackRecordRequest{ValueBoolean: models.OptionalNull[bool]()},
			false,
		},
		{
			"value_date",
			models.UpdateFeedbackRecordRequest{ValueDate: models.OptionalOf(date)},
			models.UpdateFeedbackRecordRequest{ValueDate: models.OptionalNull[time.Time]()},
			date,
		},
		{
			"user_id",
			models.UpdateFeedbackRecordRequest{UserID: models.OptionalOf("user-1")},
			models.UpdateFeedbackRecordRequest{UserID: models.OptionalNull[string]()},
			"user-1",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.column+" set binds the value", func(t *testing.T) {
			arg := assertDirectAssignment(t, &testCase.set, testCase.column)

			got := reflect.ValueOf(arg)
			if got.Kind() != reflect.Pointer || got.IsNil() || !reflect.DeepEqual(got.Elem().Interface(), testCase.wantSet) {
				t.Fatalf("bound arg = %#v, want a pointer to %#v", arg, testCase.wantSet)
			}
		})

		t.Run(testCase.column+" explicit null binds a nil pointer", func(t *testing.T) {
			arg := assertDirectAssignment(t, &testCase.null, testCase.column)

			got := reflect.ValueOf(arg)
			if got.Kind() != reflect.Pointer || !got.IsNil() {
				t.Fatalf("bound arg = %#v, want a typed nil pointer (SQL NULL)", arg)
			}
		})
	}

	t.Run("absent members are not assigned", func(t *testing.T) {
		text := "only text"

		query, _, hasUpdates := buildUpdateQuery(&models.UpdateFeedbackRecordRequest{ValueText: &text}, uuid.New())
		if !hasUpdates {
			t.Fatal("buildUpdateQuery hasUpdates = false, want true")
		}

		for _, testCase := range cases {
			if strings.Contains(query, testCase.column+" = $") {
				t.Fatalf("absent %s must not be assigned\nquery: %s", testCase.column, query)
			}
		}
	})

	t.Run("an all-absent request has no updates", func(t *testing.T) {
		if _, _, hasUpdates := buildUpdateQuery(&models.UpdateFeedbackRecordRequest{}, uuid.New()); hasUpdates {
			t.Fatal("buildUpdateQuery hasUpdates = true for an empty request, want false")
		}
	})
}

// assertDirectAssignment checks req's query assigns column directly from $1 (no eager-clear CASE)
// and returns the argument bound to it.
func assertDirectAssignment(t *testing.T, req *models.UpdateFeedbackRecordRequest, column string) any {
	t.Helper()

	query, args, hasUpdates := buildUpdateQuery(req, uuid.New())
	if !hasUpdates {
		t.Fatal("buildUpdateQuery hasUpdates = false, want true")
	}

	if !strings.Contains(query, column+" = $1") {
		t.Fatalf("query missing direct %s assignment\nquery: %s", column, query)
	}

	if clearsColumn(query, column) {
		t.Fatalf("%s must not be an eager-clear column\nquery: %s", column, query)
	}

	if len(args) == 0 {
		t.Fatalf("args empty, want the %s value first", column)
	}

	return args[0]
}

// TestBuildUpdateQuery_StampsUpdatedAtFromDatabaseClock pins PATCH to the database clock, the one
// every enrichment write and the insert default use. updated_since compares updated_at against a
// caller's watermark (ENG-3420), so a timestamp bound from the pod's clock would let that pod's
// skew hide an edit from an incremental extraction.
func TestBuildUpdateQuery_StampsUpdatedAtFromDatabaseClock(t *testing.T) {
	userID := "u1"
	id := uuid.New()

	query, args, hasUpdates := buildUpdateQuery(&models.UpdateFeedbackRecordRequest{UserID: models.OptionalOf(userID)}, id)
	if !hasUpdates {
		t.Fatal("buildUpdateQuery hasUpdates = false, want true")
	}

	if !strings.Contains(query, "updated_at = NOW()") {
		t.Fatalf("query must stamp updated_at from the database clock\nquery: %s", query)
	}

	for i, arg := range args {
		if _, isTime := arg.(time.Time); isTime {
			t.Fatalf("args[%d] binds a time.Time; updated_at must not come from the caller's clock", i)
		}
	}

	if !reflect.DeepEqual(args, []any{&userID, id}) {
		t.Fatalf("args = %v, want [user_id, id]", args)
	}
}

// TestBuildFilterConditions_PlaceholdersMatchArgs locks that every generated $N placeholder maps to
// its argument's 1-based position for any combination of filters. The placeholder is derived from
// len(args)+1 at each append precisely so the order of filters can't desync it — this guards
// against a regression to a manual counter (a trailing filter that forgot to advance it would bind
// the wrong value). Every filter is set here, so the conditions appear in the function's fixed
// order and each column's placeholder must equal its position.
func TestBuildFilterConditions_PlaceholdersMatchArgs(t *testing.T) {
	tenant := "t1"
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	until := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	createdSince := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	createdUntil := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	updatedSince := time.Date(2026, 4, 15, 0, 0, 0, 0, time.UTC)
	updatedUntil := time.Date(2026, 4, 30, 0, 0, 0, 0, time.UTC)
	valueDateMin := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	valueDateMax := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
	numberMin, numberMax := 1.5, 9.5
	scoreMin, scoreMax := -0.5, 0.5
	hasSentiment, hasEmotions, hasTranslation := true, false, true

	where, args, err := buildFilterConditions(&models.ListFeedbackRecordsFilters{
		TenantID:     &tenant,
		SubmissionID: []string{"s1"},
		SourceType:   []string{"survey", "review"},
		SourceID:     []string{"src1"},
		FieldID:      []string{"q1"},
		FieldGroupID: []string{"g1"},
		FieldType:    []models.FieldType{models.FieldTypeCategorical, models.FieldTypeText},
		ValueID:      []string{"opt_a"},
		UserID:       []string{"u1"},
		SourceName:   []string{"After match"},
		Language:     []string{"en", "ar"},

		Since: &since, Until: &until,
		CreatedSince: &createdSince, CreatedUntil: &createdUntil,
		UpdatedSince: &updatedSince, UpdatedUntil: &updatedUntil,
		ValueDateMin: &valueDateMin, ValueDateMax: &valueDateMax,
		ValueNumberMin: &numberMin, ValueNumberMax: &numberMax,

		Sentiment:         []models.SentimentValue{models.SentimentNegative, models.SentimentVeryNegative},
		SentimentScoreMin: &scoreMin, SentimentScoreMax: &scoreMax,
		Emotions:       []models.EmotionValue{models.EmotionAnger},
		HasSentiment:   &hasSentiment,
		HasEmotions:    &hasEmotions,
		HasTranslation: &hasTranslation,
	})
	if err != nil {
		t.Fatalf("buildFilterConditions() error = %v, want nil", err)
	}

	expected := []struct {
		clause string
		value  any
	}{
		{"tenant_id = $1", tenant},
		{"submission_id = ANY($2)", []string{"s1"}},
		{"source_type = ANY($3)", []string{"survey", "review"}},
		{"source_id = ANY($4)", []string{"src1"}},
		{"field_id = ANY($5)", []string{"q1"}},
		{"field_group_id = ANY($6)", []string{"g1"}},
		{"field_type = ANY($7::text[]::field_type_enum[])", []string{"categorical", "text"}},
		{"value_id = ANY($8)", []string{"opt_a"}},
		{"user_id = ANY($9)", []string{"u1"}},
		{"source_name = ANY($10)", []string{"After match"}},
		{"language = ANY($11)", []string{"en", "ar"}},
		{"collected_at >= $12", since},
		{"collected_at <= $13", until},
		{"created_at >= $14", createdSince},
		{"created_at <= $15", createdUntil},
		{"updated_at >= $16", updatedSince},
		{"updated_at <= $17", updatedUntil},
		{"value_date >= $18", valueDateMin},
		{"value_date <= $19", valueDateMax},
		{"value_number >= $20", numberMin},
		{"value_number <= $21", numberMax},
		{"sentiment = ANY($22)", []string{"negative", "very_negative"}},
		{"sentiment_score >= $23", scoreMin},
		{"sentiment_score <= $24", scoreMax},
		{"emotions && $25", []string{"anger"}},
	}

	if len(args) != len(expected) {
		t.Fatalf("args len = %d, want %d\nwhere: %s", len(args), len(expected), where)
	}

	for i, exp := range expected {
		if !strings.Contains(where, exp.clause) {
			t.Fatalf("where clause missing %q\ngot: %s", exp.clause, where)
		}

		// DeepEqual, not !=: a multi-value filter binds a []string, and comparing two interfaces
		// holding an uncomparable dynamic type panics at runtime rather than failing.
		if !reflect.DeepEqual(args[i], exp.value) {
			t.Fatalf("args[%d] = %v, want %v (placeholder in %q must bind that arg)", i, args[i], exp.value, exp.clause)
		}
	}

	// The presence filters bind nothing, so they must not consume a placeholder.
	for _, clause := range []string{"sentiment IS NOT NULL", "emotions IS NULL", "translation_lang_key IS NOT NULL"} {
		if !strings.Contains(where, clause) {
			t.Fatalf("where clause missing %q\ngot: %s", clause, where)
		}
	}
}

func TestIndexExistingBatchRecords(t *testing.T) {
	own := &models.FeedbackRecord{TenantID: "tenant-a", SubmissionID: "s1", FieldID: "q1"}

	t.Run("keys the tenant's rows by natural key", func(t *testing.T) {
		existing, err := indexExistingBatchRecords("tenant-a", []*models.FeedbackRecord{own})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if got := existing[batchRecordKey{"s1", "q1"}]; got != own {
			t.Fatalf("existing[s1/q1] = %v, want the tenant's row", got)
		}
	})

	t.Run("refuses a row of another tenant", func(t *testing.T) {
		foreign := &models.FeedbackRecord{TenantID: "tenant-b", SubmissionID: "s2", FieldID: "q1"}

		existing, err := indexExistingBatchRecords("tenant-a", []*models.FeedbackRecord{own, foreign})
		if !errors.Is(err, errBatchForeignTenantRow) {
			t.Fatalf("err = %v, want errBatchForeignTenantRow", err)
		}

		if existing != nil {
			t.Fatalf("existing = %v, want nil", existing)
		}
	})
}

func TestCreateBatchRefusesRequestOfAnotherTenant(t *testing.T) {
	repo := &FeedbackRecordsRepository{}
	reqs := []models.CreateFeedbackRecordRequest{
		{TenantID: "tenant-a", SubmissionID: "s1", FieldID: "q1"},
		{TenantID: "tenant-b", SubmissionID: "s1", FieldID: "q2"},
	}

	outcomes, err := repo.CreateBatch(context.Background(), "tenant-a", reqs, nil)
	if !errors.Is(err, errBatchMixedTenants) {
		t.Fatalf("err = %v, want errBatchMixedTenants", err)
	}

	if outcomes != nil {
		t.Fatalf("outcomes = %v, want nil", outcomes)
	}
}
