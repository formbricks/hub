package tests

import (
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverDiscardFencesInFlightDiscoveryAndCatchup(t *testing.T) {
	for _, phase := range []string{"generation", "catchup"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newStartOverFixture(t, "discard-inflight-"+phase)
			if phase == "catchup" {
				for range 2 {
					_, err := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
						ProcessBatch(t.Context(), fixture.tenant, fixture.draft.JobID)
					require.NoError(t, err)
				}

				applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
					TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
				})
				require.NoError(t, err)

				fixture.draft = applying
			}

			started, release := make(chan struct{}), make(chan struct{})

			releaseCompute := sync.OnceFunc(func() { close(release) })
			defer releaseCompute()

			var calls atomic.Int64

			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				calls.Add(1)

				var output any

				if phase == "generation" {
					assert.Equal(t, "/v1/discover", request.URL.Path)

					var input models.TaxonomyDiscoverRequest
					if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
						return
					}

					output = completedDiscovery(input)
				} else {
					assert.Equal(t, "/v1/classify", request.URL.Path)

					var input models.TaxonomyClassifyRequest
					if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
						return
					}

					result := completedClassification(input, fixture.classificationJobFixture)
					for index := range result.Records {
						result.Records[index].Assignments = []models.TaxonomyClassifyAssignment{{
							TopicID:  fixture.topicID,
							Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
						}}
					}

					output = result
				}

				close(started)

				select {
				case <-release:
				case <-request.Context().Done():
					return
				}

				assert.NoError(t, json.NewEncoder(writer).Encode(output))
			}))

			type outcome struct {
				finished bool
				err      error
			}

			completed := make(chan outcome, 1)

			go func() {
				finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
					ProcessBatch(t.Context(), fixture.tenant, fixture.draft.JobID)
				completed <- outcome{finished, err}
			}()

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("compute request did not start")
			}

			discarded, err := fixture.jobs.DiscardDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
				TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
			})
			require.NoError(t, err)
			require.Equal(t, "discarded", discarded.State)
			releaseCompute()

			select {
			case result := <-completed:
				require.NoError(t, result.err)
				require.True(t, result.finished)
			case <-time.After(3 * time.Second):
				t.Fatal("discarded worker did not finish")
			}

			require.EqualValues(t, 1, calls.Load())
			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.Equal(t, fixture.tree.runID, live.RunID)
			review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
			require.NoError(t, err)
			require.Equal(t, "discarded", review.Draft.State)
			require.Nil(t, review.Tree)
		})
	}
}
