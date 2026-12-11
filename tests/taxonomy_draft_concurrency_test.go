package tests

import (
	"errors"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func TestStartOverConcurrentApplyAndDiscardHaveOneCoherentDecision(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-concurrent-decisions")
	start := make(chan struct{})

	type outcome struct {
		draft *models.TaxonomyDraft
		err   error
	}

	applied, discarded := make(chan outcome, 1), make(chan outcome, 1)

	go func() {
		<-start

		result, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
			TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
		})
		applied <- outcome{result, err}
	}()
	go func() {
		<-start

		result, err := fixture.jobs.DiscardDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
			TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
		})
		discarded <- outcome{result, err}
	}()

	close(start)

	applyResult, discardResult := <-applied, <-discarded
	require.NoError(t, discardResult.err)
	require.Equal(t, "discarded", discardResult.draft.State)
	require.True(t, applyResult.err == nil || errors.Is(applyResult.err, huberrors.ErrConflict))
	review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
	require.NoError(t, err)
	require.Equal(t, "discarded", review.Draft.State)
	require.Nil(t, review.Tree)
	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID)
}

func TestStartOverConcurrentAdmissionsShareOnePrivateGeneration(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "draft-concurrent-admission")
	for range 3 {
		insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		})
	}

	type outcome struct {
		draft *models.TaxonomyDraft
		err   error
	}

	outcomes := make([]outcome, 8)

	var wait sync.WaitGroup
	for index := range outcomes {
		wait.Go(func() {
			outcomes[index].draft, outcomes[index].err = fixture.jobs.CreateDraft(t.Context(), models.CreateTaxonomyDraftInput{
				Request: models.CreateTaxonomyDraftRequest{
					TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1,
					ActorID: "fixture-owner", MutationID: uuid.New(),
				}, MinimumAnswerCount: 3,
			})
		})
	}

	wait.Wait()

	var id, jobID uuid.UUID

	for _, result := range outcomes {
		require.NoError(t, result.err)
		require.NotNil(t, result.draft)

		if id == uuid.Nil {
			id, jobID = result.draft.ID, result.draft.JobID
		}

		require.Equal(t, id, result.draft.ID)
		require.Equal(t, jobID, result.draft.JobID)
	}
}

func TestStartOverDecisionsHonorTenantPurgeAndDoNotResolveForeignDraftIDs(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-purge-decisions")
	foreign := models.TaxonomyDraftActionRequest{TenantID: "foreign-dataset", ActorID: "fixture-owner", MutationID: uuid.New()}
	_, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, foreign)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	_, err = fixture.jobs.DiscardDraft(t.Context(), fixture.draft.ID, foreign)
	require.ErrorIs(t, err, huberrors.ErrNotFound)
	release := holdTenantWriteLock(t.Context(), t, fixture.harness.db, fixture.tenant, false)
	action := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}
	_, err = fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, action)
	require.ErrorIs(t, err, huberrors.ErrTenantWriteConflict)
	_, err = fixture.jobs.DiscardDraft(t.Context(), fixture.draft.ID, action)
	require.ErrorIs(t, err, huberrors.ErrTenantWriteConflict)
	release()

	discarded, err := fixture.jobs.DiscardDraft(t.Context(), fixture.draft.ID, action)
	require.NoError(t, err)
	require.Equal(t, "discarded", discarded.State)
}
