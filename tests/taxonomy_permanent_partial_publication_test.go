package tests

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestPermanentProviderFailurePublishesEarlierLiveBatchesAndRetainsEveryOutcome(t *testing.T) {
	for _, kind := range []string{"refresh", "incoming", "weekly"} {
		for _, count := range []int{35, 67} {
			t.Run(fmt.Sprintf("%s/%d", kind, count), func(t *testing.T) {
				fixture := newClassificationJobFixtureWithRecords(t, "permanent-partial", count)
				ctx := t.Context()
				added := uuid.New()
				discovery, _ := discoveryPublicationClient(t, fixture.tenant, added)
				finished, err := newTaxonomyTestJobs(fixture.jobs, discovery).ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.False(t, finished)
				finishDiscoveryWithoutAdditions(t, fixture)
				setTaxonomyAutomation(t, fixture, true)
				_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_jobs SET kind=$3
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.job.ID, kind)
				require.NoError(t, err)

				if kind == "incoming" {
					_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_changes SET claimed_job_id=$2
 WHERE tenant_id=$1`, fixture.tenant, fixture.job.ID)
					require.NoError(t, err)
				}

				completed := map[uuid.UUID]bool{}
				calls := 0
				recovering := false
				client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "/v1/classify", r.URL.Path)

					var input models.TaxonomyClassifyRequest
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
						return
					}

					calls++

					output := completedClassification(input, fixture)
					for i, record := range input.Records {
						output.Records[i].Assignments[0].TopicID = added

						switch {
						case calls == 1:
							completed[record.ID] = true
						case recovering:
							assert.False(t, completed[record.ID], "Resume must not recompute published originals")
						default:
							reason := "provider_invalid_request"
							output.Records[i].Status, output.Records[i].Reason = models.TaxonomyClassifyUnsupported, &reason
							output.Records[i].Assignments = []models.TaxonomyClassifyAssignment{}
							output.Records[i].ChunksCompleted, output.Records[i].ChunksTotal = nil, nil
						}
					}

					assert.NoError(t, json.NewEncoder(w).Encode(output))
				}))
				worker := newTaxonomyTestJobs(fixture.jobs, client)
				finished, err = worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.False(t, finished)
				require.Len(t, completed, 32)

				finished, err = worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.True(t, finished)
				require.Equal(t, 2, calls, "pending peers must not dispatch after the permanent failure")

				for _, id := range fixture.records {
					outcome, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, id, fixture.tenant)
					require.NoError(t, readErr)

					if completed[id] {
						require.Len(t, outcome.Assignments, 1, "completed peers must be published with the staged topic")
						require.Equal(t, added, outcome.Assignments[0].TopicID)
					} else {
						require.Equal(t, "unsupported", outcome.Status)
						require.NotNil(t, outcome.Reason)
						require.Equal(t, "provider_invalid_request", *outcome.Reason)
					}
				}

				status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.Equal(t, "unsupported", status.State)
				require.Equal(t, "provider_invalid_request", *status.Reason)
				require.EqualValues(t, 32, status.CompletedCount)
				require.EqualValues(t, count-32, status.FailedCount)
				require.Equal(t, status.RecordCount, status.CompletedCount+status.FailedCount+status.ExcludedCount)

				var unattempted int
				require.NoError(t, fixture.harness.db.QueryRow(ctx, `SELECT count(*) FROM taxonomy_classification_inputs
 WHERE job_id=$1 AND state='unsupported' AND attempts=0`, fixture.job.ID).Scan(&unattempted))
				require.Equal(t, max(0, count-64), unattempted, "undispatched peers do not consume provider attempts")

				if kind == "incoming" {
					completedIDs := make([]uuid.UUID, 0, len(completed))
					for id := range completed {
						completedIDs = append(completedIDs, id)
					}

					var remaining, claimed, completedReceipts int
					require.NoError(t, fixture.harness.db.QueryRow(ctx, `SELECT count(*),count(claimed_job_id),
 count(*) FILTER(WHERE feedback_record_id=ANY($2::uuid[]))
 FROM taxonomy_classification_changes WHERE tenant_id=$1`, fixture.tenant, completedIDs).
						Scan(&remaining, &claimed, &completedReceipts))
					require.Equal(t, count-32, remaining, "completed source receipts must be acknowledged")
					require.Zero(t, claimed)
					require.Zero(t, completedReceipts, "completed originals must have no outstanding receipt")
				}

				request := resumeRequest(fixture)
				request.ExpectedRevision = status.TreeRevision
				_, err = fixture.jobs.ResumeJob(ctx, fixture.job.ID, request)
				require.NoError(t, err)

				recovering = true

				for range 3 {
					finished, err = worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
					require.NoError(t, err)

					if finished {
						break
					}
				}

				require.True(t, finished)

				status, err = fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.Equal(t, "completed", status.State)
				require.EqualValues(t, count, status.CompletedCount)
				require.Zero(t, status.FailedCount)
			})
		}
	}
}

func TestPermanentProviderFailureKeepsOtherReturnedFailureReasons(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "permanent-mixed", 3)
	finishDiscoveryWithoutAdditions(t, fixture)

	var failed uuid.UUID

	client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
			return
		}

		output := completedClassification(input, fixture)
		for i, reason := range []string{"provider_invalid_request", "invalid_evidence"} {
			result := &output.Records[i+1]
			result.Status, result.Reason = models.TaxonomyClassifyUnsupported, &reason
			result.Assignments = []models.TaxonomyClassifyAssignment{}
			result.ChunksCompleted, result.ChunksTotal = nil, nil
		}

		output.Records[2].Status = models.TaxonomyClassifyFailed
		failed = output.Records[2].ID
		assert.NoError(t, json.NewEncoder(w).Encode(output))
	}))
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)
	outcome, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), failed, fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, "failed", outcome.Status)
	require.Equal(t, "invalid_evidence", *outcome.Reason)
}

func TestPermanentProviderFailureCheckpointRecoversWithoutAnotherComputeCall(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "permanent-checkpoint-recovery", 35)
	finishDiscoveryWithoutAdditions(t, fixture)
	ctx := t.Context()
	batch, err := fixture.jobs.ClaimClassificationBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.NotNil(t, batch)

	response := completedClassification(batch.Request, fixture)
	for i := range response.Records {
		reason := "provider_invalid_request"
		response.Records[i].Status, response.Records[i].Reason = models.TaxonomyClassifyUnsupported, &reason
		response.Records[i].Assignments = []models.TaxonomyClassifyAssignment{}
	}

	finished, err := fixture.jobs.CheckpointClassificationBatch(ctx, *batch, response.Records)
	require.NoError(t, err)
	require.False(t, finished, "checkpoint must leave guarded publication independently recoverable")
	client := classificationHTTPClient(t, http.HandlerFunc(func(_ http.ResponseWriter, _ *http.Request) {
		t.Error("a replacement worker must finalize without dispatching pending originals")
	}))
	finished, err = newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "unsupported", status.State)
	require.EqualValues(t, 35, status.FailedCount)
}
