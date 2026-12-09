package tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverApplyCatchesUpToAFreshCutoffAndSwitchesEveryReaderAtomically(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-apply-catchup")
	beforeApply := insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "before-apply", FieldID: "feedback",
	})
	request := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}
	applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, request)
	require.NoError(t, err)
	require.Equal(t, "applying", applying.State)
	require.NotEqual(t, fixture.draft.JobID, applying.JobID)
	catchup, err := fixture.jobs.GetJob(t.Context(), fixture.tenant, applying.JobID)
	require.NoError(t, err)
	require.Equal(t, "draft_catchup", catchup.Kind)
	require.Equal(t, "classification", catchup.Phase)
	require.EqualValues(t, 4, catchup.RecordCount)
	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID)
	review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
	require.NoError(t, err)
	require.False(t, review.RequiresRebuild)
	require.NotNil(t, review.Tree)
	later := insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "after-apply-cutoff", FieldID: "feedback",
	})
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
		ProcessBatch(t.Context(), fixture.tenant, applying.JobID)
	require.NoError(t, err)
	require.True(t, finished)
	live, err = fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.draft.RunID, live.RunID)
	require.Len(t, live.Root.Children, 1)
	require.Equal(t, fixture.topicID, live.Root.Children[0].ID)

	for _, record := range append(fixture.records, beforeApply) {
		assignments, readErr := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), record, fixture.tenant)
		require.NoError(t, readErr)
		require.Equal(t, "classified", assignments.Status)
		require.Len(t, assignments.Assignments, 1)
		require.Equal(t, fixture.topicID, assignments.Assignments[0].TopicID)
	}

	arrival, err := fixture.harness.repo.GetFeedbackRecordTopicAssignments(t.Context(), later, fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, "pending", arrival.Status)
	require.Empty(t, arrival.Assignments)
	applied, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, request)
	require.NoError(t, err)
	require.Equal(t, "applied", applied.State)
	require.Equal(t, applying.JobID, applied.JobID)
	incoming, err := fixture.jobs.PrepareIncomingJob(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.NotNil(t, incoming)
	require.EqualValues(t, 1, incoming.RecordCount)
	require.Equal(t, fixture.draft.RunID, incoming.RunID)
}
