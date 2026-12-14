package tests

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/api/handlers"
	"github.com/formbricks/hub/internal/api/middleware"
	"github.com/formbricks/hub/internal/api/routes"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func draftTransportServer(t *testing.T, fixture classificationJobFixture, configured bool) *httptest.Server {
	t.Helper()

	handler := handlers.NewTaxonomyHandler(handlers.TaxonomyHandlerDependencies{
		Drafts: service.NewTaxonomyDraftsService(service.NewTaxonomyDraftsServiceParams{Repo: fixture.jobs, Configured: configured}),
	})
	mux := http.NewServeMux()
	routes.RegisterPublicTaxonomy(mux, handler)
	server := httptest.NewServer(middleware.Auth(fixture.harness.apiKey)(mux))
	t.Cleanup(server.Close)

	return server
}

func TestStartOverAPIProductionThresholdCountsTwoHundredOriginalsWithoutEmbeddings(t *testing.T) {
	fixture := newLiveClassificationFixture(t, "draft-api-production-threshold", withTaxonomyEmbeddingModel(""))
	for range 199 {
		insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
			TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
		})
	}

	server := draftTransportServer(t, fixture, true)
	input := models.CreateTaxonomyDraftRequest{
		TenantID: fixture.tenant, TreeID: fixture.tree.rootID, ExpectedRevision: 1, ActorID: "fixture-owner", MutationID: uuid.New(),
	}
	endpoint := server.URL + "/v1/taxonomy/drafts"
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.apiKey, input, http.StatusBadRequest, nil)
	insertScopeFeedbackRecord(t.Context(), t, fixture.harness.db, models.TaxonomyScope{
		TenantID: fixture.tenant, SourceType: "api", SourceID: "import", FieldID: "feedback",
	})

	var draft models.TaxonomyDraft
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.apiKey, input, http.StatusAccepted, &draft)

	var review models.TaxonomyDraftReview
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint+"/"+draft.ID.String()+"?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.EqualValues(t, 200, review.Job.RecordCount)
	require.EqualValues(t, 200, review.Job.DiscoveryRecordCount)
	require.Empty(t, fixture.harness.starter.startedRunIDs())
	live, err := fixture.harness.repo.GetTopics(t.Context(), fixture.tenant)
	require.NoError(t, err)
	require.Equal(t, fixture.tree.runID, live.RunID)
}

func TestStartOverReviewAndDiscardRemainAvailableWhenComputeIsDisabled(t *testing.T) {
	fixture := newReadyStartOverFixture(t, "draft-api-compute-disabled")
	server := draftTransportServer(t, fixture.classificationJobFixture, false)
	endpoint := server.URL + "/v1/taxonomy/drafts"
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, endpoint, fixture.harness.apiKey,
		fixture.input.Request, http.StatusServiceUnavailable, nil)
	resource := endpoint + "/" + fixture.draft.ID.String()

	var review models.TaxonomyDraftReview
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, resource+"?tenant_id="+fixture.tenant,
		fixture.harness.apiKey, nil, http.StatusOK, &review)
	require.NotNil(t, review.Tree)

	action := models.TaxonomyDraftActionRequest{TenantID: fixture.tenant, ActorID: "fixture-owner", MutationID: uuid.New()}
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, resource+"/apply", fixture.harness.apiKey, action, http.StatusServiceUnavailable, nil)
	action.MutationID = uuid.New()

	var discarded models.TaxonomyDraft
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, resource+"/discard", fixture.harness.apiKey, action, http.StatusOK, &discarded)
	require.Equal(t, "discarded", discarded.State)
}
