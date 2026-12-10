package tests

import (
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestInitialGenerationFailureIsBoundedVisibleAndNeverPublishesAnEmptyFallback(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	scope := uniqueDirectoryTaxonomyScope("initial-provider-failure")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, scope.TenantID)

	for range 3 {
		insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
			TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
		})
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	// The production 200-answer boundary is covered independently; this isolates failure recovery.
	job, created, err := jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.NoError(t, err)
	require.True(t, created)

	var calls atomic.Int64

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	for attempt := range 5 {
		finished, processErr := service.NewTaxonomyClassificationJobs(jobs, client).ProcessBatch(t.Context(), scope.TenantID, job.ID)
		require.NoError(t, processErr)
		require.Equal(t, attempt == 4, finished)
	}

	require.EqualValues(t, 5, calls.Load())
	status, err := jobs.GetJob(t.Context(), scope.TenantID, job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	run, err := harness.repo.GetRunForTenant(t.Context(), job.RunID, scope.TenantID)
	require.NoError(t, err)
	require.Equal(t, models.TaxonomyRunStatusFailed, run.Status, "run progress cannot stay running after its durable job fails")
	_, err = harness.repo.GetTopics(t.Context(), scope.TenantID)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	_, err = harness.repo.GetTree(t.Context(), job.RunID, scope.TenantID)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	retried, created, err := jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, job.ID, retried.ID)
}
