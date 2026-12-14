package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestTaxonomyFieldsUseOriginalAnswerProvenance(t *testing.T) {
	ctx := context.Background()
	harness := setupTaxonomyAPIServer(t)
	tenantID := "provenance-" + uuid.NewString()

	cleanupTaxonomyTenant(ctx, t, harness.db, tenantID)
	foreignTenant := tenantID + "-foreign"
	cleanupTaxonomyTenant(ctx, t, harness.db, foreignTenant)
	_, foreignErr := harness.db.Exec(ctx, `INSERT INTO feedback_records
 (source_type,field_id,field_type,value_text,tenant_id,submission_id)
 VALUES('formbricks_survey','unproven','text','Different tenant original',$1,$2)`,
		foreignTenant, uuid.NewString())
	require.NoError(t, foreignErr)

	cases := []struct {
		field, source, fieldType, text, metadata string
	}{
		{"open", "formbricks_survey", "text", "Slow delivery", `{"question_type":"openText","answer_origin":"open_text"}`},
		{"import", "csv", "text", "Unclear billing", `{}`},
		{"single", "formbricks_survey", "categorical", "Slow delivery", `{"question_type":"multipleChoiceSingle","answer_origin":"write_in"}`},
		{"rank", "formbricks_survey", "number", "", `{"question_type":"ranking","answer_origin":"write_in","other_text":"Unclear billing"}`},
		{"canned", "formbricks_survey", "categorical", "Slow delivery", `{"question_type":"multipleChoiceMulti","answer_origin":"choice"}`},
		{"ambiguous", "formbricks_survey", "categorical", "Old option", `{"question_type":"multipleChoiceSingle","answer_origin":"unknown"}`},
		{"matrix", "formbricks_survey", "text", "Great", `{"question_type":"matrix"}`},
		{"unproven", "formbricks_survey", "text", "Might have been mapped from a label", `{}`},
		{"blank", "csv", "text", " \t\u00a0", `{}`},
	}
	for _, item := range cases {
		_, err := harness.db.Exec(ctx, `INSERT INTO feedback_records
			(source_type, field_id, field_type, value_text, value_number, tenant_id, submission_id, metadata)
			VALUES ($1, $2, $3::field_type_enum, NULLIF($4, ''), CASE WHEN $3 = 'number' THEN 2 ELSE NULL END, $5, $6, $7::jsonb)`,
			item.source, item.field, item.fieldType, item.text, tenantID, uuid.NewString(), item.metadata)
		require.NoError(t, err)
	}

	response := doTaxonomyRequest(ctx, t, http.MethodGet,
		harness.server.URL+"/v1/taxonomy/fields?tenant_id="+url.QueryEscape(tenantID), harness.apiKey, nil)
	defer func() { require.NoError(t, response.Body.Close()) }()

	require.Equal(t, http.StatusOK, response.StatusCode)

	var fields struct {
		Data     []models.TaxonomyFieldOption `json:"data"`
		Excluded int                          `json:"excluded_record_count"`
	}
	require.NoError(t, json.NewDecoder(response.Body).Decode(&fields))

	got := make(map[string]int, len(fields.Data))
	for _, field := range fields.Data {
		got[field.FieldID] = field.RecordCount
	}

	require.Equal(t, map[string]int{"open": 1, "import": 1, "single": 1, "rank": 1}, got)
	require.Equal(t, 5, fields.Excluded, "unknown, canned, matrix, unproven and blank answers remain visibly excluded")
}

func TestExcludedDisplayCacheNeverControlsFreshJobMembership(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "excluded-display-count")
	first, err := fixture.harness.repo.CountExcludedTaxonomyOriginals(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Zero(t, first)
	_, err = fixture.harness.db.Exec(t.Context(), `INSERT INTO feedback_records
 (source_type,field_id,field_type,value_number,tenant_id,submission_id)
 VALUES('csv','rating','number',4,$1,$2)`, fixture.tenant, uuid.NewString())
	require.NoError(t, err)
	insertIncomingRecord(t, fixture)
	cached, err := fixture.harness.repo.CountExcludedTaxonomyOriginals(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Zero(t, cached, "display counts can briefly lag ingestion within their documented TTL")
	job, err := fixture.jobs.CreateRefresh(t.Context(), models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1, ActorID: "manager", MutationID: uuid.New(),
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, job.RecordCount)
	require.EqualValues(t, 1, job.ExcludedCount, "admission must bypass display-count caching")
}
