package tests

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/api/handlers"
	"github.com/formbricks/hub/internal/api/middleware"
	"github.com/formbricks/hub/internal/api/routes"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/service"
)

func TestGenerationRequiresTwoHundredEligibleOriginalAnswers(t *testing.T) {
	ctx := context.Background()
	harness := setupTaxonomyAPIServer(t)
	scope := uniqueDirectoryTaxonomyScope("generation-200")
	cleanupTaxonomyTenant(ctx, t, harness.db, scope.TenantID)
	seedEmbeddedFeedback(ctx, t, harness, scope, 199)
	// Use the production answer threshold; the shared harness lowers only its own fixture threshold.
	svc := service.NewTaxonomyService(service.NewTaxonomyServiceParams{
		Repo: harness.repo, Starter: harness.starter, EmbeddingModel: taxonomyEmbeddingModel,
		MinimumEmbeddingCount: 2,
	})
	mux := http.NewServeMux()
	routes.RegisterPublicTaxonomy(mux, handlers.NewTaxonomyHandler(handlers.TaxonomyHandlerDependencies{Service: svc, RecordTaxonomy: svc}))

	server := httptest.NewServer(middleware.Auth(harness.apiKey)(mux))
	defer server.Close()

	request := models.CreateTaxonomyRunRequest{TaxonomyScope: scope}

	below := doTaxonomyRequest(ctx, t, http.MethodPost, server.URL+"/v1/taxonomy/runs", harness.apiKey, request)
	defer func() { require.NoError(t, below.Body.Close()) }()

	require.Equal(t, http.StatusBadRequest, below.StatusCode, "199 originals cannot generate")
	require.Empty(t, harness.starter.startedRunIDs())

	seedEmbeddedFeedback(ctx, t, harness, scope, 1)

	atBoundary := doTaxonomyRequest(ctx, t, http.MethodPost, server.URL+"/v1/taxonomy/runs", harness.apiKey, request)
	defer func() { require.NoError(t, atBoundary.Body.Close()) }()

	require.Equal(t, http.StatusAccepted, atBoundary.StatusCode)
	require.Len(t, harness.starter.startedRunIDs(), 1)
}
