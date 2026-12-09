package tests

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverDiscardFencesReadyAndApplyingDraftsWithoutChangingTheLiveTree(t *testing.T) {
	for _, phase := range []string{"ready", "applying"} {
		t.Run(phase, func(t *testing.T) {
			fixture := newReadyStartOverFixture(t, "discard-"+phase)
			draft := fixture.draft

			if phase == "applying" {
				var err error

				draft, err = fixture.jobs.ApplyDraft(t.Context(), draft.ID, models.TaxonomyDraftActionRequest{
					TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
				})
				require.NoError(t, err)
			}

			request := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}
			discarded, err := fixture.jobs.DiscardDraft(t.Context(), draft.ID, request)
			require.NoError(t, err)
			require.Equal(t, "discarded", discarded.State)
			replayed, err := fixture.jobs.DiscardDraft(t.Context(), draft.ID, request)
			require.NoError(t, err)
			require.Equal(t, discarded.ID, replayed.ID)
			finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
				ProcessBatch(t.Context(), fixture.tenant, draft.JobID)
			require.NoError(t, err)
			require.True(t, finished)
			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.Equal(t, fixture.tree.runID, live.RunID)
			review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, draft.ID)
			require.NoError(t, err)
			require.Equal(t, "discarded", review.Draft.State)
			require.Nil(t, review.Tree)
			_, err = fixture.harness.repo.GetTree(t.Context(), draft.RunID, fixture.tenant)
			require.ErrorIs(t, err, huberrors.ErrNotFound)
		})
	}
}
