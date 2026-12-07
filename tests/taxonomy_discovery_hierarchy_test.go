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

func TestTaxonomyDiscoveryCarriesPrivateParentsAcrossBatchesAndPublishesOnce(t *testing.T) {
	fixture := newClassificationJobFixtureWithRecords(t, "discovery-hierarchy", 35)
	parent, child, grandchild := uuid.New(), uuid.New(), uuid.New()
	discoveryBatch := 0

	client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/discover" {
			var input models.TaxonomyDiscoverRequest
			if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
				return
			}

			discoveryBatch++
			output := completedDiscovery(input)

			support := make([]models.TaxonomyDiscoverySupport, 0, 3)
			for _, record := range input.Records[:3] {
				support = append(support, models.TaxonomyDiscoverySupport{
					RecordID: record.ID, SourceHash: record.SourceHash,
					Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
				})
			}

			if discoveryBatch == 1 {
				assert.Len(t, input.Records, 32)
				assert.EqualValues(t, 1, input.TreeRevision)
				// Deliberately child-first: publication must resolve identity rather than response order.
				output.Candidates = []models.TaxonomyDiscoveryCandidate{
					{ID: child, ParentID: &parent, Label: "Payment timing", Support: support},
					{ID: parent, Label: "Payment experience", Support: support},
				}
			} else {
				assert.Len(t, input.Records, 3)
				assert.EqualValues(t, 2, input.TreeRevision)

				ids := make([]uuid.UUID, 0, len(input.Topics))
				for _, topic := range input.Topics {
					ids = append(ids, topic.ID)
				}

				assert.Contains(t, ids, parent)
				assert.Contains(t, ids, child)
				output.Candidates = []models.TaxonomyDiscoveryCandidate{
					{ID: grandchild, ParentID: &child, Label: "Settlement delays", Support: support},
				}
			}

			assert.NoError(t, json.NewEncoder(writer).Encode(output))

			return
		}

		assert.Equal(t, "/v1/classify", request.URL.Path)

		var input models.TaxonomyClassifyRequest
		if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
			return
		}

		assert.EqualValues(t, 2, input.TreeRevision, "all staged batches form one published revision")

		output := completedClassification(input, fixture)
		for i := range output.Records {
			output.Records[i].Assignments = []models.TaxonomyClassifyAssignment{
				{TopicID: grandchild, Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}}},
			}
		}

		assert.NoError(t, json.NewEncoder(writer).Encode(output))
	}))
	for batch := range 4 {
		finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
			ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
		require.NoError(t, err)
		require.Equal(t, batch == 3, finished)
		tree, readErr := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
		require.NoError(t, readErr)

		if batch < 3 {
			require.EqualValues(t, 1, tree.Revision)
			require.Len(t, tree.Root.Children, 1)
		} else {
			require.EqualValues(t, 2, tree.Revision)
			require.Len(t, tree.Root.Children, 2)

			var published *models.TaxonomyNode

			for i := range tree.Root.Children {
				if tree.Root.Children[i].ID == parent {
					published = &tree.Root.Children[i]
				}
			}

			require.NotNil(t, published)
			require.Equal(t, child, published.Children[0].ID)
			require.Equal(t, grandchild, published.Children[0].Children[0].ID)
		}
	}

	for _, record := range fixture.records {
		assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, err)
		require.Len(t, assignments.Assignments, 1)
		require.Equal(t, grandchild, assignments.Assignments[0].TopicID)
	}
}
