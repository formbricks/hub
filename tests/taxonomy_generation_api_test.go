package tests

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/api/handlers"
	"github.com/formbricks/hub/internal/api/middleware"
	"github.com/formbricks/hub/internal/api/routes"
	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestInitialGenerationAPIAdmitsOriginalsWithoutAnEmbeddingModelOrInlineCompute(t *testing.T) {
	harness := setupTaxonomyAPIServer(t)
	scope := uniqueDirectoryTaxonomyScope("initial-api-originals")
	cleanupTaxonomyTenant(t.Context(), t, harness.db, scope.TenantID)

	for range 200 {
		insertScopeFeedbackRecord(t.Context(), t, harness.db, models.TaxonomyScope{
			TenantID: scope.TenantID, SourceType: "api", SourceID: "initial-import", FieldID: "answer",
		})
	}

	jobs := repository.NewTaxonomyJobsRepository(harness.db, models.DefaultTaxonomyProcessingLimits())
	svc := service.NewTaxonomyService(service.NewTaxonomyServiceParams{
		OrganizationPolicy: func(context.Context, string) (bool, error) { return true, nil },
		Repo:               harness.repo, Starter: harness.starter, GenerationJobs: jobs,
	})
	mux := http.NewServeMux()
	routes.RegisterPublicTaxonomy(mux, handlers.NewTaxonomyHandler(handlers.TaxonomyHandlerDependencies{
		Service: svc, RecordTaxonomy: svc, Jobs: service.NewTaxonomyJobsService(jobs, true),
	}))
	server := httptest.NewServer(middleware.Auth(harness.apiKey)(mux))
	t.Cleanup(server.Close)

	var fields models.TaxonomyFieldsResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodGet,
		server.URL+"/v1/taxonomy/fields?tenant_id="+scope.TenantID, harness.apiKey,
		nil, http.StatusOK, &fields)
	require.NotEmpty(t, fields.Data)
	require.Equal(t, 200, fields.Data[0].RecordCount)
	require.Zero(t, fields.Data[0].EmbeddingCount)

	var admitted models.CreateTaxonomyRunResponse

	blankLabel := "   "
	request := models.CreateTaxonomyRunRequest{TaxonomyScope: scope, FieldLabel: &blankLabel}
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, server.URL+"/v1/taxonomy/runs", harness.apiKey,
		request, http.StatusAccepted, &admitted)
	require.Equal(t, models.TaxonomyRunStatusRunning, admitted.Run.Status)
	require.Equal(t, 200, admitted.Run.RecordCount)
	require.NotNil(t, admitted.Run.FieldLabel)
	require.Equal(t, "All feedback", *admitted.Run.FieldLabel)
	require.Zero(t, admitted.Run.EmbeddingCount)
	require.Empty(t, harness.starter.startedRunIDs(), "admission must not dispatch the legacy in-memory generation task")

	var params struct {
		JobID uuid.UUID `json:"classification_job_id"`
	}
	require.NoError(t, json.Unmarshal(admitted.Run.Params, &params))
	job, err := jobs.GetJob(t.Context(), scope.TenantID, params.JobID)
	require.NoError(t, err)
	require.Equal(t, "initial", job.Kind)
	require.Equal(t, admitted.Run.ID, job.RunID)

	var progress models.TaxonomyJob

	endpoint := server.URL + "/v1/taxonomy/jobs/" + job.ID.String() + "?tenant_id="
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint+scope.TenantID, harness.apiKey, nil, http.StatusOK, &progress)
	require.Equal(t, admitted.Run.ID, progress.RunID)
	requestTaxonomyJSON(t.Context(), t, http.MethodGet, endpoint+"foreign-dataset", harness.apiKey, nil, http.StatusNotFound, nil)
	runnable, err := jobs.ListRunnableClassificationJobs(t.Context())
	require.NoError(t, err)
	require.Contains(t, runnable, models.TaxonomyRunnableJob{TenantID: scope.TenantID, ID: job.ID})

	var coalesced models.CreateTaxonomyRunResponse
	requestTaxonomyJSON(t.Context(), t, http.MethodPost, server.URL+"/v1/taxonomy/runs", harness.apiKey,
		request, http.StatusOK, &coalesced)
	require.True(t, coalesced.InProgress)
	require.Equal(t, admitted.Run.ID, coalesced.Run.ID)
}
