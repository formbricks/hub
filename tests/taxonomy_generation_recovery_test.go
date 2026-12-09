package tests

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestInitialGenerationRecoversIntoRealRiverWithoutAnAPIProcessCallback(t *testing.T) {
	fixture := newInitialGenerationFixture(t, "initial-river-recovery")
	job, created, err := fixture.jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MinimumAnswerCount: 3,
	})
	require.NoError(t, err)
	require.True(t, created)

	fixture.job = job
	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
				return
			}

			assert.Empty(t, input.Topics)
			assert.NoError(t, json.NewEncoder(writer).Encode(completedDiscovery(input)))

			return
		}

		assert.Equal(t, "/v1/classify", request.URL.Path)

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		output := completedClassification(input, fixture)
		for index := range output.Records {
			output.Records[index].Assignments = []models.TaxonomyClassifyAssignment{}
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))
	queue := newTaxonomyWorkerQueue(t, fixture, client)
	dispatcher := service.NewTaxonomyClassificationDispatcher(fixture.jobs, queue)
	inserted, err := dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Equal(t, 1, inserted)
	inserted, err = dispatcher.Sweep(t.Context())
	require.NoError(t, err)
	require.Zero(t, inserted)
	startTaxonomyQueue(t, queue)
	require.Eventually(t, func() bool {
		status, readErr := fixture.jobs.GetJob(t.Context(), fixture.tenant, job.ID)

		return readErr == nil && status.State == "completed"
	}, 10*time.Second, 20*time.Millisecond)
	tree, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, job.RunID, tree.RunID)

	for _, record := range fixture.records {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)
		require.Equal(t, "unmatched", assignments.Status)
		require.Empty(t, assignments.Assignments)
	}
}
