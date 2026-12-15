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
)

func TestTaxonomyPermanentProviderErrorStopsJobWithoutRetryOrPublication(t *testing.T) {
	for _, phase := range []string{"discovery", "classification"} {
		for _, reason := range []string{
			"provider_invalid_request", "unsupported_schema", "provider_authentication", "provider_permission",
		} {
			t.Run(phase+"/"+reason, func(t *testing.T) {
				// More than one batch proves a permanent failure also stops undispatched work.
				fixture := newClassificationJobFixtureWithRecords(t, "permanent-provider", 35)

				ctx := t.Context()
				if phase == "classification" {
					finishDiscoveryWithoutAdditions(t, fixture)
				}

				_, err := fixture.harness.db.Exec(ctx, `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1::uuid,$2::varchar(255),id,$3::uuid,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE tenant_id=$2`, fixture.tree.runID, fixture.tenant, fixture.tree.leafID)
				require.NoError(t, err)

				var calls atomic.Int32

				client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)

					var input models.TaxonomyClassifyRequest

					if phase == "discovery" {
						assert.Equal(t, "/v1/discover", r.URL.Path)

						var discovery models.TaxonomyDiscoverRequest
						if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&discovery)) {
							return
						}

						output := completedDiscovery(discovery)
						output.Status, output.Reason = models.TaxonomyClassifyUnsupported, &reason
						output.RecordsExamined = 0
						assert.NoError(t, json.NewEncoder(w).Encode(output))

						return
					}

					assert.Equal(t, "/v1/classify", r.URL.Path)

					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
						return
					}

					output := models.TaxonomyClassifyResponse{
						TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID,
						TreeRevision: input.TreeRevision,
						Context:      models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
						Records:      []models.TaxonomyClassifyRecordResult{},
					}
					for _, record := range input.Records {
						output.Records = append(output.Records, models.TaxonomyClassifyRecordResult{
							ID: record.ID, SourceHash: record.SourceHash, Status: models.TaxonomyClassifyUnsupported,
							Reason: &reason, Assignments: []models.TaxonomyClassifyAssignment{},
							Provider: "synthetic-provider", Model: "synthetic-model", Usage: map[string]int64{},
						})
					}

					assert.NoError(t, json.NewEncoder(w).Encode(output))
				}))
				worker := newTaxonomyTestJobs(fixture.jobs, client)
				finished, err := worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.True(t, finished, "permanent provider errors must not enter provider recovery")

				status, err := fixture.jobs.GetJob(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.Equal(t, "unsupported", status.State)
				require.NotNil(t, status.Reason)
				require.Equal(t, reason, *status.Reason)
				require.Zero(t, status.CompletedCount)

				finished, err = worker.ProcessBatch(ctx, fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.True(t, finished)
				require.EqualValues(t, 1, calls.Load())

				for _, record := range fixture.records {
					assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(ctx, record, fixture.tenant)
					require.NoError(t, readErr)
					require.Len(t, assignments.Assignments, 1)
					require.Equal(t, fixture.tree.leafID, assignments.Assignments[0].TopicID)
				}
			})
		}
	}
}

func TestInitialGenerationPermanentProviderErrorEndsRunAndAllowsANewAttempt(t *testing.T) {
	fixture := newInitialGenerationFixture(t, "initial-permanent-provider")
	ctx := t.Context()
	job, created, err := fixture.jobs.CreateInitialGeneration(ctx, models.InitialTaxonomyGenerationInput{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.NoError(t, err)
	require.True(t, created)
	client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input models.TaxonomyDiscoverRequest
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
			return
		}

		output := completedDiscovery(input)
		reason := "provider_invalid_request"
		output.Status, output.Reason, output.RecordsExamined = models.TaxonomyClassifyUnsupported, &reason, 0
		assert.NoError(t, json.NewEncoder(w).Encode(output))
	}))
	finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.True(t, finished)

	status, err := fixture.jobs.GetJob(ctx, fixture.tenant, job.ID)
	require.NoError(t, err)
	require.Equal(t, "unsupported", status.State)
	require.Equal(t, "provider_invalid_request", *status.Reason)

	run, err := fixture.harness.repo.GetRunForTenant(ctx, job.RunID, fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, models.TaxonomyRunStatusFailed, run.Status)

	_, err = fixture.harness.repo.GetTopics(ctx, fixture.tenant)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	retried, created, err := fixture.jobs.CreateInitialGeneration(ctx, models.InitialTaxonomyGenerationInput{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.NoError(t, err)
	require.True(t, created)
	require.NotEqual(t, job.ID, retried.ID)
}
