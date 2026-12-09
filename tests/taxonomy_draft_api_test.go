package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
)

func TestStartOverAPIAuthenticatesAndKeepsPrivateReviewTenantScoped(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "draft-api")
	for range 3 {
		insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		})
	}

	request := models.CreateTaxonomyDraftRequest{
		TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1, ActorID: "fixture-owner", MutationID: uuid.New(),
	}
	endpoint := fixture.harness.server.URL + "/v1/taxonomy/drafts"
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, "", request, http.StatusUnauthorized, nil)

	var draft models.TaxonomyDraft
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.apiKey, request, http.StatusAccepted, &draft)
	require.Equal(t, "building", draft.State)
	require.Equal(t, fixture.tree.runID, draft.BaseRunID)

	var review models.TaxonomyDraftReview

	resource := endpoint + "/" + draft.ID.String()
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, resource+"?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.Equal(t, draft.ID, review.Draft.ID)
	require.EqualValues(t, 3, review.Job.RecordCount)
	require.Nil(t, review.Tree)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, resource+"?tenant_id=foreign-dataset",
		fixture.harness.apiKey, nil, http.StatusNotFound, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, resource+"?tenant_id="+fixture.tenant+"&limit=1",
		fixture.harness.apiKey, nil, http.StatusBadRequest, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.apiKey, map[string]any{
		"tenant_id": fixture.tenant, "tree_id": fixture.tree.rootID, "expected_revision": 1, "actor_id": "fixture-owner",
		"mutation_id": uuid.New(), "minimum_answer_count": 1,
	}, http.StatusBadRequest, nil)
	action := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, resource+"/apply", fixture.harness.apiKey, action, http.StatusConflict, nil)
	action.MutationID = uuid.New()

	var discarded models.TaxonomyDraft
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, resource+"/discard", fixture.harness.apiKey, action, http.StatusOK, &discarded)
	require.Equal(t, "discarded", discarded.State)
	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID)
}
