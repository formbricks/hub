package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestTaxonomyRetrievalFailuresRetainTheirCategoryAndDoNotRedispatchCompletedPeers(t *testing.T) {
	for _, reason := range []string{"retrieval_input_limit", "retrieval_unavailable", "invalid_retrieval_output"} {
		t.Run(reason, func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, reason, 2)
			finishDiscoveryWithoutAdditions(t, fixture)
			failedRecord := fixture.records[1]
			dispatched := make(chan []uuid.UUID, 5)
			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var input models.TaxonomyClassifyRequest
				if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
					return
				}

				output := completedClassification(input, fixture)

				ids := make([]uuid.UUID, 0, len(input.Records))
				for index, record := range input.Records {
					ids = append(ids, record.ID)
					if record.ID != failedRecord {
						continue
					}

					output.Records[index].Status = models.TaxonomyClassifyFailed
					if reason == "retrieval_input_limit" {
						output.Records[index].Status = models.TaxonomyClassifyUnsupported
					}

					output.Records[index].Reason = &reason
					output.Records[index].Assignments = []models.TaxonomyClassifyAssignment{}
				}

				dispatched <- ids

				assert.NoError(t, json.NewEncoder(writer).Encode(output))
			}))
			worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client)

			attempts := 5
			if reason == "retrieval_input_limit" {
				attempts = 1
			}

			for attempt := range attempts {
				finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
				require.NoError(t, err)
				require.Equal(t, attempt == attempts-1, finished)

				ids := <-dispatched
				if attempt == 0 {
					require.Len(t, ids, 2)
				} else {
					require.Equal(t, []uuid.UUID{failedRecord}, ids)
				}
			}

			job, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.EqualValues(t, 1, job.CompletedCount)

			if reason == "retrieval_input_limit" {
				require.Equal(t, "unsupported", job.State)
			} else {
				require.Equal(t, "failed", job.State)
			}

			assignment, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), failedRecord, fixture.tenant)
			require.NoError(t, readErr)
			require.NotNil(t, assignment.Reason)
			require.Equal(t, reason, *assignment.Reason)

			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.EqualValues(t, 1, live.Revision, "a failed peer retains the coherent previous publication")
		})
	}
}
