package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyOrganizationAIPausesBothPhasesBeforeReservingCompute(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "organization-ai-policy", 3)

	var calls atomic.Int32

	client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)

		if r.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
				return
			}

			assert.NoError(t, json.NewEncoder(w).Encode(completedDiscovery(input)))

			return
		}

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
			return
		}

		assert.NoError(t, json.NewEncoder(w).Encode(completedClassification(input, fixture)))
	}))
	enabled := false
	policy := func(_ context.Context, tenant string) (bool, error) {
		require.Equal(t, fixture.tenant, tenant)

		return enabled, nil
	}

	worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client, policy)
	for _, phase := range []string{"discovery", "classification"} {
		before, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.Equal(t, phase, before.Phase)

		count := calls.Load()
		_, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.ErrorIs(t, err, service.ErrTaxonomyOrganizationAIPaused)
		after, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.Equal(t, before, after, "disabled policy must not claim, spend, checkpoint or publish")
		require.Equal(t, count, calls.Load())

		enabled = true
		_, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)

		enabled = false
	}

	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", status.State)
	require.EqualValues(t, 2, calls.Load())
	require.EqualValues(t, 3, status.CompletedCount)
	assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
	require.NoError(t, err)
	require.Len(t, assignments.Assignments, 1)
}
