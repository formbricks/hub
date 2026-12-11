package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func TestResumeGrantsOneWindowToOnlyUnfinishedFrozenWork(t *testing.T) {
	t.Setenv("TAXONOMY_PROCESSING_MAX_BATCHES", "2")
	ctx := t.Context()
	fixture := newProcessingBudgetFixture(t, models.TaxonomyProcessingLimits{MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800})
	compute, dispatched := budgetComputeClient(t, 0, 0)

	processor := newTaxonomyTestJobs(fixture.jobs, compute)
	for range 2 {
		_, err := processor.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
	}

	require.Len(t, dispatched, 1)
	first := <-dispatched
	request := map[string]any{"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 1, "mutation_id": uuid.New()}
	endpoint := fixture.harness.server.URL + "/v1/taxonomy/jobs/" + fixture.job.ID.String() + "/resume"

	var resumed models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, fixture.harness.apiKey, request, http.StatusAccepted, &resumed)
	require.Equal(t, fixture.job.ID, resumed.ID)
	require.True(t, fixture.job.Cutoff.Equal(resumed.Cutoff))
	require.Equal(t, "queued", resumed.State)
	require.EqualValues(t, 32, resumed.DiscoveryCompletedCount)
	require.EqualValues(t, 2, resumed.Budget.ComputeBatchLimit)
	require.Zero(t, resumed.Budget.ComputeBatches)
	require.EqualValues(t, 1, resumed.Budget.TotalComputeBatches)
	require.EqualValues(t, 1, resumed.Budget.ResumeCount)

	_, err := processor.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Len(t, dispatched, 1)
	second := <-dispatched
	require.Len(t, second, 3)

	for _, id := range second {
		require.NotContains(t, first, id)
	}
	// Lost-response replay cannot reset allowance or dispatch the completed sample again.
	var replay models.TaxonomyJob
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, fixture.harness.apiKey, request, http.StatusAccepted, &replay)
	require.EqualValues(t, 1, replay.Budget.ResumeCount)
	require.EqualValues(t, 1, replay.Budget.ComputeBatches)
	require.EqualValues(t, 2, replay.Budget.TotalComputeBatches)
	require.EqualValues(t, 35, replay.DiscoveryCompletedCount)

	// Arrivals after the original cutoff belong to subsequent incoming work.
	arrival := insertScopeFeedbackRecord(ctx, t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})
	_, err = processor.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Len(t, dispatched, 1)
	classifiedFirst := <-dispatched
	require.Len(t, classifiedFirst, 32)
	require.NotContains(t, classifiedFirst, arrival)

	_, err = processor.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	paused, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "incomplete", paused.State)
	require.EqualValues(t, 32, paused.CompletedCount)
	require.EqualValues(t, 3, paused.Budget.TotalComputeBatches)
	require.Empty(t, dispatched)

	request["mutation_id"] = uuid.New()
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, fixture.harness.apiKey, request, http.StatusAccepted, &resumed)
	require.EqualValues(t, 2, resumed.Budget.ResumeCount)
	require.EqualValues(t, 32, resumed.CompletedCount)

	_, err = processor.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Len(t, dispatched, 1)
	classifiedLast := <-dispatched
	require.Len(t, classifiedLast, 3)

	for _, id := range classifiedLast {
		require.NotContains(t, classifiedFirst, id)
		require.NotEqual(t, arrival, id)
	}

	completed, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "completed", completed.State)
	require.EqualValues(t, 35, completed.CompletedCount)
	require.EqualValues(t, 4, completed.Budget.TotalComputeBatches)
	require.EqualValues(t, 2, completed.Budget.ResumeCount)
	// Terminal polling and a replacement repository cannot dispatch completed inputs again.
	replacement := newTaxonomyTestJobs(repository.NewTaxonomyJobsRepository(fixture.harness.db,
		models.DefaultTaxonomyProcessingLimits()), compute)
	_, err = replacement.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Empty(t, dispatched)

	request["actor_id"] = "another-manager"
	requestTaxonomyJSON(ctx, t, http.MethodPost, endpoint, fixture.harness.apiKey, request, http.StatusConflict, nil)
}

func TestResumeFailedRefreshRetainsCompletedPeersAndPublishesAtomically(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "resume-failed-peers", 3)
	finishDiscoveryWithoutAdditions(t, fixture)
	erased := fixture.records[2]
	_, eraseErr := fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`, fixture.tenant, erased)
	require.NoError(t, eraseErr)

	failedRecord := fixture.records[1]

	failing := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		assert.NoError(t, json.NewDecoder(request.Body).Decode(&input))

		output := completedClassification(input, fixture)
		for index, record := range input.Records {
			if record.ID == failedRecord {
				reason := "invalid_evidence"
				output.Records[index].Status = models.TaxonomyClassifyFailed
				output.Records[index].Reason = &reason
				output.Records[index].Assignments = []models.TaxonomyClassifyAssignment{}
			}
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))
	for range 5 {
		_, err := newTaxonomyTestJobs(fixture.jobs, failing).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
	}

	job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", job.State)
	require.EqualValues(t, 1, job.CompletedCount)
	require.EqualValues(t, 1, job.ExcludedCount)
	before, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.records[0], fixture.tenant)
	require.NoError(t, err)
	require.Empty(t, before.Assignments, "an incomplete job must not partially publish its valid peers")
	resumed, err := fixture.jobs.ResumeJob(t.Context(), job.ID, resumeRequest(fixture))
	require.NoError(t, err)
	require.EqualValues(t, 1, resumed.CompletedCount)
	require.Equal(t, job.Cutoff, resumed.Cutoff)
	client, dispatched := observedClassificationClient(t, fixture)
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	request := nextDispatchedClassification(t, dispatched)
	require.Len(t, request.Records, 1)
	require.Equal(t, failedRecord, request.Records[0].ID, "Resume must never rebill the completed peer")
	completed, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)
	require.NoError(t, err)
	require.EqualValues(t, 1, completed.ExcludedCount, "Resume must reconcile an erased original only once")

	for _, record := range fixture.records {
		if record == erased {
			continue
		}

		saved, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)
		require.NotEmpty(t, saved.Assignments)
	}
}
