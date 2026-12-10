package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestFreshRefreshCannotBypassASpentWindowForTheSameSnapshot(t *testing.T) {
	ctx := t.Context()
	fixture := newProcessingBudgetFixture(t, models.TaxonomyProcessingLimits{MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800})
	compute, dispatched := budgetComputeClient(t, 0, 0)

	processor := service.NewTaxonomyClassificationJobs(fixture.jobs, compute)
	for range 2 {
		_, err := processor.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
	}

	request := map[string]any{
		"tenant_id": fixture.tenant, "actor_id": "second-manager", "expected_revision": 1,
		"tree_id": fixture.tree.rootID, "mutation_id": uuid.New(),
	}

	var coalesced models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, fixture.harness.server.URL+"/v1/taxonomy/refresh", fixture.harness.apiKey,
		request, http.StatusAccepted, &coalesced)
	require.Equal(t, fixture.job.ID, coalesced.ID)
	require.Equal(t, "incomplete", coalesced.State)
	require.EqualValues(t, 1, coalesced.Budget.ComputeBatches)
	require.Zero(t, coalesced.Budget.ResumeCount)
	require.Len(t, dispatched, 1)

	requestTaxonomyJSON(ctx, t, http.MethodPatch, fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.topicID.String(),
		fixture.harness.apiKey, map[string]any{
			"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 1,
			"mutation_id": uuid.New(), "label": "Current vocabulary",
		}, http.StatusOK, nil)
	request["expected_revision"], request["mutation_id"] = 2, uuid.New()

	var fresh models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, fixture.harness.server.URL+"/v1/taxonomy/refresh", fixture.harness.apiKey,
		request, http.StatusAccepted, &fresh)
	require.NotEqual(t, fixture.job.ID, fresh.ID)
	require.EqualValues(t, 2, fresh.TreeRevision)

	old, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "stale", old.State)
}
