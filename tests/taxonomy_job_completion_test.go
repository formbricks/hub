package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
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
			writer.WriteHeader(http.StatusOK)
			_, _ = writer.Write([]byte(`{}`))

			return
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture)))
	}))
	worker := newTaxonomyTestJobs(fixture.jobs, client)
	finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
	requireTaxonomyCheckpoint(t, err)
	require.False(t, finished)

	for attempt := 1; attempt <= 5; attempt++ {
		finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		requireTaxonomyCheckpoint(t, err)
		require.Equal(t, attempt == 5, finished)
	}

	status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", status.State)
	require.Equal(t, int64(32), status.CompletedCount)
	require.Equal(t, int64(1), status.FailedCount)

	var failedRecord string
	require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT feedback_record_id::text
 FROM taxonomy_classification_inputs WHERE tenant_id=$1 AND job_id=$2 AND state='failed'`,
		fixture.tenant, fixture.job.ID).Scan(&failedRecord))

	for _, record := range fixture.records {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)

		if record.String() != failedRecord || record == fixture.record {
			require.NotEmpty(t, assignments.Assignments)

			if record == fixture.record {
				retained := false
				for _, assignment := range assignments.Assignments {
					retained = retained || assignment.TopicID == fixture.tree.topicID
				}

				require.True(t, retained, "last good links survive partial publication")
			}
		} else {
			require.Empty(t, assignments.Assignments, "the failed record must not receive another record's result")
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
			finished, err := newTaxonomyTestJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			requireTaxonomyCheckpoint(t, err)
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
