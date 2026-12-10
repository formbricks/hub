package tests

import (
	"net/http"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestStartOverCurrentReviewRecoversPrivateDraftWithoutBrowserState(t *testing.T) {
	fixture := newStartOverFixture(t, "current-review")
	endpoint := fixture.harness.server.URL + "/v1/taxonomy/drafts?tenant_id=" + fixture.tenant
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, "", nil, http.StatusUnauthorized, nil)

	var review models.TaxonomyDraftReview
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.Equal(t, fixture.draft.ID, review.Draft.ID)
	require.Equal(t, "building", review.Draft.State)
	require.Nil(t, review.Tree)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, fixture.harness.server.URL+"/v1/taxonomy/drafts?tenant_id=foreign-dataset",
		fixture.harness.apiKey, nil, http.StatusNotFound, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint+"&limit=1", fixture.harness.apiKey, nil, http.StatusBadRequest, nil)
	_, err := fixture.jobs.DiscardDraft(t.Context(), fixture.draft.ID, models.TaxonomyDraftActionRequest{
		TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New(),
	})
	require.NoError(t, err)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusNotFound, nil)
}

func TestStartOverCurrentReviewReusesFreshnessAndRemainsAvailableWithoutCompute(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "current-review-ready")
	server := draftTransportServer(t, fixture.classificationJobFixture, false)
	endpoint := server.URL + "/v1/taxonomy/drafts?tenant_id=" + fixture.tenant

	var review models.TaxonomyDraftReview
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.Equal(t, fixture.draft.ID, review.Draft.ID)
	require.Equal(t, "ready", review.Draft.State)
	require.False(t, review.RequiresRebuild)
	require.NotNil(t, review.Tree)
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
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.True(t, review.RequiresRebuild)
	require.Nil(t, review.Tree)
}

func TestStartOverCurrentReviewTracksCatchupAndHidesAppliedDrafts(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "current-review-apply")
	action := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}
	applying, err := fixture.jobs.ApplyDraft(t.Context(), fixture.draft.ID, action)
	require.NoError(t, err)

	endpoint := fixture.harness.server.URL + "/v1/taxonomy/drafts?tenant_id=" + fixture.tenant

	var review models.TaxonomyDraftReview
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.Equal(t, "applying", review.Draft.State)
	require.Equal(t, applying.JobID, review.Job.ID)
	require.NotNil(t, review.Tree)
	finished, err := service.NewTaxonomyClassificationJobs(fixture.jobs, fixture.client).
		ProcessBatch(t.Context(), fixture.tenant, applying.JobID)
	require.NoError(t, err)
	require.True(t, finished)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint, fixture.harness.apiKey, nil, http.StatusNotFound, nil)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		fixture.harness.server.URL+"/v1/taxonomy/drafts/"+fixture.draft.ID.String()+"?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.Equal(t, "applied", review.Draft.State)
	require.NotNil(t, review.Tree)
}
