package tests

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverCatchupFailureIsBoundedAndAnExplicitApplyRetryKeepsTheReadyDraft(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-catchup-failure")
	insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "new-arrival", FieldID: "feedback",
	})
	applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
	})
	require.NoError(t, err)

	var calls atomic.Int64

	unavailable := classificationHTTPClient(t, http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		writer.WriteHeader(http.StatusServiceUnavailable)
	}))
	for attempt := range 5 {
		worker := service.NewTaxonomyClassificationJobs(fixture.jobs, unavailable)
		finished, processErr := worker.ProcessBatch(t.Context(), fixture.tenant, applying.JobID)
		require.NoError(t, processErr)
		require.Equal(t, attempt == 4, finished)
	}

	require.EqualValues(t, 5, calls.Load())
	review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
	require.NoError(t, err)
	require.Equal(t, "failed", review.Job.State)
	require.Equal(t, "ready", review.Draft.State)
	require.False(t, review.RequiresRebuild)
	require.NotNil(t, review.Tree)
	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID)
	retried, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
	})
	require.NoError(t, err)
	require.NotEqual(t, applying.JobID, retried.JobID)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
		ProcessBatch(t.Context(), fixture.tenant, retried.JobID)
	require.NoError(t, err)
	require.True(t, finished)
	live, err = fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.draft.RunID, live.RunID)
}

func TestStartOverFinalCompletionFaultRollsBackRoutingAssignmentsAndIncomingAcknowledgements(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-final-commit-fault")
	arrival := insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "new-arrival", FieldID: "feedback",
	})
	applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
	})
	require.NoError(t, err)

	name := "draft_completion_fault_" + uuid.New().String()[:8]
	// Fail the last job-status write, after the transaction has attempted its pointer and draft updates.
	sql := fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
  IF NEW.id='%s'::uuid AND NEW.state='completed' THEN RAISE EXCEPTION 'synthetic draft completion fault'; END IF;
  RETURN NEW; END $$; CREATE TRIGGER %s BEFORE UPDATE ON taxonomy_classification_jobs FOR EACH ROW EXECUTE FUNCTION %s();`,
		name, applying.JobID.String(), name, name)
	_, err = fixture.harness.db.Exec(t.Context(), sql)
	require.NoError(t, err)
	t.Cleanup(func() {
		cleanupContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		cleanupSQL := fmt.Sprintf(`DROP TRIGGER IF EXISTS %s ON taxonomy_classification_jobs; DROP FUNCTION IF EXISTS %s();`, name, name)
		_, cleanupErr := fixture.harness.db.Exec(cleanupContext, cleanupSQL)
		require.NoError(t, cleanupErr)
	})
	_, err = service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
		ProcessBatch(t.Context(), fixture.tenant, applying.JobID)
	require.Error(t, err)
	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID)

	for _, record := range append(fixture.records, arrival) {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)
		require.Empty(t, assignments.Assignments)
	}

	review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
	require.NoError(t, err)
	require.Equal(t, "applying", review.Draft.State)
	require.Equal(t, "running", review.Job.State)
	require.False(t, review.RequiresRebuild)
	incoming, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, incoming)
	require.EqualValues(t, 4, incoming.RecordCount)
	require.Equal(t, fixture.tree.runID, incoming.RunID)
}
