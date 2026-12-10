package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestInitialGenerationResumesPrivateBatchesAndPublishesOneCompleteTree(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	scope := uniqueDirectoryTaxonomyScope("initial-private-publication")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, scope.TenantID)

	records := make([]uuid.UUID, 0, 200)
	for range 200 {
		records = append(records, insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
			TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
		}))
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	job, created, err := jobs.CreateInitialGeneration(t.Context(), models.InitialTaxonomyGenerationInput{
		TenantID: scope.TenantID, ActorID: "fixture-owner", MinimumAnswerCount: 200,
	})
	require.NoError(t, err)
	require.True(t, created)
	later := insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
		TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
	})
	newTopic := uuid.New()
	discoveryCalls, classificationCalls := 0, 0

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
				return
			}

			discoveryCalls++

			output := completedDiscovery(input)
			if discoveryCalls == 1 {
				assert.Empty(t, input.Topics, "initial generation starts from an empty private vocabulary")

				support := make([]models.TaxonomyDiscoverySupport, 0, 3)
				for _, record := range input.Records[:3] {
					support = append(support, models.TaxonomyDiscoverySupport{
						RecordID: record.ID, SourceHash: record.SourceHash,
						Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
					})
				}

				output.Candidates = []models.TaxonomyDiscoveryCandidate{{ID: newTopic, Label: "Access experience", Support: support}}
			} else {
				assert.Len(t, input.Topics, 1, "a replacement worker sees the earlier committed private proposal")
				assert.Equal(t, newTopic, input.Topics[0].ID)
			}

			assert.NoError(t, json.NewEncoder(writer).Encode(output))

			return
		}

		assert.Equal(t, "/v1/classify", request.URL.Path)

		classificationCalls++

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		output := completedClassification(input, classificationJobFixture{})
		for index := range output.Records {
			output.Records[index].Assignments = []models.TaxonomyClassifyAssignment{{
				TopicID:  newTopic,
				Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
			}}
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))
	for batch := range 14 {
		// Each iteration uses a replacement worker; no runtime state carries the snapshot.
		finished, processErr := service.NewTaxonomyClassificationJobs(
			repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits()), client).
			ProcessBatch(t.Context(), scope.TenantID, job.ID)
		require.NoError(t, processErr)
		require.Equal(t, batch == 13, finished)

		if !finished {
			_, readErr := harness.repo.GetTopics(t.Context(), scope.TenantID)
			require.ErrorIs(t, readErr, huberrors.ErrNotFound)
			_, readErr = harness.repo.GetTree(t.Context(), job.RunID, scope.TenantID)
			require.ErrorIs(t, readErr, huberrors.ErrNotFound)
		}
	}

	require.Equal(t, 7, discoveryCalls)
	require.Equal(t, 7, classificationCalls)
	tree, err := harness.repo.GetTopics(t.Context(), scope.TenantID)
	require.NoError(t, err)
	require.Equal(t, job.TreeID, tree.TreeID)
	require.Len(t, tree.Root.Children, 1)
	require.Equal(t, newTopic, tree.Root.Children[0].ID)
	runTree, err := harness.repo.GetTree(t.Context(), job.RunID, scope.TenantID)
	require.NoError(t, err)
	require.Equal(t, models.TaxonomyRunStatusSucceeded, runTree.Run.Status)

	for _, record := range records {
		assignments, readErr := harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, scope.TenantID)
		require.NoError(t, readErr)
		require.Equal(t, "classified", assignments.Status)
		require.Len(t, assignments.Assignments, 1)
		require.Equal(t, newTopic, assignments.Assignments[0].TopicID)
	}

	arrival, err := harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), later, scope.TenantID)
	require.NoError(t, err)
	require.Equal(t, "pending", arrival.Status)
	require.Empty(t, arrival.Assignments)
}
