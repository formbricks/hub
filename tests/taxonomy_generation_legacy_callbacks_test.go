package tests

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestInitialGenerationRejectsTheLegacyResultCallbackBeforeChangingItsPrivateSnapshot(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	scope := uniqueDirectoryTaxonomyScope("initial-legacy-callback")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, scope.TenantID)

	var record uuid.UUID
	for range 3 {
		record = insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
			TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
		})
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	job, created, err := jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.NoError(t, err)
	require.True(t, created)

	base := harness.server.URL + "/internal/v1/taxonomy/runs/" + job.RunID.String()
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, base+"/input", harness.internalToken,
		nil, http.StatusConflict, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, base+"/heartbeat", harness.internalToken,
		nil, http.StatusConflict, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, base+"/failed", harness.internalToken,
		models.TaxonomyRunFailedRequest{Error: "legacy callback must not own a durable job"}, http.StatusConflict, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodPut,
		harness.server.URL+"/internal/v1/taxonomy/runs/"+job.RunID.String()+"/result", harness.internalToken,
		validTaxonomyResult(record), http.StatusConflict, nil)
	status, err := jobs.GetJob(t.Context(), scope.TenantID, job.ID)
	require.NoError(t, err)
	require.Equal(t, "queued", status.State)
	require.EqualValues(t, 3, status.RecordCount)
	_, err = harness.repo.GetTopics(t.Context(), scope.TenantID)
	require.ErrorIs(t, err, huberrors.ErrNotFound)

	// Durable batches have their own leases and retries, not the legacy service heartbeat.
	_, err = harness.db.Exec(t.Context(), `UPDATE taxonomy_runs
	 SET updated_at=NOW()-INTERVAL '2 hours' WHERE id=$1`, job.RunID)
	require.NoError(t, err)
	finished, err := harness.repo.FailRunIfStale(t.Context(), job.RunID, scope.TenantID,
		time.Now().Add(-time.Hour), "legacy timeout", models.TaxonomyRunFailureCodeInternalError)
	require.NoError(t, err)
	require.Nil(t, finished)
	reaped, err := harness.repo.FailStuckRuns(t.Context(), time.Hour, "legacy timeout", models.TaxonomyRunFailureCodeInternalError)
	require.NoError(t, err)

	for _, run := range reaped {
		require.NotEqual(t, job.RunID, run.ID)
	}

	run, err := harness.repo.GetRunForTenant(t.Context(), job.RunID, scope.TenantID)
	require.NoError(t, err)
	require.Equal(t, models.TaxonomyRunStatusRunning, run.Status)
}
