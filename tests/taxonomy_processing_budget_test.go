package tests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func newProcessingBudgetFixture(t *testing.T, limits models.TaxonomyProcessingLimits) classificationJobFixture {
	t.Helper()
	ctx := t.Context()

	fixture := newLiveClassificationFixture(t, "processing-budget")
	for range 35 {
		insertScopeFeedbackRecord(ctx, t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		})
	}

	jobs := repository.NewTaxonomyJobsRepository(fixture.harness.db, limits)
	job, err := jobs.CreateRefresh(ctx, models.CreateTaxonomyRefreshRequest{
		TenantID: fixture.tenant, ActorID: "manager", ExpectedRevision: 1, MutationID: uuid.New(), TreeID: fixture.tree.rootID,
	})
	require.NoError(t, err)

	fixture.jobs, fixture.job = jobs, job

	return fixture
}

func budgetComputeClient(t *testing.T, delay time.Duration, completedLimit int) (*service.TaxonomyClient, <-chan []uuid.UUID) {
	t.Helper()

	dispatched := make(chan []uuid.UUID, 10)
	compute := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyDiscoverRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			writer.WriteHeader(http.StatusBadRequest)

			return
		}

		ids := make([]uuid.UUID, 0, len(input.Records))
		for _, record := range input.Records {
			ids = append(ids, record.ID)
		}

		dispatched <- ids

		if delay > 0 {
			time.Sleep(delay)
		}

		writer.Header().Set("Content-Type", "application/json")

		if request.URL.Path == "/v1/classify" {
			output := models.TaxonomyClassifyResponse{
				TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
				Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
				Records: []models.TaxonomyClassifyRecordResult{},
			}
			one := 1

			for index, record := range input.Records {
				status := models.TaxonomyClassifyCompleted

				var reason *string

				if completedLimit > 0 && index >= completedLimit {
					status = models.TaxonomyClassifyFailed
					retryReason := "provider_unavailable"
					reason = &retryReason
				}

				output.Records = append(output.Records, models.TaxonomyClassifyRecordResult{
					ID: record.ID, SourceHash: record.SourceHash, Status: status, Reason: reason,
					ChunksCompleted: &one, ChunksTotal: &one,
					Assignments: []models.TaxonomyClassifyAssignment{}, Provider: "synthetic", Model: "budget-boundary", Usage: map[string]int64{},
				})
			}

			assert.NoError(t, json.NewEncoder(writer).Encode(output))

			return
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(models.TaxonomyDiscoverResponse{
			TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
			Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
			Status:  models.TaxonomyClassifyCompleted, Candidates: []models.TaxonomyDiscoveryCandidate{},
			RecordsExamined: len(input.Records), Provider: "synthetic", Model: "budget-boundary", Usage: map[string]int64{},
		}))
	}))

	return compute, dispatched
}

func TestProcessingBudgetPausesFrozenWorkWithoutPublishingOrRedispatchingCompletedInputs(t *testing.T) {
	ctx := t.Context()
	fixture := newProcessingBudgetFixture(t, models.TaxonomyProcessingLimits{MaxComputeBatches: 1, MaxActiveComputeSeconds: 1800})
	jobs, job := fixture.jobs, fixture.job

	var err error

	compute, dispatched := budgetComputeClient(t, 0, 0)
	processor := service.NewTaxonomyClassificationJobs(jobs, compute)
	_, err = processor.ProcessBatch(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	_, err = processor.ProcessBatch(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	progress, err := jobs.GetJob(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "incomplete", progress.State)
	require.NotNil(t, progress.Reason)
	require.Equal(t, "processing_budget", *progress.Reason)
	require.EqualValues(t, 32, progress.DiscoveryCompletedCount)
	require.EqualValues(t, 35, progress.RecordCount)
	require.Len(t, dispatched, 1)
	require.Len(t, <-dispatched, 32)

	current, err := fixture.harness.repo.GetTopics(ctx, fixture.tenant)
	require.NoError(t, err)
	require.EqualValues(t, 1, current.Revision)
	require.Equal(t, fixture.tree.rootID, current.TreeID)
}

func TestActiveComputeBudgetAccountsForCompletedAndInterruptedAdmissions(t *testing.T) {
	for _, scenario := range []string{"completed", "interrupted"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()

			fixture := newProcessingBudgetFixture(t, models.TaxonomyProcessingLimits{MaxComputeBatches: 1000, MaxActiveComputeSeconds: 1})
			if scenario == "completed" {
				compute, dispatched := budgetComputeClient(t, 1100*time.Millisecond, 0)
				_, err := service.NewTaxonomyClassificationJobs(fixture.jobs, compute).ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.Len(t, dispatched, 1)
			} else {
				batch, err := fixture.jobs.ClaimDiscoveryBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.NotNil(t, batch)

				_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_leases SET expires_at=clock_timestamp()-interval '1 second'
 WHERE tenant_id=$1 AND job_id=$2`, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
			}

			batch, err := fixture.jobs.ClaimDiscoveryBatch(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Nil(t, batch, "spent time must stop another compute admission")

			progress, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "incomplete", progress.State)
			require.Equal(t, "processing_budget", *progress.Reason)
			require.EqualValues(t, 1, progress.Budget.ComputeBatches)
			require.EqualValues(t, 1, progress.Budget.TotalComputeBatches)
			require.GreaterOrEqual(t, progress.Budget.ActiveComputeMilliseconds, int64(1000))
			require.Equal(t, progress.Budget.ActiveComputeMilliseconds, progress.Budget.TotalActiveComputeMilliseconds)

			if scenario == "interrupted" {
				require.EqualValues(t, 180000, progress.Budget.ActiveComputeMilliseconds)
				require.Zero(t, progress.DiscoveryCompletedCount)
			} else {
				require.EqualValues(t, 32, progress.DiscoveryCompletedCount)
			}
		})
	}
}
