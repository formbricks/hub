package tests

import (
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
)

func completedDiscovery(input models.TaxonomyDiscoverRequest) models.TaxonomyDiscoverResponse {
	return models.TaxonomyDiscoverResponse{
		TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
		Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
		Status:  models.TaxonomyClassifyCompleted, RecordsExamined: len(input.Records),
		Candidates: []models.TaxonomyDiscoveryCandidate{}, Provider: "synthetic-provider", Model: "synthetic-model",
		Usage: map[string]int64{"input_tokens": 17, "output_tokens": 3},
	}
}

func TestTaxonomyDiscoveryFencesExpiredAndReplacedWorkers(t *testing.T) {
	for _, replaced := range []bool{false, true} {
		t.Run(map[bool]string{false: "expired", true: "replaced"}[replaced], func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "discovery-lease", 3)
			ctx := t.Context()
			first, err := fixture.jobs.ClaimDiscoveryBatch(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.NotNil(t, first)

			_, err = fixture.jobs.ClaimDiscoveryBatch(ctx, fixture.tenant, fixture.job.ID)
			require.ErrorIs(t, err, huberrors.ErrConflict)
			_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_leases
 SET expires_at=clock_timestamp()-interval '1 second' WHERE tenant_id=$1 AND job_id=$2`, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)

			var second *models.TaxonomyDiscoveryBatch
			if replaced {
				second, err = repository.NewTaxonomyJobsRepository(fixture.harness.db, models.DefaultTaxonomyProcessingLimits()).
					ClaimDiscoveryBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.NotNil(t, second)
				require.NotEqual(t, first.Token, second.Token)
			}

			_, err = fixture.jobs.CheckpointDiscoveryBatch(ctx, *first, completedDiscovery(first.Request))
			require.ErrorIs(t, err, huberrors.ErrConflict)
			status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, "discovery", status.Phase)
			require.Zero(t, status.DiscoveryCompletedCount)

			if second != nil {
				finished, checkpointErr := fixture.jobs.CheckpointDiscoveryBatch(ctx, *second, completedDiscovery(second.Request))
				require.NoError(t, checkpointErr)
				require.False(t, finished)

				status, err = fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.Equal(t, "classification", status.Phase)
				require.EqualValues(t, 3, status.DiscoveryCompletedCount)
			}
		})
	}
}

func TestTaxonomyDiscoveryCrashesCannotRetryForever(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "discovery-crashes", 3)

	ctx := t.Context()
	for range 5 {
		batch, err := fixture.jobs.ClaimDiscoveryBatch(ctx, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.NotNil(t, batch)

		_, err = fixture.harness.db.Exec(ctx, `UPDATE taxonomy_classification_leases
 SET expires_at=clock_timestamp()-interval '1 second' WHERE tenant_id=$1 AND job_id=$2`, fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
	}

	batch, err := fixture.jobs.ClaimDiscoveryBatch(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Nil(t, batch)

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	require.Equal(t, "discovery", status.Phase)
	require.Zero(t, status.CompletedCount)
	require.Zero(t, status.DiscoveryCompletedCount)
}

func TestTaxonomyDiscoveryFailuresRetainLastPublishedAssignments(t *testing.T) {
	for _, scenario := range []struct {
		name     string
		status   models.TaxonomyClassifyStatus
		attempts int
	}{
		{"unavailable", models.TaxonomyClassifyFailed, 5},
		{"unsupported", models.TaxonomyClassifyUnsupported, 1},
		{"incomplete", models.TaxonomyClassifyIncomplete, 1},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "discovery-"+scenario.name, 3)

			ctx := t.Context()
			if scenario.name == "unavailable" {
				_, err := fixture.harness.db.Exec(ctx,
					`UPDATE taxonomy_classification_jobs SET budget_compute_batch_limit=5
 WHERE tenant_id=$1
 AND id=$2`,
					fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
			}

			_, err := fixture.harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1::uuid,$2::varchar(255),id,$3::uuid,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE tenant_id=$2`, fixture.tree.runID, fixture.tenant, fixture.tree.leafID)
			require.NoError(t, err)

			var calls atomic.Int32

			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)
				assert.Equal(t, "/v1/discover", request.URL.Path)

				if scenario.name == "unavailable" {
					writer.WriteHeader(http.StatusServiceUnavailable)

					return
				}

				var input models.TaxonomyDiscoverRequest
				if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
					return
				}

				output := completedDiscovery(input)
				output.Status, output.RecordsExamined = scenario.status, 0

				reason := "context_budget_exceeded"
				if scenario.status == models.TaxonomyClassifyIncomplete {
					reason = "processing_deadline_exceeded"
				}

				output.Reason = &reason
				assert.NoError(t, json.NewEncoder(writer).Encode(output))
			}))
			for attempt := 1; attempt <= scenario.attempts+map[bool]int{true: 1}[scenario.name == "unavailable"]; attempt++ {
				finished, processErr := newTaxonomyTestJobs(fixture.jobs, client).
					ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				requireTaxonomyCheckpoint(t, processErr)
				require.Equal(t, attempt == scenario.attempts+map[bool]int{true: 1}[scenario.name == "unavailable"], finished)
			}

			status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)

			expected := string(scenario.status)
			if scenario.name == "unavailable" {
				expected = "incomplete"

				require.Equal(t, "processing_budget", *status.Reason)
			}

			require.Equal(t, expected, status.State)
			require.Zero(t, status.DiscoveryCompletedCount)
			require.Zero(t, status.CompletedCount)

			for _, record := range fixture.records {
				assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, fixture.tenant)
				require.NoError(t, readErr)
				require.Len(t, assignments.Assignments, 1)
				require.Equal(t, fixture.tree.leafID, assignments.Assignments[0].TopicID)
			}

			finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)
			require.EqualValues(t, scenario.attempts, calls.Load())
		})
	}
}
