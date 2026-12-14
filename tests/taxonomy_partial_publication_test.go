package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func TestLiveTaxonomyJobsPublishCompletedPeersAndPreserveAttemptLimits(t *testing.T) {
	for _, kind := range []string{"refresh", "incoming", "weekly"} {
		for _, status := range []models.TaxonomyClassifyStatus{
			models.TaxonomyClassifyFailed, models.TaxonomyClassifyUnsupported, models.TaxonomyClassifyIncomplete,
		} {
			t.Run(kind+"/"+string(status), func(t *testing.T) {
				fixture := newClassificationJobFixtureWithRecords(t, "partial-publication", 2)
				finishDiscoveryWithoutAdditions(t, fixture)
				setTaxonomyAutomation(t, fixture, true)
				_, err := fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_jobs SET kind=$3
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, fixture.job.ID, kind)
				require.NoError(t, err)

				if kind == "incoming" {
					_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_classification_changes SET claimed_job_id=$2
 WHERE tenant_id=$1`, fixture.tenant, fixture.job.ID)
					require.NoError(t, err)
				}

				bad := fixture.records[1]
				calls := 0
				client := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var input models.TaxonomyClassifyRequest
					if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
						return
					}

					calls++
					if calls > 1 {
						assert.Len(t, input.Records, 1, "a completed peer must never be recomputed")
					}

					output := completedClassification(input, fixture)
					for i, record := range input.Records {
						if record.ID != bad {
							continue
						}

						reason := "invalid_evidence"
						if status == models.TaxonomyClassifyUnsupported {
							reason = "per_answer_processing_disabled"
						}

						if status == models.TaxonomyClassifyIncomplete {
							reason = "provider_incomplete"
						}

						output.Records[i].Status = status
						output.Records[i].Reason = &reason
						output.Records[i].Assignments = []models.TaxonomyClassifyAssignment{}
						output.Records[i].ChunksCompleted, output.Records[i].ChunksTotal = nil, nil
					}

					assert.NoError(t, json.NewEncoder(w).Encode(output))
				}))

				worker := newTaxonomyTestJobs(fixture.jobs, client)
				for attempt := 1; attempt <= 5; attempt++ {
					finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
					require.NoError(t, err)

					if status == models.TaxonomyClassifyFailed && attempt < 5 {
						require.False(t, finished)

						continue
					}

					require.True(t, finished)
					saved, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.records[0], fixture.tenant)
					require.NoError(t, err)
					require.NotEmpty(t, saved.Assignments)
					outcome, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), bad, fixture.tenant)
					require.NoError(t, err)
					require.Equal(t, string(status), outcome.Status)

					if kind == "incoming" {
						var (
							remaining, claimed int
							onlyBad            bool
						)
						require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*),count(claimed_job_id),bool_and(feedback_record_id=$2)
 FROM taxonomy_classification_changes WHERE tenant_id=$1`, fixture.tenant, bad).Scan(&remaining, &claimed, &onlyBad))
						require.Equal(t, 1, remaining)
						require.Zero(t, claimed)
						require.True(t, onlyBad)
					}

					if attempt == 5 {
						job, readErr := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
						require.NoError(t, readErr)
						require.False(t, job.Resumable, "the UI must not offer exhausted work")
						_, err = fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, resumeRequest(fixture))
						require.ErrorIs(t, err, huberrors.ErrConflict)

						break
					}

					var resumed models.TaxonomyJob

					current, readErr := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
					require.NoError(t, readErr)
					require.True(t, current.Resumable, "unfinished originals with attempts remaining must be offered Resume")
					requestTaxonomyJSON(t.Context(), t, http.MethodPost,
						fixture.harness.server.URL+"/v1/taxonomy/jobs/"+fixture.job.ID.String()+"/resume",
						fixture.harness.apiKey, resumeRequest(fixture), http.StatusAccepted, &resumed)

					var used int
					require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT attempts FROM taxonomy_classification_inputs
 WHERE tenant_id=$1 AND job_id=$2 AND feedback_record_id=$3`, fixture.tenant, fixture.job.ID, bad).Scan(&used))
					require.Equal(t, attempt, used, "Resume must preserve the lifetime attempt count")
				}

				require.Equal(t, 5, calls)
			})
		}
	}
}
