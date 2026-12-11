package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyRefreshFailedFinalBatchRetainsPublishedAssignments(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "failed-last-batch", 33)
	finishDiscoveryWithoutAdditions(t, fixture)
	_, err := fixture.harness.db.Exec(t.Context(), `INSERT INTO taxonomy_topic_assignments
 (run_id,tenant_id,feedback_record_id,topic_id,provenance,source_hash)
 SELECT $1::uuid,$2::varchar(255),$3::uuid,$4::uuid,'legacy',encode(sha256(convert_to(taxonomy_original_answer_text(fr),'UTF8')),'hex')
 FROM feedback_records fr WHERE fr.id=$3 AND fr.tenant_id=$2`, fixture.tree.runID, fixture.tenant, fixture.record, fixture.tree.topicID)
	require.NoError(t, err)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		if len(input.Records) == 1 {
			writer.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client)
	finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.False(t, finished)

	for attempt := 1; attempt <= 5; attempt++ {
		finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.Equal(t, attempt == 5, finished)
	}

	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	require.Equal(t, int64(32), status.CompletedCount)
	require.Equal(t, int64(1), status.FailedCount)

	for _, record := range fixture.records {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)

		if record == fixture.record {
			require.Len(t, assignments.Assignments, 1)
			require.Equal(t, fixture.tree.topicID, assignments.Assignments[0].TopicID)
		} else {
			require.Empty(t, assignments.Assignments, "successful staged batches cannot leak from a failed job")
		}
	}
}

func TestTaxonomyRefreshDistinguishesUnmatchedUnsupportedAndIncomplete(t *testing.T) {
	for _, scenario := range []struct {
		status                models.TaxonomyClassifyStatus
		jobState, recordState string
	}{
		{models.TaxonomyClassifyCompleted, "completed", "unmatched"},
		{models.TaxonomyClassifyUnsupported, "unsupported", "unsupported"},
		{models.TaxonomyClassifyIncomplete, "incomplete", "incomplete"},
	} {
		t.Run(string(scenario.status), func(t *testing.T) {
			fixture := newClassificationJobFixture(t, "completion-"+string(scenario.status))
			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var input models.TaxonomyClassifyRequest
				if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
					return
				}

				output := completedClassification(input, fixture)
				result := &output.Records[0]
				result.Assignments = []models.TaxonomyClassifyAssignment{}

				result.Status = scenario.status
				if scenario.status != models.TaxonomyClassifyCompleted {
					reason := "per_answer_processing_disabled"
					if scenario.status == models.TaxonomyClassifyIncomplete {
						reason = "provider_incomplete"
					}

					result.Reason = &reason
					result.ChunksCompleted, result.ChunksTotal = nil, nil
				}

				assert.NoError(t, json.NewEncoder(writer).Encode(output))
			}))
			finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)
			status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.Equal(t, scenario.jobState, status.State)
			assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), fixture.record, fixture.tenant)
			require.NoError(t, err)
			require.Equal(t, scenario.recordState, assignments.Status)

			if scenario.status != models.TaxonomyClassifyCompleted {
				expectedReason := "per_answer_processing_disabled"
				if scenario.status == models.TaxonomyClassifyIncomplete {
					expectedReason = "provider_incomplete"
				}

				require.NotNil(t, assignments.Reason)
				require.Equal(t, expectedReason, *assignments.Reason)
			}

			require.Empty(t, assignments.Assignments)
		})
	}
}
