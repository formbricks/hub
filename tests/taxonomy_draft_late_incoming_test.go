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

func TestStartOverActivationRecoversPostCutoffIncomingWorkOnTheOldTree(t *testing.T) {
	for _, state := range []string{"queued", "completed"} {
		t.Run(state, func(t *testing.T) {
			fixture := newReadyStartOverFixture(t, "draft-late-incoming-"+state)
			applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
				TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
			})
			require.NoError(t, err)
			later := insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
				TenantID: fixture.tenant, SourceType: "api", SourceID: "after-cutoff", FieldID: "feedback",
			})
			old, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, old)
			require.Equal(t, fixture.tree.runID, old.RunID)

			client := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				var input models.TaxonomyClassifyRequest
				if !assert.NoError(t, json.NewDecoder(request.Body).Decode(&input)) {
					return
				}

				assert.NoError(t, json.NewEncoder(writer).Encode(completedClassification(input, fixture.classificationJobFixture)))
			}))
			if state == "completed" {
				finished, processErr := service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, old.ID)
				require.NoError(t, processErr)
				require.True(t, finished)

				var receipts int
				require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT count(*) FROM taxonomy_classification_changes
 WHERE tenant_id=$1 AND feedback_record_id=$2`, fixture.tenant, later).Scan(&receipts))
				require.Zero(t, receipts, "the old live tree already acknowledged this arrival")
			}

			processor := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client)
			finished, err := processor.ProcessBatch(t.Context(), fixture.tenant, applying.JobID)
			require.NoError(t, err)
			require.True(t, finished)
			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.Equal(t, fixture.draft.RunID, live.RunID)

			var pending bool
			require.NoError(t, fixture.harness.db.QueryRow(t.Context(), `SELECT EXISTS(
 SELECT 1 FROM taxonomy_classification_changes WHERE tenant_id=$1 AND feedback_record_id=$2 AND claimed_job_id IS NULL)`,
				fixture.tenant, later).Scan(&pending))
			require.True(t, pending, "activation itself must re-pend the arrival before any obsolete worker runs")

			if state == "queued" {
				finished, err = service.NewTaxonomyClassificationJobs(fixture.jobs, client).ProcessBatch(t.Context(), fixture.tenant, old.ID)
				require.NoError(t, err)
				require.True(t, finished, "old-run workers must finish stale without consuming replacement receipts")
			}

			incoming, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.NotNil(t, incoming, "post-cutoff work must remain reachable after atomic replacement")
			require.Equal(t, fixture.draft.RunID, incoming.RunID)
			require.EqualValues(t, 1, incoming.RecordCount)
			finished, err = processor.ProcessBatch(t.Context(), fixture.tenant, incoming.ID)
			require.NoError(t, err)
			require.True(t, finished)
			assignments, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), later, fixture.tenant)
			require.NoError(t, err)
			require.Equal(t, "classified", assignments.Status)
			require.Len(t, assignments.Assignments, 1)
			require.Equal(t, fixture.topicID, assignments.Assignments[0].TopicID)
		})
	}
}
