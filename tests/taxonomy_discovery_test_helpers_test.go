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

// Existing classification journeys begin after a real, independently checkpointed empty discovery.
func finishDiscoveryWithoutAdditions(t *testing.T, fixture classificationJobFixture) {
	t.Helper()
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		assert.Equal(t, "/v1/discover", request.URL.Path)

		var input models.TaxonomyDiscoverRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(models.TaxonomyDiscoverResponse{
			TenantID: input.TenantID, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
			Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
			Status:  models.TaxonomyClassifyCompleted, RecordsExamined: len(input.Records),
			Candidates: []models.TaxonomyDiscoveryCandidate{}, Provider: "synthetic-provider", Model: "synthetic-model", Usage: map[string]int64{},
		}))
	}))

	worker := service.NewTaxonomyClassificationJobs(fixture.jobs, client)
	for batch := 0; batch <= len(fixture.records)/models.TaxonomyClassifyRecordLimit+1; batch++ {
		status, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)

		if status.Phase == "classification" {
			require.Zero(t, status.CompletedCount)

			return
		}

		finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.False(t, finished, "discovery cannot publish the full historical classification")
	}

	t.Fatal("discovery did not finish its finite sample")
}

func discoveryPublicationClient(t *testing.T, tenant string, newTopic uuid.UUID) (*service.TaxonomyClient, <-chan string) {
	t.Helper()

	paths := make(chan string, 4)
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		paths <- request.URL.Path

		if request.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
				return
			}

			support := make([]models.TaxonomyDiscoverySupport, 0, len(input.Records))
			for _, record := range input.Records {
				support = append(support, models.TaxonomyDiscoverySupport{
					RecordID: record.ID, SourceHash: record.SourceHash,
					Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
				})
			}

			assert.NoError(t, json.NewEncoder(writer).Encode(models.TaxonomyDiscoverResponse{
				TenantID: tenant, JobID: input.JobID, TreeID: input.TreeID, TreeRevision: input.TreeRevision,
				Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
				Status:  models.TaxonomyClassifyCompleted, RecordsExamined: len(input.Records),
				Candidates: []models.TaxonomyDiscoveryCandidate{{ID: newTopic, Label: "Additional supported theme", Support: support}},
				Provider:   "synthetic-provider", Model: "synthetic-model", Usage: map[string]int64{},
			}))

			return
		}

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		assert.EqualValues(t, 2, input.TreeRevision)

		present := false
		for _, topic := range input.Topics {
			present = present || topic.ID == newTopic
		}

		assert.True(t, present, "history classification must include the staged additions")

		output := models.TaxonomyClassifyResponse{
			TenantID: tenant, JobID: input.JobID,
			TreeID: input.TreeID, TreeRevision: input.TreeRevision,
			Context: models.TaxonomyClassifyAppliedContext{GraphID: input.Context.GraphID, Revision: input.Context.Revision},
			Records: []models.TaxonomyClassifyRecordResult{},
		}

		chunks := 1
		for _, record := range input.Records {
			output.Records = append(output.Records, models.TaxonomyClassifyRecordResult{
				ID: record.ID, SourceHash: record.SourceHash, Status: models.TaxonomyClassifyCompleted,
				Assignments: []models.TaxonomyClassifyAssignment{{
					TopicID:  newTopic,
					Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
				}},
				Provider: "synthetic-provider", Model: "synthetic-model", Usage: map[string]int64{},
				ChunksCompleted: &chunks, ChunksTotal: &chunks,
			})
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))

	return client, paths
}
