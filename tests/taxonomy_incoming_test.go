package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyIncomingClassifiesOnlyEnabledLiveDataset(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-durable")
	ctx := t.Context()
	record := insertScopeFeedbackRecord(ctx, t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	job, err := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job, "automatic work requires an explicit enabled setting")
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, cleanupErr := fixture.harness.db.Exec(cleanupCtx, `DELETE FROM tenant_settings WHERE tenant_id=$1`, fixture.tenant)
		require.NoError(t, cleanupErr)
	})

	settingsURL := fixture.harness.server.URL + "/v1/tenants/" + fixture.tenant + "/settings"
	requestTaxonomyJSON(ctx, t, http.MethodPatch, settingsURL, fixture.harness.apiKey,
		map[string]any{
			"taxonomy_automation_enabled": true,
			"taxonomy_automation_expected_updated_at": currentAutomationTimestamp(
				t.Context(), t,
				fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings",
				fixture.harness.apiKey,
			),
		}, http.StatusOK, nil)
	job, err = fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job, "a committed eligible arrival survives without an ingestion-process callback")
	require.Equal(t, "incoming", job.Kind)
	require.Equal(t, int64(1), job.RecordCount)
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	input := nextDispatchedClassification(t, dispatched)
	require.Equal(t, fixture.tenant, input.TenantID)
	require.Len(t, input.Records, 1)
	require.Equal(t, record, input.Records[0].ID)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, assignments.Assignments, 1)
	require.Equal(t, fixture.tree.leafID, assignments.Assignments[0].TopicID)
	job, err = fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.Nil(t, job, "a completed source version must not be classified again")
}

func TestTaxonomyIncomingPauseDuringComputeRetainsAndResumesSourceVersion(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "incoming-pause")
	ctx := t.Context()
	record := insertScopeFeedbackRecord(ctx, t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	settings := service.NewTenantSettingsService(repository.NewTenantSettingsRepository(fixture.harness.db))
	enabled := true
	_, err := settings.PatchSettings(ctx, fixture.tenant, &models.PatchTenantSettingsRequest{
		TaxonomyAutomationEnabled: models.Optional[bool]{Present: true, Value: &enabled},
		TaxonomyAutomationExpectedUpdatedAt: models.OptionalTimestamp{Present: true, Value: currentAutomationTimestamp(
			ctx,
			t,
			fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings",
			fixture.harness.apiKey,
		)},
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		_, cleanupErr := fixture.harness.db.Exec(cleanupCtx, `DELETE FROM tenant_settings WHERE tenant_id=$1`, fixture.tenant)
		require.NoError(t, cleanupErr)
	})

	job, err := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, job)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		disabled := false
		_, pauseErr := settings.PatchSettings(request.Context(), fixture.tenant, &models.PatchTenantSettingsRequest{
			TaxonomyAutomationEnabled: models.Optional[bool]{Present: true, Value: &disabled},
			TaxonomyAutomationExpectedUpdatedAt: models.OptionalTimestamp{Present: true, Value: currentAutomationTimestamp(
				request.Context(), t,
				fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings",
				fixture.harness.apiKey,
			)},
		})
		assert.NoError(t, pauseErr)
		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", status.State)
	require.NotNil(t, status.Reason)
	require.Equal(t, "automation_paused", *status.Reason)

	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, fixture.tenant)
	require.NoError(t, err)
	require.Empty(t, assignments.Assignments)

	_, err = settings.PatchSettings(ctx, fixture.tenant, &models.PatchTenantSettingsRequest{
		TaxonomyAutomationEnabled: models.Optional[bool]{Present: true, Value: &enabled},
		TaxonomyAutomationExpectedUpdatedAt: models.OptionalTimestamp{Present: true, Value: currentAutomationTimestamp(
			ctx,
			t,
			fixture.harness.server.URL+"/v1/tenants/"+fixture.tenant+"/settings",
			fixture.harness.apiKey,
		)},
	})
	require.NoError(t, err)
	resumed, err := fixture.jobs.PrepareIncomingJob(ctx, fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, resumed, "pausing must release the source receipt for a later enabled worker")
	require.NotEqual(t, job.ID, resumed.ID)
}
