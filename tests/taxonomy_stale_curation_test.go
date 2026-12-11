package tests

import (
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/formbricks/hub/internal/models"
	"github.com/formbricks/hub/internal/repository"
	"github.com/formbricks/hub/internal/service"
)

func TestCuratedTreeRejectsPublicationComputedBeforeRename(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	scope := uniqueDirectoryTaxonomyScope("curated-stale-publication")
	cleanupTaxonomyTenant(ctx, t, harness.db, scope.TenantID)
	live := seedDirectoryTree(ctx, t, harness.db, scope.TenantID, "directory", "Product", "Access")
	activateDirectoryRun(ctx, t, harness.db, scope.TenantID, live.runID)
	recordID := seedEmbeddedFeedback(ctx, t, harness, scope, 1)[0]
	runID := startRunForScope(ctx, t, harness, scope)
	materializeTaxonomyRunInput(ctx, t, harness, runID)

	var mutation models.TaxonomyTopicMutationResponse
	requestTaxonomyJSON(ctx, t, http.MethodPatch,
		harness.server.URL+"/v1/taxonomy/topics/"+live.topicID.String(), harness.apiKey,
		models.RenameTaxonomyTopicRequest{
			TenantID:         scope.TenantID,
			ActorID:          "analyst",
			ExpectedRevision: 1,
			MutationID:       uuid.New(),
			Label:            "Customer experience",
		}, http.StatusOK, &mutation)

	response := doTaxonomyRequest(ctx, t, http.MethodPut,
		harness.server.URL+"/internal/v1/taxonomy/runs/"+runID.String()+"/result", harness.internalToken,
		validTaxonomyResult(recordID))
	defer func() { require.NoError(t, response.Body.Close()) }()

	require.Equal(t, http.StatusConflict, response.StatusCode)

	terminal, err := harness.repo.GetRunForTenant(ctx, runID, scope.TenantID)
	require.NoError(t, err)
	require.Equal(t, models.TaxonomyRunStatusFailed,
		terminal.Status, "callback conflict must commit terminalization without a worker failure callback")

	var tree models.TaxonomyTopicsResponse
	requestTaxonomyJSON(ctx, t, http.MethodGet,
		taxonomyURL(harness.server.URL, "/v1/taxonomy/topics", url.Values{"tenant_id": {scope.TenantID}}),
		harness.apiKey, nil, http.StatusOK, &tree)
	require.Equal(t, live.rootID, tree.TreeID)
	require.Equal(t, "Customer experience", tree.Root.Children[0].Label)
}

func TestTaxonomySnapshotRejectsNewlyExcludedAnswer(t *testing.T) {
	ctx := t.Context()
	harness := setupTaxonomyAPIServer(t)
	scope := uniqueTaxonomyScope("curated-input-provenance")
	cleanupTaxonomyTenant(ctx, t, harness.db, scope.TenantID)
	recordID := seedEmbeddedFeedback(ctx, t, harness, scope, 1)[0]
	runID := startRunForScope(ctx, t, harness, scope)
	materializeTaxonomyRunInput(ctx, t, harness, runID)
	// Source corrections can restore authoritative choice provenance after dispatch.
	// The feedback is retained, but must no longer be sent or linked as original text.
	records := service.NewFeedbackRecordsService(repository.NewFeedbackRecordsRepository(harness.db),
		harness.embeddingsRepo, "", nil, nil, "", 0, "en-US")
	_, err := records.UpdateFeedbackRecord(ctx, recordID,
		&models.UpdateFeedbackRecordRequest{
			Metadata: json.RawMessage(`{"question_type":"multipleChoiceSingle","answer_origin":"choice"}`),
		})
	require.NoError(t, err)

	for _, operation := range []struct {
		method, path string
		body         any
	}{
		{http.MethodGet, "/input", nil},
		{http.MethodPut, "/result", validTaxonomyResult(recordID)},
	} {
		t.Run(operation.path, func(t *testing.T) {
			response := doTaxonomyRequest(ctx, t, operation.method,
				harness.server.URL+"/internal/v1/taxonomy/runs/"+runID.String()+operation.path,
				harness.internalToken, operation.body)
			defer func() { require.NoError(t, response.Body.Close()) }()

			require.Equal(t, http.StatusConflict, response.StatusCode)
		})
	}
}
