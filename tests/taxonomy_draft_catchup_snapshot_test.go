package tests

import (
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverCatchupRechecksLiveEditsAppliedContextAndErasureAfterCompute(t *testing.T) {
	for _, change := range []string{"rename", "legacy_rename", "applied_context", "erasure", "failed_delivery", "arrival", "catchup_source"} {
		t.Run(change, func(t *testing.T) {
			fixture := newReadyStartOverFixture(t, "draft-catchup-snapshot-"+change)

			var changedArrival uuid.UUID
			if change == "catchup_source" {
				changedArrival = insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
					TenantID: fixture.tenant, SourceType: "api", SourceID: "catchup-only", FieldID: "feedback",
				})
			}

			applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
				TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
			})
			require.NoError(t, err)

			started, release := make(chan struct{}), make(chan struct{})

			releaseCompute := sync.OnceFunc(func() { close(release) })
			defer releaseCompute()

			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var input models.TaxonomyClassifyRequest
				if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
					return
				}

				output := completedClassification(input, fixture.classificationJobFixture)
				for index := range output.Records {
					output.Records[index].Assignments = []models.TaxonomyClassifyAssignment{{
						TopicID:  fixture.topicID,
						Evidence: []models.TaxonomyAssignmentEvidence{{Start: 0, End: 5}},
					}}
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
				finished, processErr := service.NewTaxonomyClassificationJobs(fixture.jobs, client).
					ProcessBatch(t.Context(), fixture.tenant, applying.JobID)
				completed <- outcome{finished, processErr}
			}()

			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("catch-up request did not start")
			}

			var later uuid.UUID

			switch change {
			case "rename":
				requestTaxonomyJSON(t.Context(), t, http.MethodPatch,
					fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.leafID.String(), fixture.harness.apiKey,
					map[string]any{
						"tenant_id":         fixture.tenant,
						"expected_revision": 1,
						"actor_id":          "fixture-owner",
						"label":             "Changed live meaning",
						"mutation_id":       uuid.New(),
					},
					http.StatusOK, nil)
			case "legacy_rename":
				_, err = fixture.harness.db.Exec(t.Context(), `UPDATE taxonomy_nodes SET label='Changed by previous replica'
     WHERE run_id=$1 AND id=$2`, fixture.tree.runID, fixture.tree.leafID)
				require.NoError(t, err)
			case "applied_context", "failed_delivery":
				version, status := 1, http.StatusOK
				if change == "failed_delivery" {
					version, status = 2, http.StatusBadRequest
				}

				requestTaxonomyJSON(t.Context(), t, http.MethodPut, fixture.harness.server.URL+"/v1/taxonomy/context", fixture.harness.apiKey,
					map[string]any{
						"tenant_id": fixture.tenant, "configuration_revision": 1, "graph_id": "changed-context", "graph_revision": 1,
						"document": map[string]any{"schemaVersion": version, "sections": []any{}},
					}, status, nil)
			case "erasure":
				_, err = fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
					fixture.tenant, fixture.records[0])
				require.NoError(t, err)
			case "arrival":
				later = insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
					TenantID: fixture.tenant, SourceType: "api", SourceID: "during-compute", FieldID: "feedback",
				})
			case "catchup_source":
				_, err = fixture.harness.db.Exec(t.Context(), `UPDATE feedback_records SET value_text='Corrected catchup original'
 WHERE tenant_id=$1 AND id=$2`, fixture.tenant, changedArrival)
				require.NoError(t, err)
			}

			releaseCompute()

			select {
			case result := <-completed:
				require.NoError(t, result.err)
				require.True(t, result.finished)
			case <-time.After(3 * time.Second):
				t.Fatal("catch-up did not finish")
			}

			review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
			require.NoError(t, err)
			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)

			switch change {
			case "failed_delivery", "arrival":
				require.Equal(t, "applied", review.Draft.State)
				require.Equal(t, "completed", review.Job.State)
				require.Equal(t, fixture.draft.RunID, live.RunID)
			case "catchup_source":
				require.Equal(t, "ready", review.Draft.State)
				require.Equal(t, "stale", review.Job.State)
				require.False(t, review.RequiresRebuild)
				require.NotNil(t, review.Tree)
				require.Equal(t, fixture.tree.runID, live.RunID)

				retried, retryErr := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
					TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
				})
				require.NoError(t, retryErr)
				require.NotEqual(t, applying.JobID, retried.JobID)
				finished, retryErr := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
					ProcessBatch(t.Context(), fixture.tenant, retried.JobID)
				require.NoError(t, retryErr)
				require.True(t, finished)
				assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), changedArrival, fixture.tenant)
				require.NoError(t, readErr)
				require.Equal(t, "classified", assignments.Status)
			default:
				require.Equal(t, "stale", review.Draft.State)
				require.Equal(t, "stale", review.Job.State)
				require.Equal(t, fixture.tree.runID, live.RunID)
				require.Nil(t, review.Tree)
			}

			if later != uuid.Nil {
				assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), later, fixture.tenant)
				require.NoError(t, readErr)
				require.Equal(t, "pending", assignments.Status)
			}
		})
	}
}
