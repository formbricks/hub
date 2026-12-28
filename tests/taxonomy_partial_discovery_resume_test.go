package tests

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestPartialDiscoveryPublicationResumesItsOwnVocabularyAndLaterCuration(t *testing.T) {
	for _, edited := range []bool{false, true} {
		t.Run(map[bool]string{false: "resume own publication", true: "resume after later curation"}[edited], func(t *testing.T) {
			fixture := newClassificationJobFixtureWithRecords(t, "partial-discovery-resume", 3)
			added := uuid.New()
			discovery, _ := discoveryPublicationClient(t, fixture.tenant, added)
			_, err := newTaxonomyTestJobs(fixture.jobs, discovery).ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)

			requests := make(chan models.TaxonomyClassifyRequest, 2)
			calls := 0
			bad := fixture.records[2]
			compute := classificationHTTPClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var input models.TaxonomyClassifyRequest
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&input)) {
					return
				}

				requests <- input

				calls++

				output := completedClassification(input, fixture)
				for i, record := range input.Records {
					output.Records[i].Assignments[0].TopicID = added

					if record.ID == bad && calls == 1 {
						reason := "provider_incomplete"
						output.Records[i].Status = models.TaxonomyClassifyIncomplete
						output.Records[i].Reason = &reason
						output.Records[i].Assignments = []models.TaxonomyClassifyAssignment{}
						output.Records[i].ChunksCompleted, output.Records[i].ChunksTotal = nil, nil
					}
				}

				assert.NoError(t, json.NewEncoder(w).Encode(output))
			}))
			worker := newTaxonomyTestJobs(fixture.jobs, compute)
			finished, err := worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)

			first := <-requests
			partial, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.EqualValues(t, 2, partial.TreeRevision, "the job must retain the revision it published itself")
			require.Equal(t, "incomplete", partial.State)

			if edited {
				requestTaxonomyJSON(t.Context(), t, http.MethodPatch,
					fixture.harness.server.URL+"/v1/taxonomy/topics/"+added.String(), fixture.harness.apiKey,
					map[string]any{
						"tenant_id": fixture.tenant, "actor_id": "manager", "expected_revision": 2,
						"mutation_id": uuid.New(), "label": "Edited after partial publication",
					}, http.StatusOK, nil)
			}

			request := resumeRequest(fixture)
			request.ExpectedRevision = partial.TreeRevision

			resumed, err := fixture.jobs.ResumeJob(t.Context(), fixture.job.ID, request)
			require.NoError(t, err)
			require.Equal(t, fixture.job.Cutoff, resumed.Cutoff)
			finished, err = worker.ProcessBatch(t.Context(), fixture.tenant, fixture.job.ID)
			require.NoError(t, err)
			require.True(t, finished)

			second := <-requests
			require.Len(t, second.Records, 1)
			require.Equal(t, bad, second.Records[0].ID)
			tree, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)

			if edited {
				// The resumed window classifies against the curator's edit, not the frozen label.
				require.EqualValues(t, 3, second.TreeRevision)
				require.Len(t, second.Topics, len(first.Topics), "published candidates must not be duplicated on Resume")
				require.Contains(t, topicLabels(second.Topics), "Edited after partial publication")
				require.EqualValues(t, 3, tree.Revision, "Resume must not publish the same addition twice")

				return
			}

			require.Equal(t, first.TreeRevision, second.TreeRevision)
			require.ElementsMatch(t, first.Topics, second.Topics, "published candidates must not be duplicated on Resume")
			require.EqualValues(t, 2, tree.Revision, "Resume must not publish the same addition twice")
		})
	}
}
