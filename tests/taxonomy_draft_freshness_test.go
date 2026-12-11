package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/huberrors"
	"github.com/formbricks/hub/internal/models"
)

func TestStartOverReadyReviewRechecksCurationAndAppliedContextButAllowsArrivalsAndFailedSync(t *testing.T) {
	for _, change := range []string{"rename", "applied_context", "failed_context_delivery", "arrival"} {
		t.Run(change, func(t *testing.T) {
			fixture := newReadyStartOverFixture(t, "draft-ready-"+change)
			switch change {
			case "rename":
				requestTaxonomyJSON(t.Context(), t, http.MethodPatch,
					fixture.harness.server.URL+"/v1/taxonomy/topics/"+fixture.tree.leafID.String(), fixture.harness.apiKey,
					map[string]any{
						"tenant_id":         fixture.tenant,
						"expected_revision": 1,
						"actor_id":          "fixture-owner",
						"label":             "Renamed live meaning",
						"mutation_id":       uuid.New(),
					},
					http.StatusOK, nil)
			case "applied_context", "failed_context_delivery":
				version, want := 1, http.StatusOK
				if change == "failed_context_delivery" {
					version, want = 2, http.StatusBadRequest
				}

				requestTaxonomyJSON(t.Context(), t, http.MethodPut, fixture.harness.server.URL+"/v1/taxonomy/context", fixture.harness.apiKey,
					map[string]any{
						"tenant_id": fixture.tenant, "configuration_revision": 1, "graph_id": "new-context", "graph_revision": 1,
						"document": map[string]any{"schemaVersion": version, "sections": []any{}},
					}, want, nil)
			case "arrival":
				insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
					TenantID: fixture.tenant, SourceType: "api", SourceID: "later-import", FieldID: "feedback",
				})
			}

			review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
			require.NoError(t, err)

			stale := change == "rename" || change == "applied_context"
			require.Equal(t, stale, review.RequiresRebuild)

			if stale {
				require.Nil(t, review.Tree)
			} else {
				require.NotNil(t, review.Tree)
			}

			live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
			require.NoError(t, err)
			require.Equal(t, fixture.tree.runID, live.RunID)

			decision, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
				TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
			})
			if stale {
				require.ErrorIs(t, err, huberrors.ErrConflict)
			} else {
				require.NoError(t, err)
				require.Equal(t, "applying", decision.State)
			}
		})
	}
}

func TestStartOverCreateDoesNotReturnAReadyDraftWithErasedSupport(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-ready-create-erasure")
	_, err := fixture.harness.db.Exec(t.Context(), `DELETE FROM feedback_records WHERE tenant_id=$1 AND id=$2`,
		fixture.tenant, fixture.records[0])
	require.NoError(t, err)
	review, err := fixture.jobs.GetDraftReview(t.Context(), fixture.tenant, fixture.draft.ID)
	require.NoError(t, err)
	require.True(t, review.RequiresRebuild)
	require.Nil(t, review.Tree)

	input := fixture.input
	input.Request.MutationID = uuid.New()
	_, err = fixture.jobs.CreateDraft(t.Context(), input)
	require.ErrorIs(t, err, huberrors.ErrConflict)
	require.ErrorContains(t, err, "discard")

	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID)
}
